package configfetcher

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/kong/kubernetes-ingress-controller/v3/internal/adminapi"
)

// startHangingAdminAPI starts an Admin API that accepts connections but never responds,
// simulating a gateway which is unresponsive.
func startHangingAdminAPI(t *testing.T) *adminapi.Client {
	t.Helper()

	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	// Cleanups run in LIFO order: unblock handlers first, then close the server.
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(done) })

	client, err := adminapi.NewTestClient(server.URL)
	require.NoError(t, err)
	return client
}

func TestTryFetchingValidConfigFromGateways_GatewayRequestTimeout(t *testing.T) {
	const timeout = 200 * time.Millisecond

	clients := []*adminapi.Client{
		startHangingAdminAPI(t),
		startHangingAdminAPI(t),
	}
	fetcher := NewDefaultKongLastGoodConfigFetcher(false, "").WithGatewayRequestTimeout(timeout)

	start := time.Now()
	err := fetcher.TryFetchingValidConfigFromGateways(t.Context(), logr.Discard(), clients, nil)
	elapsed := time.Since(start)

	require.Error(t, err)
	require.Less(t, elapsed, 10*timeout, "fetching should be bounded by the per-gateway timeout")
	_, ok := fetcher.LastValidConfig()
	require.False(t, ok)
}
