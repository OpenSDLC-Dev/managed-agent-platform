package platformclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

func TestLeaseProtocol(t *testing.T) {
	var polls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("%s Accept = %q", r.URL.Path, r.Header.Get("Accept"))
		}
		if r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("anthropic-version") != "2023-06-01" {
			t.Error("unexpected authentication or version")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /prefix/v1/environments/env_test/work/poll":
			if r.Header.Get("Anthropic-Worker-ID") != "runner" || r.URL.Query().Get("block_ms") != "999" || r.Header.Get("Anthropic-Beta") != "managed-agents-2026-04-01" || r.URL.Query().Get("beta") != "true" {
				t.Error("missing poll metadata")
			}
			if polls.Add(1) == 1 {
				io.WriteString(w, "null")
				return
			}
			w.Header().Set(domain.WorkDispatchHeader, domain.WorkDispatchVersion)
			w.Header().Set("Traceparent", "trace")
			io.WriteString(w, `{"id":"work_a","data":{"id":"sesn_a"},"secret":"abc"}`)
		case "POST /prefix/v1/environments/env_test/work/work_a/ack":
			if r.Header.Get(domain.WorkDispatchHeader) != domain.WorkDispatchVersion {
				t.Error("ack lost dispatch negotiation")
			}
			io.WriteString(w, `{"id":"work_a"}`)
		case "POST /prefix/v1/environments/env_test/work/work_a/heartbeat":
			if r.URL.Query().Get("expected_last_heartbeat") != "2026-01-01T00:00:00+00:00" {
				t.Error("invalid expected heartbeat")
			}
			io.WriteString(w, `{"lease_extended":true,"state":"active","ttl_seconds":10,"last_heartbeat":"next"}`)
		case "POST /prefix/v1/environments/env_test/work/work_a/stop":
			checkBody(t, r, `{"force":true}`)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	defer s.Close()
	c := New(s.URL+"/prefix/", "test-key", nil)
	ctx := t.Context()
	if w, _, err := c.Poll(ctx, "env_test", "runner", 999); err != nil || w != nil {
		t.Fatalf("empty poll: %v %v", w, err)
	}
	work, header, err := c.Poll(ctx, "env_test", "runner", 999)
	if err != nil || work == nil || work.ID != "work_a" || work.Data.ID != "sesn_a" || work.Secret != "abc" || header.Get("traceparent") != "trace" || header.Get(domain.WorkDispatchHeader) != domain.WorkDispatchVersion {
		t.Fatalf("poll: %+v %v %v", work, header, err)
	}
	if err := c.Ack(ctx, "env_test", work.ID, true); err != nil {
		t.Fatal(err)
	}
	hb, err := c.Heartbeat(ctx, "env_test", work.ID, "2026-01-01T00:00:00+00:00")
	if err != nil || !hb.LeaseExtended || hb.TTLSeconds != 10 || hb.LastHeartbeat != "next" {
		t.Fatalf("heartbeat: %+v %v", hb, err)
	}
	if err := c.Stop(ctx, "env_test", work.ID); err != nil {
		t.Fatal(err)
	}
}

func checkBody(t *testing.T, r *http.Request, want string) {
	t.Helper()
	var a, b any
	if json.NewDecoder(r.Body).Decode(&a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
		t.Errorf("%s body: %#v want %s", r.URL.Path, a, want)
	}
}

func TestToolEventsPageFilters(t *testing.T) {
	var requests atomic.Int32
	var failed atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/sessions/sesn_a/events" || q.Get("order") != "desc" || q.Get("limit") != "20" || !reflect.DeepEqual(q["types[]"], []string{"agent.tool_use", "user.tool_result"}) {
			t.Errorf("bad event query: %s", r.URL)
		}
		requests.Add(1)
		switch q.Get("page") {
		case "":
			io.WriteString(w, `{"data":[{"id":"new","input":{"n":9007199254740993}}],"next_page":"a+b/c?"}`)
		case "a+b/c?":
			if failed.CompareAndSwap(false, true) {
				w.Header().Set("Retry-After", "0.001")
				w.WriteHeader(http.StatusRequestTimeout)
				return
			}
			io.WriteString(w, `{"data":[{"id":"old"}],"next_page":null}`)
		default:
			t.Errorf("unknown cursor: %s", r.URL)
		}
	}))
	defer s.Close()
	c := New(s.URL, "env", nil)
	stream := c.Events(t.Context(), "sesn_a", 20, domain.EventAgentToolUse, domain.EventUserToolResult)
	var ids []string
	for event, err := range stream {
		if err != nil {
			t.Fatal(err)
		}
		if event.ID == "new" && string(event.Input) != `{"n":9007199254740993}` {
			t.Errorf("input changed: %s", event.Input)
		}
		ids = append(ids, event.ID)
	}
	if fmt.Sprint(ids) != "[new old]" {
		t.Fatal(ids)
	}
	for item, err := range stream {
		if err != nil || item.ID != "new" {
			t.Fatalf("second iteration did not start on the first page: %q %v", item.ID, err)
		}
		break
	}
	if requests.Load() != 4 {
		t.Fatalf("unexpected page requests %d", requests.Load())
	}
}

func TestMemoryAuthorityAndPreconditions(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" {
			t.Error("unexpected API key")
		}
		if r.URL.Path == "/v1/sessions/s" {
			if r.Header.Get("Authorization") != "Bearer env" {
				t.Error("environment credential changed")
			}
			io.WriteString(w, `{"status":"idle","archived_at":null}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer session" || r.Header.Get("Anthropic-Beta") != "agent-memory-2026-07-22" {
			t.Error("invalid memory authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/memory_stores/ms/memories":
			checkBody(t, r, `{"path":"/a","content":""}`)
		case "POST /v1/memory_stores/ms/memories/m":
			checkBody(t, r, `{"content":"","precondition":{"type":"content_sha256","content_sha256":"old"}}`)
		case "DELETE /v1/memory_stores/ms/memories/m":
			if r.URL.Query().Get("expected_content_sha256") != "old" {
				t.Error("lost delete precondition")
			}
		default:
			t.Errorf("unexpected request %v", r.URL)
		}
		io.WriteString(w, `{"id":"m"}`)
	}))
	defer s.Close()
	c := New(s.URL, "env", nil)
	m := c.Memories("session")
	ctx := t.Context()
	if err := m.Create(ctx, "ms", "/a", ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(ctx, "ms", "m", "", "old"); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx, "ms", "m", "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Session(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if err := c.Memories("").Create(ctx, "ms", "/a", ""); err == nil {
		t.Fatal("empty session credential accepted")
	}
}

func TestStatusSurvivesTruncatedError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4096")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusPreconditionFailed)
		io.WriteString(w, `{"error":{"message":"secret"}}`)
	}))
	defer s.Close()
	c := New(s.URL, "secret", nil)
	_, err := c.Heartbeat(t.Context(), "e", "w", "last")
	var status *Error
	if !errors.As(err, &status) || status.StatusCode != 412 || status.Header.Get("Retry-After") != "5" || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unexpected status %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = c.Session(ctx, "s"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

func TestInvalidSessionOrPageCannotLookEmpty(t *testing.T) {
	for _, body := range []string{"null", "{}", "{}{}", "[", `{"data":null}`, `{"data":[{"id":"event"}],"next_page":"stuck"}`} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
			defer s.Close()
			c := New(s.URL, "env", nil)
			var seen int
			var failure error
			for _, err := range c.Events(t.Context(), "s", 1, domain.EventAgentToolUse) {
				if err != nil {
					failure = err
					break
				}
				seen++
				if seen > 1 {
					t.Fatal("repeated page")
				}
			}
			if failure == nil {
				t.Error("invalid page accepted")
			}
			if body == "null" {
				if _, err := c.Session(t.Context(), "s"); err == nil {
					t.Error("null session accepted")
				}
			}
		})
	}
}

func TestResourceProtocol(t *testing.T) {
	var attempts sync.Map
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, retried := attempts.LoadOrStore(r.URL.RequestURI(), true); r.Method == http.MethodGet && !retried {
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/v1/skills/sk/versions/latest":
			io.WriteString(w, `{"id":"sv","name":"report"}`)
		case "/v1/skills/sk/versions/sv/content", "/v1/files/f/content":
			if r.Header.Get("Accept") != "application/binary" {
				t.Errorf("download Accept = %q", r.Header.Get("Accept"))
			}
			w.Header().Set("X-Test", "archive")
			io.WriteString(w, "abc")
		case "/v1/memory_stores/ms/memories":
			if r.URL.Query().Get("limit") != "20" || r.URL.Query().Get("view") != "full" {
				t.Error("wrong memory page")
			}
			io.WriteString(w, `{"data":[{"type":"memory","id":"m","path":"/a","content_sha256":"abc","content":"text"}]}`)
		case "/v1/memory_stores/ms/memories/m":
			if r.URL.Query().Get("view") != "full" {
				t.Error("missing view")
			}
			io.WriteString(w, `{"type":"memory","id":"m","path":"/a","content_sha256":"abc","content":"text"}`)
		case "/v1/sessions/s/events":
			checkBody(t, r, `{"events":[{"type":"user.tool_result","tool_use_id":"e","is_error":false,"content":[{"type":"text","text":"out"}]}]}`)
			io.WriteString(w, `{"data":[]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer s.Close()
	c := New(s.URL, "env", nil)
	ctx := t.Context()
	version, err := c.Skill(ctx, "sk", "latest")
	if err != nil || version.ID != "sv" || version.Name != "report" {
		t.Fatalf("version: %+v %v", version, err)
	}
	check := func(response *http.Response, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		b, err := io.ReadAll(response.Body)
		if string(b) != "abc" || err != nil || response.Header.Get("X-Test") != "archive" {
			t.Fatalf("download: %s %v", b, err)
		}
	}
	check(c.SkillContent(ctx, "sk", version.ID))
	check(c.File(ctx, "f"))
	m := c.Memories("session")
	mem, err := m.Get(ctx, "ms", "m")
	if err != nil || mem.ContentSHA256 != "abc" || mem.Content != "text" {
		t.Fatalf("memory: %+v %v", mem, err)
	}
	count := 0
	for item, err := range m.List(ctx, "ms", "full", 20) {
		if err != nil || item != mem {
			t.Fatalf("memory list: %+v %v", item, err)
		}
		count++
	}
	if count != 1 {
		t.Fatal(count)
	}
	if err := c.ToolResult(ctx, "s", "e", "out", false); err != nil {
		t.Fatal(err)
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadRecoversConnectionLoss(t *testing.T) {
	n := 0
	c := New("http://test.invalid", "env", transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		if n == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"running"}`)), Request: r}, nil
	}))
	session, err := c.Session(t.Context(), "s")
	if err != nil || session.Status != domain.SessionRunning || n != 2 {
		t.Fatalf("requests=%d session=%v error=%v", n, session, err)
	}
}

func TestReadRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		attempts int
		wait     time.Duration
	}{
		{"exhausted", 503, 3, 3 * time.Second},
		{"rate-limit", 429, 3, 3 * time.Second},
		{"disabled", 503, 1, 0},
		{"missing", 404, 1, 0},
		{"cancelled", 503, 1, time.Second},
		{"poll", 503, 1, 0},
		{"stop-status", 503, 1, 0},
		{"memory-write", 503, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				c := New("http://test.invalid", "env", transportFunc(func(req *http.Request) (*http.Response, error) {
					attempts++
					h := http.Header{"Retry-After-Ms": {"1500"}}
					if tc.name == "disabled" {
						h.Set("X-Should-Retry", "false")
					}
					return &http.Response{StatusCode: tc.status, Header: h, Body: http.NoBody, Request: req}, nil
				}))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				var err error
				switch tc.name {
				case "poll":
					_, _, err = c.Poll(ctx, "env", "worker", 0)
				case "stop-status":
					_, err = c.StopStatus(ctx, "env", "work", "s")
				case "memory-write":
					err = c.Memories("lease").Create(ctx, "store", "/memo", "text")
				default:
					if tc.name == "cancelled" {
						time.AfterFunc(time.Second, cancel)
					}
					_, err = c.Session(ctx, "s")
				}
				if err == nil || (tc.name == "cancelled" && !errors.Is(err, context.Canceled)) ||
					attempts != tc.attempts || time.Since(start) != tc.wait {
					t.Errorf("attempts=%d elapsed=%s err=%v, want %d attempts in %s", attempts, time.Since(start), err, tc.attempts, tc.wait)
				}
			})
		})
	}
}

func TestToolResultReceiptMatchesOneSubmission(t *testing.T) {
	const event = `{"type":"user.tool_result","id":"sevt_answer","tool_use_id":"sevt_call"}`
	for _, tc := range []struct {
		data string
		ok   bool
	}{
		{"", true}, // The API elides a result already on the log.
		{event, true},
		{event + "," + event, false},
		{strings.Replace(event, "user.tool_result", "agent.tool_use", 1), false},
		{strings.Replace(event, "sevt_answer", "", 1), false},
	} {
		c := New("http://test.invalid", "env", transportFunc(func(r *http.Request) (*http.Response, error) {
			body := io.NopCloser(strings.NewReader(`{"data":[` + tc.data + `]}`))
			return &http.Response{StatusCode: 200, Body: body, Request: r}, nil
		}))
		err := c.ToolResult(t.Context(), "s", "sevt_call", "done", false)
		if (err == nil) != tc.ok {
			t.Errorf("echo %q: %v", tc.data, err)
		}
	}
}

func TestUnconfirmedWrites(t *testing.T) {
	for _, body := range []string{"", "null", "{", "<html>proxy error</html>", `{"id":"wrong"}`, `{"id":"work_a"}{}`} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, body)
			}))
			defer s.Close()
			c := New(s.URL, "key", nil)
			ctx := t.Context()
			if err := c.Ack(ctx, "env", "work_a", false); err == nil {
				t.Error("unconfirmed lease accepted")
			}
			if err := c.ToolResult(ctx, "s", "use", "done", false); err == nil {
				t.Error("unconfirmed tool result accepted")
			}
			if err := c.Memories("session").Delete(ctx, "ms", "m", "sha"); err == nil {
				t.Error("unconfirmed memory deletion accepted")
			}
		})
	}
}

// An unreadable lease or memory must not look like a valid empty response.
func TestIncompleteState(t *testing.T) {
	for _, body := range []string{"null", "{}", `{"state":"active","lease_extended":true}`} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, body)
			}))
			defer s.Close()
			c := New(s.URL, "key", nil)
			ctx := t.Context()
			if _, err := c.Heartbeat(ctx, "env", "work", "last"); err == nil {
				t.Error("incomplete lease accepted")
			}
			if _, err := c.Memories("session").Get(ctx, "store", "m"); err == nil {
				t.Error("incomplete memory accepted")
			}
		})
	}
}

func TestDownloadRequiresCompleteResponse(t *testing.T) {
	for _, status := range []int{http.StatusPartialContent, http.StatusNoContent, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "8")
				w.WriteHeader(status)
				io.WriteString(w, "short")
			}))
			defer s.Close()
			c := New(s.URL, "key", nil)
			for _, fetch := range []func() (*http.Response, error){
				func() (*http.Response, error) { return c.File(t.Context(), "f") },
				func() (*http.Response, error) { return c.SkillContent(t.Context(), "s", "v") },
			} {
				resp, err := fetch()
				if err != nil {
					if status == http.StatusOK {
						t.Fatal(err)
					}
					continue
				}
				_, err = io.ReadAll(resp.Body)
				resp.Body.Close()
				if status != http.StatusOK || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("status %d cannot yield a complete download, read error %v", status, err)
				}
			}
		})
	}
}

func TestInvalidDestinationCannotSendCredentials(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		io.WriteString(w, `{"status":"idle"}`)
	}))
	defer s.Close()
	for _, tc := range []struct{ url, id string }{
		{s.URL, "."}, {s.URL, ".."}, {s.URL, ""}, {s.URL + "?key=secret", "s"},
		{s.URL + "#fragment", "s"}, {strings.Replace(s.URL, "://", "://user:secret@", 1), "s"}, {"", "s"},
	} {
		_, err := New(tc.url, "key", nil).Session(t.Context(), tc.id)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid URL: %v", err)
		}
	}
	if requests.Load() != 0 {
		t.Error("invalid destination received a request")
	}
}

// A null full-view content cannot replace local bytes. An explicitly empty
// file, on the other hand, must survive a full download.
func TestMemoryViewValidation(t *testing.T) {
	for _, tc := range []struct {
		view, content string
		ok            bool
	}{{"full", "null", false}, {"basic", "null", true}, {"full", `""`, true}} {
		t.Run(tc.view+"-"+tc.content, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				row := `{"type":"memory","id":"m","content_sha256":"abc","path":"/path","content":` + tc.content + "}"
				if strings.HasSuffix(r.URL.Path, "/m") {
					io.WriteString(w, row)
					return
				}
				io.WriteString(w, `{"data":[`+row+"]}")
			}))
			defer s.Close()
			m := New(s.URL, "env", nil).Memories("token")
			rows := 0
			for _, err := range m.List(t.Context(), "ms", tc.view, 20) {
				rows++
				if (err == nil) != tc.ok {
					t.Errorf("list: %v", err)
				}
			}
			if rows != 1 {
				t.Errorf("got %d rows", rows)
			}
			if tc.view == "full" {
				if _, err := m.Get(t.Context(), "ms", "m"); (err == nil) != tc.ok {
					t.Errorf("get: %v", err)
				}
			}
		})
	}
}
