package webhook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTripChecked(r *http.Request, begin func() (func(), error)) (*http.Response, error) {
	defer r.Body.Close()
	release, err := begin()
	if err != nil {
		return nil, err
	}
	release()
	return fn(r)
}

func (f *fixture) reply(status int) {
	f.transport = roundTrip(func(_ *http.Request) (*http.Response, error) {
		if status == 0 {
			return nil, fmt.Errorf("address: %w", dialguard.ErrRefused)
		}
		if status < 0 {
			return nil, errors.New("connection failed")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://other.example"}}, Body: io.NopCloser(strings.NewReader("ignored"))}, nil
	})
}

func (f *fixture) checkEndpoint(state, reason string, failing bool) {
	f.t.Helper()
	var gotState, gotReason string
	var gotFailing bool
	if err := f.pool.QueryRow(f.t.Context(), `SELECT state,disabled_reason,failing_since IS NOT NULL
        FROM webhook_endpoints WHERE id='one'`).Scan(&gotState, &gotReason, &gotFailing); err != nil {
		f.t.Fatal(err)
	}
	if gotState != state || gotReason != reason || gotFailing != failing {
		f.t.Fatalf("got %q %q failing=%v, want %q %q failing=%v", gotState, gotReason, gotFailing, state, reason, failing)
	}
}

func TestWebhookAttemptLimit(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("needs_revision")
	for i, status := range []int{400, -1, 503} {
		f.reply(status)
		f.step(true)
		f.checkEndpoint("enabled", "", true)
		if i < 2 {
			f.count(1)
			var n int
			var delay float64
			if err := f.pool.QueryRow(t.Context(), `SELECT attempts,extract(epoch FROM (ready_at-failing_since)) FROM webhook_deliveries
                JOIN webhook_endpoints ON id=endpoint_id`).Scan(&n, &delay); err != nil || n != i+1 || delay < 5 || delay > 125 {
				t.Fatalf("retry %d delay %f: %v", n, delay, err)
			}
			f.step(false)
			f.ready()
		}
	}
	f.count(0)
	f.step(false)
	for range 1000 {
		if d := retryDelay(0); d < 5*time.Second || d >= 60*time.Second {
			t.Fatalf("first backoff %v", d)
		}
		if d := retryDelay(1); d < 10*time.Second || d >= 120*time.Second {
			t.Fatalf("second backoff %v", d)
		}
	}
}

func TestWebhookDisableAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reason string
	}{
		{"redirect", 307, redirectReason}, {"not-modified", 304, redirectReason}, {"private-address", 0, addressReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.subscribe("one", "default")
			f.emit("interrupted")
			f.emit("needs_revision")
			f.reply(tc.status)
			f.step(true)
			f.checkEndpoint("disabled", tc.reason, false)
			f.count(0)
			f.step(false)
			f.emit("max_iterations_reached")
			f.count(0)
		})
	}
	t.Run("24-hours", func(t *testing.T) {
		f := setup(t)
		f.subscribe("one", "default")
		f.reply(429)
		f.emit("interrupted")
		f.step(true)
		f.exec(`UPDATE webhook_endpoints SET failing_since=clock_timestamp()-interval '23 hours 55 minutes'`)
		f.ready()
		f.step(true)
		f.checkEndpoint("enabled", "", true)
		f.reply(204)
		f.ready()
		f.step(true)
		f.checkEndpoint("enabled", "", false)
		f.reply(500)
		f.emit("needs_revision")
		f.step(true)
		f.checkEndpoint("enabled", "", true)
		f.exec(`UPDATE webhook_endpoints SET failing_since=clock_timestamp()-interval '24 hours'`)
		f.ready()
		f.step(true)
		f.checkEndpoint("disabled", sustainedReason, true)
		f.count(0)
	})
}

func TestWebhookLeases(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	ctx := t.Context()
	claim := func() job {
		t.Helper()
		j, err := f.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	f.reply(503)
	// Simulate three crashes after reserving a POST but before settlement.
	send := func() job {
		t.Helper()
		j := claim()
		if _, err := f.deliver(ctx, j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	first := send()
	f.step(false)
	f.exec(`UPDATE webhook_endpoints SET lease_until=clock_timestamp()-interval '1 second'`)
	f.ready()
	second := send()
	if second.previous != 1 || second.event != first.event {
		t.Fatal("lease did not recover")
	}
	if err := f.settle(ctx, first, result{disable: redirectReason}); err != nil {
		t.Fatal(err)
	}
	f.checkEndpoint("enabled", "", false)
	f.count(1)
	f.exec(`UPDATE webhook_endpoints SET lease_until=clock_timestamp()-interval '1 second'`)
	f.ready()
	if j := send(); j.previous != 2 {
		t.Fatal("third claim")
	}
	f.exec(`UPDATE webhook_endpoints SET lease_until=clock_timestamp()-interval '1 second'`)
	f.ready()
	f.transport = roundTrip(func(_ *http.Request) (*http.Response, error) { t.Fatal("fourth attempt"); return nil, nil })
	f.step(true)
	f.count(0)
	f.step(false)
	f.emit("interrupted")
	pending := claim()
	f.exec(`DELETE FROM webhook_endpoints WHERE id='one'`)
	if _, err := f.deliver(ctx, pending); err != nil {
		t.Fatal(err)
	}
	f.count(0)
}

func TestWebhookRunnerShutdown(t *testing.T) {
	f := setup(t)
	Run(t.Context(), f.pool, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { Run(ctx, f.pool, f.cipher); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown stalled")
	}
}

func TestConcurrentWebhookClaims(t *testing.T) {
	f := setup(t)
	for _, id := range []string{"one", "two", "three"} {
		f.subscribe(id, "default")
	}
	f.emit("needs_revision")
	f.emit("interrupted")
	ctx := t.Context()
	for remaining := 2; remaining > 0; remaining-- {
		results := make(chan job, 12)
		var group sync.WaitGroup
		for range cap(results) {
			group.Go(func() {
				j, err := f.claim(ctx)
				if err == nil {
					results <- j
				} else if !errors.Is(err, pgx.ErrNoRows) {
					t.Error(err)
				}
			})
		}
		group.Wait()
		close(results)
		seen := map[string]bool{}
		for j := range results {
			if j.previous != 0 || seen[j.endpoint] {
				t.Fatal("multiple workers own one endpoint")
			}
			seen[j.endpoint] = true
			if err := f.settle(ctx, j, result{success: true}); err != nil {
				t.Fatal(err)
			}
		}
		if len(seen) != 3 {
			t.Fatalf("claimed %d endpoints", len(seen))
		}
		f.count((remaining - 1) * 3)
	}
}

func TestWebhookSigningFailureDoesNotSpendAnAttempt(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	f.exec(`UPDATE webhook_endpoints SET key_id='offline',failing_since=clock_timestamp()-interval '25 hours'`)
	f.transport = roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("called receiver before signing")
		return nil, nil
	})
	for i := 0; i < 4; i++ {
		if more, err := f.runner.step(t.Context()); more || err == nil || err.Error() != "cannot open webhook signing key" {
			t.Fatalf("key outage %d: more=%v err=%v", i, more, err)
		}
		f.checkEndpoint("enabled", "", true)
		f.step(false)
		f.exec(`UPDATE webhook_endpoints SET lease_until=clock_timestamp()-interval '1 second'`)
		f.ready()
	}
	f.exec(`UPDATE webhook_endpoints SET key_id='test'`)
	f.reply(200)
	f.step(true)
	f.checkEndpoint("enabled", "", false)
	f.count(0)
}

func TestWebhookAttemptIsReservedOnce(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	j, err := f.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	f.transport = roundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("lost connection")
	})
	for range 2 {
		if _, err = f.deliver(t.Context(), j); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("same reservation sent %d requests", calls)
	}
}

func TestWebhookLeaseIsBoundToWorkspace(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("needs_revision")
	j, err := f.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	foreign := j
	foreign.workspace = "other"
	f.transport = roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("contacted an endpoint in another workspace")
		return nil, nil
	})
	if _, err := f.deliver(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	if err := f.settle(t.Context(), foreign, result{disable: redirectReason}); err != nil {
		t.Fatal(err)
	}
	f.checkEndpoint("enabled", "", false)
	f.count(1)
	f.reply(204)
	outcome, err := f.deliver(t.Context(), j)
	if err != nil || !outcome.success {
		t.Fatalf("original reservation unavailable: %v", err)
	}
	if err := f.settle(t.Context(), j, outcome); err != nil {
		t.Fatal(err)
	}
	f.count(0)
}

func TestWebhookCancelsPendingDial(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	tr := transport()
	started, exited, cleanup := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(cleanup)
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		defer close(exited)
		if _, ok := ctx.Deadline(); !ok {
			t.Error("dial lost the delivery deadline")
		}
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-cleanup:
			return nil, context.Canceled
		}
	}
	f.transport = tr
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.runner.step(ctx) }()
	select {
	case <-started:
	case <-done:
		t.Fatal("did not attempt delivery")
	case <-time.After(5 * time.Second):
		t.Fatal("did not enter dial")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled during shutdown")
	}
	select {
	case <-exited:
	default:
		t.Fatal("delivery finished while dialing was still active")
	}
	checkAttempts(t, f, 0)
}

func checkAttempts(t *testing.T, f *fixture, want int) {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT attempts FROM webhook_deliveries`).Scan(&n); err != nil || n != want {
		t.Fatalf("attempts=%d, want %d: %v", n, want, err)
	}
}

// Exercise a late net/http writer after the caller observed cancellation.
type lateWriter struct {
	cancel context.CancelFunc
	begin  func() (func(), error)
}

func (tr *lateWriter) RoundTripChecked(req *http.Request, begin func() (func(), error)) (*http.Response, error) {
	defer req.Body.Close()
	tr.begin = begin
	tr.cancel()
	return nil, req.Context().Err()
}

func TestWebhookCanceledBeforeWrite(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tr := &lateWriter{cancel: cancel}
	f.transport = tr
	if _, err := f.runner.step(ctx); !errors.Is(err, context.Canceled) || tr.begin == nil {
		t.Fatalf("step: %v", err)
	}
	if release, err := tr.begin(); release != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("late write admitted or failed to retire: %v", err)
	}
	checkAttempts(t, f, 0)
}

type shutdownTransport struct {
	cancel context.CancelFunc
	before bool
}

func (tr shutdownTransport) RoundTripChecked(req *http.Request, begin func() (func(), error)) (*http.Response, error) {
	defer req.Body.Close()
	if tr.before {
		tr.cancel()
	}
	release, err := begin()
	if err == nil {
		release()
	}
	tr.cancel()
	return nil, req.Context().Err()
}

func TestWebhookShutdownAtDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		before   bool
		attempts int
	}{
		{"before", true, 2},
		{"after", false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.subscribe("one", "default")
			f.emit("interrupted")
			f.exec(`UPDATE webhook_deliveries SET attempts=2`)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.transport = shutdownTransport{cancel, tc.before}
			if _, err := f.runner.step(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("step: %v", err)
			}
			checkAttempts(t, f, tc.attempts)
			f.checkEndpoint("enabled", "", false)
		})
	}
}

func TestWebhookExpiredBeforeReservation(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	ctx := t.Context()
	f.transport = roundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("sent without a reservation"); return nil, nil })
	for _, attempts := range []int{0, 2} {
		j, err := f.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a caller resuming after its lease elapsed. Nobody else has
		// claimed the endpoint yet, so both copies still carry this lease.
		err = f.pool.QueryRow(ctx, `UPDATE webhook_endpoints SET lease_until=clock_timestamp()-interval '1 second'
            WHERE id=$1 RETURNING lease_until`, j.endpoint).Scan(&j.lease)
		if err != nil {
			t.Fatal(err)
		}
		j.previous = attempts
		f.exec("UPDATE webhook_deliveries SET ready_at=$1,attempts=$2", j.lease, attempts)
		outcome, err := f.deliver(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.settle(ctx, j, outcome); err != nil {
			t.Fatal(err)
		}
		f.count(1)
		f.checkEndpoint("enabled", "", false)
		var ready bool
		if err = f.pool.QueryRow(ctx, "SELECT ready_at<=clock_timestamp() AND attempts=$1 FROM webhook_deliveries", attempts).Scan(&ready); err != nil || !ready {
			t.Fatalf("expired lease consumed or delayed an attempt: %v", err)
		}
	}
	f.reply(http.StatusNoContent)
	f.step(true)
	f.count(0)
}

// net/http can prefer a request timeout over the first Write's error.
type maskedTimeout struct{ t *testing.T }

func (rt maskedTimeout) RoundTripChecked(req *http.Request, begin func() (func(), error)) (*http.Response, error) {
	defer req.Body.Close()
	release, err := begin()
	if err == nil {
		release()
		rt.t.Fatal("sent while the workspace was locked for archive")
	}
	return nil, context.DeadlineExceeded
}

func TestWebhookLocalLockTimeoutPreservesThirdAttempt(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	f.subscribe("one", "default")
	f.emit("interrupted")
	f.exec(`UPDATE webhook_endpoints SET failing_since=clock_timestamp()-interval '25 hours'`)
	f.exec(`UPDATE webhook_deliveries SET attempts=2`)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM workspaces WHERE id='default' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	cfg := f.pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "150ms"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	r := f.runner
	r.pool = pool
	r.transport = maskedTimeout{t}
	_, err = r.step(ctx)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("lost local lock error: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	f.checkEndpoint("enabled", "", true)
	f.count(1)
	checkAttempts(t, f, 2)
	f.exec(`UPDATE webhook_endpoints SET lease_until=NULL`)
	f.ready()
	f.reply(204)
	f.step(true)
	f.count(0)
	f.checkEndpoint("enabled", "", false)
}
