package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/kong/go-database-reconciler/pkg/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	managercfg "github.com/kong/kubernetes-ingress-controller/v3/pkg/manager/config"
	testhelpers "github.com/kong/kubernetes-ingress-controller/v3/test/helpers"
)

// TestDiagnosticsServer_ConfigDumps tests that the diagnostics server can receive and serve config dumps.
// It's primarily to test that write and read operations run simultaneously do not fall into a race condition.
func TestDiagnosticsServer_ConfigDumps(t *testing.T) {
	ctx := t.Context()

	client, port := setupTestServer(ctx, t)
	configsCh := client.Configs

	// Use a WaitGroup to ensure that both the write and read operations are run simultaneously.
	readWriteWg := sync.WaitGroup{}
	readWriteWg.Add(2)

	// Write 1000 config dumps to the Server.
	const configDumpsToWrite = 1000
	go func() {
		readWriteWg.Done()
		readWriteWg.Wait()

		failed := false
		for range configDumpsToWrite {
			failed = !failed // Toggle failed flag.
			configsCh <- ConfigDump{
				Config:          file.Content{},
				Meta:            DumpMeta{Failed: failed},
				RawResponseBody: []byte("fake error body"),
			}
		}
	}()
	t.Log("Started writing config dumps")

	readWriteWg.Done()
	readWriteWg.Wait()

	httpClient := &http.Client{}
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		resp, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/successful", port))
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		resp, err = httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/failed", port))
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		resp, err = httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/raw-error", port))
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}, time.Second*5, time.Millisecond*10)
}

// TestDiagnosticsServer_Diffs tests the diff endpoint using fake data.
func TestDiagnosticsServer_Diffs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, port := setupTestServer(ctx, t)
	diffCh := client.Diffs

	// initially write the max number of cached diffs
	configDumpsToWrite := diffHistorySize
	configDiffs := map[string]ConfigDiff{}
	var first, last string
	init := sync.Once{}
	for i := 0; i < configDumpsToWrite; i++ {
		diff := testConfigDiff()
		configDiffs[diff.Hash] = diff
		init.Do(func() { first = diff.Hash })
		diffCh <- diff
		last = diff.Hash
	}

	// Wait for all diffs to be processed by the collector before making HTTP requests.
	// This prevents race conditions where the HTTP handler might return data before all
	// diffs have been stored in the collector's diff map.
	httpClient := &http.Client{}
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		resp, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/diff-report", port))
		require.NoError(t, err)
		defer resp.Body.Close()

		got := DiffResponse{}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))

		// Check that all sent diffs have been processed.
		require.Len(t, got.Available, configDumpsToWrite, "expected all %d diffs to be available", configDumpsToWrite)
	}, time.Second*5, time.Millisecond*10, "all diffs should be processed")

	// Request the diff report.

	resp, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/diff-report", port))
	require.NoError(t, err)
	defer resp.Body.Close()

	b := new(bytes.Buffer)
	_, err = b.ReadFrom(resp.Body)
	require.NoError(t, err)
	got := DiffResponse{}
	require.NoError(t, json.Unmarshal(b.Bytes(), &got))

	// the diff returned should be the last one sent
	require.Equal(t, last, got.ConfigHash)

	// Having gotten a response, check that its available list contains all the diffs we've sent, and that we have the
	// expected number of diffs.
	actual := map[string]interface{}{}
	for _, available := range got.Available {
		actual[available.ConfigHash] = nil
	}
	require.Equal(t, len(actual), len(configDiffs))
	for expected := range configDiffs {
		_, ok := actual[expected]
		require.Truef(t, ok, "expected hash %s not found in report", expected)
	}

	// send an additional diff and confirm that the ring buffer clears out an item, so its length does not exceed the max
	extra := testConfigDiff()
	configDiffs[extra.Hash] = extra
	diffCh <- extra

	// Wait for the extra diff to be processed before checking the results.
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		resp, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/diff-report?hash=%s", port, extra.Hash))
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "extra diff should be available")
	}, time.Second*5, time.Millisecond*10, "extra diff should be processed")

	second, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/diff-report", port))
	require.NoError(t, err)
	defer second.Body.Close()

	b = new(bytes.Buffer)
	_, err = b.ReadFrom(second.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b.Bytes(), &got))
	require.Equal(t, len(got.Available), diffHistorySize)

	// confirm that the by hash endpoints cannot retrieve the last diff sent, and get a 404 for the first (now discarded)
	// diff sent
	third, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/diff-report?hash=%s", port, extra.Hash))
	require.NoError(t, err)
	defer third.Body.Close()
	require.Equal(t, third.StatusCode, http.StatusOK)

	fourth, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/config/diff-report?hash=%s", port, first))
	require.NoError(t, err)
	defer fourth.Body.Close()
	require.Equal(t, fourth.StatusCode, http.StatusNotFound)
}

// TestDiagnosticsServer_PprofEndpoints tests that the pprof endpoints serve actual profiles
// and not the index page. Regression test for https://github.com/Kong/kubernetes-ingress-controller/issues/8061.
func TestDiagnosticsServer_PprofEndpoints(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	port := testhelpers.GetFreePort(t)

	s := NewServer(logr.Discard(), ServerConfig{
		ProfilingEnabled: true,
		ListenerPort:     port,
	})

	go func() {
		err := s.Listen(ctx)
		require.NoError(t, err)
	}()

	require.EventuallyWithT(t, func(t *assert.CollectT) {
		conn, err := net.Dial("tcp", fmt.Sprintf("localhost:%d", port))
		if !assert.NoError(t, err) {
			return
		}
		conn.Close()
	}, 5*time.Second, 100*time.Millisecond, "Server should be ready")

	httpClient := &http.Client{}
	for _, endpoint := range []string{
		"allocs",
		"block",
		"goroutine",
		"heap",
		"mutex",
		"threadcreate",
	} {
		t.Run(endpoint, func(t *testing.T) {
			resp, err := httpClient.Get(fmt.Sprintf("http://localhost:%d/debug/pprof/%s?debug=1", port, endpoint))
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NotContains(t, string(body), "<html>", "endpoint %s returned the pprof index page instead of a profile", endpoint)
			require.NotEmpty(t, body, "endpoint %s returned an empty profile", endpoint)
			require.NotContains(t, resp.Header.Get("Content-Type"), "text/html", "endpoint %s returned the pprof index page instead of a profile", endpoint)
		})
	}
}

func testConfigDiff() ConfigDiff {
	return ConfigDiff{
		Hash:      uuid.Must(uuid.NewV7()).String(),
		Timestamp: time.Now().Format(time.RFC3339),
		Entities: []EntityDiff{
			{
				Action: "fakeaction1",
				Diff:   "fakediff1",
			},
			{
				Action: "fakeaction2",
				Diff:   "fakediff2",
			},
		},
	}
}

// setupTestServer sets up a diagnostics server for testing. It returns a client attached to it and the port it's running on.
func setupTestServer(ctx context.Context, t *testing.T) (Client, int) {
	diagnosticsCollector := NewCollector(logr.Discard(), managercfg.Config{
		DumpSensitiveConfig: true,
	})
	diagnosticsHandler := NewConfigDiagnosticsHTTPHandler(diagnosticsCollector, true)

	port := testhelpers.GetFreePort(t)
	t.Logf("Obtained a free port: %d", port)

	s := NewServer(logr.Discard(), ServerConfig{
		ListenerPort: port,
	}, WithConfigDiagnostics(diagnosticsHandler))
	client := diagnosticsCollector.Client()

	go func() {
		err := s.Listen(ctx)
		require.NoError(t, err)
	}()
	t.Log("Started diagnostics server")

	go func() {
		err := diagnosticsCollector.Start(ctx)
		require.NoError(t, err)
	}()
	t.Log("Started diagnostics collector")

	// Wait for the server to be ready
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		conn, err := net.Dial("tcp", fmt.Sprintf("localhost:%d", port))
		if !assert.NoError(c, err) {
			return
		}
		conn.Close()
	}, 5*time.Second, 100*time.Millisecond, "Server should be ready")

	return client, port
}
