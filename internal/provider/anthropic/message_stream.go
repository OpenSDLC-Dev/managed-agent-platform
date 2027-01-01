package anthropic

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"
)

// SDK v2's generic stream decodes every named event as a model event and
// skips empty data. Interpose at the SDK decoder boundary so the event name
// is still available before a gateway diagnostic can turn into a tool call.
func (p *anthropicProvider) openStream(ctx context.Context, params sdk.MessageNewParams, opts ...option.RequestOption) *ssestream.Stream[sdk.MessageStreamEventUnion] {
	var resp *http.Response
	err := p.client.Post(ctx, "v1/messages", params, &resp, append(opts, option.WithJSONSet("stream", true))...)
	if err != nil {
		return ssestream.NewStream[sdk.MessageStreamEventUnion](nil, err)
	}
	d := &messageDecoder{Decoder: ssestream.NewDecoder(resp), response: resp}
	return ssestream.NewStream[sdk.MessageStreamEventUnion](d, nil)
}

type messageDecoder struct {
	ssestream.Decoder
	response *http.Response
	err      error
}

func (d *messageDecoder) Err() error { return d.err }

func (d *messageDecoder) Next() bool {
	for d.Decoder.Next() {
		e := d.Event()
		switch e.Type {
		case "message_start", "message_delta", "message_stop", "content_block_start", "content_block_delta", "content_block_stop", "message", "completion":
			if len(bytes.TrimSpace(e.Data)) == 0 {
				d.err = fmt.Errorf("empty %s event", e.Type)
				return false
			}
			return true
		case "error":
			// A wrapped decoder loses the SDK's automatic HTTP context.
			// Retain it for error classification and the opening retry budget.
			r := d.response
			failure := &sdk.Error{StatusCode: r.StatusCode, Request: r.Request, Response: r,
				RequestID: r.Header.Get("Request-Id"), WorkspaceID: r.Header.Get("Anthropic-Workspace-Id")}
			d.err = failure
			if err := failure.UnmarshalJSON(bytes.TrimSpace(e.Data)); err != nil {
				d.err = fmt.Errorf("decode stream error: %w", err)
			}
			return false
		}
	}
	d.err = d.Decoder.Err()
	return false
}
