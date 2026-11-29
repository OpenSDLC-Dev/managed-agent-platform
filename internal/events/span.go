package events

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"

// Backend names the model backend one request goes to: the protocol its
// endpoint speaks and the model id sent upstream. It is telemetry's view of the
// route the provider registry resolved — never the credential, and never the
// provider itself, which would drag model backends into the event log.
type Backend struct {
	// Provider is the OTel gen_ai.provider.name — "anthropic" or "openai",
	// which are the protocol values the registry routes on.
	Provider string
	// Model is the gen_ai.request.model: what the endpoint was asked for.
	Model string
}

// StartModelRequest emits the span.model_request_start event and opens the
// matching OTel client span from one instrumentation point, so the wire
// events and the OTel trace can never drift (AGENTS.md principle 3). Finish
// records the turn's metrics from the same point, for the same reason. The
// returned context carries the span for downstream propagation.
func (l *Log) StartModelRequest(ctx context.Context, sessionID domain.ID, backend Backend) (context.Context, *ModelRequest, error) {
	return l.StartModelRequestOn(ctx, sessionID, "", backend, nil)
}

// StartModelRequestOn is StartModelRequest for one thread's turn (plan 35):
// the start and end events are written on that thread's own log; an empty
// threadID is the primary.
//
// The start's commit also processes what the request consumes (#793): the
// thread's request inputs below it that no earlier start stamped are stamped
// 1 µs before the start's own processed_at, as the reference stamps a
// consumed input (AppendOptions.Consume). then runs in that commit — the
// brain passes its lease proof, so a claimant that lost its item neither
// stamps nor calls the model; nil is none.
func (l *Log) StartModelRequestOn(ctx context.Context, sessionID, threadID domain.ID, backend Backend, then func(context.Context, pgx.Tx) error) (context.Context, *ModelRequest, error) {
	// A child's turn names its thread, so two concurrent turns of one
	// session stay distinguishable in a trace.
	attrs := []attribute.KeyValue{attribute.String("session.id", sessionID.String())}
	if threadID != "" {
		attrs = append(attrs, attribute.String("session.thread_id", threadID.String()))
	}
	ctx, span := otel.GetTracerProvider().Tracer(tracerName).Start(ctx, "model_request",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...))
	evs, err := l.AppendWith(ctx, sessionID, []NewEvent{{
		Type:     domain.EventSpanModelRequestStart,
		ThreadID: threadID,
	}}, AppendOptions{ThreadID: threadID, Consume: true, Then: then})
	if err != nil {
		// No wire event landed, so the exported span must say why it is
		// alone: an errored, immediately-ended span records an aborted
		// attempt rather than silently drifting from the log.
		span.SetStatus(codes.Error, "failed to append span.model_request_start: "+err.Error())
		span.End()
		return ctx, nil, err
	}
	return ctx, &ModelRequest{
		log: l, sessionID: sessionID, threadID: threadID, startID: evs[0].ID, startSeq: evs[0].Seq, span: span,
		backend: backend,
	}, nil
}

// ModelRequest is one in-flight model call being traced.
type ModelRequest struct {
	log       *Log
	sessionID domain.ID
	threadID  domain.ID // the turn's thread; empty for the primary
	startID   domain.ID
	startSeq  int64
	span      trace.Span
	usage     domain.ModelUsage // recorded by ModelDone for Finish's attributes
	// hasUsage records whether ModelDone was given a reading. A turn that died
	// before reporting usage has none, and neither has one whose endpoint
	// reported none (#90); emitting a pair of zeroes for either would dilute
	// the token histogram with readings no model ever produced.
	hasUsage bool
	backend  Backend
	// called is when the call to the provider began, stamped by ModelCalling;
	// zero for a request that never reached it.
	called time.Time
	// modelElapsed is how long the call to the provider took, stamped by
	// ModelDone, and done says ModelDone ran: a call can end on the clock tick
	// it began on, so a zero elapsed is a reading, not its absence. See
	// ModelDone for why Finish cannot measure this itself.
	modelElapsed time.Duration
	done         bool
}

// ModelCalling marks the start of the call to the model provider, where the
// model-latency clock starts. The caller invokes it just before the call, not
// at the span start: the brain reads the request's history and builds it
// after the start commits (#793), which is platform work, and the span's own
// start and its wire timestamps stay where the start committed. Repeat calls
// keep the first mark.
func (m *ModelRequest) ModelCalling() {
	if m.called.IsZero() {
		m.called = time.Now()
	}
}

// ModelDone records what the call to the model provider cost: how long it took,
// and the usage it reported (nil when it reported none, or when the stream
// failed before saying). The caller must invoke it as soon as the model's
// stream ends — before settling the turn.
//
// Both are facts of the model's call, known exactly here, which is why they are
// taken here rather than at Finish. The span and the wire events deliberately
// stay open past this point: Finish runs after the settlement transaction so it
// can record whether the end event actually committed. But settlement is a
// session-locked Postgres transaction the model had nothing to do with, so
// measuring the duration to Finish would file database contention under a
// model-latency instrument — and only on the paths that reach settlement, since
// the abandon paths finish straight after the stream, leaving the metric
// inconsistent with itself. Usage sourced from settlement would be worse: a
// turn that streams a full answer and then loses its lease renders no end event
// at all, so tokens the model really spent and really billed would go
// unrecorded on exactly the paths that already cost money for nothing.
//
// Repeat calls keep the first reading. The duration runs from ModelCalling;
// without that mark there was no call to time, and none is taken.
func (m *ModelRequest) ModelDone(usage *domain.ModelUsage) {
	if m.done {
		return
	}
	m.done = true
	if !m.called.IsZero() {
		m.modelElapsed = time.Since(m.called)
	}
	if usage != nil {
		m.usage, m.hasUsage = *usage, true
	}
}

// CallUsage distinguishes an attempted call without a reading from a failure
// during request assembly, before the provider saw any request.
func (m *ModelRequest) CallUsage() (*domain.ModelUsage, bool) {
	if m == nil || m.called.IsZero() {
		return nil, false
	}
	if !m.hasUsage {
		return nil, true
	}
	return &m.usage, true
}

// SetAttributes records extra attributes on the model_request span — per-turn
// facts known only after the span opens, such as Level-1 skill injection. Kept
// off the wire event: these are trace-only observability, not conversation state.
func (m *ModelRequest) SetAttributes(attrs ...attribute.KeyValue) {
	m.span.SetAttributes(attrs...)
}

// StartEventID is the id of the span.model_request_start event, which the
// end event references as model_request_start_id.
func (m *ModelRequest) StartEventID() domain.ID { return m.startID }

// StartSeq is the start event's seq. The request consumes every input of its
// thread below it that no earlier request did (#793), so it bounds the history
// the brain reads for the request once the start has committed.
func (m *ModelRequest) StartSeq() int64 { return m.startSeq }

// EndEvent renders the span.model_request_end wire event for the caller to
// append — the turn's settlement commits it atomically with the rest of the
// turn's output, so an uncommitted turn leaves no half-told span on the log.
// Finish then closes the OTel side; both halves live on ModelRequest so the
// wire event and the OTel span still come from one instrumentation point
// (AGENTS.md principle 3).
//
// usage is what the wire event reports; a failing turn passes the zero value,
// because the schema wants a model_usage object whether or not a model ever
// produced one. It deliberately does not feed the token metric — that reads the
// usage ModelDone took from the stream itself. Settlement is the wrong place to
// learn what the model spent: it renders this event on some paths and not
// others, so sourcing the metric here would both invent zeroes for turns the
// model never costed and drop real spend for turns that never settle.
func (m *ModelRequest) EndEvent(isError bool, usage domain.ModelUsage) (NewEvent, error) {
	payload, err := json.Marshal(map[string]any{
		"is_error":               isError,
		"model_request_start_id": m.startID.String(),
		"model_usage":            usage,
	})
	if err != nil {
		return NewEvent{}, err
	}
	now := time.Now().UTC()
	return NewEvent{
		Type:        domain.EventSpanModelRequestEnd,
		Payload:     payload,
		ProcessedAt: &now,
		ThreadID:    m.threadID,
	}, nil
}

// Finish closes the OTel span and records the turn's metrics. commitErr is the
// fate of the transaction that carried the EndEvent (or the reason no end event
// was attempted): non-nil records the drift explicitly, so the trace never masks
// an aborted request as a clean one.
func (m *ModelRequest) Finish(ctx context.Context, isError bool, commitErr error) {
	switch {
	case commitErr != nil:
		m.span.SetStatus(codes.Error, "span.model_request_end not committed: "+commitErr.Error())
	case isError:
		m.span.SetStatus(codes.Error, "model request failed")
	}
	m.span.SetAttributes(
		attribute.Int64("model.input_tokens", m.usage.InputTokens),
		attribute.Int64("model.output_tokens", m.usage.OutputTokens),
	)
	m.recordMetrics(ctx, isError, commitErr)
	m.span.End()
}

// StartOutcomeEvaluation opens the OTel span for one grading cycle from the
// same instrumentation point that owns its wire events (AGENTS.md principle
// 3). Unlike StartModelRequest it appends no start event itself: the
// span.outcome_evaluation_start committed in the settlement transaction that
// scheduled this cycle (the two-phase design keeps the model call outside
// every session lock), so the caller passes that event's id in.
func (l *Log) StartOutcomeEvaluation(ctx context.Context, sessionID domain.ID, outcomeID domain.ID, iteration int64, startID domain.ID, backend Backend) (context.Context, *OutcomeEvaluation) {
	ctx, span := otel.GetTracerProvider().Tracer(tracerName).Start(ctx, "outcome_evaluation",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("session.id", sessionID.String()),
			attribute.String("outcome.id", outcomeID.String()),
			attribute.Int64("outcome.iteration", iteration),
		))
	return ctx, &OutcomeEvaluation{
		log: l, sessionID: sessionID, outcomeID: outcomeID,
		iteration: iteration, startID: startID, span: span, backend: backend,
	}
}

// OutcomeEvaluation is one in-flight grading cycle being traced.
type OutcomeEvaluation struct {
	log       *Log
	sessionID domain.ID
	outcomeID domain.ID
	iteration int64
	startID   domain.ID
	span      trace.Span
	backend   Backend
}

// errHeartbeatStale aborts a heartbeat append whose grading cycle already
// settled underneath it.
var errHeartbeatStale = errors.New("outcome evaluation no longer live")

// Heartbeat appends one span.outcome_evaluation_ongoing — the liveness
// signal the docs describe as distinguishing "actively running" from
// "stuck" while the grader's reasoning stays opaque. The append is fenced
// on the entry still being `evaluating`, under the same session row lock
// every settlement takes: a cycle settled underneath us (an interrupt's flip
// commits with a queue cancel the grader only notices at its next lease
// renewal) must not put a liveness signal after its terminal end event, so
// the stale append aborts instead — a skip, not an error. The fence is
// cycle liveness, not lease ownership: a reclaimed cycle being re-graded is
// still live, and its old brain's heartbeat stays truthful.
func (o *OutcomeEvaluation) Heartbeat(ctx context.Context) error {
	payload, err := json.Marshal(map[string]any{
		"outcome_id": o.outcomeID, "iteration": o.iteration,
	})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err = o.log.AppendWith(ctx, o.sessionID, []NewEvent{{
		Type: domain.EventSpanOutcomeEvalOngoing, Payload: payload, ProcessedAt: &now,
	}}, AppendOptions{
		MutateOutcomes: func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
			for _, e := range evals {
				if e.OutcomeID == o.outcomeID && e.Result == domain.OutcomeResultEvaluating {
					return evals, nil
				}
			}
			return nil, errHeartbeatStale
		},
	})
	if errors.Is(err, errHeartbeatStale) {
		return nil
	}
	return err
}

// EndEvent renders the terminal (or cycle-ending) span.outcome_evaluation_end
// for the caller's settlement to commit atomically with the entry mutation.
func (o *OutcomeEvaluation) EndEvent(result, explanation string, usage domain.ModelUsage) (NewEvent, error) {
	payload, err := json.Marshal(map[string]any{
		"outcome_id":                  o.outcomeID,
		"outcome_evaluation_start_id": o.startID.String(),
		"iteration":                   o.iteration,
		"result":                      result,
		"explanation":                 explanation,
		"usage":                       usage,
	})
	if err != nil {
		return NewEvent{}, err
	}
	now := time.Now().UTC()
	return NewEvent{Type: domain.EventSpanOutcomeEvalEnd, Payload: payload, ProcessedAt: &now}, nil
}

// Finish closes the OTel span. commitErr is the fate of the transaction that
// carried the EndEvent, so the trace never masks an aborted cycle as clean.
func (o *OutcomeEvaluation) Finish(result string, commitErr error) {
	switch {
	case commitErr != nil:
		o.span.SetStatus(codes.Error, "span.outcome_evaluation_end not committed: "+commitErr.Error())
	case result == domain.OutcomeResultFailed:
		// failed is a verdict about the deliverables, not a platform fault —
		// the span stays clean; the result attribute carries it.
	}
	o.span.SetAttributes(attribute.String("outcome.result", result))
	o.span.End()
}
