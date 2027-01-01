package anthropic

import (
	"errors"
	"net/http"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/shared"
)

// An opening api_error can be the endpoint's 500 delivered over HTTP 200
// (#1119). Until a content block starts we can discard the message header and
// recover without replaying text, thinking or a tool call.
func (s *stream) nextEvent() bool {
	if s.events.Next() {
		return true
	}
	if s.reopen == nil {
		return false
	}
	delay, ok := openingRetryDelay(s.events.Err())
	if !ok {
		return false
	}
	_ = s.events.Close()
	s.events = s.reopen(delay)
	s.reopen = nil
	s.usage = domain.ModelUsage{}
	s.sawUsage = false
	return s.events.Next()
}

func openingRetryDelay(err error) (time.Duration, bool) {
	var failure *sdk.Error
	if !errors.As(err, &failure) || failure.StatusCode != http.StatusOK ||
		(failure.Type() != shared.ErrorTypeAPIError && failure.Type() != shared.ErrorTypeOverloadedError) {
		return 0, false
	}
	h := failure.Response.Header
	if h.Get("X-Should-Retry") == "false" {
		return 0, false
	}
	if ms := h.Get("Retry-After-Ms"); ms != "" {
		d, err := time.ParseDuration(ms + "ms")
		return d, err == nil && d >= 0
	}
	if after := h.Get("Retry-After"); after != "" {
		if d, err := time.ParseDuration(after + "s"); err == nil {
			return d, d >= 0
		}
		at, err := http.ParseTime(after)
		return time.Until(at), err == nil
	}
	return 500 * time.Millisecond, true
}
