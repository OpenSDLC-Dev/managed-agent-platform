package platformclient

import (
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"time"
)

func retryableRead(err error) bool {
	var status *Error
	if errors.As(err, &status) {
		switch status.StatusCode {
		case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
			return true
		default:
			return status.StatusCode >= 500
		}
	}
	var transport *url.Error
	return errors.As(err, &transport)
}

// RetryDelay shares the two quick backoffs used by reads and heartbeats.
// Each caller decides which errors are safe to retry and owns its deadline.
// Server hints take precedence over the jittered 500 ms and 1 s defaults.
func RetryDelay(err error, attempt int, maxBackoff time.Duration) (time.Duration, bool) {
	if attempt < 1 || attempt > 2 {
		return 0, false
	}
	var status *Error
	if errors.As(err, &status) {
		h := status.Header
		if h.Get("X-Should-Retry") == "false" {
			return 0, false
		}
		if ms := h.Get("Retry-After-Ms"); ms != "" {
			if d, e := time.ParseDuration(ms + "ms"); e == nil && d > 0 {
				return d, true
			}
		}
		if after := h.Get("Retry-After"); after != "" {
			if d, e := time.ParseDuration(after + "s"); e == nil && d > 0 {
				return d, true
			}
			if at, e := http.ParseTime(after); e == nil {
				if d := time.Until(at); d > 0 {
					return d, true
				}
			}
		}
	}
	d := 500 * time.Millisecond << (attempt - 1)
	return min(maxBackoff, d-time.Duration(rand.Int64N(int64(d)/4+1))), true
}
