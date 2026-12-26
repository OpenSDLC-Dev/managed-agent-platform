package executor

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgx can return from Close before the server has seen Terminate or EOF.
// Hold just those two signals until cleanup. Normal queries still reach
// PostgreSQL, including the last round trip on the dedicated connection.
type delayedBackendClose struct {
	net.Conn
	terminate []byte
	held      *atomic.Bool
}

func (c *delayedBackendClose) Write(p []byte) (int, error) {
	if bytes.Equal(p, c.terminate) {
		c.held.Store(true)
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *delayedBackendClose) Close() error {
	if c.held.Load() {
		return nil
	}
	return c.Conn.Close()
}

func TestSwitchBackendBeforeServerSeesDisconnect(t *testing.T) {
	h, from := boundHarness(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	target := &switchTarget{id: "docker:new"}
	cfg := h.pool.Config()
	dial := cfg.ConnConfig.DialFunc
	var held atomic.Bool
	terminate, err := (&pgproto3.Terminate{}).Encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = c.Close() })
		return &delayedBackendClose{c, terminate, &held}, nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	run, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	release, err := (&Executor{pool: pool}).holdBackend(run, stop)
	if err != nil {
		t.Fatal(err)
	}
	_, active := SwitchBackend(ctx, h.pool, target, from, target.id)
	stop(nil)
	release()
	if !errors.Is(active, errExecutorsActive) {
		t.Fatalf("live executor: %v", active)
	}
	if !held.Load() {
		t.Fatal("the test did not delay the database disconnect")
	}
	if _, err := SwitchBackend(ctx, h.pool, target, from, target.id); err != nil {
		t.Fatalf("after release, before disconnect: %v", err)
	}
	h.checkBinding(t, target.id)
}

// Simulate a write timeout before the unlock reaches PostgreSQL.
type timedOutBackendUnlock struct {
	net.Conn
	timedOut *atomic.Pointer[timedOutBackendUnlock]
	closed   atomic.Bool
}

func (c *timedOutBackendUnlock) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("pg_advisory_unlock_shared")) {
		c.timedOut.Store(c)
		return 0, os.ErrDeadlineExceeded
	}
	return c.Conn.Write(p)
}

func (c *timedOutBackendUnlock) Close() error {
	err := c.Conn.Close()
	c.closed.Store(true)
	return err
}

func TestBackendUnlockTimeoutClosesTransport(t *testing.T) {
	h, _ := boundHarness(t)
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	cfg := h.pool.Config()
	dial := cfg.ConnConfig.DialFunc
	var timedOut atomic.Pointer[timedOutBackendUnlock]
	unblock := make(chan struct{})
	defer close(unblock)
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if timedOut.Load() != nil {
			// Keep pgx's asynchronous CancelRequest from closing the original
			// connection until after we check that release closed it.
			select {
			case <-unblock:
				return nil, context.Canceled
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &timedOutBackendUnlock{Conn: c, timedOut: &timedOut}, nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	release, err := (&Executor{pool: pool}).holdBackend(ctx, stop)
	if err != nil {
		t.Fatal(err)
	}
	stop(nil)
	release()
	c := timedOut.Load()
	if c == nil {
		t.Fatal("the test did not time out the unlock")
	}
	if !c.closed.Load() {
		t.Fatal("release returned with the database transport still open")
	}
}
