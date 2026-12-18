//go:build envtest

package envtest

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"go.uber.org/zap/zaptest/observer"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kong/kubernetes-ingress-controller/v3/internal/manager/consts"
	"github.com/kong/kubernetes-ingress-controller/v3/pkg/manager"
	testhelpers "github.com/kong/kubernetes-ingress-controller/v3/test/helpers"
	"github.com/kong/kubernetes-ingress-controller/v3/test/helpers/certificate"
	"github.com/kong/kubernetes-ingress-controller/v3/test/internal/helpers"
)

// TestManagerDoesntStartUntilKubernetesAPIReachable ensures that the manager and its Runnables are not start until the
// Kubernetes API server is reachable.
func TestManagerDoesntStartUntilKubernetesAPIReachable(t *testing.T) {
	t.Parallel()

	scheme := Scheme(t, WithKong)
	envcfg := Setup(t, scheme)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t.Log("Setting up a proxy for Kubernetes API server so that we can interrupt it")
	u, err := url.Parse(envcfg.Host)
	require.NoError(t, err)
	apiServerProxy, err := helpers.NewTCPProxy(u.Host)
	require.NoError(t, err)
	go func() {
		err := apiServerProxy.Run(ctx)
		assert.NoError(t, err)
	}()
	apiServerProxy.StopHandlingConnections()

	t.Log("Replacing Kubernetes API server address with the proxy address")
	envcfg.Host = fmt.Sprintf("https://%s", apiServerProxy.Address())

	loggerHook := RunManager(ctx, t, envcfg, AdminAPIOptFns())
	hasLog := func(expectedLog string) bool {
		return lo.ContainsBy(loggerHook.All(), func(entry observer.LoggedEntry) bool {
			return strings.Contains(entry.Message, expectedLog)
		})
	}

	t.Log("Ensuring manager is waiting for Kubernetes API to be ready")
	const expectedKubernetesAPICheckErrorLog = "Retrying Kubernetes API readiness check after error"
	require.Eventually(t, func() bool { return hasLog(expectedKubernetesAPICheckErrorLog) }, time.Minute, time.Millisecond)

	t.Log("Ensure manager hasn't been started yet and no config sync has happened")
	const configurationSyncedToKongLog = "Successfully synced configuration to Kong"
	const startingManagerLog = "Starting manager"
	require.False(t, hasLog(configurationSyncedToKongLog))
	require.False(t, hasLog(startingManagerLog))

	t.Log("Starting accepting connections in Kubernetes API proxy so that manager can start")
	apiServerProxy.StartHandlingConnections()

	t.Log("Ensuring manager has been started and config sync has happened")
	require.Eventually(t, func() bool {
		return hasLog(startingManagerLog) &&
			hasLog(configurationSyncedToKongLog)
	}, time.Minute, time.Millisecond)
}

func TestManager_NoLeakedGoroutinesAfterContextCancellation(t *testing.T) {
	// Goroutines leaked by earlier tests in this package (e.g. managers run with GracefulShutdownTimeout=0 hit
	// https://github.com/kubernetes-sigs/controller-runtime/issues/3218) must not fail this test, which only
	// checks the goroutines started by its own manager. Must be the first statement of the test.
	ignorePreexisting := goleak.IgnoreCurrent()

	ts := NewTelemetryServer(t)
	ts.Start(t.Context(), t)

	// Not using t.Parallel() because goleak.VerifyNone(t) does not work with parallel tests.
	t.Cleanup(func() {
		ts.Stop(t)
		t.Logf("Checking for goroutine leaks")
		// Some goroutines exit asynchronously after the manager has stopped, e.g. client-go workqueue's
		// updateUnfinishedWorkLoop notices the queue shutdown only on its next tick (every 500ms), which is
		// longer than goleak's built-in retry window (~0.5s). Give them time to exit before reporting leaks.
		deadline := time.Now().Add(consts.DefaultGracefulShutdownTimeout)
		for goleak.Find(ignorePreexisting) != nil && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		goleak.VerifyNone(t, ignorePreexisting)
	})

	scheme := Scheme(t, WithKong)
	envcfg := Setup(t, scheme)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	diagnosticsServerPort := testhelpers.GetFreePort(t)
	webhookServerPort := testhelpers.GetFreePort(t)
	webhookCert, webhookKey := certificate.MustGenerateCertPEMFormat(
		certificate.WithDNSNames("localhost"),
	)
	ctx = ctrllog.IntoContext(ctx, testr.New(t))
	t.Log("Running the manager")
	m := SetupManager(ctx, t, manager.NewRandomID(), envcfg, AdminAPIOptFns(),
		WithDefaultEnvTestsConfig(envcfg),
		WithDiagnosticsServer(diagnosticsServerPort),
		WithAdmissionWebhookEnabled(webhookKey, webhookCert, webhookServerPort),
		WithTelemetry(ts.Endpoint(), 100*time.Millisecond),
		// A non-zero graceful shutdown timeout (WithDefaultEnvTestsConfig sets 0) makes the manager wait for all
		// runnables to exit and drain their errors before Run returns. With 0, controller-runtime (< v0.22) leaves
		// runnables blocked on sending errors and goroutines waiting for them forever:
		// https://github.com/kubernetes-sigs/controller-runtime/issues/3218
		// It must be passed after WithDefaultEnvTestsConfig to take effect.
		WithGracefulShutdownTimeout(consts.DefaultGracefulShutdownTimeout),
	)
	runErr := make(chan error, 1)
	go func() {
		runErr <- m.Run(ctx)
	}()

	t.Log("Waiting for the manager to become ready")
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		require.NoError(t, m.IsReady())
	}, time.Minute, time.Millisecond)

	const (
		waitTime = 3 * time.Second
		tickTime = 10 * time.Millisecond
	)
	t.Log("Waiting for the anonymous reports to become ready")
	require.Eventuallyf(t, func() bool {
		select {
		case <-ts.ReportChan():
			return true
		case <-time.After(tickTime):
			return false
		}
	}, waitTime, tickTime, "telemetry report never matched expected value")

	t.Log("Cancelling context")
	cancel()

	t.Logf("Waiting for the manager to stop gracefully, this should happen within %f seconds",
		consts.DefaultGracefulShutdownTimeout.Seconds(),
	)
	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(2 * consts.DefaultGracefulShutdownTimeout):
		require.Fail(t, "manager did not stop in time after context cancellation")
	}
}
