package executor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// A session-wide listing can outlive a child's tool pause and recovery.
// Even when there was no failed row to delete, the old pass cannot write
// a failure or announce it in the resumed thread's new work cycle.
func TestUnknownToolChildResetsInFlightDiscovery(t *testing.T) {
	h := mcpHarness(t)
	ctx := workspace.WithID(t.Context(), workspace.Default)
	began, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			close(began)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	agent := `{"type":"agent","id":"agent_worker","version":1,"name":"worker","model":{"id":"fixture-model"},"system":"","description":"","tools":[],"skills":[],"mcp_servers":[{"type":"url","name":"down","url":"` + down.URL + `"}]}`
	child := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, agent)
	h.setThread(t, child, "running", "")
	h.enqueueMCP(t)
	item, err := h.queue.Claim(ctx, queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim discovery: %+v, %v", item, err)
	}
	done := make(chan error, 1)
	go func() { done <- h.exec.processMCP(ctx, item) }()
	finish := sync.OnceFunc(func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("discover: %v", err)
		}
	})
	defer finish()
	select {
	case <-began:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not start")
	}

	h.prov.sb.failPath = "lost.txt"
	use := h.appendOn(t, child, domain.EventAgentToolUse, writeUse("lost.txt", "new"))
	h.enqueueToolExec(t)
	h.stepOnce(t)
	h.checkUnknown(t, child, use)
	body := `{"events":[{"type":"user.message","session_thread_id":"` + child.String() + `","content":[{"type":"text","text":"Check the result."}]}]}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/sessions/"+h.sid.String()+"/events", strings.NewReader(body))
	req.Header.Set("x-api-key", apitest.OwnedKey(t, h.pool))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.NewHandler(h.pool, h.blobs, h.cipher, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body.String())
	}
	finish()
	if len(h.threadCatalog(t, child)) != 0 || len(h.sessionErrors(t)) != 1 {
		t.Fatalf("old discovery crossed the reset: rows=%v, errors=%d", h.threadCatalog(t, child), len(h.sessionErrors(t)))
	}
	h.enqueueMCP(t)
	h.stepOnce(t)
	if h.threadCatalog(t, child)["down"].status != "failed" || len(h.sessionErrors(t)) != 2 {
		t.Fatalf("lost current discovery: rows=%v, errors=%d", h.threadCatalog(t, child), len(h.sessionErrors(t)))
	}
}
