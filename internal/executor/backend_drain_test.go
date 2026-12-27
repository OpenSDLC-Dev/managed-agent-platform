package executor

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mcp/mcptest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool"
)

// Block the other slot in provisioning so cancellation of real sandbox work
// acts as the synchronization point for the independent request.
type pendingProvision struct {
	sandbox.Provider
	entered, stopped chan struct{}
}

func (p pendingProvision) Provision(ctx context.Context, _ sandbox.Spec) (sandbox.Sandbox, error) {
	close(p.entered)
	<-ctx.Done()
	close(p.stopped)
	return nil, ctx.Err()
}

type pendingSearch func(context.Context)

func (p pendingSearch) Search(ctx context.Context, _ webtool.SearchRequest) ([]webtool.SearchResult, error) {
	p(ctx)
	return nil, ctx.Err()
}

func TestBackendLockLossDrainsRequests(t *testing.T) {
	for _, kind := range []string{"self-web", "cloud-web", "self-mcp", "cloud-mcp-spill"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			h := mcpHarnessWith(t, Config{PollInterval: 5 * time.Millisecond})
			provision := pendingProvision{h.prov, make(chan struct{}), make(chan struct{})}
			h.exec.provider = provision
			cloud := *h
			cloud.sid, cloud.envID = pgtest.NewSession(t, h.pool, "cloud")
			pgtest.SetSessionStatus(t, h.pool, cloud.sid, "running")
			cloud.suspend(t, writeUse("blocked", "value"))
			if strings.HasPrefix(kind, "self-") {
				if _, err := h.pool.Exec(ctx, `UPDATE environments SET kind='self_hosted', config='{"type":"self_hosted"}' WHERE id=$1`, h.envID); err != nil {
					t.Fatal(err)
				}
			} else {
				h.hasSandbox()
			}
			web := strings.HasSuffix(kind, "-web")
			want := int32(1)
			if web {
				want = 2
			}
			var calls atomic.Int32
			started, answer := make(chan struct{}), make(chan struct{})
			during := func() {
				if calls.Add(1) != want {
					return
				}
				close(started)
				select {
				case <-answer:
				case <-ctx.Done():
				}
			}
			if web {
				h.exec.searcher = pendingSearch(func(context.Context) { during() })
				h.suspendWeb(t, searchUse("first"), searchUse("pending"))
			} else {
				text := "the answer"
				if kind == "cloud-mcp-spill" {
					text = strings.Repeat("x", toolset.MaxOutputBytes+5000)
				}
				url := mcptest.Server(t, mcptest.Tool{Name: "search", Result: text, While: during})
				h.declareListedMCPServers(t, [2]string{"docs", url})
				h.appendMCPToolUse(t, "docs", "search", `{}`)
				h.enqueueMCP(t)
			}
			done := make(chan error, 1)
			go func() { done <- h.exec.Run(ctx) }()
			wait := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("timeout waiting for %s", what)
				}
			}
			wait(started, "request")
			wait(provision.entered, "Cloud provisioning")
			disconnectBackendLock(t, ctx, h)
			wait(provision.stopped, "sandbox cancellation")
			close(answer)
			if err := <-done; !errors.Is(err, errBackendLockLost) {
				t.Fatalf("executor error %v", err)
			}
			if calls.Load() != want {
				t.Fatalf("got %d requests", calls.Load())
			}
			if web {
				if results := h.toolResults(t); len(results) != 2 || results[0].IsError || results[1].IsError || h.liveOf(t, queue.WebExec) != 0 {
					t.Fatalf("unfinished Web request (%d results)", len(results))
				}
			} else {
				if results := h.mcpResults(t); len(results) != 1 || results[0]["is_error"] == true || h.liveOf(t, queue.MCPExec) != 0 {
					t.Fatalf("unfinished MCP request (%d results)", len(results))
				}
				if len(h.prov.sb.files) > 0 || h.prov.attachCount() != 0 {
					t.Fatal("spilled an MCP result to a disconnected sandbox")
				}
			}
		})
	}
}

type pendingSpill struct {
	*fakeProvider
	entered chan struct{}
}
type pendingSpillFile struct {
	sandbox.Sandbox
	entered chan struct{}
}

func (p pendingSpill) AttachLocal(context.Context, domain.ID) (sandbox.Sandbox, error) {
	return pendingSpillFile{p.sb, p.entered}, nil
}
func (s pendingSpillFile) WriteFile(ctx context.Context, _ string, _ []byte) error {
	close(s.entered)
	<-ctx.Done()
	return ctx.Err()
}

func TestBackendLockLossStopsAnActiveSpill(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := mcpHarness(t)
	entered := make(chan struct{})
	h.exec.provider = pendingSpill{h.prov, entered}
	url := mcptest.Server(t, mcptest.Tool{Name: "search", Result: strings.Repeat("x", toolset.MaxOutputBytes+5000)})
	h.declareListedMCPServers(t, [2]string{"docs", url})
	h.appendMCPToolUse(t, "docs", "search", `{}`)
	h.enqueueMCP(t)
	done := make(chan error, 1)
	go func() { done <- h.exec.Run(ctx) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("MCP spill never started")
	}
	disconnectBackendLock(t, ctx, h)
	if err := <-done; !errors.Is(err, errBackendLockLost) {
		t.Fatalf("spill did not stop on lock loss: %v", err)
	}
	if got := h.mcpResults(t); len(got) != 1 || got[0]["is_error"] == true || strings.Contains(lastBlockText(t, got[0]), "/tmp/tool_outputs/") {
		t.Fatal("the remote answer should survive without a file notice")
	}
}

func TestBackendShutdownCancelsRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := mcpHarness(t)
	entered := make(chan struct{})
	h.exec.searcher = pendingSearch(func(ctx context.Context) { close(entered); <-ctx.Done() })
	h.suspendWeb(t, searchUse("shutdown"))
	done := make(chan error, 1)
	go func() { done <- h.exec.Run(ctx) }()
	select {
	case <-entered:
		cancel()
	case <-time.After(8 * time.Second):
		t.Fatal("search never started")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("search outlived shutdown")
	}
}
