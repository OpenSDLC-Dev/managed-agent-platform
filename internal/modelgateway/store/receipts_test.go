package store_test

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Drop the database response after it arrives. PostgreSQL has already
// committed, but the gateway cannot tell whether it did.
type spendCommitFault struct {
	left    atomic.Int32
	armed   atomic.Bool
	dropped atomic.Bool
}

func (d *spendCommitFault) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(q.SQL, "commit") && d.left.Add(-1) == 0 {
		d.armed.Store(true)
	}
	return ctx
}

func (*spendCommitFault) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type spendReplyConn struct {
	net.Conn
	fault *spendCommitFault
}

func (c *spendReplyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.fault.armed.Swap(false) {
		c.fault.dropped.Store(true)
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestMonthlySpendLostCommitReply(t *testing.T) {
	for _, tc := range []struct {
		name    string
		commit  int32
		pending int
		amount  string
	}{{"receipt", 1, 1, "0"}, {"ledger", 2, 0, "0.01"}} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			p := mkProvider(t, s, both())
			dep, err := s.CreateDeployment(ctx, store.Deployment{ProviderID: p.ID, UpstreamModel: "m", Kind: store.KindChat, Enabled: true, PriceCurrency: "CNY",
				Prices: store.Prices{Input: price(2000), Output: price(0), CacheRead: price(0), CacheWrite: price(0)}})
			if err != nil {
				t.Fatal(err)
			}
			var fault spendCommitFault
			fault.left.Store(tc.commit)
			cfg := db.Config()
			cfg.ConnConfig.Tracer = &fault
			dial := cfg.ConnConfig.DialFunc
			cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dial(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return &spendReplyConn{c, &fault}, nil
			}
			client, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			// An empty alias avoids an independent model-window commit.
			_, err = store.New(client).RecordUsage(ctx, usage("meter", "", dep.ID, &store.Tokens{Input: 5}))
			client.Close()
			if !fault.dropped.Load() || err == nil {
				t.Errorf("dropped=%t, error=%v", fault.dropped.Load(), err)
			}
			check := func(want int, amount string) {
				t.Helper()
				var pending, posted int
				if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM modelgateway.pending_usage),
					(SELECT count(*) FROM modelgateway.usage)`).Scan(&pending, &posted); err != nil {
					t.Fatal(err)
				}
				v, err := s.SpendLimit(ctx, "default")
				if err != nil || pending != want || posted != 1-want || v.SettledCNY != amount {
					t.Errorf("pending=%d, posted=%d, spend=%+v, err=%v", pending, posted, v, err)
				}
			}
			check(tc.pending, tc.amount)
			for range 2 {
				if err := s.SettlePendingUsage(ctx, "default"); err != nil {
					t.Fatal(err)
				}
			}
			check(0, "0.01")
		})
	}
}

// Without a cap, regular maintenance can still recover an interrupted
// charge even when the organization never sends another request.
func TestMonthlySpendIdleRecovery(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	p := mkProvider(t, s, both())
	dep, err := s.CreateDeployment(ctx, store.Deployment{ProviderID: p.ID, UpstreamModel: "m", Kind: store.KindChat, Enabled: true, PriceCurrency: "CNY",
		Prices: store.Prices{Input: price(2000), Output: price(0), CacheRead: price(0), CacheWrite: price(0)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE modelgateway.usage ADD CONSTRAINT reject_usage CHECK(false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordUsage(ctx, usage("key", "meter", dep.ID, &store.Tokens{Input: 5})); err == nil {
		t.Fatal("failed ledger write reported success")
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE modelgateway.usage DROP CONSTRAINT reject_usage`); err != nil {
		t.Fatal(err)
	}
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); s.RunRetention(run, time.Hour, 24*time.Hour) }()
	defer func() { cancel(); <-done }()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		v, err := s.SpendLimit(run, "default")
		if err != nil {
			t.Fatal(err)
		}
		if v.SettledCNY == "0.01" && v.LimitMinor == nil {
			return
		}
		select {
		case <-run.Done():
			t.Fatalf("idle settlement: %+v", v)
		case <-tick.C:
		}
	}
}

// Repeated request IDs need distinct receipts. Concurrent recoveries from
// another workspace must keep the original price and UTC completion month.
func TestMonthlySpendPendingUsage(t *testing.T) {
	s, pool := newStore(t)
	ctx := t.Context()
	p := mkProvider(t, s, both())
	dep, err := s.CreateDeployment(ctx, store.Deployment{ProviderID: p.ID, UpstreamModel: "m", Kind: store.KindChat, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workspaces(id,public_id,name) VALUES('sibling','wrkspc_00000000000000000000000002','Sibling')`)
	exec(`UPDATE modelgateway.deployments SET price_currency='CNY',price_input=10000.000000000000001,
		price_cache_read=0,price_cache_write=0,price_output=0 WHERE id=$1`, dep.ID)
	exec(`ALTER TABLE modelgateway.usage_daily ADD CONSTRAINT reject_daily CHECK(false) NOT VALID`)
	u := usage("meter", "meter", dep.ID, &store.Tokens{Input: 1, Output: 2})
	u.PrincipalID, u.SessionID, u.TTFT = "principal_1", "sesn_1", 555*time.Microsecond
	for range 2 {
		if _, err := s.RecordUsage(ctx, u); err == nil {
			t.Fatal("failed daily rollup reported success")
		}
	}
	if err := s.SettlePendingUsage(ctx, "unknown"); err != nil {
		t.Fatalf("an unrelated workspace could reach pending charges: %v", err)
	}
	if err := s.SettlePendingUsage(ctx, "sibling"); err == nil {
		t.Fatal("recovery succeeded while the write fault was active")
	}
	var ok bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM modelgateway.pending_usage)=2
		AND NOT EXISTS (SELECT FROM modelgateway.usage)
		AND NOT EXISTS (SELECT FROM modelgateway.usage_actor_daily)
		AND NOT EXISTS (SELECT FROM modelgateway.monthly_spend)`).Scan(&ok); err != nil || !ok {
		t.Fatalf("pending usage missing or partly posted: %v", err)
	}
	exec(`ALTER TABLE modelgateway.usage_daily DROP CONSTRAINT reject_daily`)
	exec(`UPDATE modelgateway.pending_usage SET created_at='2025-12-31 23:59:59.999999+00'`)
	if err := s.DeleteDeployment(ctx, dep.ID); err != nil {
		t.Fatal(err)
	}
	const callers = 6
	start := make(chan struct{})
	results := make(chan error, callers)
	for range callers {
		go func() {
			<-start
			results <- s.SettlePendingUsage(ctx, "sibling")
		}()
	}
	close(start)
	for range callers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM modelgateway.pending_usage)
		AND (SELECT count(*) FROM modelgateway.usage WHERE workspace_id='default' AND request_id='req_1'
			AND principal_id='principal_1' AND session_id='sesn_1' AND ttft_us=555 AND cost_currency='CNY'
			AND created_at='2025-12-31 23:59:59.999999+00')=2
		AND (SELECT principal_id='principal_1' AND requests=2 AND day='2025-12-31'
			AND cost=0.020000000000000000002 FROM modelgateway.usage_actor_daily)
		AND (SELECT requests=2 AND day='2025-12-31' AND cost=0.020000000000000000002 FROM modelgateway.usage_daily)
		AND (SELECT month_start='2025-12-01' AND cost_cny=0.020000000000000000002 FROM modelgateway.monthly_spend)
		AND (SELECT sum(input_tokens)=2 AND sum(output_tokens)=4 FROM modelgateway.model_rate_windows)`).Scan(&ok); err != nil || !ok {
		t.Fatalf("recovery changed the time, price, charge count or model windows: %v", err)
	}
}
