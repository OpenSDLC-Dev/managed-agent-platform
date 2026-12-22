package executor

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/k8s"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

type namedBackend struct {
	sandbox.Provider
	key string
	err error
}

func (p namedBackend) BackendID(context.Context) (string, error) { return p.key, p.err }

func TestBackendFirstStart(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	const replicas = 12
	start := make(chan struct{})
	type result struct {
		key string
		err error
	}
	done := make(chan result, replicas)
	for i := range replicas {
		go func() {
			<-start
			key := []string{"docker:first", "k8s:ns:another"}[i%2]
			e := &Executor{pool: pool, provider: namedBackend{key: key}}
			done <- result{key, e.bindBackend(ctx)}
		}()
	}
	close(start)
	var results []result
	for range replicas {
		results = append(results, <-done)
	}
	var chosen string
	if err := pool.QueryRow(ctx, `SELECT backend_id FROM executor_backend`).Scan(&chosen); err != nil {
		t.Fatal(err)
	}
	accepted := 0
	for _, r := range results {
		if r.key == chosen {
			if r.err != nil {
				t.Errorf("matching start rejected: %v", r.err)
			}
			accepted++
		} else if !errors.Is(r.err, errDifferentBackend) {
			t.Errorf("other backend: %v", r.err)
		}
	}
	if accepted != replicas/2 {
		t.Fatalf("admitted %d", accepted)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO executor_backend(singleton,backend_id) VALUES(false,'other')`); err == nil {
		t.Fatal("allowed two bindings")
	}
}

// A concurrent first insert can still be uncommitted when a matching
// replica starts. A stronger database default must not make it fail.
func TestBackendWaitsForFirstReplica(t *testing.T) {
	pool := pgtest.NewPool(t)
	pgtest.DefaultRepeatableRead(t, pool)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	const id = "docker:shared"
	if _, err := first.Exec(ctx, `INSERT INTO executor_backend (backend_id) VALUES ($1)`, id); err != nil {
		t.Fatal(err)
	}
	replica := &Executor{pool: pool, provider: namedBackend{key: id}}
	done := make(chan error, 1)
	go func() { done <- replica.bindBackend(ctx) }()
	waitFor(t, func() bool {
		var waiting bool
		if err := first.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid))
		)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("matching replica failed to bind: %v", err)
	}
}

func TestBackendUnavailable(t *testing.T) {
	pool := pgtest.NewPool(t)
	down := errors.New("backend unavailable")
	for _, p := range []namedBackend{{err: down}, {key: " "}} {
		e := &Executor{pool: pool, provider: p}
		if err := e.Run(t.Context()); err == nil || p.err != nil && !errors.Is(err, down) {
			t.Fatalf("failed lookup: %v", err)
		}
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM executor_backend`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected binding: %d, %v", n, err)
	}
}

func TestBackendMismatchBeforeClaims(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	if err := h.exec.bindBackend(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.suspend(t, writeUse("placement", "first"))
	other := New(h.pool, h.log, h.queue, namedBackend{Provider: h.exec.provider, key: "test:different"}, h.blobs, h.cipher, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := other.Run(ctx); !errors.Is(err, errDifferentBackend) {
		t.Fatalf("mismatched executor: %v", err)
	}
	if len(h.toolResults(t)) != 0 || h.prov.sb.writes != 0 || h.liveOf(t, queue.ToolExec) != 1 {
		t.Fatal("other backend claimed work")
	}
	h.stepOnce(t)
	if count := len(h.toolResults(t)); count != 1 || h.prov.sb.writes != 1 {
		t.Fatalf("valid owner: %d results, %d writes", count, h.prov.sb.writes)
	}
}

func TestDockerExecutorReplicas(t *testing.T) {
	provider := func() *docker.Provider {
		p, err := docker.New(docker.Config{})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	testExecutorReplicas(t, provider(), provider())
}

func TestKubernetesExecutorReplicas(t *testing.T) {
	provider := func() *k8s.Provider {
		p, err := k8s.New(k8s.Config{Context: os.Getenv("MAP_K8S_CONTEXT"), Namespace: os.Getenv("MAP_K8S_NAMESPACE")})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	testExecutorReplicas(t, provider(), provider())
}

// Hold the session lock until both replicas are queued for the first
// provision. Release it before joining the two calls, even on test failure.
func provisionTogether(t *testing.T, h *harness, peer *Executor, network domain.Networking) {
	t.Helper()
	ctx, cancel := context.WithTimeout(workspace.WithID(t.Context(), workspace.Default), time.Minute)
	defer cancel()
	var group sync.WaitGroup
	var workspaces [2]sandbox.Sandbox
	func() {
		holder, err := h.exec.lockSandbox(ctx, h.sid)
		if err != nil {
			t.Fatal(err)
		}
		defer group.Wait()
		defer holder.Release()
		defer unlockSession(holder, h.sid)
		for i, e := range []*Executor{h.exec, peer} {
			group.Go(func() {
				sb, err := e.provisionSandbox(ctx, h.sid, sessionRun{networking: network}, func() {})
				if err != nil {
					t.Errorf("replica %d: %v", i, err)
					return
				}
				workspaces[i] = sb
			})
		}
		waitFor(t, func() bool {
			var waiting int
			if err := holder.QueryRow(ctx, `SELECT count(*) FROM pg_locks
                WHERE locktype='advisory' AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid))`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			return waiting == len(workspaces)
		})
	}()
	if workspaces[0] == nil || workspaces[1] == nil || workspaces[0].ID() != workspaces[1].ID() {
		t.Fatal("replicas did not acquire one workspace")
	}
	if err := workspaces[0].WriteFile(ctx, "/workspace/shared", []byte("same")); err != nil {
		t.Fatal(err)
	}
	if b, err := workspaces[1].ReadFile(ctx, "/workspace/shared"); err != nil || string(b) != "same" {
		t.Fatalf("peer read %q: %v", b, err)
	}
}

func testExecutorReplicas(t *testing.T, a, b sandbox.Provider) {
	t.Helper()
	cfg := Config{Image: testImage, Workdir: "/workspace"}
	h := newHarnessWith(t, a, cfg)
	network := domain.Networking{Type: domain.NetUnrestricted}
	h.setNetworking(t, network)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := a.Reap(ctx, h.sid); err != nil {
			t.Error(err)
		}
	})
	peer := New(h.pool, h.log, h.queue, b, h.blobs, h.cipher, cfg)
	for _, e := range []*Executor{h.exec, peer} {
		if err := e.bindBackend(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	provisionTogether(t, h, peer, network)
	h.suspend(t, writeUse("placement", "same-layer"))
	h.stepOnce(t)
	h.exec = peer
	h.suspend(t, readUse("placement"))
	h.stepOnce(t)
	got := h.toolResults(t)
	if len(got) != 2 || got[0].IsError || got[1].IsError || !strings.Contains(resultText(got[1]), "same-layer") {
		t.Fatalf("replica did not read first write: %+v", got)
	}
}
