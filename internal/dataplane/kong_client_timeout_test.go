package dataplane

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/require"

	"github.com/kong/kubernetes-ingress-controller/v3/internal/adminapi"
	"github.com/kong/kubernetes-ingress-controller/v3/internal/dataplane/deckgen"
	"github.com/kong/kubernetes-ingress-controller/v3/internal/dataplane/kongstate"
	"github.com/kong/kubernetes-ingress-controller/v3/test/mocks"
)

// TestKongClient_Update_UnresponsiveGateway ensures that generating the configuration for a gateway whose Admin API
// accepts connections but never responds (e.g. a stale keep-alive connection to a gone gateway) is bounded by
// the request timeout instead of blocking the update indefinitely.
func TestKongClient_Update_UnresponsiveGateway(t *testing.T) {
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

	gatewayClient, err := adminapi.NewTestClient(server.URL)
	require.NoError(t, err)

	configBuilder := newMockKongConfigBuilder()
	// A plugin requires fetching its schema from the gateway's Admin API to fill in its defaults.
	configBuilder.kongState = &kongstate.KongState{
		Plugins: []kongstate.Plugin{
			{Plugin: kong.Plugin{Name: kong.String("key-auth")}},
		},
	}
	updateStrategyResolver := mocks.NewUpdateStrategyResolver()
	kongClient := setupTestKongClient(t,
		updateStrategyResolver,
		&mockGatewayClientsProvider{gatewayClients: []*adminapi.Client{gatewayClient}},
		mocks.ConfigurationChangeDetector{ConfigurationChanged: true},
		configBuilder,
		nil,
		&mockKongLastValidConfigFetcher{},
	)

	start := time.Now()
	err = kongClient.Update(t.Context())
	elapsed := time.Since(start)

	require.ErrorIs(t, err, deckgen.ErrAdminAPIUnavailable)
	// setupTestKongClient configures a 1s request timeout.
	require.Less(t, elapsed, 5*time.Second, "update should be bounded by the request timeout")
	_, updated := updateStrategyResolver.LastUpdatedContentForURL(gatewayClient.BaseRootURL())
	require.False(t, updated, "configuration should not be sent when generating it failed")
}
