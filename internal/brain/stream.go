package brain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
)

// modelRequestError marks a failed provider call. Local replay and tool-output
// validation failures have their own settlement, even after a span opened.
type modelRequestError struct{ error }

func (e modelRequestError) Unwrap() error { return e.error }

// turnResult is one model response translated into event material.
type turnResult struct {
	// text holds the response's text blocks in arrival order; the wire
	// agent.message content is text-only.
	text []domain.ContentBlock
	// messageEventID is the preview-reserved id the buffered agent.message
	// must be appended under (zero when the turn produced no text).
	messageEventID domain.ID
	toolUses       []provider.ToolUse
	// cut is set when the output cap cut off the last of toolUses. That call
	// holds {} as its input and is answered rather than run (turnEvents).
	cut        bool
	stopReason string
	// usage is what the model reported, or nil when the endpoint reported
	// nothing — the two are different facts and only the first belongs in
	// the token metric (#90). A turn that never reached its done chunk also
	// leaves this nil.
	usage *domain.ModelUsage
	// firstTokenAt is when the first content delta — thinking or text —
	// arrived from the model, the stop side of the time-to-first-token
	// measurement. Zero for a turn that streamed no content (a straight-to-tool
	// call, an empty stream): there is no first token, so none is recorded.
	firstTokenAt time.Time
	// thinking is the response's leading run of signed thinking and redacted
	// blocks, each with the prefix digest it was produced under — or its
	// route's anyPrefixDigest, when the endpoint said its thinking may go back
	// under any prefix (#883) — which the settlement keeps for replay when the
	// turn commits an answer (#67).
	thinking []events.ThinkingBlock
}

// thinkingBlock and redactedBlock are the content blocks a kept thinking block
// is sent back as, in the Messages API's shape.
type thinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type redactedBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

// streamTurn drives one provider stream, broadcasting message previews as
// deltas arrive and appending each agent.thinking as its block closes. desc is
// the backend req goes to: every kept thinking block records its model and is
// hashed under its route. The lease keeper runs alongside; this function only distinguishes the two
// failure worlds — provider errors surface bare (they become the turn's
// session.error), brain-side database failures wrap as infra (the turn is
// abandoned to lease expiry, not reported as a model failure).
func (b *Brain) streamTurn(ctx context.Context, sid, threadID domain.ID, p provider.Provider, req provider.Request, desc provider.Descriptor) (*turnResult, error) {
	stream, err := p.Generate(ctx, req)
	if err != nil {
		err = fmt.Errorf("model request: %w", err)
		var local *provider.PreparationError
		if errors.As(err, &local) {
			return nil, err
		}
		return nil, modelRequestError{err}
	}
	defer func() { _ = stream.Close() }()

	turn := &turnResult{}
	var msgPreview, thinkingPreview *events.Preview
	var thinkingIndex int64
	// entry maps a provider content-block index to its slot in turn.text:
	// the wire delta index addresses "which entry in the previewed event's
	// content array", not the provider's block numbering.
	entry := map[int64]int{}

	// The open thinking block's text and signature, kept verbatim — a
	// signature covers the text as the model sent it — or, for a redacted
	// block, its payload.
	var thinkText, thinkSig strings.Builder
	var redacted string
	// leading stays true while the response has produced only kept thinking:
	// a block after text, a tool call or an unsigned block would replay ahead
	// of what preceded it, under a prefix it was not produced under, so the run
	// of kept blocks ends at the first of those (docs/plan/60_thinking-replay.md
	// decision 3). next is the block index the run continues at: a block the
	// stream carried no chunk for still sits in the response, and the gap it
	// leaves in the indices ends the run too.
	leading := true
	var next int64
	// keep holds a block of the run; its digest waits for the done chunk,
	// which says what the endpoint checks (digestThinking).
	keep := func(id domain.ID, index int64, block any) error {
		raw, err := json.Marshal(block)
		if err != nil {
			return err
		}
		turn.thinking = append(turn.thinking, events.ThinkingBlock{EventID: id, Model: desc.Model, Block: raw})
		next = index + 1
		return nil
	}

	closeThinking := func() error {
		if thinkingPreview == nil {
			return nil
		}
		id := thinkingPreview.EventID()
		// The buffered event carries the preview's reserved id — that id
		// match is what concludes the start-only preview client-side. On
		// the turn's thread, where the preview went (plan 35 decision 2).
		_, err := b.log.Append(ctx, sid, []events.NewEvent{
			{ID: id, Type: domain.EventAgentThinking, ThreadID: threadID},
		})
		thinkingPreview = nil
		text, sig, data := thinkText.String(), thinkSig.String(), redacted
		thinkText.Reset()
		thinkSig.Reset()
		redacted = ""
		if err != nil {
			return infra("close thinking: %w", err)
		}
		switch {
		case !leading:
		case data != "":
			return keep(id, thinkingIndex, redactedBlock{Type: "redacted_thinking", Data: data})
		case sig != "":
			return keep(id, thinkingIndex, thinkingBlock{Type: "thinking", Thinking: text, Signature: sig})
		default:
			leading = false
		}
		return nil
	}
	// openThinking makes the block at index the open thinking event: a chunk on
	// a new provider block index closes the previous block's event first.
	openThinking := func(index int64) error {
		if thinkingPreview != nil && index != thinkingIndex {
			if err := closeThinking(); err != nil {
				return err
			}
		}
		if thinkingPreview == nil {
			if index != next {
				leading = false
			}
			thinkingIndex = index
			var err error
			thinkingPreview, err = b.log.StartPreviewOn(ctx, sid, threadID, domain.EventAgentThinking)
			if err != nil {
				return infra("thinking preview: %w", err)
			}
		}
		return nil
	}

	// unfinished is a tool input that stops before its JSON object is
	// complete, or before it began (io.ErrUnexpectedEOF, or io.EOF for
	// whitespace alone). Whether the output cap cut it off is known only once
	// the stream has ended: the cap cuts what is still open when it is
	// reached, under a stop reason that arrives after it (#951). An adapter
	// hands a tool call on when its block closes, so the call holds {} until
	// then, and anything generated after it (passed) makes its input the
	// model's own malformation. When the turn fails on it, nothing of the
	// response is kept but how the stream ended, and reading on is bounded as
	// every turn's reading is, by the route's stall guard.
	var unfinished error
	// notObject marks an unfinished string or array: only an object, or
	// nothing yet, can be a cut one, so its turn fails whatever ended it.
	notObject := false
	// passed is set when the stream carried content after its last tool call,
	// whose block is lastTool: the cap then cut that content, not the call.
	// A later call clears it, unless an unfinished input came first.
	passed := false
	var lastTool int64
	for stream.Next() {
		c := stream.Chunk()
		switch {
		case c.Kind == provider.KindToolUse && unfinished == nil:
			passed = false
		case len(turn.toolUses) > 0 && generated(c, lastTool):
			passed = true
		}
		if unfinished != nil {
			if c.Kind != provider.KindDone {
				continue
			}
			if passed || !provider.CutOff(c.StopReason) {
				turn.stopReason, turn.usage = c.StopReason, copyUsage(c.Usage)
				continue
			}
		}
		switch c.Kind {
		case provider.KindThinkingDelta:
			// Thinking is the first content a reasoning model streams, so it is
			// the first token whenever it comes before any text. Guarded on content
			// like the text path below: a content-free thinking delta — empty or
			// all NULs, the text lane's own rule — is not a token.
			if turn.firstTokenAt.IsZero() && toolset.SanitizeText(c.Text) != "" {
				turn.firstTokenAt = time.Now()
			}
			// The preview is start-only (agent.thinking carries no content);
			// one event per thinking block.
			if err := openThinking(c.Index); err != nil {
				return nil, err
			}
			thinkText.WriteString(c.Text)

		case provider.KindThinkingSignature:
			if err := openThinking(c.Index); err != nil {
				return nil, err
			}
			thinkSig.WriteString(c.Signature)

		case provider.KindRedactedThinking:
			// A redacted block arrives whole: its event opens and closes at once.
			if err := closeThinking(); err != nil {
				return nil, err
			}
			if err := openThinking(c.Index); err != nil {
				return nil, err
			}
			redacted = c.Data
			if err := closeThinking(); err != nil {
				return nil, err
			}

		case provider.KindTextDelta:
			if err := closeThinking(); err != nil {
				return nil, err
			}
			leading = false
			// The model is a NUL producer like any other (#228): Postgres
			// jsonb cannot store `\u0000`, so one NUL in a delta would fault
			// the buffered agent.message append and reclaim-loop the turn.
			// Stripped at arrival — ahead of the empty guard, so a delta of
			// nothing but NULs is an empty delta.
			c.Text = toolset.SanitizeText(c.Text)
			// An empty delta adds no text. Skipping it before anything is
			// allocated keeps the content array dense: a block that never
			// produces text gets no entry, so the preview's delta indices
			// and the buffered event's content indices always agree, and
			// no preview is opened for an event that will never land.
			if c.Text == "" {
				continue
			}
			// The first non-empty text delta is the first token when no thinking
			// preceded it. Stamped after the empty-delta guard so a block that
			// streams only empty deltas does not count as content.
			if turn.firstTokenAt.IsZero() {
				turn.firstTokenAt = time.Now()
			}
			if msgPreview == nil {
				msgPreview, err = b.log.StartPreviewOn(ctx, sid, threadID, domain.EventAgentMessage)
				if err != nil {
					return nil, infra("message preview: %w", err)
				}
				turn.messageEventID = msgPreview.EventID()
			}
			idx, ok := entry[c.Index]
			if !ok {
				idx = len(turn.text)
				entry[c.Index] = idx
				turn.text = append(turn.text, domain.ContentBlock{Type: "text"})
			}
			turn.text[idx].Text += c.Text
			if err := msgPreview.Delta(ctx, int64(idx), c.Text); err != nil {
				return nil, infra("message delta: %w", err)
			}

		case provider.KindToolUse:
			if err := closeThinking(); err != nil {
				return nil, err
			}
			leading = false
			// The event we are about to durably emit must carry a JSON
			// object: the log is append-only, and a tool_use block whose
			// input is `"oops"` or a truncated `{` would either abort every
			// settlement (a silent reclaim loop) or make the model reject
			// every future replay of this session.
			lastTool = c.Index
			tu := *c.ToolUse
			tu.Name = toolset.SanitizeText(tu.Name)
			input, err := normalizeToolInput(tu.Input)
			if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				unfinished = fmt.Errorf("tool %q: %w", tu.Name, err)
				start := bytes.TrimLeft(tu.Input, " \t\r\n")
				notObject = len(start) > 0 && start[0] != '{'
				input, err = json.RawMessage("{}"), nil
			}
			if err != nil {
				return nil, fmt.Errorf("tool %q: %w", tu.Name, err)
			}
			tu.Input = input
			turn.toolUses = append(turn.toolUses, tu)

		case provider.KindDone:
			if err := closeThinking(); err != nil {
				return nil, err
			}
			if err := digestThinking(turn, req, desc.Route, c.ThinkingAnyPrefix); err != nil {
				return nil, err
			}
			turn.stopReason = c.StopReason
			turn.usage = copyUsage(c.Usage)
		}
	}
	// The cap cut the last tool call if nothing generated followed it and its
	// input was unfinished or empty: an adapter hands on a block cut before
	// any input as {}, which a stop reason saying the turn was cut off tells
	// from a call the model meant to make with no arguments. The call is
	// answered, not run (#951): {} would be a broader call for a tool whose
	// arguments are all optional (turnEvents; docs/DIVERGENCES.md, turn
	// classification).
	n := len(turn.toolUses)
	cut := provider.CutOff(turn.stopReason) && n > 0 && !passed && string(turn.toolUses[n-1].Input) == "{}"
	if unfinished != nil && (notObject || !cut || stream.Err() != nil) {
		// An unfinished input the cap did not cut is the model's own
		// malformation, and never goes out. The turn goes back with the
		// error, because what the call spent is a fact of the call: runTurn
		// records it for a failed turn too.
		note := provider.StopNote(turn.stopReason, turn.usage)
		if passed {
			note += "; the response went on past it"
		}
		if err := stream.Err(); err != nil {
			return turn, modelRequestError{fmt.Errorf("%w (%s; model stream: %w)", unfinished, note, err)}
		}
		return turn, fmt.Errorf("%w (%s)", unfinished, note)
	}
	if err := stream.Err(); err != nil {
		return turn, modelRequestError{fmt.Errorf("model stream: %w", err)}
	}
	if turn.stopReason == "" {
		return nil, fmt.Errorf("model stream ended without a stop reason")
	}
	if cut {
		turn.cut = true
		slog.WarnContext(ctx, "brain: the output cap cut off a tool call; it is answered, not run",
			"session_id", sid.String(), "tool", noteLabel(turn.toolUses[n-1].Name),
			"stop", provider.StopNote(turn.stopReason, turn.usage))
	}
	return turn, nil
}

// generated reports whether a chunk carries something the model generated
// after the tool call whose block is lastTool (#951). An empty or NUL-only text
// or thinking delta carries nothing, and neither does an empty signature or
// one that seals a thinking block begun before that call. A signature on a
// later block is that block, on a model that sends no thinking text.
func generated(c provider.Chunk, lastTool int64) bool {
	switch c.Kind {
	case provider.KindDone:
		return false
	case provider.KindTextDelta, provider.KindThinkingDelta:
		return toolset.SanitizeText(c.Text) != ""
	case provider.KindThinkingSignature:
		return c.Signature != "" && c.Index > lastTool
	}
	return true
}

// digestThinking gives each block a finished response kept the digest it is
// stored under. When the endpoint said its thinking may go back under any
// prefix (#883) that is the route's anyPrefixDigest, and nothing else of the
// request matters. Otherwise it is the prefix the block was produced under —
// the request's chain, which each kept block extends before the next — and a
// request that showed the model URL media keeps nothing: the bytes behind a URL
// can change while the request stays the same.
func digestThinking(turn *turnResult, req provider.Request, route string, anyPrefix bool) error {
	if len(turn.thinking) == 0 {
		return nil
	}
	if anyPrefix {
		d := anyPrefixDigest(route)
		for i := range turn.thinking {
			turn.thinking[i].PrefixDigest = d
		}
		return nil
	}
	if media, err := urlMedia(req); err != nil || media {
		turn.thinking = nil
		return err
	}
	chain, err := requestChain(route, req)
	if err != nil {
		return err
	}
	for i := range turn.thinking {
		turn.thinking[i].PrefixDigest = chain.sum()
		if err := chain.add("assistant", turn.thinking[i].Block); err != nil {
			return err
		}
	}
	return nil
}

func stripValue(v any) (any, error) {
	switch x := v.(type) {
	case string:
		return toolset.SanitizeText(x), nil
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			k = toolset.SanitizeText(k)
			// Two different keys that collide once stripped would leave Go
			// map iteration to pick which value survives — a write targeting
			// either of two files on a coin flip. Fail the turn visibly.
			if _, dup := m[k]; dup {
				return nil, fmt.Errorf("input keys collide at %q after NUL strip", k)
			}
			var err error
			if m[k], err = stripValue(e); err != nil {
				return nil, err
			}
		}
		return m, nil
	case []any:
		for i, e := range x {
			var err error
			if x[i], err = stripValue(e); err != nil {
				return nil, err
			}
		}
		return x, nil
	}
	return v, nil
}

// copyUsage copies a done chunk's usage rather than aliasing it: the chunk
// belongs to the provider, and the turn outlives the stream it came from.
func copyUsage(u *domain.ModelUsage) *domain.ModelUsage {
	if u == nil {
		return nil
	}
	c := *u
	return &c
}

// normalizeToolInput accepts an absent or null input as the empty object,
// rejects anything that is not a JSON object, and re-encodes what it accepts
// through Go rather than passing the model's bytes along. The rewrite is what
// makes the payload storable: the input is the one model-produced value that
// reaches jsonb as raw bytes — every Go-string lane is coerced to valid UTF-8
// at marshal time, this one is not — so a NUL escape, a lone surrogate escape
// (well-formed JSON to Go, SQLSTATE 22P02 to Postgres), or raw invalid UTF-8
// (22021) would each fault the append and reclaim-loop the item (#228).
// Decoding launders the last two to U+FFFD, stripValue removes the NULs, and
// UseNumber carries every numeric lexeme through untouched. The null case is
// decided by the decode, not by comparing bytes: decoding any JSON null —
// padded with whitespace or not — into a map leaves it nil and reports no
// error, so a byte comparison would wave ` null ` through as a valid object.
func normalizeToolInput(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("input must be a JSON object: %w", err)
	}
	// Probing with Token, not More: More treats a trailing ] or } as the end
	// of a collection and reports nothing left, which would silently discard
	// the malformed suffix and execute the valid prefix of corrupted output.
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("input must be a single JSON object")
	}
	if obj == nil {
		return json.RawMessage("{}"), nil
	}
	v, err := stripValue(obj)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}
