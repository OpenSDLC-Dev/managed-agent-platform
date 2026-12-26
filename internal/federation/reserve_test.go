package federation

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/jackc/pgx/v5"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

func TestAssertionExpiresDuringClaim(t *testing.T) {
	p := pgtest.NewPool(t)
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	var now time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	a := assertion{from: now.Add(-time.Minute), until: now.Add(time.Second), replay: make([]byte, 32)}
	if err := a.reserve(ctx, tx, "same"); err != nil {
		t.Fatal(err)
	}
	pid := make(chan int32, 1)
	blocked := make(chan error, 1)
	go func() {
		blocked <- pgx.BeginTxFunc(ctx, p, pgx.TxOptions{}, func(other pgx.Tx) error {
			pid <- int32(other.Conn().PgConn().PID())
			return a.reserve(ctx, other, "same")
		})
	}()
	var waiter int32
	select {
	case waiter = <-pid:
	case err := <-blocked:
		t.Fatalf("transaction ended before acquiring lock: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	var seen bool
	for {
		select {
		case err := <-blocked:
			t.Fatalf("claim returned before release: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
		var waiting bool
		err := tx.QueryRow(ctx, `SELECT pg_backend_pid()=ANY(pg_blocking_pids($1::integer)),clock_timestamp()`, waiter).Scan(&waiting, &now)
		if err != nil {
			t.Fatal(err)
		}
		if !now.Before(a.until) {
			if !seen || !waiting {
				t.Fatal("wait did not span assertion expiry")
			}
			break
		}
		seen = seen || waiting
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-blocked; !errors.Is(err, ErrDenied) {
		t.Fatalf("expired grant: %v", err)
	}
	var count int
	if err := p.QueryRow(ctx, `SELECT count(*) FROM federation_assertions`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rows=%d err=%v", count, err)
	}
	t.Log("observed wait, rolled back first claimant, expired waiter did not commit")
}
