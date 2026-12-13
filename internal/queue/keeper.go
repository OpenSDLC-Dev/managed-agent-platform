package queue

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// LeaseKeeper renews a claimed item's lease on a timer while its holder works, so
// a long tool run or model stream cannot let the lease lapse and hand the item to
// a second claimant mid-work. Each renewal is bounded by the lease it is racing,
// so a stalled database cannot hang the holder behind an unreturnable Extend, and
// losing the lease cancels the work context the holder runs under.
//
// One keeper serves both consumers — the brain's turn loop (a model can think
// far longer than any inter-chunk gap, e.g. a long time-to-first-token on a big
// replayed context) and the executor's item processing (a slow image pull or a
// long-running tool). The timing semantics below are subtle enough that they
// must exist once, not once per consumer.
type LeaseKeeper struct {
	cancel context.CancelCauseFunc
	quit   chan struct{}
	done   chan struct{}
	failed error // written once by the goroutine before done closes
	// start is the monotonic base last is measured from; storing an instant
	// instead would compare a wall clock against the ticker's monotonic one —
	// provider.StallGuard measures the model endpoint the same way.
	start time.Time
	last  atomic.Int64 // nanoseconds since start of the last reported progress

	// mu serializes periodic renewals and the holder's Renew. deadline is on
	// the local monotonic clock. The holder reads item.Lease after Close.
	mu       sync.Mutex
	deadline time.Time
	q        *Queue
	item     *Item
	ttl      time.Duration
}

// KeepLease starts a keeper that extends item's lease to ttl at every ttl/3 until
// Close, and returns a child context cancelled when a renewal fails (the lease is
// lost). Run the work under the returned context and call Close when it finishes;
// Close reports the first renewal failure, if any.
//
// stall bounds how long the holder may report no progress before the keeper gives
// up on it: the work is cancelled and, deliberately, the lease is left to lapse,
// so the item becomes reclaimable exactly as it would if the process had died.
// That is the containment #383 was missing — a wedged sandbox call leaves the row
// untouched, so renewal succeeds forever and the documented crash recovery never
// fires, because nothing crashed. A stall of zero or less keeps a keeper that
// renews for as long as its holder lives, which is what the brain's turn loop
// wants: its silence is bounded a layer down, by provider.StallGuard on the model
// stream itself.
//
// Progress is reported by the holder (a tool finished, a mount landed), never
// inferred here, because only the holder can tell a long step from a stuck one.
// Detection costs up to one tick on top of the budget, since both live on the
// same ticker — and the tick is the shorter of ttl/3 and the budget itself, so a
// lease much longer than the budget cannot stretch that cost with it. An
// in-flight renewal can delay the next stall check by the remaining lease
// budget plus one bounded read if the renewal times out.
func (q *Queue) KeepLease(ctx context.Context, item *Item, ttl, stall time.Duration) (context.Context, *LeaseKeeper) {
	kctx, cancel := context.WithCancelCause(ctx)
	k := &LeaseKeeper{cancel: cancel, quit: make(chan struct{}), done: make(chan struct{}), start: time.Now(),
		q: q, item: item, ttl: ttl}
	// Renew at a third of the lease. Guard the degenerate case: a sub-3ns TTL
	// (operator misconfiguration — a lease that short is unusable anyway) would
	// otherwise make the interval zero and panic time.NewTicker.
	interval := ttl / 3
	if interval <= 0 {
		interval = ttl
	}
	// The stall check rides this same tick, so a lease far longer than the stall
	// budget would push detection out with it: at a three-hour TTL the tick is an
	// hour, and a wedge that the budget says costs half an hour would cost an hour
	// and a half — during which this consumer, which processes one item at a time,
	// runs nothing else. The two knobs are independently tunable and neither
	// binary can validate a relation the queue is free to change, so the tick
	// takes the shorter of the two instead. Renewing more often than a third of a
	// lease is only extra UPDATEs; detecting a wedge later than the budget says is
	// the defect (#383).
	if stall > 0 && stall < interval {
		interval = stall
	}
	// Start the budget before launching the goroutine so a delayed first tick
	// cannot count scheduler latency as extra lease time.
	k.deadline = time.Now().Add(ttl)
	go func() {
		defer close(k.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-k.quit:
				return
			case <-kctx.Done():
				return
			case <-t.C:
				// Checked before renewing, so a wedged item's lease is never
				// bought another interval it cannot use. Written as
				// elapsed-minus-last rather than last-plus-stall: the left side
				// cannot underflow (last is an elapsed time this keeper stored,
				// so never ahead of now), while the right side would wrap
				// negative — and stall instantly — for a budget near the
				// duration ceiling, which time.ParseDuration accepts.
				if stall > 0 && time.Since(k.start)-time.Duration(k.last.Load()) > stall {
					k.failed = ErrWorkStalled
					k.cancel(ErrWorkStalled)
					return
				}
				if err := k.extend(kctx); err != nil {
					k.failed = err
					k.cancel(nil)
					return
				}
			}
		}
	}()
	return kctx, k
}

func (k *LeaseKeeper) extend(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	// A slow renewal can buffer the next tick. Give each attempt the time
	// left since the last acknowledgment, independent of ticker cadence (#392).
	if time.Until(k.deadline) <= 0 {
		return fmt.Errorf("queue: keep lease %s: %w", k.item.ID, ErrLeaseLost)
	}
	ectx, cancel := context.WithDeadline(ctx, k.deadline)
	err := k.q.Extend(ectx, k.item, k.ttl)
	cancel()
	if err == nil {
		k.deadline = time.Now().Add(k.ttl)
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return k.recoverExtend(ctx)
	}
	return err
}

// The timed-out UPDATE may already have committed. Only the same hand-out's
// advanced, live expiry proves that. A read on a fresh context can also stall,
// so allow at most one renewal interval, capped at a second.
func (k *LeaseKeeper) recoverExtend(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, min(k.ttl/3, time.Second))
	defer cancel()
	item := k.item
	var lease time.Time
	var remaining time.Duration
	// Waiting for a pool connection has already consumed database lease time
	// by the time the statement runs. Start the local timer after acquisition.
	conn, err := k.q.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("queue: recover extend %s: %w", item.ID, err)
	}
	defer conn.Release()
	start := time.Now()
	err = conn.QueryRow(ctx,
		`SELECT lease_expires_at, lease_expires_at - statement_timestamp()
		 FROM work_items WHERE id = $1 AND claim_generation = $3 AND state = $4
		   AND lease_expires_at > $2 AND lease_expires_at > clock_timestamp()`,
		pgx.QueryExecModeExec, item.ID, item.Lease, item.claimGeneration, item.leaseState()).Scan(&lease, &remaining)
	// Allow for time spent receiving the proof. Reading the expiry does not
	// buy a fresh TTL, and the client and database clocks may disagree.
	deadline := start.Add(remaining)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && time.Until(deadline) <= 0) {
		err = ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("queue: recover extend %s: %w", item.ID, err)
	}
	item.Lease = lease
	k.deadline = deadline
	return nil
}

// Renew proves, right now, that the item is still this holder's, by renewing
// its lease for a whole TTL in one statement that succeeds only while the item
// is active, its lease unexpired and still the value this keeper holds. A
// cancelled item (a user.interrupt's queue.CancelSession), a reclaimed one and
// a lapsed one all fail it with ErrLeaseLost. It is the proof a holder takes
// right before an action it cannot take back — a billed model call — and it
// leaves that action a full lease. The instant between its statement and the
// action stays open, as it must between any check and any act; what closes
// that one is the settling commit's own lease proof, which rejects a stale
// holder's output whatever it did in between. It goes through the keeper,
// under the lock the keeper's own renewals take, because both write the
// item's lease.
func (k *LeaseKeeper) Renew(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.q.extend(ctx, k.item, k.ttl, true); err != nil {
		return err
	}
	k.deadline = time.Now().Add(k.ttl)
	return nil
}

// AssertLive pins a running claim for a partial result commit. Serialize
// the lease comparison with heartbeat updates and bound any lock wait by
// the current renewal deadline. The caller commits before doing more I/O.
func (k *LeaseKeeper) AssertLive(ctx context.Context, tx pgx.Tx) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	ctx, cancel := context.WithDeadline(ctx, k.deadline)
	defer cancel()
	if err := k.q.Assert(ctx, tx, k.item); err != nil {
		return err
	}
	return CheckDispatchLease(ctx, tx, k.item.ID)
}

// Progress reports that the work has moved: another tool answered, another mount
// landed. It is what keeps a long but healthy item alive, so it belongs at the
// steps a wedge would stop — never on a timer, which would report progress a
// wedged holder is not making. Safe from any goroutine. A keeper started with no
// stall budget ignores what it records, but the store still happens, so a caller
// that reports on a hot path pays for it whether or not anything reads it.
func (k *LeaseKeeper) Progress() { k.last.Store(int64(time.Since(k.start))) }

// Close stops the keeper and reports the first extension failure. The goroutine
// has exited when Close returns, so the item's lease value is stable again for
// the settling append to use as its ownership proof.
func (k *LeaseKeeper) Close() error {
	close(k.quit)
	<-k.done
	k.cancel(nil)
	return k.failed
}
