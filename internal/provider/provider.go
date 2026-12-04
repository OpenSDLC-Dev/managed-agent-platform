// Package provider abstracts model backends behind Anthropic Messages
// semantics. A provider instance is constructed purely from configuration
// (protocol / model / base_url / api_key — AGENTS.md principle 4): the
// anthropic protocol adapter works against ANY endpoint speaking Anthropic
// Messages — a gateway, a proxy, or a self-hosted model — never just
// api.anthropic.com. The registry resolves an agent's model string to a
// configured provider.
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/telemetry"
)

// Config constructs one provider instance.
type Config struct {
	Protocol string            // "anthropic" | "openai"
	Model    string            // model id sent to the upstream endpoint
	BaseURL  string            // endpoint base URL; required (no implicit default host)
	APIKey   string            // credential for the endpoint
	Headers  map[string]string // optional extra headers (gateway routing etc.)
	// DelegatedInference selects the platform gateway's per-claim credential.
	// Only these routes receive the token; direct vendor routes keep APIKey.
	// It excludes static credentials, including authentication headers.
	DelegatedInference bool
	// StallTimeout is how long this endpoint may send nothing at all before its
	// turn is abandoned (#121); zero takes DefaultStallTimeout. It is per route
	// because the worst legitimate silence is a property of the endpoint — a
	// hosted gateway answers in seconds, a queued self-hosted model may take
	// minutes to send its first byte. See StallGuard for what it bounds and why
	// it is not an HTTP client timeout.
	StallTimeout time.Duration
	// MaxTokens is the default output cap for turns that set none themselves;
	// a Request.MaxTokens always wins. Per route because the right cap is a
	// property of the endpoint and the workload behind it: an agent that
	// writes whole files through tool calls dies mid-input on a cap sized for
	// chat (the outcomes acceptance hit exactly that). Zero keeps the
	// adapter's own default — anthropic sends its required-field fallback,
	// openai omits the field so the endpoint's default applies.
	MaxTokens int64
	// FlattenSearchResults flattens search_result blocks inside replayed
	// tool_result content to text (via SearchResultText) before the request
	// leaves the anthropic adapter. Valid only on protocol: anthropic routes
	// — openai always flattens (provider/openai), so the flag would be a
	// no-op there. Default off: a conformant Anthropic Messages endpoint
	// needs no flattening, and the flag exists only for an endpoint that
	// rejects the block (#565), not as the adapter's default behavior — see
	// docs/DIVERGENCES.md.
	FlattenSearchResults bool
}

// Request is one model turn in Anthropic Messages semantics. Content and
// tool definitions stay as raw Anthropic wire JSON so the anthropic-protocol
// adapter is near-zero-conversion by default; lossy mappings are confined to
// the non-Anthropic adapters (see provider/openai) except where a route
// opts the anthropic adapter into one (FlattenSearchResults, above).
type Request struct {
	Effort    domain.ModelEffort // empty lets the endpoint choose its default
	System    string
	Messages  []Message
	Tools     []json.RawMessage // Anthropic tool definitions, verbatim
	MaxTokens int64
	// BuiltinTools names the Tools entries that are the platform's own
	// built-in definitions (agent_toolset_20260401), by provenance: the brain
	// marks a name only when the definition it offers under that name is the
	// toolset expansion's, and never offers a built-in beside another
	// definition of its name, so no custom or MCP tool is ever in it. It is
	// the only licence a lossy adapter has to rewrite a definition's schema
	// (provider/openai strips keywords from these alone, #682); nil names none.
	BuiltinTools map[string]bool
	// SessionID is the session the turn belongs to, sent as SessionHeader;
	// empty sends none.
	SessionID string
}

// SessionHeader carries a call's session to the endpoint: the model gateway
// keys per-session cost and cache locality on it and strips it before its own
// upstream call (docs/plan/59_model-gateway.md). Another endpoint ignores it.
const SessionHeader = "X-MAP-Session-ID"

// ThinkingPrefixHeader is the model gateway's word, on a Messages answer, that
// the answer's thinking may go back under any prefix: its value is
// "unchecked" when the upstream that produced it checks none (#883,
// docs/plan/61_thinking-replay-via-gateway.md). An answer without it keeps
// plan 60's rule, the Messages API's.
const ThinkingPrefixHeader = "X-MAP-Thinking-Prefix"

// CallHeaders are the headers every adapter sets on a call beside the route's
// own, which NewRegistry keeps from naming them: the W3C trace context of
// ctx, when it carries a span, and the request's SessionHeader, when it names
// a session.
func CallHeaders(ctx context.Context, req Request) map[string]string {
	h := map[string]string{}
	telemetry.Inject(ctx, h)
	if req.SessionID != "" {
		h[SessionHeader] = req.SessionID
	}
	return h
}

// Message is one conversational turn.
type Message struct {
	Role    string          // "user" | "assistant"
	Content json.RawMessage // Anthropic content: a string or an array of blocks
}

// ChunkKind discriminates streaming increments of a turn.
type ChunkKind string

const (
	// KindTextDelta appends text to the content block at Index.
	KindTextDelta ChunkKind = "text_delta"
	// KindThinkingDelta appends thinking text to the block at Index.
	KindThinkingDelta ChunkKind = "thinking_delta"
	// KindThinkingSignature appends Signature to the thinking block at Index.
	// The signature is what lets a block go back to the model on a later request
	// (#67): an endpoint that checks refuses a thinking block without one, and on
	// a model that omits thinking text it is the only part of the block that
	// carries the reasoning.
	KindThinkingSignature ChunkKind = "thinking_signature"
	// KindRedactedThinking is one complete redacted_thinking block at Index, its
	// opaque payload in Data. Like a signed block, it goes back verbatim.
	KindRedactedThinking ChunkKind = "redacted_thinking"
	// KindToolUse is one tool invocation, its input fully accumulated. A block
	// the output cap cut off arrives with the input as far as it got, which
	// need not be valid JSON (#951).
	KindToolUse ChunkKind = "tool_use"
	// KindDone closes the turn with stop reason and usage.
	KindDone ChunkKind = "done"
)

// Chunk is one streaming increment.
type Chunk struct {
	Kind      ChunkKind
	Index     int64  // content block index (text/thinking deltas)
	Text      string // text/thinking fragment
	Signature string // KindThinkingSignature only
	Data      string // KindRedactedThinking only

	ToolUse *ToolUse // KindToolUse only

	StopReason string // KindDone only: end_turn | tool_use | max_tokens | …
	// Usage is KindDone only, and nil means the endpoint reported none —
	// not that it reported zeroes. An adapter must send nil when no usage
	// object arrived on the wire: an OpenAI-compatible gateway that ignores
	// stream_options.include_usage would otherwise be indistinguishable from
	// a model that ran for free, and the token metric would record it as one
	// (#90).
	Usage *domain.ModelUsage
	// ThinkingAnyPrefix is KindDone only: the endpoint said, in
	// ThinkingPrefixHeader, that this turn's thinking may go back under any
	// prefix. An adapter that reads no such word leaves it false.
	ThinkingAnyPrefix bool
}

// CutOff reports whether a stop reason says the output cap cut the response
// off, so a block still open when it was reached may be incomplete: the two
// the SDK's own tool loop treats so (#951).
func CutOff(stopReason string) bool {
	return stopReason == "max_tokens" || stopReason == "model_context_window_exceeded"
}

// StopNote says how far a stream got, for the error that ends it early and for
// the answer to a call the output cap cut off: the stop reason and the output
// count tell a stream the output cap ended from one that failed on its own
// (#951). A nil usage is an endpoint that reported
// none. Without a stop reason the count is left out: the message_delta that
// carries both never came, so any count is message_start's opening snapshot.
func StopNote(reason string, usage *domain.ModelUsage) string {
	switch {
	case reason == "":
		return "no stop reason"
	case usage == nil:
		return "stop_reason " + reason
	}
	return fmt.Sprintf("stop_reason %s, %d output tokens", reason, usage.OutputTokens)
}

// ToolUse is a tool call emitted by the model (KindToolUse says when Input may
// be incomplete).
type ToolUse struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// Stream yields one turn's chunks in order.
//
//	for stream.Next() { chunk := stream.Chunk(); … }
//	if err := stream.Err(); err != nil { … }
type Stream interface {
	Next() bool
	Chunk() Chunk
	Err() error
	Close() error
}

// PreparationError means the adapter rejected the request before sending it.
// A session can resume on a route that supports its input.
type PreparationError struct{ Err error }

func (e *PreparationError) Error() string { return e.Err.Error() }
func (e *PreparationError) Unwrap() error { return e.Err }

// Provider runs single model turns against one configured backend.
type Provider interface {
	Generate(ctx context.Context, req Request) (Stream, error)
}

// Factory constructs a Provider for one protocol. It must be cheap and must
// acquire no per-instance resource — no private http.Transport, no connection
// pool, no goroutine — because the registry calls it once per turn rather than
// retaining what it builds (see Registry). Both adapters satisfy this by
// sharing http.DefaultClient.
//
// It must also be safe to call concurrently: the registry holds no lock, so
// turns in flight on different sessions enter the factory at the same time.
//
// An adapter that genuinely cannot be cheap must cache the shared resource
// itself, and must key that cache by the endpoint alone — protocol, base URL,
// credential, headers. NOT by the whole Config: under a pass-through route
// Config.Model is the agent's model string, so a Config-keyed cache would be
// keyed by client input and would rebuild issue #88 inside the adapter.
//
// None of this forbids a *turn* from acquiring something: Generate starts the
// StallGuard's watcher goroutine, which the stream releases on Close. What the
// factory must not acquire is anything that outlives the instance it builds.
type Factory func(Config) (Provider, error)

// Route binds an agent-facing model string to a provider config. Model "*"
// is the default route.
type Route struct {
	Model  string
	Config Config
}

// Registry resolves agent model strings to constructed providers. Routing is
// exact-match with an optional "*" default, so an enterprise maps its model
// names onto endpoints purely in configuration.
//
// Nothing is retained, deliberately. Providers used to be cached per model
// string, and under a "*" route that string is whatever a client put on its
// agent — so the map grew without bound in the long-running brain (issue #88).
// Keying it by the route instead would bound it, but the cache was buying too
// little to pay for the branch: a constructed provider is a value struct over
// the shared http.DefaultClient, the connection pool that matters lives in the
// process-global http.DefaultTransport, and Provider is called once per turn
// immediately before a model round trip that dwarfs the construction. With
// nothing to insert into, the bound is a property of the type rather than of a
// policy — and the registry owns copies of everything it was given, so it is
// immutable after NewRegistry and needs no lock.
type Registry struct {
	routes    map[string]Config
	fallback  *Config
	factories map[string]Factory
}

func NewRegistry(routes []Route, factories map[string]Factory) (*Registry, error) {
	// The registry owns its copies — of the factory table as much as of each
	// route's Headers below. Aliasing the caller's map would leave a live
	// handle on the dispatch table the lock-free Provider path reads.
	r := &Registry{
		routes:    make(map[string]Config, len(routes)),
		factories: make(map[string]Factory, len(factories)),
	}
	for protocol, f := range factories {
		r.factories[protocol] = f
	}
	for _, route := range routes {
		if route.Model == "" {
			return nil, fmt.Errorf("route model must not be empty (use %q for the default route)", "*")
		}
		if route.Config.Protocol == "" || route.Config.BaseURL == "" {
			return nil, fmt.Errorf("route %q needs a protocol and a base_url", route.Model)
		}
		// Validated against the registry's own copy, and by nil rather than
		// presence: Provider dispatches through this table without a nil
		// check, so a protocol mapped to a nil Factory would pass a
		// comma-ok test and panic a turn instead of failing construction.
		if r.factories[route.Config.Protocol] == nil {
			return nil, fmt.Errorf("route %q uses unknown protocol %q", route.Model, route.Config.Protocol)
		}
		// After the protocol checks above, so a route with no protocol (or an
		// invalid one) fails with that error rather than this one. Checked
		// here rather than only in LoadRoutes so a route built programmatically
		// (evals, acceptance) is held to the same invariant as one loaded from
		// config.
		if route.Config.FlattenSearchResults && route.Config.Protocol != "anthropic" {
			return nil, fmt.Errorf("route %q: flatten_search_results is only valid on protocol: anthropic routes", route.Model)
		}
		if route.Config.DelegatedInference && route.Config.APIKey != "" {
			return nil, fmt.Errorf("route %q: delegated_inference excludes api_key", route.Model)
		}
		// Names that differ only in case are one HTTP header, and an adapter
		// applies its headers from a map: which value went out would change
		// between provider instances while the route's Route did not.
		seen := make(map[string]bool, len(route.Config.Headers))
		for k := range route.Config.Headers {
			name := strings.ToLower(k)
			if route.Config.DelegatedInference && (name == "authorization" || name == "x-api-key") {
				return nil, fmt.Errorf("route %q: delegated_inference excludes authentication headers", route.Model)
			}
			if seen[name] {
				return nil, fmt.Errorf("route %q sets header %q more than once, in different cases", route.Model, name)
			}
			switch name {
			case "traceparent", "tracestate", strings.ToLower(SessionHeader):
				return nil, fmt.Errorf("route %q sets header %q, which each call sets itself", route.Model, name)
			}
			seen[name] = true
		}
		// The registry owns its config copies: Headers is a reference
		// type, and sharing it with the caller's Route slice would let a
		// later mutation reach every constructed provider.
		cfg := route.Config
		cfg.Headers = cloneHeaders(route.Config.Headers)
		if route.Model == "*" {
			if r.fallback != nil {
				return nil, fmt.Errorf("duplicate default (%q) route", "*")
			}
			r.fallback = &cfg
			continue
		}
		if _, dup := r.routes[route.Model]; dup {
			return nil, fmt.Errorf("duplicate route for model %q", route.Model)
		}
		r.routes[route.Model] = cfg
	}
	return r, nil
}

// Descriptor is what may be said out loud about the backend a model routes to:
// the protocol its endpoint speaks and the model id sent upstream. It exists so
// telemetry can name the backend without being handed a Config, which carries
// the credential — the redaction is the type's shape, not a caller's discipline.
type Descriptor struct {
	Delegated bool
	Protocol  string
	Model     string
	// Route tells routes apart by where a request goes and how the adapter
	// renders it — the protocol, the base URL, the headers and key a gateway
	// may route by, and flatten_search_results — digested so it names none of
	// them. A model's thinking is bound to it (#67): a block produced over one
	// route does not go back over another.
	Route string
}

// BillingRoutes describes which configured models use the managed gateway.
// Only public model names enter the shared admission configuration.
func (r *Registry) BillingRoutes() map[string]*string {
	routes := make(map[string]*string, len(r.routes)+1)
	add := func(model string, c Config) {
		if c.DelegatedInference {
			routes[model] = &c.Model
		} else {
			routes[model] = nil
		}
	}
	for model, c := range r.routes {
		add(model, c)
	}
	if r.fallback != nil {
		add("*", *r.fallback)
	}
	return routes
}

// Describe resolves a model string to its backend's Descriptor, reporting
// whether a route exists. It answers from configuration alone and never
// constructs a provider, so telemetry about an unroutable model costs nothing.
func (r *Registry) Describe(model string) (Descriptor, bool) {
	cfg, ok := r.route(model)
	if !ok {
		return Descriptor{}, false
	}
	return Descriptor{Delegated: cfg.DelegatedInference, Protocol: cfg.Protocol, Model: cfg.Model, Route: routeDigest(cfg)}, true
}

// routeDigest is Descriptor.Route. What it covers is digested rather than
// said: a Descriptor is what may be said out loud, and the key, a header or a
// URL may carry what may not. Header names compare as HTTP compares them, and
// NewRegistry refuses two alike but for case, so lower-cased they sort into
// one order.
func routeDigest(cfg Config) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %t", cfg.Protocol, cfg.BaseURL, cfg.APIKey, cfg.FlattenSearchResults)
	if cfg.DelegatedInference {
		// Keep static routes' identities unchanged. The credential mode matters,
		// but a rotating claim token must never invalidate thinking replay.
		fmt.Fprint(h, " delegated_inference")
	}
	names := make([]string, 0, len(cfg.Headers))
	for k := range cfg.Headers {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	for _, k := range names {
		fmt.Fprintf(h, " %q %q", strings.ToLower(k), cfg.Headers[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// route resolves a model string to its config, applying the pass-through of the
// agent's own model name when the route names no upstream one. That the
// passed-through string is client-controlled — it reaches here from an agent's
// spec or from a session's agent_with_overrides, and so, via Describe, sets the
// gen_ai.request.model metric attribute's cardinality — is a deliberate
// operator responsibility, not an oversight: see deploy/compose/README.md and
// issue #88.
func (r *Registry) route(model string) (Config, bool) {
	cfg, ok := r.routes[model]
	if !ok {
		if r.fallback == nil {
			return Config{}, false
		}
		cfg = *r.fallback
	}
	if cfg.Model == "" {
		cfg.Model = model
	}
	return cfg, true
}

// Provider constructs the provider for an agent's model string. When the
// route's config has no upstream model set, the agent's own model string
// passes through (a gateway that understands the platform's model names).
// Every call constructs a fresh instance; see the Registry doc for why.
func (r *Registry) Provider(model string) (Provider, error) {
	return r.ProviderForClaim(model, "")
}

// ProviderForClaim constructs a provider using the current claim's token only
// when its route explicitly selects delegated inference. No token is retained
// in the registry or included in Describe's stable route identity.
func (r *Registry) ProviderForClaim(model, token string) (Provider, error) {
	cfg, ok := r.route(model)
	if !ok {
		return nil, fmt.Errorf("no provider route for model %q", model)
	}
	if cfg.DelegatedInference {
		if token == "" {
			return nil, fmt.Errorf("route for model %q requires a delegated inference token", model)
		}
		cfg.APIKey = token
	}
	cfg.Headers = cloneHeaders(cfg.Headers)
	return r.factories[cfg.Protocol](cfg)
}

func cloneHeaders(h map[string]string) map[string]string {
	if h == nil {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = v
	}
	return out
}
