package multiinstance_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kong/kubernetes-ingress-controller/v3/pkg/manager"
	"github.com/kong/kubernetes-ingress-controller/v3/pkg/manager/multiinstance"
)

// TestDiagnosticsServer_PprofEndpoints tests that the diagnostics server serves actual pprof
// profiles and not the index page. Regression test for
// https://github.com/Kong/kubernetes-ingress-controller/issues/8061.
func TestDiagnosticsServer_PprofEndpoints(t *testing.T) {
	server := multiinstance.NewDiagnosticsServer(0, multiinstance.WithPprofHandler())
	instanceID, err := manager.NewID("test-instance")
	require.NoError(t, err)
	server.RegisterInstance(instanceID, nil)

	for _, endpoint := range []string{
		"allocs",
		"block",
		"goroutine",
		"heap",
		"mutex",
		"threadcreate",
	} {
		t.Run(endpoint, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/debug/pprof/"+endpoint+"?debug=1", nil)
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, req)

			resp := recorder.Result()
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NotContains(t, string(body), "<html>", "endpoint %s returned the pprof index page instead of a profile", endpoint)
			require.NotEmpty(t, body, "endpoint %s returned an empty profile", endpoint)
			require.NotContains(t, resp.Header.Get("Content-Type"), "text/html", "endpoint %s returned the pprof index page instead of a profile", endpoint)
		})
	}

	// The index page should still be served at the root.
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, req)

	resp := recorder.Result()
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, recorder.Header().Get("Content-Type"), "text/html")
}
