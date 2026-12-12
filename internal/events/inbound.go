package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/unknownkey"
)

// Inbound validation for POST /v1/sessions/{id}/events. Only the wire's seven
// inbound types exist; each is validated field-by-field against the reference
// schema and normalized so every nullable wire field is stored explicitly
// (rendering is then a merge of payload + envelope, less the nulls
// internal/api's eventWire omits). Content blocks are
// kept as the client's raw bytes after validation, so they round-trip
// byte-for-byte.
//
// A message or interrupt's session_thread_id is validated for shape here and
// resolved against the log by RouteInbound (route.go); an answer's is checked
// for its type and dropped (answerClaim). Tool-result references are
// cross-checked against the log by ValidateToolResults (toolflow.go) — that
// needs a database, so it runs in the API's send transaction, not here; so
// do user.define_outcome's single-active check and file-rubric validation
// (ValidateDefineOutcomes in the API layer).

// Credential is the class of credential a batch arrives under. It partitions
// inbound event types between management callers (API keys and human sessions)
// and self-hosted workers (environment keys and per-item sessions tokens):
// EnvironmentCredential may post only user.tool_result (on self_hosted
// environments), and every other inbound event type requires
// ManagementCredential. The zero value is ManagementCredential, so an
// unclassified caller can never post a worker's user.tool_result.
type Credential int

const (
	// ManagementCredential is an API key or a human: the zero value.
	ManagementCredential Credential = iota
	// EnvironmentCredential is a worker's environment key or its item's
	// sessions token.
	EnvironmentCredential
)

// ErrEnvironmentCredentialRequired refuses a user.tool_result sent under any
// credential but a worker's; NormalizeInbound wraps it with the event's index,
// and the API answers it 403 permission_error, as the reference does — in its
// words, the index prefix included (2026-09-02 batch2
// `sessW.send.user.tool_result.console-auth`, #540). The credential it names is
// the reference's: here a worker's environment key or its sessions token is
// what posts one.
var ErrEnvironmentCredentialRequired = errors.New("`user.tool_result` may only be sent with environment credentials " +
	"(the self-hosted runner's Session-Instance JWT); " +
	"an API key or Console session cannot post this event type")

// ErrManagementCredentialRequired refuses any management-only inbound event
// type (everything except user.tool_result) sent under a worker credential
// (an environment key or per-item sessions token). NormalizeInbound wraps it
// with the event's index and type, and the API answers it 403 permission_error.
var ErrManagementCredentialRequired = errors.New("may only be sent with management credentials " +
	"(an API key or Console session); " +
	"an environment key or sessions token cannot post this event type")

// verbatim is an inbound refusal already in the reference's recorded words,
// index and all, so NormalizeInbound passes it through rather than prefixing
// "events[i]: " (#540). ours is the refusal in this platform's words, which a
// create's initial_events keeps (NormalizeInitialEvents): no recording reaches
// that surface, and the reference's sentences name a send batch's `events`.
type verbatim struct{ ref, ours string }

func (e verbatim) Error() string { return e.ref }

// NormalizeInbound validates one send batch. envKind is the session's
// environment kind ("cloud" | "self_hosted") and cred the class of credential
// the batch arrived under: EnvironmentCredential is limited to
// user.tool_result (on self_hosted environments), and every other inbound
// event type requires ManagementCredential.
func NormalizeInbound(envKind string, cred Credential, raws []json.RawMessage) ([]NewEvent, error) {
	return normalizeBatch(envKind, cred, raws, true)
}

// NormalizeInitialEvents is NormalizeInbound for a session's or deployment's
// initial_events, refusing in this platform's words throughout (see verbatim).
func NormalizeInitialEvents(envKind string, cred Credential, raws []json.RawMessage) ([]NewEvent, error) {
	return normalizeBatch(envKind, cred, raws, false)
}

func normalizeBatch(envKind string, cred Credential, raws []json.RawMessage, reference bool) ([]NewEvent, error) {
	if len(raws) == 0 {
		if !reference {
			return nil, errors.New("events must contain at least one event")
		}
		// 2026-09-02 batch2 `sessT.send.empty-events` (#540).
		return nil, errors.New("events: must contain at least 1 item")
	}
	out := make([]NewEvent, 0, len(raws))
	var prev domain.EventType
	for i, raw := range raws {
		ev, err := normalizeOne(envKind, cred, i, raw)
		var v verbatim
		if errors.As(err, &v) {
			if reference {
				return nil, err
			}
			err = errors.New(v.ours)
		}
		if err != nil {
			return nil, fmt.Errorf("events[%d]: %w", i, err)
		}
		if !reference && ev.Type == domain.EventUserMessage && ev.ThreadID != "" {
			return nil, fmt.Errorf("events[%d]: session_thread_id cannot address an initial message", i)
		}
		if ev.Type == domain.EventSystemMessage {
			if i != len(raws)-1 {
				return nil, fmt.Errorf("events[%d]: system.message must be the final event in the request", i)
			}
			switch prev {
			case domain.EventUserMessage, domain.EventUserToolResult, domain.EventUserCustomToolRes:
			default:
				return nil, fmt.Errorf("events[%d]: system.message must immediately follow a user.message, user.tool_result, or user.custom_tool_result in the same request", i)
			}
		}
		if err := rejectNUL(ev.Payload); err != nil {
			return nil, fmt.Errorf("events[%d]: %w", i, err)
		}
		prev = ev.Type
		out = append(out, ev)
	}
	return out, nil
}

// rejectNUL walks every decoded string in the payload (values and keys) and
// rejects U+0000: it is valid JSON (the \u0000 escape) but Postgres jsonb cannot store
// it, and letting it through would turn a well-formed request into a 500 at
// insert time.
func rejectNUL(payload json.RawMessage) error {
	var v any
	if err := json.Unmarshal(payload, &v); err != nil {
		return err
	}
	return walkStrings(v)
}

func walkStrings(v any) error {
	switch x := v.(type) {
	case string:
		for _, r := range x {
			if r == 0 {
				return fmt.Errorf(`strings must not contain U+0000 (the \u0000 escape): it cannot be stored`)
			}
		}
	case []any:
		for _, e := range x {
			if err := walkStrings(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, e := range x {
			if err := walkStrings(k); err != nil {
				return err
			}
			if err := walkStrings(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// normalizeOne validates the batch's event i.
func normalizeOne(envKind string, cred Credential, i int, raw json.RawMessage) (NewEvent, error) {
	obj, err := asObject(raw, "event")
	if err != nil {
		return NewEvent{}, err
	}
	typRaw, ok := obj["type"]
	if !ok {
		return NewEvent{}, fmt.Errorf("type is required")
	}
	var typ string
	if err := json.Unmarshal(typRaw, &typ); err != nil {
		return NewEvent{}, fmt.Errorf("type must be a string")
	}

	et := domain.EventType(typ)
	switch et {
	case domain.EventUserMessage,
		domain.EventUserInterrupt,
		domain.EventUserToolConfirm,
		domain.EventUserCustomToolRes,
		domain.EventSystemMessage,
		domain.EventUserDefineOutcome:
		// Check credential before reading event fields so a worker credential
		// cannot approve ask-gated tools (including platform-executed MCP calls),
		// drive turns, interrupt sessions, or inject operator system messages.
		if cred != ManagementCredential {
			return NewEvent{}, fmt.Errorf("`%s` %w", et, ErrManagementCredentialRequired)
		}
		switch et {
		case domain.EventUserMessage:
			ev, err := normalizeUserMessage(obj, i)
			if _, supplied := obj["session_thread_id"]; err == nil && supplied {
				ev.ThreadID, err = threadClaim(obj)
				if err == nil && ev.ThreadID == "" {
					return NewEvent{}, errors.New("session_thread_id must name a paused child thread")
				}
			}
			return ev, err
		case domain.EventUserInterrupt:
			return normalizeUserInterrupt(obj)
		case domain.EventUserToolConfirm:
			return normalizeToolConfirmation(obj, i)
		case domain.EventUserCustomToolRes:
			return normalizeToolResult(obj, et, "custom_tool_use_id")
		case domain.EventSystemMessage:
			return normalizeSystemMessage(obj)
		case domain.EventUserDefineOutcome:
			return normalizeDefineOutcome(obj)
		}
	case domain.EventUserToolResult:
		// The credential first, before anything else about the event is
		// read: the reference refuses a management caller on every session
		// (#662). What it answers an environment credential on a cloud
		// session is unobserved — the refusal below is an inference in
		// docs/DIVERGENCES.md.
		if cred != EnvironmentCredential {
			return NewEvent{}, ErrEnvironmentCredentialRequired
		}
		if envKind != "self_hosted" {
			return NewEvent{}, fmt.Errorf("user.tool_result is only valid on self_hosted environments")
		}
		return normalizeToolResult(obj, et, "tool_use_id")
	}
	// Any other type — platform-emitted, a stream-only preview frame, or
	// unknown — is refused in the reference's words (2026-09-02 batch2
	// `sessT.send.unknown-type`, #540). Only the platform-emitted case is
	// recorded (an agent.message); the other two share its sentence.
	return NewEvent{}, verbatim{
		ref:  fmt.Sprintf("Failed to parse request: events[%d].type: %q is not a valid value", i, typ),
		ours: fmt.Sprintf("event type %q cannot be sent", typ),
	}
}

// normalizeUserMessage validates the batch's event i, a user.message.
func normalizeUserMessage(obj map[string]json.RawMessage, i int) (NewEvent, error) {
	if err := allowKeys(obj, "type", "content", "session_thread_id"); err != nil {
		return NewEvent{}, err
	}
	// A plain string is accepted alongside the block array and stored verbatim
	// so the echo round-trips; replay renders it as one text block, which is
	// why the empty string is refused for the same reason an empty text block
	// is (validateBlock). This is ours, not the SDK's: the content union
	// (checked against anthropic-sdk-go v1.70.1 — betasessionevent.go
	// BetaManagedAgentsUserMessageEventParamsContentUnion) has text, image,
	// document and redacted arms and no string arm, and every reference schema
	// types this content as an array. Registered in docs/DIVERGENCES.md rather
	// than tightened, because clients already send it.
	if raw, ok := obj["content"]; ok && !isNullRaw(raw) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if s == "" {
				return NewEvent{}, fmt.Errorf("content must not be empty")
			}
			return newEvent(domain.EventUserMessage, fields{"content": raw})
		}
	}
	content, err := requireBlocks(obj, "content", blocksUserMessage)
	var be *blockError
	if errors.As(err, &be) && errors.Is(be.err, errEmptyText) {
		// The reference's words for an empty text block in a user.message
		// (2026-09-02 batch2 `sessT.send.user.message.empty-text-block`,
		// #540). The other carriers' are never recorded and keep ours.
		return NewEvent{}, verbatim{
			ref:  fmt.Sprintf("events.%d.user_message.content.%d.text: value is required", i, be.index),
			ours: be.Error(),
		}
	}
	if err != nil {
		return NewEvent{}, err
	}
	return newEvent(domain.EventUserMessage, fields{"content": content})
}

// StampInterrupts stamps the user.interrupt events among evs processed now:
// an interrupt is consumed on receipt, by the send that carries it, whatever
// it reaches, as the reference processes one (2026-09-02/batch2.json
// sessT.events.after-outcome idx 35-37), and nothing later would stamp it
// (#793). The send calls it once its interrupt arms have run, so no interrupt
// is stamped ahead of the results it synthesized.
func StampInterrupts(evs []NewEvent) {
	now := time.Now().UTC()
	for i := range evs {
		if evs[i].Type == domain.EventUserInterrupt {
			evs[i].ProcessedAt = &now
		}
	}
}

func normalizeUserInterrupt(obj map[string]json.RawMessage) (NewEvent, error) {
	if err := allowKeys(obj, "type", "session_thread_id"); err != nil {
		return NewEvent{}, err
	}
	claim, err := threadClaim(obj)
	if err != nil {
		return NewEvent{}, err
	}
	ev, err := newEvent(domain.EventUserInterrupt, fields{"session_thread_id": nullRaw})
	ev.ThreadID = claim
	return ev, err
}

// normalizeToolConfirmation validates the batch's event i, a
// user.tool_confirmation.
func normalizeToolConfirmation(obj map[string]json.RawMessage, i int) (NewEvent, error) {
	if err := allowKeys(obj, "type", "result", "tool_use_id", "deny_message", "session_thread_id"); err != nil {
		return NewEvent{}, err
	}
	result, err := requireString(obj, "result")
	if err != nil {
		return NewEvent{}, err
	}
	if result != "allow" && result != "deny" {
		return NewEvent{}, fmt.Errorf(`result must be "allow" or "deny"`)
	}
	toolUseID, err := requireString(obj, "tool_use_id")
	if err != nil {
		return NewEvent{}, err
	}
	denyMessage := nullRaw
	if raw, set := obj["deny_message"]; set && !isNullRaw(raw) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return NewEvent{}, fmt.Errorf("deny_message must be a string")
		}
		if result != "deny" {
			// 2026-09-02 batch2
			// `sessT.send.tool_confirmation.deny_message-on-allow` (#540).
			return NewEvent{}, verbatim{
				ref:  fmt.Sprintf("Invalid tool_confirmation event at index %d: deny_message is only allowed when result is 'deny'", i),
				ours: `deny_message is only allowed when result is "deny"`,
			}
		}
		denyMessage = raw
	}
	if err := answerClaim(obj); err != nil {
		return NewEvent{}, err
	}
	return newEvent(domain.EventUserToolConfirm, fields{
		"result":            mustJSON(result),
		"tool_use_id":       mustJSON(toolUseID),
		"deny_message":      denyMessage,
		"session_thread_id": nullRaw,
	})
}

// normalizeToolResult covers user.tool_result and user.custom_tool_result,
// which share every field except the tool-use reference key.
func normalizeToolResult(obj map[string]json.RawMessage, typ domain.EventType, refKey string) (NewEvent, error) {
	if err := allowKeys(obj, "type", refKey, "content", "is_error", "session_thread_id"); err != nil {
		return NewEvent{}, err
	}
	ref, err := requireString(obj, refKey)
	if err != nil {
		return NewEvent{}, err
	}
	content := nullRaw
	if raw, set := obj["content"]; set && !isNullRaw(raw) {
		content, err = validateBlocks(raw, "content", blocksToolResult)
		if err != nil {
			return NewEvent{}, err
		}
	}
	isError := nullRaw
	if raw, set := obj["is_error"]; set && !isNullRaw(raw) {
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return NewEvent{}, fmt.Errorf("is_error must be a boolean")
		}
		isError = raw
	}
	if err := answerClaim(obj); err != nil {
		return NewEvent{}, err
	}
	return newEvent(typ, fields{
		refKey:              mustJSON(ref),
		"content":           content,
		"is_error":          isError,
		"session_thread_id": nullRaw,
	})
}

// Rubric bounds, from the SDK's typed schema and the plan's own choices:
// the text rubric's content cap is the reference's (BetaManagedAgentsTextRubricParams,
// "Maximum 262144 characters"); max_iterations 1–20 defaulting to 3 mirrors
// "Default 3, max 20" with the out-of-range 400 being ours (INFERRED).
const (
	maxRubricChars       = 262144
	defaultMaxIterations = 3
	maxMaxIterations     = 20
)

// normalizeDefineOutcome validates a user.define_outcome and mints the
// outcome's server-generated outc_ id into the payload, so the echo — a plain
// merge of payload + envelope — carries every field the wire requires
// (description, rubric, max_iterations, outcome_id). The DB-backed checks
// (one active outcome at a time; the file rubric's existence, scope, and byte
// cap) run in the API's send transaction, not here.
func normalizeDefineOutcome(obj map[string]json.RawMessage) (NewEvent, error) {
	if err := allowKeys(obj, "type", "description", "rubric", "max_iterations"); err != nil {
		return NewEvent{}, err
	}
	// Required and non-empty: the SDK pins only requiredness; rejecting the
	// present-but-empty string is ours (INFERRED, docs/DIVERGENCES.md).
	description, err := requireString(obj, "description")
	if err != nil {
		return NewEvent{}, err
	}
	rubric, err := normalizeRubric(obj["rubric"])
	if err != nil {
		return NewEvent{}, err
	}
	maxIterations := int64(defaultMaxIterations)
	if raw, set := obj["max_iterations"]; set && !isNullRaw(raw) {
		var n json.Number
		if err := json.Unmarshal(raw, &n); err != nil {
			return NewEvent{}, fmt.Errorf("max_iterations must be an integer")
		}
		v, err := n.Int64()
		if err != nil {
			return NewEvent{}, fmt.Errorf("max_iterations must be an integer")
		}
		if v < 1 || v > maxMaxIterations {
			return NewEvent{}, fmt.Errorf("max_iterations must be between 1 and %d", maxMaxIterations)
		}
		maxIterations = v
	}
	return newEvent(domain.EventUserDefineOutcome, fields{
		"description":    mustJSON(description),
		"rubric":         rubric,
		"max_iterations": mustJSON(maxIterations),
		"outcome_id":     mustJSON(domain.NewID(domain.PrefixOutcome).String()),
	})
}

// normalizeRubric validates the rubric union: {type:"text", content} with the
// reference's content cap, or {type:"file", file_id}.
func normalizeRubric(raw json.RawMessage) (json.RawMessage, error) {
	if raw == nil || isNullRaw(raw) {
		return nil, fmt.Errorf("rubric is required")
	}
	obj, err := asObject(raw, "rubric")
	if err != nil {
		return nil, err
	}
	typ, err := requireString(obj, "type")
	if err != nil {
		return nil, fmt.Errorf("rubric %w", err)
	}
	switch typ {
	case "text":
		if err := allowKeys(obj, "type", "content"); err != nil {
			return nil, fmt.Errorf("rubric: %w", err)
		}
		content, err := requireString(obj, "content")
		if err != nil {
			return nil, fmt.Errorf("rubric %w", err)
		}
		if n := len([]rune(content)); n > maxRubricChars {
			return nil, fmt.Errorf("rubric content must be at most %d characters (got %d)", maxRubricChars, n)
		}
	case "file":
		if err := allowKeys(obj, "type", "file_id"); err != nil {
			return nil, fmt.Errorf("rubric: %w", err)
		}
		if _, err := requireString(obj, "file_id"); err != nil {
			return nil, fmt.Errorf("rubric %w", err)
		}
	default:
		return nil, fmt.Errorf(`rubric type must be "text" or "file"`)
	}
	return json.Marshal(obj)
}

func normalizeSystemMessage(obj map[string]json.RawMessage) (NewEvent, error) {
	if err := allowKeys(obj, "type", "content"); err != nil {
		return NewEvent{}, err
	}
	content, err := requireBlocks(obj, "content", blocksTextOnly)
	if err != nil {
		return NewEvent{}, err
	}
	return newEvent(domain.EventSystemMessage, fields{"content": content})
}

// --- shared plumbing ---

type fields map[string]json.RawMessage

var nullRaw = json.RawMessage("null")

func newEvent(typ domain.EventType, f fields) (NewEvent, error) {
	payload, err := json.Marshal(f)
	if err != nil {
		return NewEvent{}, err
	}
	return NewEvent{Type: typ, Payload: payload}, nil
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // strings and bools cannot fail to marshal
	}
	return raw
}

func asObject(raw json.RawMessage, what string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s must be a JSON object", what)
	}
	return obj, nil
}

// allowKeys refuses a key of obj outside allowed, naming the one
// unknownkey.Least picks.
func allowKeys(obj map[string]json.RawMessage, allowed ...string) error {
	if key, ok := unknownkey.Least(obj, allowed...); ok {
		return fmt.Errorf("unknown field %q", key)
	}
	return nil
}

func requireString(obj map[string]json.RawMessage, key string) (string, error) {
	raw, ok := obj[key]
	if !ok || isNullRaw(raw) {
		return "", fmt.Errorf("%s is required", key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a string", key)
	}
	if s == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return s, nil
}

func isNullRaw(raw json.RawMessage) bool {
	return string(raw) == "null"
}

// readClaim reads an inbound event's explicit session_thread_id: set is false
// for null or absent, and anything but a string is refused.
func readClaim(obj map[string]json.RawMessage) (claim string, set bool, err error) {
	raw, ok := obj["session_thread_id"]
	if !ok || isNullRaw(raw) {
		return "", false, nil
	}
	if err := json.Unmarshal(raw, &claim); err != nil {
		return "", false, errors.New("session_thread_id must be a string or null")
	}
	return claim, true, nil
}

// threadClaim reads the target of an interrupt or a recovery message. A
// string must be a well-formed thread id by domain.WellFormedID — a malformed
// one is refused in the reference's words (2026-09-02 batch2
// `sessK.send.interrupt.sth_-prefix` and `.unknown-thread`, #540), while a
// reference-format one goes on to the lookup (#841). The claim rides
// NewEvent.ThreadID out of normalization for RouteInbound to resolve against
// the log as the one thread the interrupt ends; the stored payload keeps
// session_thread_id null, rendered per surface like every thread-addressable
// event.
func threadClaim(obj map[string]json.RawMessage) (domain.ID, error) {
	s, set, err := readClaim(obj)
	if err != nil || !set {
		return "", err
	}
	if !domain.WellFormedID(s, domain.PrefixSessionThread) {
		return "", verbatim{ref: "Invalid session_thread_id: " + s,
			ours: fmt.Sprintf("session_thread_id %q is not a session thread id", s)}
	}
	return domain.ID(s), nil
}

// answerClaim checks a tool confirmation's or a tool result's
// session_thread_id for its type alone, and drops whatever the string says.
// The reference was recorded accepting a tool confirmation that named another
// thread of the session, an unknown thread or an `sth_` value, and storing it
// on the call's own thread (#334–#336 `sessK2.send.tool_confirmation.*`;
// #841): it routes an answer by the call it answers, as RouteInbound does, so
// the claim decides nothing. A tool result's and a custom tool result's claim
// go the same way (INFERRED, docs/DIVERGENCES.md; neither is recorded):
// RouteInbound routes all three by the one lookup.
func answerClaim(obj map[string]json.RawMessage) error {
	_, _, err := readClaim(obj)
	return err
}

// Content-block vocabularies per carrier event.
var (
	blocksUserMessage = map[string]bool{"text": true, "image": true, "document": true}
	blocksToolResult  = map[string]bool{"text": true, "image": true, "document": true, "search_result": true}
	blocksTextOnly    = map[string]bool{"text": true}
)

func requireBlocks(obj map[string]json.RawMessage, key string, allowed map[string]bool) (json.RawMessage, error) {
	raw, ok := obj[key]
	if !ok || isNullRaw(raw) {
		return nil, fmt.Errorf("%s is required", key)
	}
	return validateBlocks(raw, key, allowed)
}

// blockError is validateBlocks' refusal of one block, its index kept for a
// carrier that words the refusal its own way (normalizeUserMessage).
type blockError struct {
	what  string
	index int
	err   error
}

func (e *blockError) Error() string { return fmt.Sprintf("%s[%d]: %v", e.what, e.index, e.err) }
func (e *blockError) Unwrap() error { return e.err }

// errEmptyText is validateBlock's refusal of a text block whose text is "".
var errEmptyText = errors.New("text block text must not be empty")

// validateBlocks checks each content block against the wire schema and
// reassembles the array from the original raw block bytes.
func validateBlocks(raw json.RawMessage, what string, allowed map[string]bool) (json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%s must be an array of content blocks", what)
	}
	for i, item := range items {
		if err := validateBlock(item, allowed); err != nil {
			return nil, &blockError{what: what, index: i, err: err}
		}
	}
	out, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func validateBlock(raw json.RawMessage, allowed map[string]bool) error {
	obj, err := asObject(raw, "content block")
	if err != nil {
		return err
	}
	typ, err := requireString(obj, "type")
	if err != nil {
		return err
	}
	if !allowed[typ] {
		return fmt.Errorf("content block type %q is not allowed here", typ)
	}
	switch typ {
	case "text":
		if err := allowKeys(obj, "type", "text"); err != nil {
			return err
		}
		// json.Unmarshal of null into a string is a silent no-op, so null
		// must be ruled out explicitly.
		var s string
		if raw, ok := obj["text"]; !ok || isNullRaw(raw) || json.Unmarshal(raw, &s) != nil {
			return fmt.Errorf("text block requires a string text field")
		}
		// The reference API rejects an empty text block in a tool result —
		// its runner substitutes "(no output)" for one (since anthropic-sdk-go
		// v1.63.1 — betasessiontoolrunner.go toToolResultContent) — and the
		// user-side carriers that reach here are replayed to a Messages
		// endpoint, which rejects it too, so accepting it would wedge the
		// session; system.message shares the rule for uniformity (its text
		// folds into the system string, where empty is harmless) (INFERRED,
		// docs/DIVERGENCES.md).
		if s == "" {
			return errEmptyText
		}
		return nil
	case "image":
		if err := allowKeys(obj, "type", "source"); err != nil {
			return err
		}
		return validateSource(obj["source"], map[string]bool{"base64": true, "url": true, "file": true})
	case "document":
		if err := allowKeys(obj, "type", "source", "context", "title"); err != nil {
			return err
		}
		for _, k := range []string{"context", "title"} {
			if raw, set := obj[k]; set && !isNullRaw(raw) {
				var s string
				if json.Unmarshal(raw, &s) != nil {
					return fmt.Errorf("%s must be a string", k)
				}
			}
		}
		return validateSource(obj["source"], map[string]bool{"base64": true, "text": true, "url": true, "file": true})
	case "search_result":
		if err := allowKeys(obj, "type", "source", "title", "citations", "content"); err != nil {
			return err
		}
		// A search result's source is its URL — a plain string.
		if _, err := requireString(obj, "source"); err != nil {
			return err
		}
		if _, err := requireString(obj, "title"); err != nil {
			return err
		}
		// citations and citations.enabled are both required on the wire.
		raw, set := obj["citations"]
		if !set || isNullRaw(raw) {
			return fmt.Errorf("citations is required on search_result blocks")
		}
		cit, err := asObject(raw, "citations")
		if err != nil {
			return err
		}
		if err := allowKeys(cit, "enabled"); err != nil {
			return err
		}
		var enabled bool
		if raw, ok := cit["enabled"]; !ok || isNullRaw(raw) || json.Unmarshal(raw, &enabled) != nil {
			return fmt.Errorf("citations requires a boolean enabled field")
		}
		content, ok := obj["content"]
		if !ok || isNullRaw(content) {
			return fmt.Errorf("search_result requires content")
		}
		_, err = validateBlocks(content, "content", blocksTextOnly)
		return err
	}
	return nil
}

// validateSource checks an image/document source union member.
func validateSource(raw json.RawMessage, kinds map[string]bool) error {
	if raw == nil || isNullRaw(raw) {
		return fmt.Errorf("source is required")
	}
	obj, err := asObject(raw, "source")
	if err != nil {
		return err
	}
	typ, err := requireString(obj, "type")
	if err != nil {
		return err
	}
	if !kinds[typ] {
		return fmt.Errorf("source type %q is not allowed here", typ)
	}
	switch typ {
	case "base64", "text":
		if err := allowKeys(obj, "type", "data", "media_type"); err != nil {
			return err
		}
		if _, err := requireString(obj, "data"); err != nil {
			return err
		}
		_, err := requireString(obj, "media_type")
		return err
	case "url":
		if err := allowKeys(obj, "type", "url"); err != nil {
			return err
		}
		_, err := requireString(obj, "url")
		return err
	case "file":
		if err := allowKeys(obj, "type", "file_id"); err != nil {
			return err
		}
		_, err := requireString(obj, "file_id")
		return err
	}
	return nil
}
