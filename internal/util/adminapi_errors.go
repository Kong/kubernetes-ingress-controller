package util

import (
	"context"
	"errors"
	"net"
)

// IsAdminAPIUnavailableErr tells whether err returned by a Kong Admin API call means that no response was received from
// the Admin API: the context was cancelled or its deadline was exceeded, or a transport-level error occurred
// (dial failure, connection refused or reset, I/O timeout, TLS handshake failure, etc.).
//
// Errors carrying an HTTP response from the Admin API (e.g. *kong.APIError for a 404) are not considered as such,
// as they prove the Admin API is reachable. Callers can use this to stop issuing further requests to an
// Admin API which is not going to respond, instead of waiting for each of them to time out.
func IsAdminAPIUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// *url.Error returned by http.Client.Do implements net.Error as well.
	var netErr net.Error
	return errors.As(err, &netErr)
}
