package executor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/jackc/pgx/v5"
)

// webHarness is the executor harness wired to stub Tavily/Jina servers, so
// web_exec runs hit real adapter HTTP paths with no sandbox involved.
func webHarness(t *testing.T, searchBody, fetchBody string) *harness {
	t.Helper()
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(searchBody))
	}))
	t.Cleanup(search.Close)
	fetch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(fetchBody))
	}))
	t.Cleanup(fetch.Close)

	prov := &fakeProvider{sb: &fakeSandbox{}}
	h := newHarnessWith(t, prov, Config{
		TavilyAPIKey:     "tvly-test",
		WebSearchBaseURL: search.URL,
		WebFetchBaseURL:  fetch.URL,
	})
	h.prov = prov
	return h
}

// suspendWeb mimics the brain suspending a turn that carries a web call: the
// agent.tool_use intents and one web_exec item, one transaction.
func (h *harness) suspendWeb(t *testing.T, uses ...string) []domain.Event {
	t.Helper()
	// pgtest starts with no tools. A real web call comes from a configured toolset.
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resolved_agent=jsonb_set(resolved_agent,'{tools}','[{"type":"agent_toolset_20260401"}]') WHERE id=$1 AND resolved_agent->'tools'='[]'`, h.sid.String()); err != nil {
		t.Fatal(err)
	}
	var evs []events.NewEvent
	for _, u := range uses {
		evs = append(evs, events.NewEvent{Type: domain.EventAgentToolUse, Payload: json.RawMessage(u)})
	}
	out, err := h.log.AppendWith(context.Background(), h.sid, evs, events.AppendOptions{
		Then: func(ctx context.Context, tx pgx.Tx) error {
			_, err := h.queue.Enqueue(ctx, tx, h.envID, h.sid, queue.WebExec)
			return err
		},
	})
	if err != nil {
		t.Fatalf("suspendWeb: %v", err)
	}
	return out
}

func searchUse(query string) string {
	b, _ := json.Marshal(map[string]any{"name": "web_search", "input": map[string]string{"query": query}})
	return string(b)
}

func fetchUse(url string) string {
	b, _ := json.Marshal(map[string]any{"name": "web_fetch", "input": map[string]string{"url": url}})
	return string(b)
}

type resultBody = anthropic.BetaManagedAgentsAgentToolResultEvent

func (h *harness) toolResults(t *testing.T) []resultBody {
	t.Helper()
	evs := h.types(t, "agent.tool_result")
	out := make([]resultBody, len(evs))
	for i, ev := range evs {
		if err := json.Unmarshal(ev.Body, &out[i]); err != nil {
			t.Fatalf("result %s: %v", ev.ID, err)
		}
	}
	return out
}

// userSays appends a user.message carrying text, the way the API records one —
// the place a URL the user provides comes from (#823).
func (h *harness) userSays(t *testing.T, text string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": text}}})
	if _, err := h.log.Append(context.Background(), h.sid,
		[]events.NewEvent{{Type: domain.EventUserMessage, Payload: payload}}); err != nil {
		t.Fatalf("userSays: %v", err)
	}
}

func (h *harness) stepOnce(t *testing.T) {
	t.Helper()
	worked, err := h.exec.step(context.Background())
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if !worked {
		t.Fatal("step found no work")
	}
}

func TestWebSearchAnswersWithSearchResultBlocks(t *testing.T) {
	h := webHarness(t, `{"results":[
		{"title":"Go docs","url":"https://go.dev/doc/","content":"How to write Go."},
		{"title":"Spec","url":"https://go.dev/ref/spec","content":"The reference."}]}`, "")
	uses := h.suspendWeb(t, searchUse("golang docs"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	r := results[0]
	if r.ToolUseID != uses[0].ID.String() || r.IsError {
		t.Errorf("result = %+v, want a non-error answer to the web_search use", r)
	}
	if len(r.Content) != 2 || r.Content[0].Type != "search_result" {
		t.Fatalf("content = %+v, want two search_result blocks", r.Content)
	}
	first := r.Content[0]
	if first.Title != "Go docs" || first.Source.OfString != "https://go.dev/doc/" {
		t.Errorf("hit = %+v, want the Tavily hit's title and URL", first)
	}
	if len(first.Content) != 1 || first.Content[0].Type != "text" || first.Content[0].Text != "How to write Go." {
		t.Errorf("hit content = %+v, want one text block with the snippet", first.Content)
	}
	// Every block, not just the first: the flag is set per block, so a partial
	// enablement has to fail here rather than hide behind hit one.
	for i, b := range r.Content {
		if !b.JSON.Citations.Valid() || !b.Citations.Enabled {
			t.Errorf("block %d citations = %+v, want present with enabled true", i, b.Citations)
		}
	}

	// No sandbox was provisioned; the turn resumes on a fresh model_turn.
	if h.prov.provisions != 0 {
		t.Errorf("provisions = %d, want 0 — web tools never touch a sandbox", h.prov.provisions)
	}
	if n := h.liveOf(t, queue.WebExec); n != 0 {
		t.Errorf("live web_exec = %d, want 0 (completed)", n)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1", n)
	}
}

func TestWebToolsReportProgressPerAnsweredCall(t *testing.T) {
	// A web_exec item is bounded by silence like any other (#383), and this lane
	// touches no sandbox — so the only thing that can make a healthy turn look
	// wedged is a turn with many calls: each backend allows its request 60s, and
	// this driver answers them one at a time. Reporting per answered call is what
	// keeps that turn alive; without it the item is cancelled partway through a
	// turn that was answering perfectly well, and every reclaim is cut short at
	// the same place — each one re-billing the call it cancelled in flight.
	// Counted, not timed.
	h := webHarness(t, `{"results":[]}`, "")
	h.suspendWeb(t, searchUse("one"), searchUse("two"), searchUse("three"))

	var reports int
	results, faultErr, runErr := h.exec.runWebTools(context.Background(), h.sid, func() { reports++ })
	if runErr != nil || faultErr != nil {
		t.Fatalf("runWebTools: runErr=%v faultErr=%v", runErr, faultErr)
	}
	if len(results) != 3 {
		t.Fatalf("results = %d, want 3", len(results))
	}
	if reports != 4 {
		t.Errorf("progress reports = %d, want 4 (one per web call, plus the pass boundary that reports the last one answering)", reports)
	}
}

func TestWebSearchNoHitsAnswersWithTextBlock(t *testing.T) {
	h := webHarness(t, `{"results":[]}`, "")
	h.suspendWeb(t, searchUse("no such thing"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("results = %+v, want one non-error result", results)
	}
	// A text block saying so, not an empty content array: the search-results
	// docs prescribe a plain text outcome for an empty search, and an empty
	// array is indistinguishable from a tool that returned nothing at all.
	if len(results[0].Content) != 1 || results[0].Content[0].Type != "text" || results[0].Content[0].Text != "No results found." {
		t.Errorf("content = %+v, want one 'No results found.' text block", results[0].Content)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1", n)
	}
}

// The whole search answer honors the per-tool-call log budget: snippets are
// included whole while they fit; a hit past the budget keeps title and URL
// with empty content. Backend strings are NUL-sanitized (jsonb cannot store
// one — a faulted append would reclaim-loop), a hit without a URL is dropped,
// and an empty title falls back to the URL (the inbound validator reads both
// as required non-empty).
func TestWebSearchBoundsAndNormalizesTheAnswer(t *testing.T) {
	big := strings.Repeat("a", 60<<10)
	hits, _ := json.Marshal(map[string]any{"results": []map[string]string{
		{"title": "first", "url": "https://a.example/", "content": big},
		{"title": "second", "url": "https://b.example/", "content": big},
		{"title": "third\x00third", "url": "https://c.example/\x00", "content": "sni\x00ppet"},
		{"title": "", "url": "https://d.example/", "content": "snippet"},
		{"title": "no-url", "url": "", "content": "dropped"},
	}})
	h := webHarness(t, string(hits), "")
	h.suspendWeb(t, searchUse("golang"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("results = %+v, want one non-error result", results)
	}
	blocks := results[0].Content
	if len(blocks) != 4 {
		t.Fatalf("blocks = %d, want 4 (the URL-less hit dropped)", len(blocks))
	}
	var total int
	for _, b := range blocks {
		for _, c := range b.Content {
			total += len(c.Text)
			if strings.Contains(c.Text, "\x00") {
				t.Errorf("snippet carries a NUL byte")
			}
		}
	}
	if total > toolset.MaxOutputBytes {
		t.Errorf("total snippet bytes = %d, want <= the %d log budget", total, toolset.MaxOutputBytes)
	}
	// Only the first 60KiB snippet fits — two of them exceed the 100KiB
	// budget — so the second hit keeps its title and URL with no content.
	if len(blocks[0].Content) != 1 || len(blocks[1].Content) != 0 {
		t.Errorf("budget split = %d/%d content blocks, want 1/0", len(blocks[0].Content), len(blocks[1].Content))
	}
	if blocks[1].Title != "second" || blocks[1].Source.OfString != "https://b.example/" {
		t.Errorf("over-budget hit lost its identity: %+v", blocks[1])
	}
	if blocks[2].Title != "thirdthird" || blocks[2].Source.OfString != "https://c.example/" {
		t.Errorf("NUL sanitation: %+v", blocks[2])
	}
	if blocks[3].Title != "https://d.example/" {
		t.Errorf("empty title did not fall back to the URL: %+v", blocks[3])
	}
}

func TestWebFetchAnswersWithDocumentBlock(t *testing.T) {
	const body = "---\nmeta-viewport: width=device-width\ntitle: The Page\n---\n\n# The Page\n\nBody text."
	h := webHarness(t, "", body)
	h.userSays(t, "Summarize https://example.com/page please.")
	uses := h.suspendWeb(t, fetchUse("https://example.com/page"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	r := results[0]
	if r.ToolUseID != uses[0].ID.String() || r.IsError {
		t.Errorf("result = %+v, want a non-error answer", r)
	}
	var fetches int
	if err := h.pool.QueryRow(t.Context(), `SELECT fetches FROM session_cost_totals WHERE session_id=$1 AND scope_thread=''`, h.sid.String()).Scan(&fetches); err != nil || fetches != 1 {
		t.Fatalf("web fetch usage = %d, %v", fetches, err)
	}
	var count int
	if err := h.pool.QueryRow(t.Context(), `SELECT (usage->'server_tool_use'->>'web_fetch_requests')::int FROM sessions WHERE id=$1`, h.sid.String()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("public fetch count = %d, %v", count, err)
	}
	if len(r.Content) != 1 || r.Content[0].Type != "document" {
		t.Fatalf("content = %+v, want one document block", r.Content)
	}
	block := r.Content[0]
	if block.Title != "The Page" || block.Source.Type != "text" ||
		block.Source.MediaType != "text/plain" || block.Source.Data != body {
		t.Errorf("document = %s, want reader title and unchanged markdown in a text/plain source", block.RawJSON())
	}
	if h.prov.provisions != 0 {
		t.Errorf("provisions = %d, want 0", h.prov.provisions)
	}
}

func TestWebFetchDocumentEmptyAndCappedBodies(t *testing.T) {
	const url = "https://example.com/page"
	for _, tc := range []struct{ name, page string }{
		{"empty", ""},
		{"capped", "Title: A\x00B\n\n" + strings.Repeat("猫", toolset.MaxOutputBytes/2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := webHarness(t, "", tc.page)
			h.userSays(t, url)
			h.suspendWeb(t, fetchUse(url))
			h.stepOnce(t)
			results := h.toolResults(t)
			if len(results) != 1 || results[0].IsError || len(results[0].Content) != 1 {
				t.Fatalf("unexpected fetch results: %d", len(results))
			}
			b := results[0].Content[0]
			if b.Type != "document" || b.Source.Type != "text" || b.Source.MediaType != "text/plain" {
				t.Fatalf("unexpected document source %q/%q/%q", b.Type, b.Source.Type, b.Source.MediaType)
			}
			if tc.page == "" {
				if b.JSON.Title.Valid() || b.Source.Data != toolset.NoOutput {
					t.Errorf("empty document = %s", b.RawJSON())
				}
				return
			}
			body, marked := strings.CutSuffix(b.Source.Data, "\n[output truncated]")
			unused := toolset.MaxOutputBytes - len(b.Title) - len(body)
			if b.Title != "AB" || !marked || unused < 0 || unused >= len("猫") ||
				!strings.HasPrefix(strings.ReplaceAll(tc.page, "\x00", ""), body) || !strings.HasSuffix(body, "猫") {
				t.Errorf("capped title = %q, unused bytes = %d, marked = %t", b.Title, unused, marked)
			}
		})
	}
}

// A mixed turn: the web call is answered by this web_exec pass, and the
// sandbox call rides a chained tool_exec — never the same item, so a BYOC
// worker polling tool_exec can never see an unanswered web call.
func TestMixedTurnChainsToolExecAfterWebCalls(t *testing.T) {
	h := webHarness(t, `{"results":[]}`, "")
	h.suspendWeb(t, searchUse("golang"), writeUse("out.txt", "hello"))

	h.stepOnce(t)

	// The web call is answered; the sandbox call is not — its tool_exec is.
	if results := h.toolResults(t); len(results) != 1 {
		t.Fatalf("results after web pass = %d, want 1 (the web call only)", len(results))
	}
	if h.prov.provisions != 0 {
		t.Errorf("provisions after web pass = %d, want 0", h.prov.provisions)
	}
	if n := h.liveOf(t, queue.WebExec); n != 0 {
		t.Errorf("live web_exec = %d, want 0 (completed)", n)
	}
	if n := h.liveOf(t, queue.ToolExec); n != 1 {
		t.Fatalf("live tool_exec = %d, want 1 (chained for the sandbox call)", n)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 0 {
		t.Errorf("live model_turn = %d, want 0 — the sandbox call is still unanswered", n)
	}

	// The chained pass answers the sandbox call and only then wakes the brain.
	h.stepOnce(t)
	if results := h.toolResults(t); len(results) != 2 {
		t.Fatalf("results after sandbox pass = %d, want 2", len(results))
	}
	if h.prov.provisions != 1 {
		t.Errorf("provisions after sandbox pass = %d, want 1", h.prov.provisions)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1", n)
	}
}

// An outstanding MCP call takes the web pass's chain ahead of the sandbox
// call: a tool_exec is the one kind a BYOC worker claims, and a worker has no
// surface to answer an MCP call with, so the same hold-back that keeps a
// tool_exec behind a web call keeps it behind this one.
func TestWebPassChainsMCPAheadOfTheSandbox(t *testing.T) {
	h := webHarness(t, `{"results":[]}`, "")
	h.appendMCPToolUse(t, "docs", "search", `{}`)
	h.suspendWeb(t, searchUse("golang"), writeUse("out.txt", "hello"))

	h.stepOnce(t)

	if n := h.liveOf(t, queue.WebExec); n != 0 {
		t.Errorf("live web_exec = %d, want 0 (completed)", n)
	}
	if n := h.liveOf(t, queue.MCPExec); n != 1 {
		t.Fatalf("live mcp_exec = %d, want 1 (chained ahead of the sandbox call)", n)
	}
	if n := h.liveOf(t, queue.ToolExec); n != 0 {
		t.Errorf("live tool_exec = %d, want 0 — the MCP pass chains it in turn", n)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 0 {
		t.Errorf("live model_turn = %d, want 0 — two calls are still unanswered", n)
	}
}

func TestWebSearchUnconfiguredAnswersIsError(t *testing.T) {
	// No TavilyAPIKey: the searcher is unconfigured. The call still gets an
	// answer — an is_error naming the missing variable — so the session
	// continues and the misconfiguration is visible, instead of the item
	// reclaim-looping or the tool silently vanishing.
	prov := &fakeProvider{sb: &fakeSandbox{}}
	h := newHarnessWith(t, prov, Config{})
	h.prov = prov
	h.suspendWeb(t, searchUse("golang"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("results = %+v, want one is_error result", results)
	}
	var raw struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	evs := h.types(t, "agent.tool_result")
	_ = json.Unmarshal(evs[0].Body, &raw)
	if len(raw.Content) != 1 || !strings.Contains(raw.Content[0].Text, "TAVILY_API_KEY") {
		t.Errorf("error text = %+v, want it to name TAVILY_API_KEY", raw.Content)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1 — an answered error still resumes the turn", n)
	}
}

func TestWebToolBadInputAnswersIsError(t *testing.T) {
	h := webHarness(t, `{"results":[]}`, "page")
	h.suspendWeb(t, `{"name":"web_fetch","input":{}}`, `{"name":"web_search","input":{"query":"   "}}`,
		`{"name":"web_fetch","input":{"url":"file:///etc/passwd"}}`)

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 3 {
		t.Fatalf("results = %d, want 3", len(results))
	}
	for i, r := range results {
		if !r.IsError {
			t.Errorf("result %d = %+v, want is_error for the bad argument", i, r)
		}
	}
	// End-to-end shape only; the executor-seam check itself is pinned below
	// the adapters by TestWebFetchRejectsNonHTTPSchemesBeforeTheFetch (the
	// jina adapter rejects the same schemes, so this answer alone cannot
	// tell the two guards apart).
	if text := results[2].Content[0].Text; !strings.Contains(text, "http or https") {
		t.Errorf("file:// answer = %q, want it to name the http-or-https requirement", text)
	}
}

// stubSearcher and recordingFetcher drive runWebTool directly — below the
// adapters — so behavior the adapters would mask stays pinned: the Tavily hit
// cap truncates a long result list before the executor ever sees it, and the
// jina adapter re-validates URL schemes.
type stubSearcher struct{ hits []webtool.SearchResult }

func (s stubSearcher) Search(context.Context, webtool.SearchRequest) ([]webtool.SearchResult, error) {
	return s.hits, nil
}

type recordingFetcher struct {
	calls   int
	lastURL string
}

func (f *recordingFetcher) Fetch(_ context.Context, url string) (webtool.FetchResult, error) {
	f.calls++
	f.lastURL = url
	return webtool.FetchResult{Content: "page"}, nil
}

func TestWebSearchDropsAHitWhoseMetadataBustsTheBudget(t *testing.T) {
	e := &Executor{searcher: stubSearcher{hits: []webtool.SearchResult{
		{Title: strings.Repeat("t", toolset.MaxOutputBytes), URL: "https://big.example/", Content: "x"},
		{Title: "small", URL: "https://small.example/", Content: "snippet"},
	}}}

	res := e.runWebTool(context.Background(), "", toolUse{name: "web_search", input: json.RawMessage(`{"query":"golang"}`)}, toolset.WebOptions{})

	if res.IsError {
		t.Fatalf("result = %+v, want a non-error answer", res)
	}
	if len(res.SearchResults) != 1 || res.SearchResults[0].Source != "https://small.example/" {
		t.Errorf("blocks = %+v, want only the small hit — title and source charge the budget too", res.SearchResults)
	}
}

// countingSearcher records whether the executor reached the backend at all.
type countingSearcher struct{ calls int }

func (s *countingSearcher) Search(context.Context, webtool.SearchRequest) ([]webtool.SearchResult, error) {
	s.calls++
	return []webtool.SearchResult{{Title: "t", URL: "https://example.com/", Content: "c"}}, nil
}

// The schema the model is handed puts minLength 2 on query — the reference's,
// as recorded (#682) — so the executor's own input check holds the same floor
// rather than searching for what that schema calls invalid. It counts as
// minLength does: code points, not bytes, and the string as sent, untrimmed —
// "q " is two characters and the schema admits it. The one refusal the schema
// does not make is a query of whitespace alone, which the check refused before
// the floor existed and still does.
func TestWebSearchHoldsTheSchemasMinimumQueryLength(t *testing.T) {
	for _, tc := range []struct {
		query string
		ok    bool
	}{
		{"q", false},
		{"", false},
		{"q ", true},
		{" q", true},
		{"天", false}, // one code point, three bytes
		{"天氣", true},
		{"go", true},
		{"  ", false}, // two characters, but blank
	} {
		s := &countingSearcher{}
		e := &Executor{searcher: s}
		in, _ := json.Marshal(map[string]string{"query": tc.query})

		res := e.runWebTool(context.Background(), "", toolUse{name: "web_search", input: in}, toolset.WebOptions{})

		if tc.ok {
			if res.IsError || s.calls != 1 {
				t.Errorf("query %q: result = %+v after %d searches, want one search and a non-error answer", tc.query, res, s.calls)
			}
			continue
		}
		if !res.IsError || !strings.Contains(res.Content, "at least 2 characters") {
			t.Errorf("query %q: result = %+v, want is_error naming the 2-character minimum", tc.query, res)
		}
		if s.calls != 0 {
			t.Errorf("query %q: searches = %d, want 0 — the check runs before the backend", tc.query, s.calls)
		}
	}
}

func TestWebFetchRejectsNonHTTPSchemesBeforeTheFetch(t *testing.T) {
	f := &recordingFetcher{}
	e := &Executor{fetcher: f}

	res := e.runWebTool(context.Background(), "", toolUse{name: "web_fetch", input: json.RawMessage(`{"url":"file:///etc/passwd"}`)}, toolset.WebOptions{})

	if !res.IsError || !strings.Contains(res.Content, "http or https") {
		t.Fatalf("result = %+v, want is_error naming the http-or-https requirement", res)
	}
	if f.calls != 0 {
		t.Errorf("fetcher calls = %d, want 0 — the executor seam rejects the scheme before the fetch", f.calls)
	}
}

func TestWebFetchHandsTheAdapterTheTrimmedURL(t *testing.T) {
	h := webHarness(t, "", "")
	f := &recordingFetcher{}
	h.exec.fetcher = f
	h.userSays(t, "https://example.com/page")

	res := h.exec.runWebTool(context.Background(), h.sid, toolUse{name: "web_fetch", input: json.RawMessage(`{"url":"  https://example.com/page  "}`)}, toolset.WebOptions{})

	if res.IsError {
		t.Fatalf("result = %+v, want a non-error answer", res)
	}
	if f.lastURL != "https://example.com/page" {
		t.Errorf("fetched URL = %q, want the trimmed input", f.lastURL)
	}
}

func TestWebBackendErrorAnswersIsError(t *testing.T) {
	// The body carries a NUL: it lands in the backend error's excerpt, which
	// rides fail()'s error text — a path that never passes Runner.dispatch, so
	// only the executor's result-event boundary stands between it and jsonb.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "secret-internal\x00detail", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	prov := &fakeProvider{sb: &fakeSandbox{}}
	h := newHarnessWith(t, prov, Config{TavilyAPIKey: "tvly-k", WebSearchBaseURL: srv.URL})
	h.prov = prov
	h.suspendWeb(t, searchUse("golang"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("results = %+v, want one is_error result", results)
	}
	if text := results[0].Content[0].Text; strings.IndexByte(text, 0) >= 0 {
		t.Errorf("error text carries a NUL byte: %q", text)
	}
	if n := h.liveOf(t, queue.WebExec); n != 0 {
		t.Errorf("live web_exec = %d, want 0 — a backend error is the model's, not a reclaim loop", n)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1", n)
	}
}

// A tool_exec pass never answers a web call — the stray-item guard: it runs
// the sandbox tools it finds (none here), leaves the web call for the web
// driver instead of feeding it to the Runner's unknown-tool arm, and HEALS
// the stray shape by chaining a web_exec — no current enqueue site produces a
// tool_exec with a web call outstanding, but completing the item over one
// would otherwise strand the session permanently.
func TestToolExecPassHealsAStrayWebCall(t *testing.T) {
	h := webHarness(t, `{"results":[{"title":"t","url":"https://a.example/","content":"c"}]}`, "")
	h.suspend(t, searchUse("golang")) // enqueues tool_exec, not web_exec — the stray shape

	// Claim the tool_exec directly so this exercises exactly the sandbox pass.
	item, err := h.queue.Claim(context.Background(), queue.ToolExec, h.exec.cfg.LeaseTTL)
	if err != nil || item == nil {
		t.Fatalf("claim tool_exec: %+v %v", item, err)
	}
	if err := h.exec.process(workspace.WithID(t.Context(), item.WorkspaceID), item); err != nil {
		t.Fatalf("process: %v", err)
	}

	if results := h.toolResults(t); len(results) != 0 {
		t.Fatalf("results = %+v, want none — the sandbox pass must not answer web calls", results)
	}
	if n := h.liveOf(t, queue.ToolExec); n != 0 {
		t.Errorf("live tool_exec = %d, want 0 (completed)", n)
	}
	if n := h.liveOf(t, queue.WebExec); n != 1 {
		t.Fatalf("live web_exec = %d, want 1 — the heal chain", n)
	}

	// The healed chain runs and the session continues.
	h.stepOnce(t)
	if results := h.toolResults(t); len(results) != 1 {
		t.Fatalf("results after heal = %d, want the web answer", len(results))
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1", n)
	}
}

// An executor with neither JINA_API_KEY nor WEBFETCH_BASE_URL leaves
// web_fetch unconfigured — an is_error naming the variables, never a silent
// default egress of model-chosen URLs to the public reader endpoint.
func TestWebFetchUnconfiguredAnswersIsError(t *testing.T) {
	prov := &fakeProvider{sb: &fakeSandbox{}}
	h := newHarnessWith(t, prov, Config{})
	h.prov = prov
	h.suspendWeb(t, fetchUse("https://example.com/"))

	h.stepOnce(t)

	results := h.toolResults(t)
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("results = %+v, want one is_error result", results)
	}
	evs := h.types(t, "agent.tool_result")
	var raw struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(evs[0].Body, &raw)
	if len(raw.Content) != 1 || !strings.Contains(raw.Content[0].Text, "JINA_API_KEY") {
		t.Errorf("error text = %+v, want it to name JINA_API_KEY", raw.Content)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 1 {
		t.Errorf("live model_turn = %d, want 1", n)
	}
}

func TestWebFetchOutsideAllowedDomainsAnswersIsError(t *testing.T) {
	h := webHarness(t, "", "")
	f := &recordingFetcher{}
	e := h.exec
	e.fetcher, e.webAllowed = f, egress.NewHostSet([]string{"example.com", "*.example.com"})
	// Both provided, so only the allowlist decides.
	h.userSays(t, "https://evil.test/x and https://docs.example.com/page")

	denied := e.runWebTool(context.Background(), h.sid, toolUse{name: "web_fetch", input: json.RawMessage(`{"url":"https://evil.test/x"}`)}, toolset.WebOptions{})
	if !denied.IsError || !strings.Contains(denied.Content, "allowed domains") {
		t.Fatalf("denied result = %+v, want is_error naming the allowlist", denied)
	}
	if f.calls != 0 {
		t.Errorf("fetcher calls = %d, want 0 — a denied host must never be fetched", f.calls)
	}

	allowed := e.runWebTool(context.Background(), h.sid, toolUse{name: "web_fetch", input: json.RawMessage(`{"url":"https://docs.example.com/page"}`)}, toolset.WebOptions{})
	if allowed.IsError || f.calls != 1 {
		t.Errorf("allowed result = %+v (fetcher calls %d), want a fetch of the in-list host", allowed, f.calls)
	}
}

func TestWebSearchFiltersHitsOutsideAllowedDomains(t *testing.T) {
	e := &Executor{
		searcher: stubSearcher{hits: []webtool.SearchResult{
			{Title: "in", URL: "https://docs.example.com/a", Content: "kept"},
			{Title: "out", URL: "https://evil.test/b", Content: "dropped"},
		}},
		webAllowed: egress.NewHostSet([]string{"*.example.com"}),
	}

	res := e.runWebTool(context.Background(), "", toolUse{name: "web_search", input: json.RawMessage(`{"query":"golang"}`)}, toolset.WebOptions{})

	if res.IsError {
		t.Fatalf("result = %+v, want a non-error answer", res)
	}
	if len(res.SearchResults) != 1 || res.SearchResults[0].Source != "https://docs.example.com/a" {
		t.Errorf("blocks = %+v, want only the in-list hit", res.SearchResults)
	}

	// Every hit outside the list answers as the documented zero-hit shape, so
	// the model reads an outcome, not an error.
	e.searcher = stubSearcher{hits: []webtool.SearchResult{{Title: "out", URL: "https://evil.test/b", Content: "x"}}}
	res = e.runWebTool(context.Background(), "", toolUse{name: "web_search", input: json.RawMessage(`{"query":"golang"}`)}, toolset.WebOptions{})
	if res.IsError || res.Content != "No results found." {
		t.Errorf("all-filtered result = %+v, want the zero-hit text answer", res)
	}
}

// New builds the allowlist only from a non-empty config: an unset
// WEBTOOL_ALLOWED_DOMAINS must stay a nil set (unrestricted), never invert
// into HostSet's own nil-set deny-all semantics.
func TestNewBuildsTheAllowlistOnlyWhenConfigured(t *testing.T) {
	if e := New(nil, nil, nil, nil, nil, nil, Config{}); e.webAllowed != nil {
		t.Error("empty config built an allowlist — unset must mean unrestricted")
	}
	e := New(nil, nil, nil, nil, nil, nil, Config{WebAllowedDomains: []string{"example.com"}})
	if e.webAllowed == nil || !e.webAllowed.Match("example.com") || e.webAllowed.Match("evil.test") {
		t.Errorf("configured allowlist = %+v, want example.com admitted and evil.test refused", e.webAllowed)
	}
}

// TestAStalledWebPassKeepsTheCallsItPaidFor: a web call that answered has been
// paid for — the backend billed it and spent its rate limit — so a stall must
// not throw it away for the reclaim to buy again. It is the same rule the
// tool_exec lane follows for a side effect already spent, and the same
// precondition holds: a stall means this claimant still held the lease when it
// gave it up, so its settlement is accepted. Only a lease genuinely lost commits
// nothing.
func TestAStalledWebPassKeepsTheCallsItPaidFor(t *testing.T) {
	// The second call blocks past the stall budget; the first answers at once.
	release := make(chan struct{})
	var calls atomic.Int32
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[]}`))
	}))
	// Released before the server is closed (cleanups are LIFO): Close waits on
	// outstanding handlers, and this channel is what lets the blocked one go.
	t.Cleanup(search.Close)
	t.Cleanup(func() { close(release) })

	prov := &fakeProvider{sb: &fakeSandbox{}}
	h := newHarnessWith(t, prov, Config{
		TavilyAPIKey:     "tvly-test",
		WebSearchBaseURL: search.URL,
		LeaseTTL:         1500 * time.Millisecond,
		StallTimeout:     time.Second,
	})
	h.prov = prov
	h.suspendWeb(t, searchUse("answered"), searchUse("wedged"))

	item, err := h.queue.Claim(context.Background(), queue.WebExec, 1500*time.Millisecond)
	if err != nil || item == nil {
		t.Fatalf("claim: %+v %v", item, err)
	}
	err = h.exec.processWeb(context.Background(), item)
	if !errors.Is(err, queue.ErrWorkStalled) {
		t.Fatalf("processWeb = %v, want it to report the stall", err)
	}

	if got := len(h.toolResults(t)); got != 1 {
		t.Errorf("results = %d, want 1 (the call that answered before the stall must not be re-run)", got)
	}
	// And the rest rides a fresh web_exec rather than a tool_exec that could not
	// answer a web call at all.
	if n := h.liveOf(t, queue.WebExec); n != 1 {
		t.Errorf("live web_exec = %d, want 1 (the call the stall cut short)", n)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 0 {
		t.Errorf("live model_turn = %d, want 0 (a call is still unanswered)", n)
	}
}

func TestWebDomainsPerThread(t *testing.T) {
	h := webHarness(t, "", "")
	child := h.childThread(t, "running")
	const mainTools = `[{"type":"agent_toolset_20260401","configs":[
 {"name":"web_search","allowed_domains":["Docs.Example.com/guide"]},
 {"name":"web_fetch","blocked_domains":["example.com"]}]}]`
	const childTools = `[{"type":"agent_toolset_20260401","configs":[
 {"name":"web_search","blocked_domains":["docs.example.com/guide"]},
 {"name":"web_fetch","allowed_domains":["docs.example.com"],"max_content_tokens":2}]}]`
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resolved_agent=jsonb_set(resolved_agent,'{tools}',$2::jsonb) WHERE id=$1`, h.sid.String(), mainTools); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `UPDATE session_threads SET agent=jsonb_set(agent,'{tools}',$2::jsonb) WHERE id=$1`, child.String(), childTools); err != nil {
		t.Fatal(err)
	}
	const inside = "https://sub.docs.example.com/guide/page?q=1"
	const outside = "https://docs.example.com/guided"
	h.exec.webAllowed = egress.NewHostSet([]string{"*.example.com"})
	h.exec.searcher = stubSearcher{[]webtool.SearchResult{
		{URL: inside}, {URL: outside}, {URL: "https://notexample.com/guide"}, {URL: "bad url"}}}
	f := &recordingFetcher{}
	h.exec.fetcher = f
	h.userSays(t, "Read "+inside+" and https://example.com/page")
	primary := h.suspendWeb(t, searchUse("search"), fetchUse(inside), fetchUse("https://outside.test/url"))
	cs := h.appendOn(t, child, domain.EventAgentToolUse, searchUse("search"))
	cf := h.appendOn(t, child, domain.EventAgentToolUse, fetchUse(inside))
	denied := h.appendOn(t, child, domain.EventAgentToolUse, fetchUse("https://other.example.com/page"))
	h.stepOnce(t)
	byID := map[string]resultBody{}
	for _, r := range h.toolResults(t) {
		byID[r.ToolUseID] = r
	}
	if len(byID) != 6 {
		t.Fatalf("results = %v", byID)
	}
	for id, want := range map[domain.ID]string{primary[0].ID: inside, cs: outside} {
		r := byID[id.String()]
		if r.IsError || len(r.Content) != 1 || r.Content[0].Type != "search_result" || r.Content[0].Source.OfString != want {
			t.Errorf("search %s: %+v", id, r)
		}
	}
	for id, reason := range map[domain.ID]string{
		primary[1].ID: "Web fetch error: url_not_allowed — sub.docs.example.com is a domain this agent is blocked from fetching (blocked_domains). Retrying this or other URLs on that domain will not work.",
		primary[2].ID: "WEBTOOL_ALLOWED_DOMAINS", denied: "(allowed_domains)"} {
		r := byID[id.String()]
		if !r.IsError || len(r.Content) != 1 || !strings.Contains(r.Content[0].Text, reason) {
			t.Errorf("refusal %s: %+v", id, r)
		}
	}
	if r := byID[cf.String()]; r.IsError || len(r.Content) != 1 || r.Content[0].Type != "document" || r.Content[0].Source.Data != "pa" || f.calls != 1 || f.lastURL != inside {
		t.Errorf("fetch %v, provider %+v", r, f)
	}
	var searches int
	if err := h.pool.QueryRow(t.Context(), `SELECT searches FROM session_cost_totals WHERE session_id=$1 AND scope_thread=''`, h.sid.String()).Scan(&searches); err != nil || searches != 2 {
		t.Fatalf("search usages = %d, %v", searches, err)
	}
}

func TestWebDomainsFenceAllSearchHits(t *testing.T) {
	h := webHarness(t, `{"results":[{"title":"not allowed","url":"https://a.notexample.com/path"}]}`, "")
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resolved_agent=jsonb_set(resolved_agent,'{tools}','[{"type":"agent_toolset_20260401","configs":[{"name":"web_search","allowed_domains":["example.com"]}]}]') WHERE id=$1`, h.sid.String()); err != nil {
		t.Fatal(err)
	}
	h.suspendWeb(t, searchUse("search"))
	h.stepOnce(t)
	results := h.toolResults(t)
	if len(results) != 1 || results[0].IsError || len(results[0].Content) != 1 || results[0].Content[0].Text != "No results found." {
		t.Fatalf("filtered: %v", results)
	}
	var searches int
	if err := h.pool.QueryRow(t.Context(), `SELECT searches FROM session_cost_totals WHERE session_id=$1 AND scope_thread=''`, h.sid.String()).Scan(&searches); err != nil || searches != 1 {
		t.Fatalf("successful empty search usage: %d %v", searches, err)
	}
}

func TestWebFetchContentBudget(t *testing.T) {
	const text = "中😸word"
	h := webHarness(t, "", text)
	h.userSays(t, "https://example.com/page")
	u := toolUse{name: "web_fetch", input: json.RawMessage(`{"url":"https://example.com/page"}`)}
	for cap, want := range map[int64]string{0: text, 1: "", 2: "", 3: "中", 6: "中", 7: "中😸", 8: "中😸w", 11: text, 1<<63 - 1: text} {
		got := h.exec.runWebTool(t.Context(), h.sid, u, toolset.WebOptions{MaxContentTokens: cap})
		if want == "" {
			if got.IsError || got.Document != nil || got.Content != toolset.NoOutput {
				t.Errorf("limit %d: %+v, want empty-output text", cap, got)
			}
			continue
		}
		if got.IsError || got.Document == nil || got.Document.Source.Data != want {
			t.Errorf("limit %d: %+v, want %q", cap, got, want)
		}
	}
}

type locationSearcher struct{ request webtool.SearchRequest }

func (s *locationSearcher) Search(_ context.Context, req webtool.SearchRequest) ([]webtool.SearchResult, error) {
	s.request = req
	return nil, nil
}

func TestWebSearchLocation(t *testing.T) {
	h := webHarness(t, "", "")
	const configs = `[{"type":"agent_toolset_20260401","configs":[{"name":"web_search","user_location":{"type":"approximate","country":"GB","city":"Test City","region":"Test Region","timezone":"Europe/London"}}]}]`
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resolved_agent=jsonb_set(resolved_agent,'{tools}',$2::jsonb) WHERE id=$1`, h.sid.String(), configs); err != nil {
		t.Fatal(err)
	}
	s := &locationSearcher{}
	h.exec.searcher = s
	h.suspendWeb(t, searchUse("search"))
	h.stepOnce(t)
	if s.request != (webtool.SearchRequest{Query: "search", Country: "GB"}) {
		t.Errorf("provider request = %+v", s.request)
	}
}

func TestWebFetchNoCompleteCharacter(t *testing.T) {
	const url = "https://example.com/page"
	const tools = `[{"type":"agent_toolset_20260401","configs":[{"name":"web_fetch","max_content_tokens":2}]}]`
	for _, tc := range []struct{ name, body string }{
		{"first CJK character", "中tail"},
		{"first emoji", "😸tail"},
		{"empty page", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := webHarness(t, "", tc.body)
			if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resolved_agent=jsonb_set(resolved_agent,'{tools}',$2::jsonb) WHERE id=$1`, h.sid.String(), tools); err != nil {
				t.Fatal(err)
			}
			h.userSays(t, url)
			h.suspendWeb(t, fetchUse(url))
			h.stepOnce(t)
			results := h.toolResults(t)
			if len(results) != 1 || results[0].IsError || len(results[0].Content) != 1 {
				t.Fatalf("unexpected fetch result: %+v", results)
			}
			block := results[0].Content[0]
			if block.Type != "text" || block.Text != toolset.NoOutput || block.JSON.Source.Valid() || block.JSON.Title.Valid() {
				t.Fatalf("expected only an empty-output text block, got %s", block.RawJSON())
			}
			var internal, public int
			if err := h.pool.QueryRow(t.Context(), `SELECT c.fetches, (s.usage->'server_tool_use'->>'web_fetch_requests')::int
              FROM sessions s JOIN session_cost_totals c ON c.session_id=s.id AND c.scope_thread=''
              WHERE s.id=$1`, h.sid.String()).Scan(&internal, &public); err != nil || internal != 1 || public != 0 {
				t.Fatalf("internal %d, public %d, err %v", internal, public, err)
			}
		})
	}
}

// Compare a decoded path exactly once. Keep the original link in the
// search result, including its query and escaped spelling.
func TestWebSearchConfiguredPathEncoding(t *testing.T) {
	for _, tc := range []struct{ entry, link string }{
		{"two%20words", "two%20words"}, {"two words", "two%20words"},
		{"%E6%96%87", "%E6%96%87"}, {"文", "%E6%96%87"},
		{"a+b", "a+b"}, {"100%", "100%25"}, {"two%2520words", "two%2520words"},
	} {
		for _, key := range []string{"allowed_domains", "blocked_domains"} {
			t.Run(key+"/"+tc.entry, func(t *testing.T) {
				config := map[string]any{"name": "web_search", key: []string{"docs.example/" + tc.entry}}
				raw, err := json.Marshal(map[string]any{"type": "agent_toolset_20260401", "configs": []any{config}})
				if err != nil {
					t.Fatal(err)
				}
				opts, err := toolset.WebPolicies([]json.RawMessage{raw})
				if err != nil {
					t.Fatal(err)
				}
				matched := "https://docs.example/" + tc.link + "/guide?q=1"
				sibling := "https://docs.example/" + tc.link + "s"
				e := &Executor{searcher: stubSearcher{hits: []webtool.SearchResult{{URL: matched}, {URL: sibling}}}}
				got := e.runWebTool(t.Context(), "", toolUse{name: "web_search", input: json.RawMessage(`{"query":"guide"}`)}, opts["web_search"])
				want := matched
				if key == "blocked_domains" {
					want = sibling
				}
				if got.IsError || len(got.SearchResults) != 1 || got.SearchResults[0].Source != want {
					t.Fatalf("entry %q: got %v want only %q", tc.entry, got.SearchResults, want)
				}
			})
		}
	}
}
