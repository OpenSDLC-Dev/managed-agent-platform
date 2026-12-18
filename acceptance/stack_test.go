package acceptance

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/brain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modeltest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/openai"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
	"github.com/jackc/pgx/v5"
)

const sandboxImage = "debian:stable-slim"

// scriptedModel plays one provider stream per Generate call.
type scriptedModel struct {
	mu      sync.Mutex
	scripts [][]provider.Chunk
	inputs  []provider.Message
	respond func(provider.Request) []provider.Chunk
	call    int
}

func (p *scriptedModel) Generate(_ context.Context, req provider.Request) (provider.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.respond != nil {
		return &scriptedStream{chunks: p.respond(req)}, nil
	}
	if p.call >= len(p.scripts) {
		return nil, fmt.Errorf("scripted model: no script for call %d", p.call)
	}
	if len(req.Messages) > 0 {
		p.inputs = append(p.inputs, req.Messages[len(req.Messages)-1])
	}
	s := p.scripts[p.call]
	p.call++
	return &scriptedStream{chunks: s}, nil
}

type scriptedStream struct {
	chunks []provider.Chunk
	i      int
}

func (s *scriptedStream) Next() bool {
	if s.i >= len(s.chunks) {
		return false
	}
	s.i++
	return true
}
func (s *scriptedStream) Chunk() provider.Chunk { return s.chunks[s.i-1] }
func (s *scriptedStream) Err() error            { return nil }
func (s *scriptedStream) Close() error          { return nil }

// Each stack owns its database, worker loops and sandbox sessions.
type stack struct {
	url      string
	key      string
	scripted *scriptedModel
}

func modelStack(t *testing.T, live string, scripts [][]provider.Chunk) *stack {
	t.Helper()
	if !modeltest.TierEnabled(live) {
		return newStack(t, scripts)
	}
	cfg := modeltest.Endpoint(t, live)
	registry, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{
		Protocol: cfg.Protocol, Model: cfg.Model, BaseURL: cfg.BaseURL, APIKey: cfg.APIKey,
	}}}, map[string]provider.Factory{"anthropic": anthropic.New, "openai": openai.New})
	if err != nil {
		t.Fatal(err)
	}
	sbx, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return newStackWithRegistry(t, registry, sbx)
}

func newStack(t *testing.T, scripts [][]provider.Chunk) *stack {
	t.Helper()
	sbx, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatalf("the rehearsal requires Docker: %v", err)
	}

	return newStackWithProvider(t, scripts, sbx)
}

func newStackWithProvider(t *testing.T, scripts [][]provider.Chunk, sbx sandbox.Provider) *stack {
	t.Helper()
	scripted := &scriptedModel{scripts: scripts}
	registry, err := provider.NewRegistry(
		[]provider.Route{{
			Model: "*",
			Config: provider.Config{
				Protocol: "anthropic",
				Model:    "acceptance-scripted",
				BaseURL:  "http://scripted.invalid",
				APIKey:   "unused",
			},
		}},
		map[string]provider.Factory{
			"anthropic": func(provider.Config) (provider.Provider, error) { return scripted, nil },
		},
	)
	if err != nil {
		t.Fatalf("build the provider registry: %v", err)
	}

	s := newStackWithRegistry(t, registry, sbx)
	s.scripted = scripted
	return s
}

func newStackWithRegistry(t *testing.T, registry *provider.Registry, sbx sandbox.Provider) *stack {
	t.Helper()
	ctx := context.Background()

	pool := pgtest.NewPool(t)

	// One in-memory blob store shared by the API (file uploads, downloads),
	// the brain (rubric snapshots) and the executor (deliverable harvest) —
	// the same sharing the compose stack gets from MinIO.
	blobs := blobtest.Mem()
	srv := httptest.NewServer(api.NewHandler(pool, blobs, nil, nil, apitest.PasswordLogin(pool)))
	t.Cleanup(srv.Close)

	s := &stack{url: srv.URL, key: apitest.SetupKey(t, pool, srv.URL)}
	// Registered before the loop-stop cleanup so LIFO runs it after the loops
	// have stopped — when no executor can re-provision behind the reap.
	t.Cleanup(func() {
		// This database belongs to the test. Include sessions created by
		// external clients even when they fail before returning their IDs.
		rows, err := pool.Query(ctx, "SELECT id FROM sessions")
		if err != nil {
			t.Error(err)
			return
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Error(err)
			return
		}
		if err := sandboxtest.ReapSessions(sbx, ids); err != nil {
			t.Error(err)
		}
	})

	loopCtx, stop := context.WithCancel(ctx)
	brainDone := runLoop(func() error {
		return brain.New(pool, registry, blobs, brain.Config{
			LeaseTTL:     2 * time.Minute,
			PollInterval: 100 * time.Millisecond,
		}).Run(loopCtx)
	})
	execDone := runLoop(func() error {
		return executor.New(pool, events.NewLog(pool), queue.New(pool), sbx, blobs, nil, executor.Config{
			Image:        sandboxImage,
			LeaseTTL:     5 * time.Minute,
			PollInterval: 100 * time.Millisecond,
		}).Run(loopCtx)
	})
	t.Cleanup(func() {
		stop()
		waitLoop(t, "brain", brainDone)
		waitLoop(t, "executor", execDone)
	})

	return s
}

func runLoop(run func() error) chan error {
	done := make(chan error, 1)
	go func() { done <- run() }()
	return done
}

// waitLoop accepts both spellings of a clean shutdown — brain.Run returns
// ctx.Err(), executor.Run returns nil — and reports anything else.
func waitLoop(t *testing.T, name string, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("%s loop exited with %v, want a clean shutdown", name, err)
		}
	case <-time.After(30 * time.Second):
		t.Errorf("%s loop did not stop within 30s of cancellation", name)
	}
}
