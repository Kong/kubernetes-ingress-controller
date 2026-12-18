package util_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"testing"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/require"

	"github.com/kong/kubernetes-ingress-controller/v3/internal/util"
)

func TestIsAdminAPIUnavailableErr(t *testing.T) {
	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil",
			err:      nil,
			expected: false,
		},
		{
			name:     "context canceled",
			err:      fmt.Errorf("wrapped: %w", context.Canceled),
			expected: true,
		},
		{
			name:     "context deadline exceeded",
			err:      fmt.Errorf("wrapped: %w", context.DeadlineExceeded),
			expected: true,
		},
		{
			name:     "dial error",
			err:      fmt.Errorf("making HTTP request: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}),
			expected: true,
		},
		{
			name:     "url error",
			err:      fmt.Errorf("making HTTP request: %w", &url.Error{Op: "Get", URL: "http://kong:8001", Err: errors.New("EOF")}),
			expected: true,
		},
		{
			name:     "API error",
			err:      kong.NewAPIError(http.StatusNotFound, "Not found"),
			expected: false,
		},
		{
			name:     "API error with 5xx status",
			err:      kong.NewAPIError(http.StatusInternalServerError, "An unexpected error occurred"),
			expected: false,
		},
		{
			name:     "other error",
			err:      errors.New("failed to decode response"),
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, util.IsAdminAPIUnavailableErr(tc.err))
		})
	}
}
