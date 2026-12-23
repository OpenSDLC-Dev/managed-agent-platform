package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/codes"
)

// The web driver: web_exec items run web_fetch/web_search in this process —
// no sandbox Provision — for cloud AND self_hosted sessions alike
// (docs/plan/15_web-tools.md). The brain enqueues web_exec instead of
// tool_exec whenever a turn carries a web call, because a tool_exec is
// visible to a BYOC worker whose official toolset implements only the six
// sandbox tools; this driver answers the web calls and only then chains the
// tool_exec for whatever sandbox work rode the same turn.
//
// The session's networking policy deliberately does not constrain these calls
// (the reference documents that networking "does not affect the allowed
// domains for the web_search or web_fetch tools"): web egress originates
// here, in the executor's process, structurally outside the per-session gate.

// processWeb runs one web_exec item to completion. It mirrors process — the
// consumer span, the dead-session drain, the lease keeper, the one-commit
// settlement — minus everything sandbox.
func (e *Executor) processWeb(ctx context.Context, item *queue.Item) (err error) {
	ctx, span := consumerSpan(ctx, item, "web_exec")
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			e.report(ctx, item, err)
		}
		span.End()
	}()

	// Drain work for a session that is no longer live, exactly as process
	// does; the loaded state (networking, skills, vaults) is sandbox business
	// and unused here.
	_, live, err := e.sessionForRun(ctx, item)
	if err != nil || !live {
		return err
	}

	// Progress is one answered call, not one finished item: a turn may hold many
	// web calls and each backend allows its request 60s
	// (internal/webtool/{tavily,jina}), so a turn of 31 slow-but-answering
	// fetches would otherwise be silent past a 30m budget, and a turn that was
	// answering perfectly well would be cut short. The settlement below keeps
	// what it had answered, so the reclaim resumes rather than looping — but it
	// resumes having paid twice for the call cancelled in flight, and it will be
	// cut short again at the same distance into what remains (#383).
	kctx, keeper := e.queue.KeepLease(ctx, item, e.cfg.LeaseTTL, e.cfg.StallTimeout)
	results, faultErr, runErr := e.runWebTools(kctx, item.SessionID, keeper.Progress)
	kerr := keeper.Close()
	// A stall is not a lost lease here either. This claimant still held the item
	// when it gave the lease up, and a web call that answered was *paid for* — a
	// re-run spends the backend's quota and its money again — so the answers
	// commit and only the calls behind the stall are re-derived, the same
	// partial commit the tool_exec lane makes for a side effect already spent.
	// A lease genuinely lost still commits nothing: the row is someone else's by
	// then, and the settlement below would be refused anyway.
	stalled := errors.Is(kerr, queue.ErrWorkStalled)
	if kerr != nil && !stalled {
		return fmt.Errorf("lease keeper: %w", kerr)
	}
	if runErr != nil {
		return runErr
	}
	// The only web fault is a dead context (lease lost, shutdown). On a stall the
	// *item's* context is still alive — only the keeper's child was cancelled —
	// so the commit below can run; on the others it cannot, and an interrupted
	// run commits NOTHING, the same all-or-nothing a cancelled model turn
	// settles to.
	if faultErr != nil && !stalled {
		return faultErr
	}
	if stalled && len(results) == 0 {
		// Nothing to commit, but the fault still names the call the stall cut
		// short — which with zero results is the *first* one, and the only place
		// its identity is written down.
		return fmt.Errorf("lease keeper: %w", stallFault(kerr, faultErr))
	}
	// Fold the two into one error before the settlement rather than at each exit
	// out of it, the tool_exec lane's shape: every path from here — including a
	// settlement that fails, the worst case and the one that most needs the
	// diagnosis — then carries the sentinel and the cut-short call together.
	if stalled {
		faultErr = stallFault(kerr, faultErr)
	}

	// Commit the results, the follow-on work, and the item's fate together
	// under the session lock, mirroring process's settlement: settleDrain
	// wakes each thread whose calls are now all answered, then chains — an
	// outstanding MCP call rides a chained mcp_exec, which takes precedence
	// over the sandbox built-ins for the reason it does everywhere (the
	// tool_exec that would otherwise come next is the one kind a BYOC worker
	// claims, and it has no surface to answer an MCP call with); sandbox
	// built-ins still runnable ride a chained tool_exec (the second half of
	// the web-first hold-back); a web call of this lane's own still runnable —
	// a stall cut the pass short, or a sibling committed one under this live
	// item — hands THIS item back rather than enqueuing a second (#383);
	// nothing runnable completes the item.
	if err := e.commitResults(ctx, item, results, func(ctx context.Context, tx pgx.Tx) error {
		return e.settleDrain(ctx, tx, item, drainOptions{})
	}); err != nil {
		// The stall rides along, as it does in the tool_exec lane: a settlement
		// that fails here is the worst case — the answers lost AND the item left
		// to the lease — and reporting the append error alone would drop both the
		// sentinel an operator matches on and the call the stall cut short.
		if stalled {
			return fmt.Errorf("append web tool results: %w (keeper: %w)", err, faultErr)
		}
		return fmt.Errorf("append web tool results: %w", err)
	}
	// Committed, and still a stall: the item is settled but the run was cut
	// short, and the operator needs to know which of the two happened.
	if stalled {
		return fmt.Errorf("lease keeper: %w", faultErr)
	}
	return nil
}

// runWebTools answers the session's unanswered web calls, oldest first,
// recording each through the same instrument as every sandbox tool. Unlike a
// sandbox run there is no backend to fault: an unreachable page, an HTTP
// error, a missing key are all the model's to read, so every call yields a
// result — except when the context dies mid-call (lease lost, shutdown),
// where the outcome is untrustworthy and the rest is left for the reclaim.
func (e *Executor) runWebTools(ctx context.Context, sid domain.ID, progress func()) ([]events.NewEvent, error, error) {
	uses, err := runnableToolUses(ctx, e.pool, sid)
	if err != nil {
		return nil, nil, err
	}
	var results []events.NewEvent
	policies := map[domain.ID]map[string]toolset.WebOptions{}
	for _, u := range uses {
		if !toolset.IsWebTool(u.name) {
			continue
		}
		// One report per web call, at the top of the iteration (see
		// internal/executor/files.go): the item is bounded by silence, and a
		// turn's calls are answered one at a time (#383).
		progress()
		// Answered under a thread-scoped interrupt since the scan: skipped, and
		// cancelled by the call's own watch if it happens mid-call (decision 9).
		// A check that fails is a pass cut short, never answers thrown away:
		// the calls answered so far were paid for, so they commit and the
		// item comes back for the rest; with nothing answered it faults.
		if answered, err := events.Answered(ctx, e.pool, sid, u.id); err != nil {
			if len(results) == 0 {
				return nil, nil, fmt.Errorf("tool %s (%s): answered check: %w", u.name, u.id, err)
			}
			slog.ErrorContext(ctx, "executor: web pass cut short, its answers committed",
				"tool_use", u.id, "tool", u.name, "error", err)
			break
		} else if answered {
			continue
		}
		tools, loaded := policies[u.thread]
		if !loaded {
			tools, err = e.threadWebPolicies(ctx, sid, u.thread)
			if err != nil {
				if len(results) == 0 {
					return nil, nil, fmt.Errorf("read web policy for tool %s: %w", u.id, err)
				}
				slog.ErrorContext(ctx, "executor: could not read web policy, committing earlier answers", "tool_use", u.id, "error", err)
				break
			}
			policies[u.thread] = tools
		}
		opts, enabled := tools[u.name]
		if enabled && u.name == "web_search" {
			if err := sessioncost.QuoteSearch(ctx, e.pool, sid.String(), u.thread.String(), u.id.String()); err != nil {
				return results, nil, err
			}
		}
		cctx, stop := e.answeredWatch(ctx, sid, u.id, e.cfg.LeaseTTL/3)
		start := time.Now()
		res := toolset.Result{Content: u.name + ": tool is no longer enabled for this agent", IsError: true}
		if enabled {
			res = e.runWebTool(cctx, sid, u, opts)
		}
		if stop() {
			toolset.RecordRun(ctx, u.name, time.Since(start), res, context.Canceled)
			continue
		}
		toolset.RecordRun(ctx, u.name, time.Since(start), res, ctx.Err())
		if ctx.Err() != nil {
			return results, fmt.Errorf("tool %s (%s): %w", u.name, u.id, ctx.Err()), nil
		}
		ev, err := toolResultEvent(u.id, res)
		if err != nil {
			return results, nil, err
		}
		if !res.IsError {
			ev.WebTool, ev.WebToolCall = u.name, u.id.String()
		}
		ev.ThreadID, ev.CrossPosted = u.thread, u.crossPosted
		results = append(results, ev)
	}
	// The loop reports as each call starts, so the last one's completion is
	// reported here — otherwise it and the settlement behind it would share one
	// silent interval.
	progress()
	return results, nil, nil
}

// runWebTool answers one web call. Failures land as is_error results rather
// than faults: a permanently-bad URL or a dead backend would otherwise
// reclaim-loop the item forever, and the model can read the error and try
// something else — the same recovery contract as a sandbox tool's nonzero
// exit. The backends' errors already redact credentials (webtool.HTTPError).
func (e *Executor) runWebTool(ctx context.Context, sid domain.ID, u toolUse, opts toolset.WebOptions) toolset.Result {
	fail := func(msg string) toolset.Result { return toolset.Result{Content: msg, IsError: true} }
	switch u.name {
	case "web_search":
		if e.searcher == nil {
			return fail("web_search is not configured: the executor is missing TAVILY_API_KEY")
		}
		var in struct {
			Query string `json:"query"`
		}
		// The floor is the schema's minLength (toolset's web_search
		// definition), counted as minLength counts: code points of the string
		// as sent, untrimmed. A blank query is refused as it was before the
		// floor existed, though the schema alone would admit two spaces.
		if err := json.Unmarshal(u.input, &in); err != nil ||
			utf8.RuneCountInString(in.Query) < toolset.WebSearchMinQueryLength || strings.TrimSpace(in.Query) == "" {
			return fail(fmt.Sprintf(`web_search: input requires a non-blank "query" string of at least %d characters`,
				toolset.WebSearchMinQueryLength))
		}
		hits, err := e.searcher.Search(ctx, webtool.SearchRequest{Query: in.Query, Country: opts.Country})
		if err != nil {
			return fail("web_search: " + err.Error())
		}
		// No hits answers as a text block, not an empty content array: the
		// public search-results docs prescribe exactly that ("return a plain
		// text block describing the outcome ... instead of raising an error"),
		// and an empty array is indistinguishable from a tool that returned
		// nothing at all.
		if len(hits) == 0 {
			return toolset.Result{Content: "No results found."}
		}
		// The whole answer honors the same event-log budget every sandbox tool
		// does (toolset.MaxOutputBytes is per tool CALL, not per block): a
		// hit's title and source charge the budget first — they are
		// backend-controlled too, and five oversized titles would bust the
		// cap as surely as one oversized snippet — then its snippet is
		// included only while it fits the remaining budget whole; a hit whose
		// snippet is past the budget keeps its title and URL — enough for
		// the model to web_fetch it — with an empty content array. Backend
		// strings are sanitized (a jsonb column cannot store a NUL byte, and a
		// faulted append would reclaim-loop the item forever re-fetching), a
		// hit without a source URL is dropped (nothing to cite or fetch), and
		// an empty title falls back to the URL — the platform's own inbound
		// validator reads both fields as required non-empty, and an
		// unsatisfiable block on the append-only log would wedge every replay.
		budget := toolset.MaxOutputBytes
		blocks := make([]domain.SearchResultBlock, 0, len(hits))
		for _, h := range hits {
			source := toolset.SanitizeText(h.URL)
			if source == "" {
				continue
			}
			// The operator's allowlist (#225) prunes hits like the other
			// normalizations do: a source outside it is dropped rather than
			// flagged, so the model never sees — and so never tries to fetch —
			// a domain the operator has fenced off.
			if e.webAllowed != nil || len(opts.AllowedDomains)+len(opts.BlockedDomains) > 0 {
				su, err := url.Parse(source)
				if err != nil || su.Hostname() == "" || (su.Scheme != "http" && su.Scheme != "https") ||
					(e.webAllowed != nil && !e.webAllowed.Match(su.Hostname())) || webRefusal(opts, su) != "" {
					continue
				}
			}
			title := toolset.SanitizeText(h.Title)
			if title == "" {
				title = source
			}
			if len(title)+len(source) > budget {
				continue
			}
			budget -= len(title) + len(source)
			content := []domain.ContentBlock{}
			if snippet := toolset.CapOutput(toolset.SanitizeText(h.Content)); snippet != "" && len(snippet) <= budget {
				content = append(content, domain.ContentBlock{Type: "text", Text: snippet})
				budget -= len(snippet)
			}
			blocks = append(blocks, domain.SearchResultBlock{
				Type:      "search_result",
				Citations: domain.SearchResultCitations{Enabled: true},
				Content:   content,
				Source:    source,
				Title:     title,
			})
		}
		if len(blocks) == 0 {
			return toolset.Result{Content: "No results found."}
		}
		return toolset.Result{SearchResults: blocks}
	case "web_fetch":
		if e.fetcher == nil {
			return fail("web_fetch is not configured: the executor is missing JINA_API_KEY (or a WEBFETCH_BASE_URL naming a keyless reader endpoint)")
		}
		var in struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(u.input, &in); err != nil || strings.TrimSpace(in.URL) == "" {
			return fail(`web_fetch: input requires a non-empty "url" string`)
		}
		// The web tools egress from this process, outside the per-session
		// gate, so the executor rejects non-http(s) schemes at its own seam —
		// defense in depth ahead of the adapter's identical check — before a
		// model-chosen URL (file://, gopher://, ...) reaches the reader
		// backend's network position.
		target := strings.TrimSpace(in.URL)
		parsed, perr := url.Parse(target)
		if perr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return fail(`web_fetch: "url" must be an http or https URL`)
		}
		if e.webAllowed != nil && !e.webAllowed.Match(parsed.Hostname()) {
			return fail(fmt.Sprintf("web_fetch: host %q is outside the operator's allowed domains (WEBTOOL_ALLOWED_DOMAINS)", parsed.Hostname()))
		}
		// The description's provenance rule (#823, webprovenance.go): a URL
		// the session was not given is refused before anything is fetched,
		// and what is fetched is the given URL as it was written, never the
		// model's spelling of it. A failed lookup refuses too: the rule is a
		// guard, and an unchecked fetch is what it guards against.
		if setting := webRefusal(opts, parsed); setting != "" {
			return fail(fmt.Sprintf("Web fetch error: url_not_allowed — %s is a domain this agent is blocked from fetching (%s). Retrying this or other URLs on that domain will not work.", parsed.Hostname(), setting))
		}
		given, err := e.webFetchSource(ctx, sid, target)
		if errors.Is(err, errReadingBudget) {
			return fail("web_fetch: " + err.Error() + "; fetch a URL exactly as it was given, or find this page with web_search first")
		}
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "executor: web_fetch provenance check failed", "session", sid, "error", err)
			}
			return fail("web_fetch: could not check where this URL came from; try again")
		}
		if given == "" {
			return fail("web_fetch: this URL was not provided by the user or returned by a web_search or " +
				"web_fetch result in this session, and web_fetch fetches only such URLs, exactly as given. " +
				"Use one of those URLs, or find this page with web_search first.")
		}
		page, err := e.fetcher.Fetch(ctx, given)
		if err != nil {
			return fail("web_fetch: " + err.Error())
		}
		// Keep the event log cap independent of the per-agent limit. Count
		// one UTF-8 byte per token conservatively, with no truncation marker.
		title := capLabel(page.Title)
		body := toolset.SanitizeText(page.Content)
		budget := toolset.MaxOutputBytes - len(title)
		if n := opts.MaxContentTokens; n > 0 {
			body = toolset.TruncateRunes(body, int(min(int64(budget), n)))
			// An empty document cannot be replayed through Chat or Gemini.
			// The fetch succeeded even if its first character did not fit.
			if body == "" {
				return toolset.Result{Content: toolset.NoOutput}
			}
		} else {
			if body == "" {
				body = toolset.NoOutput
			}
			body = toolset.CapOutputTo(body, budget)
		}
		return toolset.Result{Document: &domain.TextDocumentBlock{
			Type: "document", Title: title,
			Source: domain.TextDocumentSource{Type: "text", MediaType: "text/plain", Data: body},
		}}
	}
	// Unreachable while IsWebTool and this switch agree; the check is what
	// keeps them agreeing.
	return fail(fmt.Sprintf("unknown web tool %q", u.name))
}
