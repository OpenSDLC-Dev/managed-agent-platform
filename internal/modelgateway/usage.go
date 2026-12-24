package modelgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/catalog"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/profile"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/jackc/pgx/v5"
)

// outcome is what one admitted request reports to the ledger, filled in as
// it is served.
type outcome struct {
	quote         *store.PriceQuote
	sessionQuoted bool
	finishReceipt func(*store.Tokens, bool) error
	completeUsage bool
	at            *catalog.Attempt // the attempt that answered, or the last one made
	status        int              // the HTTP status the caller was given
	upstream      int              // the HTTP status the last attempt's upstream answered, zero when it answered none
	errType       string           // the error the caller was given, "" when none
	tokens        *store.Tokens    // as the upstream reported them; nil when it did not
	ttft          time.Duration    // until a stream's first event that is not a keep-alive; zero for a whole answer
}

// The caller may act on a terminal frame before the HTTP handler returns.
// Commit the actual upstream counters before exposing that frame.
func (o *outcome) settleSession(atTerminal bool) error {
	if !o.sessionQuoted || o.finishReceipt == nil {
		return nil
	}
	// A stream can end with an error after both provisional counters
	// appeared at message_start. Keep those quantities for diagnosis.
	o.completeUsage = o.completeUsage || (atTerminal && o.errType == "")
	if err := o.finishReceipt(o.tokens, o.completeUsage); err != nil {
		return err
	}
	o.sessionQuoted = false
	return nil
}

// recordTimeout bounds the ledger write a finished request makes.
const recordTimeout = 10 * time.Second

// record writes the request to the ledger once it is over, under a context
// its caller's leaving does not end, so a request whose caller left is
// recorded all the same. The write follows the answer's last byte but comes
// before net/http ends the response, so a caller waits on it the time one
// settlement takes. A replica shutting down records every request that
// ends within its shutdown's grace (cmd/modelgateway) — one still running
// when the grace runs out is cut off unrecorded. The write bound is lifted while the ledger is
// written — nothing goes to the caller then, and an HTTP/2 stream whose
// bound fires is reset and takes no new one — and what net/http writes
// after the handler returns, a small answer it buffered or the end of a
// chunked one, gets a bound of its own after it, so a slow write here
// cannot spend the bound the answer was given. A failed write is the
// operator's to see in the log, never the caller's.
func (h *handler) record(w http.ResponseWriter, r *http.Request, c caller, alias, model, path string, proto profile.Protocol, start time.Time, out *outcome) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	defer func() { _ = rc.SetWriteDeadline(time.Now().Add(time.Duration(writeStall.Load()))) }()
	u := store.Usage{
		Quote: out.quote, WorkspaceID: c.workspaceID, RequestID: requestID(r), APIKeyID: c.keyID, PrincipalID: c.principalID, Model: ledgerText(model), Alias: alias,
		SessionID: r.Header.Get(SessionHeader), Protocol: string(proto), Endpoint: routes[path].endpoint,
		Status: out.status, ErrorType: ledgerText(out.errType), Tokens: out.tokens, Latency: time.Since(start), TTFT: out.ttft,
	}
	if out.at != nil {
		u.DeploymentID, u.CredentialID = out.at.Deployment.ID, out.at.Credential.ID
	}
	if err := out.settleSession(false); err != nil {
		slog.ErrorContext(r.Context(), "modelgateway: session settlement failed", "request_id", u.RequestID, "error", err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
	defer cancel()
	cost, err := h.cfg.Store.RecordUsage(ctx, u)
	if err != nil {
		slog.ErrorContext(ctx, "modelgateway: usage could not be recorded", "request_id", u.RequestID,
			"api_key_id", u.APIKeyID, "deployment", u.DeploymentID, "error", err)
	}
	observe(context.WithoutCancel(r.Context()), u, routes[path].operation, out.at, cost)
}

// maxLedgerText bounds the text a ledger row takes from a caller or an
// upstream: the model name sent, which the wildcard alias admits whatever it
// is, and the error type an upstream names.
const maxLedgerText = 256

// ledgerText is s, a string decoded from JSON and so valid UTF-8, as
// Postgres text holds it: without the NUL a JSON string may carry, which
// would fail the row, and cut to maxLedgerText bytes at a character's start.
func ledgerText(s string) string {
	return cut(strings.ReplaceAll(s, "\x00", ""), maxLedgerText)
}

// cut is s cut to n bytes, at a character's start.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// admit counts the request against the public model alias's organization budget,
// and answers a refusal itself: 429 rate_limit_error with retry-after in
// whole seconds, until the minute the refusal counted in ends.
func (h *handler) admit(w http.ResponseWriter, r *http.Request, c caller, model string) bool {
	// Reading a complete body can observe a TCP half-close. net/http cancels
	// its context then, although the caller can still read our answer. Match
	// the upstream path's contract, with a separate bound for database waits.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
	defer cancel()
	a, err := h.cfg.Store.AdmitModel(ctx, model)
	if err != nil {
		writeError(w, r, internal(r, "rate limit check failed", err))
		return false
	}
	if a.Admitted {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(a.RetryAfter))
	writeError(w, r, &apiError{http.StatusTooManyRequests, "rate_limit_error",
		"the organization's " + a.Limit + " limit for model " + model + " is reached"})
	return false
}

// usageCounts are the counts of an Anthropic usage object, by the store's
// fields.
var usageCounts = []struct {
	key string
	get func(*store.Tokens) *int64
}{
	{"input_tokens", func(t *store.Tokens) *int64 { return &t.Input }},
	{"output_tokens", func(t *store.Tokens) *int64 { return &t.Output }},
	{"cache_creation_input_tokens", func(t *store.Tokens) *int64 { return &t.CacheWrite }},
	{"cache_read_input_tokens", func(t *store.Tokens) *int64 { return &t.CacheRead }},
}

// maxCount bounds a count the ledger reads: 2^32 tokens is some four hundred
// times the largest context window offered (10M tokens), so a count above
// it is a broken upstream's, read as nothing. Under it, a day's rollup reaches bigint's bound only past two
// billion such answers in one day for one key, alias and deployment, where
// one overflow would fail every later write to that day.
const maxCount = 1 << 32

// usageOf lays the counts an Anthropic usage object names over prev, each
// read by its exact key: a stream's message_delta counts are whole-message
// totals that overwrite message_start's, and the ones it omits keep theirs,
// as the SDK accumulates them (checked against anthropic-sdk-go v1.70.1 —
// messageutil.go Message.Accumulate) — but for output_tokens, which the SDK
// takes as zero when a delta leaves it out or null, where the ledger keeps
// the count it had rather than record a count no upstream reported.
// MiniMax's message_start reports zeros and its message_delta every count;
// DeepSeek's report all of them in both (probed 2026-10-07). A null, a count
// that is not a whole number or is past maxCount, or a missing usage counts
// as nothing, so the result is prev when no count is read.
func usageOf(prev *store.Tokens, raw json.RawMessage) *store.Tokens {
	var u map[string]json.RawMessage
	if json.Unmarshal(raw, &u) != nil {
		return prev
	}
	t := store.Tokens{InputMissing: true, OutputMissing: true}
	if prev != nil {
		t = *prev
	}
	read := false
	for _, c := range usageCounts {
		if n, ok := countOf(u[c.key]); ok {
			*c.get(&t) = n
			switch c.key {
			case "input_tokens":
				t.InputMissing = false
			case "output_tokens":
				t.OutputMissing = false
			}
			read = true
		}
	}
	var split map[string]json.RawMessage
	if json.Unmarshal(u["cache_creation"], &split) == nil {
		if hour, ok := countOf(split["ephemeral_1h_input_tokens"]); ok {
			t.CacheWrite1h = hour
		}
	}
	if !read {
		return prev
	}
	return &t
}

// chatUsageOf reads an OpenAI usage object, by its exact keys, in the
// ledger's meaning, the Messages API's: input is the prompt tokens not read
// from the cache, and cache reads are counted apart. Both vendors count the
// cache reads inside prompt_tokens and report them as
// prompt_tokens_details.cached_tokens; DeepSeek also as
// prompt_cache_hit_tokens, read when the details are absent (probed
// 2026-10-08). Cache writes, also inside prompt_tokens, are
// prompt_tokens_details.cache_write_tokens (checked against
// github.com/openai/openai-go/v3 v3.73.0 — completion.go
// CompletionUsagePromptTokensDetails), which Kimi reports for kimi-k3
// (platform.kimi.ai's context-caching guide). A usage without either
// prompt_tokens or completion_tokens, null, or a count usageOf would not
// read, is nil; cache counts past the prompt's are read as the prompt.
func chatUsageOf(raw json.RawMessage) *store.Tokens {
	var u map[string]json.RawMessage
	if json.Unmarshal(raw, &u) != nil || u == nil {
		return nil
	}
	prompt, okPrompt := countOf(u["prompt_tokens"])
	completion, okCompletion := countOf(u["completion_tokens"])
	if !okPrompt && !okCompletion {
		return nil
	}
	cached, ok := countOf(member(u["prompt_tokens_details"], "cached_tokens"))
	if !ok {
		cached, _ = countOf(u["prompt_cache_hit_tokens"])
	}
	written, _ := countOf(member(u["prompt_tokens_details"], "cache_write_tokens"))
	cached = min(cached, prompt)
	written = min(written, prompt-cached)
	return &store.Tokens{Input: prompt - cached - written, Output: completion, CacheWrite: written, CacheRead: cached, InputMissing: !okPrompt, OutputMissing: !okCompletion}
}

// countOf reads a count: a whole number from zero to maxCount, not null.
func countOf(v json.RawMessage) (int64, bool) {
	var n int64
	if len(v) == 0 || bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, &n) != nil || n < 0 || n > maxCount {
		return 0, false
	}
	return n, true
}

// member is the value under the exact keys path in a JSON object, nil when
// any is missing.
func member(b []byte, path ...string) json.RawMessage {
	for _, k := range path {
		var obj map[string]json.RawMessage
		if json.Unmarshal(b, &obj) != nil {
			return nil
		}
		b = obj[k]
	}
	return b
}

// errorTypeOf is the type an Anthropic error envelope, a body or an event's
// data, names, or the type Anthropic gives status when it names none — or
// names one carrying a NUL, which no Anthropic type has (and a lone one
// would leave the ledger no error to record).
func errorTypeOf(b []byte, status int) string {
	var typ string
	if json.Unmarshal(member(b, "error", "type"), &typ) == nil && typ != "" && !strings.ContainsRune(typ, 0) {
		return typ
	}
	for t, s := range errorStatus {
		if s == status {
			return t
		}
	}
	return "api_error"
}

const missingSpendPrice = "The organization spending limit requires a complete CNY price for the serving deployment."

// Apply the organization's settled spend before the upstream protocol and
// capability filters. In-flight calls can finish above the cap.
func (h *handler) withinSpend(r *http.Request, space string) (bool, *apiError) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
	defer cancel()
	v, err := h.cfg.Store.SpendLimit(ctx, space)
	if err != nil {
		return false, internal(r, "monthly spend check failed", err)
	}
	if v.LimitMinor != nil && !v.Reached {
		// Reconcile completed calls before admitting another one. Only a
		// capped organization depends on this write path for admission.
		// Leave time to recheck the limit even if recovery times out. An
		// administrator may have disabled it while the ledger was blocked.
		recovery, stop := context.WithTimeout(ctx, recordTimeout/2)
		settlementErr := h.cfg.Store.SettlePendingUsage(recovery, space)
		stop()
		v, err = h.cfg.Store.SpendLimit(ctx, space)
		if err != nil {
			return false, internal(r, "monthly spend check failed", err)
		}
		if settlementErr != nil && v.LimitMinor != nil {
			slog.ErrorContext(ctx, "modelgateway: monthly spend settlement pending", "error", settlementErr)
			return false, invalid("The organization spending limit cannot be checked while model usage is pending settlement. Try again after settlement succeeds.")
		}
	}
	if v.Reached {
		if v.LimitMinor != nil && *v.LimitMinor == 0 {
			return false, invalid("Your organization has paused model requests with a zero spending limit. Ask an organization administrator to change the limit. Monthly usage resets on %s at 00:00 UTC.", v.ResetsAt.Format(time.DateOnly))
		}
		return false, invalid("You have reached your specified organization API usage limits. You will regain access on %s at 00:00 UTC.", v.ResetsAt.Format(time.DateOnly))
	}
	return v.LimitMinor != nil, nil
}

// Only a deployment that can carry this request can supply a usable price.
// Dispatch checks the selected quote again after backoff and lock waits.
func (h *handler) pricedAttempts(r *http.Request, attempts []catalog.Attempt) ([]catalog.Attempt, *apiError) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
	defer cancel()
	ids := make([]string, 0, len(attempts))
	for _, at := range attempts {
		ids = append(ids, at.Deployment.ID)
	}
	prices, err := h.cfg.Store.PricedDeployments(ctx, ids)
	if err != nil {
		return nil, internal(r, "model pricing check failed", err)
	}
	kept := attempts[:0]
	for _, at := range attempts {
		if prices[at.Deployment.ID] {
			kept = append(kept, at)
		}
	}
	if len(kept) == 0 {
		return nil, invalid(missingSpendPrice)
	}
	return kept, nil
}

// Only a local refusal before the first attempt can certify zero usage.
// A provider can return the same error text after a billable call.
func (h *handler) spendRefusal(w http.ResponseWriter, r *http.Request, c caller, delegated bool, refusal *apiError) *apiError {
	if refusal.status != http.StatusBadRequest {
		return refusal
	}
	if delegated {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
		defer cancel()
		if err := h.cfg.Store.RecordSpendRefusal(ctx, c.sessionCall(), refusal.msg); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return internal(r, "spending limit refusal lost its claim", err)
			}
			// Preserve the original refusal over this authenticated hop. The
			// brain rechecks the claim and any reservation before trusting it.
			slog.ErrorContext(ctx, "modelgateway: recording spending limit refusal failed", "error", err)
			w.Header().Set(provider.SpendRefusalHeader, sessioncost.CallID(c.workID, c.generation))
		}
	}
	w.Header().Set("x-should-retry", "false")
	return refusal
}

// A public request can outlive a disconnected client. Bound this read
// independently just like the ledger write.
func (h *handler) quoteDeployment(r *http.Request, dep string, requireCNY bool) (*store.PriceQuote, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
	defer cancel()
	return h.cfg.Store.QuoteDeployment(ctx, dep, requireCNY)
}
