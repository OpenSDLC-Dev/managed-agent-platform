// Package anthropic adapts any endpoint speaking the Anthropic Messages
// protocol to the provider interface, via the official SDK with a
// configurable base URL — an enterprise gateway, a proxy, or a self-hosted
// model are all just configuration. Requests pass through near-verbatim:
// content blocks and tool definitions are the Anthropic wire shapes already —
// unless a route opts into flatten_search_results (searchresult.go).
package anthropic

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/respjson"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"
)

// New constructs the adapter from configuration alone.
func New(cfg provider.Config) (provider.Provider, error) {
	return Defaults{}.New(cfg)
}

// Defaults selects optional Messages parameters for an endpoint.
type Defaults struct {
	AdaptiveThinking bool
	Effort           domain.ModelEffort
}

func (d Defaults) New(cfg provider.Config) (provider.Provider, error) {
	if cfg.BaseURL == "" {
		// Deliberate: no silent fallback to api.anthropic.com (AGENTS.md
		// principle 4) — pointing at an endpoint is a conscious choice.
		return nil, fmt.Errorf("anthropic provider requires a base_url")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("anthropic provider requires a model")
	}
	opts := []option.RequestOption{
		// Constructed purely from configuration: without this, the SDK
		// autoloads ambient ANTHROPIC_* credentials (auth-token env,
		// profile files) underneath our options and would leak the
		// operator's real Anthropic credential to a third-party base_url.
		//
		// It also decides what construction costs, which the registry
		// depends on: this branch skips the SDK's DefaultClientOptions,
		// so no per-client http.Transport is cloned and every instance
		// shares http.DefaultClient. That is why provider.Registry can
		// build one of these per turn instead of retaining them (#88).
		// Replacing this with a narrower credential guard would give
		// each instance its own connection pool — re-read the Registry
		// doc before doing so.
		//
		// The same skip costs us the SDK's ResponseHeaderTimeout, so the turn
		// is bounded by a provider.StallGuard instead — which the skip is not
		// the only reason for: the SDK retries a transport error, so a header
		// timeout registered on its client would buy a wedged endpoint three
		// budgets rather than one, and it would still not cover a stream that
		// dies mid-SSE (#121).
		option.WithoutEnvironmentDefaults(),
		// CallHeaders propagates the platform turn. A second SDK span
		// would overwrite that parent and could record gateway secrets
		// or message bodies outside the platform's redaction boundary.
		option.WithoutOpenTelemetry(),
		option.WithBaseURL(cfg.BaseURL),
		// Keep the existing Messages contract across SDK upgrades. The v2
		// credential option would take over Authorization, which may belong
		// to a gateway. Explicit route and call headers still apply last.
		option.WithHeader("X-Api-Key", cfg.APIKey),
		option.WithHeaderDel("Authorization"),
		option.WithHeader("Anthropic-Version", "2023-06-01"),
		// Every byte the endpoint sends is a sign of life for that guard. The
		// SDK owns the response body, and a middleware is the only place an
		// adapter can reach it; the guard rides the request context because
		// this client is built once and serves whatever turns follow.
		//
		// Record transport admission and the endpoint's prefix header per call.
		option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
			state, _ := req.Context().Value(requestStateKey{}).(*requestState)
			if state != nil {
				state.attempts++
			}
			resp, err := next(req)
			if err != nil || resp == nil {
				return resp, err
			}
			if state != nil {
				state.unchecked = resp.Header.Get(provider.ThinkingPrefixHeader) == "unchecked"
			}
			resp.Body = provider.ProgressBody(req.Context(), resp.Body)
			return resp, nil
		}),
	}
	for k, v := range cfg.Headers {
		opts = append(opts, option.WithHeader(k, v))
	}
	client := sdk.NewClient(opts...)
	return &anthropicProvider{
		delegated:            cfg.DelegatedInference,
		defaults:             d,
		client:               client,
		model:                cfg.Model,
		stall:                cfg.StallTimeout,
		maxTokens:            cfg.MaxTokens,
		flattenSearchResults: cfg.FlattenSearchResults,
		redact:               provider.NewRedactor(cfg),
	}, nil
}

type anthropicProvider struct {
	delegated bool
	defaults  Defaults
	client    sdk.Client
	model     string
	// stall is how long this endpoint may say nothing before the turn is
	// abandoned; zero takes provider.DefaultStallTimeout.
	stall time.Duration
	// maxTokens is the route's default output cap for turns that set none;
	// zero takes defaultMaxTokens.
	maxTokens int64
	// flattenSearchResults is the route's opt-in accommodation for an
	// endpoint that rejects search_result blocks inside replayed tool_result
	// content (#565); see flattenSearchResults in searchresult.go. Default
	// false keeps the adapter near-zero-conversion.
	flattenSearchResults bool
	// Both endpoint diagnostics and transport errors can include credentials.
	redact provider.Redactor
}

// The SDK runs its HTTP middleware and retries before openStream returns.
// A local construction error never reaches the middleware. The last response
// determines whether this call's thinking prefix can be replayed unchecked.
type requestState struct {
	attempts  int
	unchecked bool
}

type requestStateKey struct{}

// defaultMaxTokens applies when neither the request nor the route config sets
// one; the wire field is required.
const defaultMaxTokens = 8192

func (p *anthropicProvider) Generate(ctx context.Context, req provider.Request) (provider.Stream, error) {
	params := sdk.MessageNewParams{
		Model:     sdk.Model(p.model),
		MaxTokens: req.MaxTokens,
	}
	if p.defaults.AdaptiveThinking {
		params.Thinking.OfAdaptive = &sdk.ThinkingConfigAdaptiveParam{}
	}
	if effort := cmp.Or(req.Effort, p.defaults.Effort); effort != "" {
		params.OutputConfig.Effort = sdk.OutputConfigEffort(effort)
	}
	if params.MaxTokens == 0 {
		params.MaxTokens = p.maxTokens
	}
	if params.MaxTokens == 0 {
		params.MaxTokens = defaultMaxTokens
	}
	if req.System != "" {
		params.System = []sdk.TextBlockParam{{Text: req.System}}
	}
	// param.SetJSON carries the raw wire bytes through field- and
	// value-preserving (the marshaler compacts and HTML-escapes the
	// override's raw JSON, so the bytes are equal as JSON, not verbatim;
	// checked against anthropic-sdk-go v1.70.1 — packages/param/encoder.go
	// MarshalWithExtras and MarshalUnion; checked against anthropic-sdk-go
	// v1.70.1 — internal/encoding/json/opt.go rawMessageEncoder).
	// Round-tripping through the SDK's typed variants instead would silently
	// drop fields and tool types the pinned SDK version doesn't model yet;
	// validity is the endpoint's judgment, not this adapter's.
	for i, m := range req.Messages {
		role, err := json.Marshal(m.Role)
		if err != nil {
			return nil, &provider.PreparationError{Err: err}
		}
		content := m.Content
		if p.flattenSearchResults {
			content = flattenSearchResults(content)
		}
		wire, err := json.Marshal(map[string]json.RawMessage{
			"role":    role,
			"content": content,
		})
		if err != nil {
			return nil, &provider.PreparationError{Err: fmt.Errorf("messages[%d]: %w", i, err)}
		}
		var mp sdk.MessageParam
		param.SetJSON(wire, &mp)
		params.Messages = append(params.Messages, mp)
	}
	for i, t := range req.Tools {
		if !json.Valid(t) {
			return nil, &provider.PreparationError{Err: fmt.Errorf("tools[%d]: invalid JSON", i)}
		}
		var tp sdk.ToolUnionParam
		param.SetJSON(t, &tp)
		params.Tools = append(params.Tools, tp)
	}

	// The guard bounds the whole call, the wait for response headers included:
	// cancelling the context the SDK was handed also stops it retrying, which a
	// timeout inside its HTTP client would not.
	var call []option.RequestOption
	for k, v := range provider.CallHeaders(ctx, req) {
		call = append(call, option.WithHeader(k, v))
	}
	gctx, guard := provider.NewStallGuard(ctx, p.stall)
	state := &requestState{}
	gctx = context.WithValue(gctx, requestStateKey{}, state)
	events := p.openStream(gctx, params, call...)
	if err := events.Err(); err != nil {
		err = p.requestError(err)
		if state.attempts == 0 {
			err = &provider.PreparationError{Err: err}
		}
		err = guard.Cause(err)
		guard.Stop()
		return nil, err
	}
	// The stream carries the redactor too: an endpoint can report a failure
	// mid-stream under HTTP 200, and that error surfaces from Err() after
	// Next(), never from here.
	s := &stream{events: events, redact: p.redact, guard: guard, state: state}
	if state.attempts == 1 {
		// An SSE error arrives after the SDK's HTTP retry loop has finished.
		// Share the original guard, and give the replay no HTTP retries of its own.
		s.reopen = func(delay time.Duration) *ssestream.Stream[sdk.MessageStreamEventUnion] {
			select {
			case <-gctx.Done():
				return ssestream.NewStream[sdk.MessageStreamEventUnion](nil, gctx.Err())
			case <-time.After(delay):
				retry := p.openStream(gctx, params, append(call, option.WithMaxRetries(0))...)
				if err := retry.Err(); err != nil {
					_ = retry.Close()
					return ssestream.NewStream[sdk.MessageStreamEventUnion](nil, p.requestError(err))
				}
				return retry
			}
		}
	}
	return s, nil
}

// A session reports the endpoint's explanation without the SDK's URL and
// HTTP envelope. Keep the redacted diagnostic and its cause for other callers.
type responseError struct {
	error
	message string
}

func (e responseError) SessionMessage() string { return e.message }
func (e responseError) Unwrap() error          { return e.error }

func (p *anthropicProvider) requestError(err error) error {
	safe := p.redact.Error(err)
	var apiErr *sdk.Error
	var body struct {
		Error struct{ Message string } `json:"error"`
	}
	if errors.As(err, &apiErr) {
		raw := []byte(apiErr.RawJSON())
		if refusal := provider.ReadSpendRefusal(p.delegated, apiErr.Response, raw, p.redact); refusal != nil {
			return refusal
		}
		// The SDK reports only the request path. Keep the gateway account
		// in operator diagnostics without rebuilding a credential-bearing URL.
		// With no password the username itself can be a token.
		if r := apiErr.Request; r != nil && r.URL != nil {
			user := r.URL.User
			if password, _ := user.Password(); password != "" && user.Username() != "" {
				safe = fmt.Errorf("gateway user %q: %w", p.redact.String(user.Username()), safe)
			}
		}
		if json.Unmarshal(raw, &body) == nil && body.Error.Message != "" {
			return responseError{safe, p.redact.String(body.Error.Message)}
		}
	}
	return safe
}

// stream translates the Messages API event stream into provider chunks:
// text/thinking deltas pass through as they arrive; tool_use inputs
// accumulate and emit when their block ends (message_stop ends a cut one);
// message_delta carries stop reason and
// output usage, emitted as the final done chunk.
type stream struct {
	events *ssestream.Stream[sdk.MessageStreamEventUnion]
	reopen func(time.Duration) *ssestream.Stream[sdk.MessageStreamEventUnion]
	redact provider.Redactor
	guard  *provider.StallGuard
	state  *requestState
	cur    provider.Chunk
	err    error
	// pending holds chunks one wire event produced beyond the first: a thinking
	// block an endpoint sends whole on its start yields its text and its
	// signature.
	pending []provider.Chunk

	// tool_use accumulation for the currently open block
	toolIndex int64
	toolID    string
	toolName  string
	toolJSON  []byte
	toolSeed  json.RawMessage // complete input carried on content_block_start
	inTool    bool

	usage domain.ModelUsage
	// sawUsage records that a usage object actually arrived on the wire, so
	// the done chunk can say "the endpoint reported none" rather than report
	// zeroes (#90). Presence is judged by the decoder's field metadata, not
	// by the counters: an endpoint that genuinely spent nothing sends an
	// object full of zeroes, and that is a reading like any other.
	sawUsage   bool
	stopReason string
	done       bool
}

// reportedUsage reports whether a usage field arrived as an actual usage
// object. Presence alone is too weak a test: the decoder marks a field valid
// whenever it was present and parsed, whatever its JSON kind, so an endpoint
// answering `"usage": "bad"` or `"usage": []` would otherwise be taken for a
// reading of zero — the exact false zero this distinction exists to remove
// (#90). An empty object still counts: the endpoint answered, and zeroes are
// its answer.
func reportedUsage(f respjson.Field) bool {
	return f.Valid() && strings.HasPrefix(strings.TrimSpace(f.Raw()), "{")
}

func (s *stream) Chunk() provider.Chunk { return s.cur }
func (s *stream) Err() error            { return s.err }

func (s *stream) Close() error {
	err := s.events.Close()
	// After the body, so a close that still reads is not aborted by the very
	// cancellation that releases the guard.
	s.guard.Stop()
	return err
}

// endTool closes the open tool block and returns its chunk. Streamed deltas
// are authoritative; the start-block seed covers endpoints that sent the input
// up front instead. The emitted input must be a copy — s.toolJSON's backing
// array is reused by the next tool block, and an aliased slice would corrupt
// an already-delivered chunk.
func (s *stream) endTool() provider.Chunk {
	s.inTool = false
	input := json.RawMessage(append([]byte(nil), s.toolJSON...))
	if len(input) == 0 {
		input = s.toolSeed
	}
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	return provider.Chunk{Kind: provider.KindToolUse, Index: s.toolIndex, ToolUse: &provider.ToolUse{
		ID: s.toolID, Name: s.toolName, Input: input,
	}}
}

// stopNote is provider.StopNote over what message_delta has reported so far,
// for an error that ends the stream early.
func (s *stream) stopNote() string {
	var usage *domain.ModelUsage
	if s.sawUsage {
		usage = &s.usage
	}
	return provider.StopNote(s.stopReason, usage)
}

func (s *stream) Next() bool {
	if len(s.pending) > 0 {
		s.cur, s.pending = s.pending[0], s.pending[1:]
		return true
	}
	if s.err != nil || s.done {
		return false
	}
	for s.nextEvent() {
		ev := s.events.Current()
		if ev.Type != "message_start" || len(ev.Message.Content) > 0 {
			s.reopen = nil
		}
		switch ev.Type {
		case "message_start":
			if reportedUsage(ev.Message.JSON.Usage) {
				s.sawUsage = true
				u := ev.Message.Usage
				s.usage.InputTokens = u.InputTokens
				s.usage.CacheCreationInputTokens = u.CacheCreationInputTokens
				s.usage.CacheWrite1h = u.CacheCreation.Ephemeral1hInputTokens
				s.usage.CacheReadInputTokens = u.CacheReadInputTokens
				// The official API's output count here is partial and the final
				// message_delta supersedes it, so taking it costs nothing there.
				// An endpoint that reports its whole reading up front and closes
				// with a stop-reason-only message_delta is the case this exists
				// for: without it that turn reports zero output tokens (#128).
				s.usage.OutputTokens = u.OutputTokens
			}

		case "content_block_start":
			switch ev.ContentBlock.Type {
			case "redacted_thinking":
				// No delta follows: the whole opaque payload is on the start.
				s.cur = provider.Chunk{Kind: provider.KindRedactedThinking, Index: ev.Index, Data: ev.ContentBlock.Data}
				return true
			case "thinking":
				// The official protocol starts a thinking block empty and streams
				// it, but an endpoint may send the block whole here, as it may a
				// tool input; dropping either part would lose the block.
				var out []provider.Chunk
				if ev.ContentBlock.Thinking != "" {
					out = append(out, provider.Chunk{Kind: provider.KindThinkingDelta, Index: ev.Index, Text: ev.ContentBlock.Thinking})
				}
				if ev.ContentBlock.Signature != "" {
					out = append(out, provider.Chunk{Kind: provider.KindThinkingSignature, Index: ev.Index, Signature: ev.ContentBlock.Signature})
				}
				if len(out) > 0 {
					s.cur, s.pending = out[0], out[1:]
					return true
				}
			case "text":
				// Likewise a text block: text carried on its start would
				// otherwise be lost, and the brain would not see the block.
				if ev.ContentBlock.Text != "" {
					s.cur = provider.Chunk{Kind: provider.KindTextDelta, Index: ev.Index, Text: ev.ContentBlock.Text}
					return true
				}
			}
			if ev.ContentBlock.Type == "tool_use" {
				if s.inTool {
					// Losing the still-open tool call silently would make
					// the brain dispatch a different tool set than the
					// model produced; a malformed stream must fail loudly.
					s.err = fmt.Errorf("tool_use block %d started before block %d closed", ev.Index, s.toolIndex)
					return false
				}
				s.inTool = true
				s.toolIndex = ev.Index
				s.toolID = ev.ContentBlock.ID
				s.toolName = ev.ContentBlock.Name
				s.toolJSON = s.toolJSON[:0]
				s.toolSeed = nil
				// The official protocol starts tool blocks with input {}
				// and streams the JSON via deltas, but other
				// Anthropic-protocol endpoints may put the complete input
				// on the start block; dropping it would invoke the tool
				// with empty arguments. The raw bytes pass through
				// verbatim — re-encoding a decoded value would round large
				// integers through float64.
				if raw := ev.ContentBlock.JSON.Input.Raw(); raw != "" && raw != "{}" && raw != "null" {
					s.toolSeed = json.RawMessage(raw)
				}
			}

		case "content_block_delta":
			switch ev.Delta.Type {
			case "text_delta":
				s.cur = provider.Chunk{Kind: provider.KindTextDelta, Index: ev.Index, Text: ev.Delta.Text}
				return true
			case "thinking_delta":
				s.cur = provider.Chunk{Kind: provider.KindThinkingDelta, Index: ev.Index, Text: ev.Delta.Thinking}
				return true
			case "signature_delta":
				s.cur = provider.Chunk{Kind: provider.KindThinkingSignature, Index: ev.Index, Signature: ev.Delta.Signature}
				return true
			case "input_json_delta":
				if s.inTool && ev.Index == s.toolIndex {
					s.toolJSON = append(s.toolJSON, ev.Delta.PartialJSON...)
				}
			}

		case "content_block_stop":
			if s.inTool && ev.Index == s.toolIndex {
				s.cur = s.endTool()
				return true
			}

		case "message_delta":
			if r := string(ev.Delta.StopReason); r != "" {
				s.stopReason = r
			}
			if reportedUsage(ev.JSON.Usage) {
				s.sawUsage = true
			}
			// Cumulative counters override the message_start snapshot when
			// the endpoint reports them here; a frame without usage must
			// not zero what an earlier frame already reported.
			if ev.Usage.OutputTokens > 0 {
				s.usage.OutputTokens = ev.Usage.OutputTokens
			}
			if ev.Usage.InputTokens > 0 {
				s.usage.InputTokens = ev.Usage.InputTokens
			}
			if ev.Usage.CacheCreationInputTokens > 0 {
				s.usage.CacheCreationInputTokens = ev.Usage.CacheCreationInputTokens
			}
			if ev.Usage.CacheReadInputTokens > 0 {
				s.usage.CacheReadInputTokens = ev.Usage.CacheReadInputTokens
			}

		case "message_stop":
			// An endpoint that stops at its output cap mid-input can skip the
			// cut block's content_block_stop (#951). Under a stop reason that
			// says the turn was cut off — the two the SDK's own tool loop
			// treats so — message_stop ends the block as surely: it goes out
			// as it stands, ahead of the done chunk, and the brain reads its
			// unfinished input as a cut one, whatever streamed beside it:
			// blocks may interleave, and a block open at the end was open
			// when the cap was reached. Any other stop reason, or none,
			// leaves an open block unexplained.
			if s.inTool && !provider.CutOff(s.stopReason) {
				s.err = fmt.Errorf("message_stop with tool_use block %d still open (%s)",
					s.toolIndex, s.stopNote())
				return false
			}
			if s.stopReason == "" {
				// Without message_delta there is no stop reason and no
				// output usage; a hollow done chunk would silently corrupt
				// session state downstream.
				s.err = fmt.Errorf("message_stop without a stop reason (missing message_delta)")
				return false
			}
			s.done = true
			var usage *domain.ModelUsage
			if s.sawUsage {
				u := s.usage
				usage = &u
			}
			done := provider.Chunk{Kind: provider.KindDone, StopReason: s.stopReason, Usage: usage,
				ThinkingAnyPrefix: s.state.unchecked}
			if s.inTool {
				s.cur, s.pending = s.endTool(), append(s.pending, done)
				return true
			}
			s.cur = done
			return true
		}
	}
	err := s.redact.Error(s.events.Err())
	// A drained stream without message_stop is a truncated turn, not a
	// success: callers must never mistake it for a turn that merely
	// produced no done chunk.
	if err == nil {
		err = errors.New("model stream ended before message_stop")
	}
	// Either way the stream ended early, and what message_delta had said by
	// then tells a turn the output cap cut off from a dropped stream (#951).
	err = fmt.Errorf("%w (%s)", err, s.stopNote())
	// Last, so an endpoint that went silent is named as one: what the aborted
	// read reports is a bare cancellation either way.
	s.err = s.guard.Cause(err)
	return false
}
