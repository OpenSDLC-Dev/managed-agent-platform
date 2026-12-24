package modelgateway_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

func TestLeaseExpiresWhileWaitingForSessionBillingLock(t *testing.T) {
	e := newEnv(t)
	_, item := e.delegated("principal_pgtest")
	dep := e.deployment(e.provider("http://localhost"), "billing")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lock, err := e.pool.Begin(ctx)
	e.must(err)
	defer lock.Rollback(ctx)
	_, err = lock.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, item.SessionID)
	e.must(err)
	type result struct {
		allowed bool
		err     error
	}
	finished := make(chan result, 1)
	go func() {
		quote, err := e.s.AdmitSessionAttempt(ctx, store.SessionCall{Workspace: "default", Session: item.SessionID.String(), Work: item.ID.String(), Generation: item.InferenceGeneration}, "waiting", dep.ID, false)
		finished <- result{quote != nil, err}
	}()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		var waiting bool
		e.must(e.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)))`, lock.Conn().PgConn().PID()).Scan(&waiting))
		if waiting {
			break
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			t.Fatal("request did not block on the session lock")
		}
	}
	_, err = lock.Exec(ctx, `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, item.ID)
	e.must(err)
	e.must(lock.Commit(ctx))
	res := <-finished
	if res.err != nil || res.allowed {
		t.Fatalf("expired admission = %t %v", res.allowed, res.err)
	}
	var quotes int
	e.must(e.pool.QueryRow(ctx, `SELECT count(*) FROM session_cost_entries WHERE session_id=$1`, item.SessionID).Scan(&quotes))
	if quotes != 0 {
		t.Fatalf("expired lease left %d quotes", quotes)
	}
}

func TestIncompleteUpstreamUsageBlocksBudgetWhileExplicitZeroIsFree(t *testing.T) {
	for _, tc := range []struct {
		name, usage        string
		unknown, truncated bool
	}{{"missing_output", `{"input_tokens":0}`, true, false}, {"explicit_zero", `{"input_tokens":0,"output_tokens":0}`, false, false}, {"broken_stream", `{"input_tokens":0,"output_tokens":1}`, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			up := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ fakeCall) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_one\",\"model\":\"meter\",\"usage\":%s}}\n\n", tc.usage)
				if tc.truncated {
					fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"partial output\"}}\n\n")
					return
				}
				fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"answer\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			})
			p := e.provider(up.URL)
			e.credential(p, "sk-meter", 1)
			dep := e.deployment(p, "meter")
			e.alias("meter", target(dep, 0))
			_, err := e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_currency='CNY',price_input=1,price_output=1,price_cache_read=0,price_cache_write=0 WHERE id=$1`, dep.ID)
			e.must(err)
			q, it := e.delegated("principal_pgtest")
			_, err = e.pool.Exec(e.ctx, `UPDATE sessions SET budget_minor='1' WHERE id=$1`, it.SessionID)
			e.must(err)
			e.start()
			res, b := e.do("POST", "/v1/messages", `{"model":"meter","messages":[],"max_tokens":9,"stream":true}`, map[string]string{"x-api-key": it.InferenceToken})
			terminal := "event: message_stop"
			if tc.truncated {
				terminal = "event: error"
			}
			if res.StatusCode != 200 || !strings.Contains(string(b), terminal) {
				t.Fatalf("stream = %d %s", res.StatusCode, b)
			}
			var unknown bool
			e.must(e.pool.QueryRow(e.ctx, `SELECT unknown_count>0 FROM session_cost_totals WHERE session_id=$1 AND scope_thread=''`, it.SessionID).Scan(&unknown))
			if unknown != tc.unknown {
				t.Fatalf("partial observation marked unknown=%t, want %t", unknown, tc.unknown)
			}
			e.must(q.Complete(e.ctx, e.pool, it))
			_, err = q.Enqueue(e.ctx, e.pool, it.EnvironmentID, it.SessionID, queue.ModelTurn)
			e.must(err)
			next, err := q.Claim(e.ctx, queue.ModelTurn, time.Minute)
			e.must(err)
			if next == nil {
				t.Fatal("missing next claim")
			}
			res, _ = e.do("POST", "/v1/messages", `{"model":"meter","messages":[],"max_tokens":9,"stream":true}`, map[string]string{"x-api-key": next.InferenceToken})
			wantCode, wantCalls := 200, 2
			if tc.unknown {
				wantCode, wantCalls = 400, 1
			}
			if res.StatusCode != wantCode || len(up.recorded()) != wantCalls {
				t.Fatalf("subsequent inference = %d, calls=%d", res.StatusCode, len(up.recorded()))
			}
		})
	}
}

func TestTwoAdmittedThreadsFinishAcrossTheSharedBudget(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	up := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
		select {
		case arrived <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		writeBody(w, 200, `{"id":"msg_a","type":"message","role":"assistant","model":"meter","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10000,"output_tokens":0}}`)
	})
	p := e.provider(up.URL)
	e.credential(p, "sk-twin", 1)
	dep := e.deployment(p, "meter")
	e.alias("meter", target(dep, 0))
	_, err := e.pool.Exec(ctx, `UPDATE modelgateway.deployments SET price_currency='CNY',price_input=1,price_output=1,price_cache_read=0,price_cache_write=0 WHERE id=$1`, dep.ID)
	e.must(err)
	q, first := e.delegated("principal_pgtest")
	_, err = e.pool.Exec(ctx, `UPDATE sessions SET budget_minor='1' WHERE id=$1`, first.SessionID)
	e.must(err)
	child := domain.NewID(domain.PrefixSessionThread)
	_, err = e.pool.Exec(ctx, `INSERT INTO session_threads(id,session_id,parent_thread_id,agent,agent_name,status) SELECT $1,id,$3,resolved_agent,'worker','running' FROM sessions WHERE id=$2`, child, first.SessionID, domain.PrimaryThreadID(first.SessionID))
	e.must(err)
	_, err = q.EnqueueThread(ctx, e.pool, first.EnvironmentID, first.SessionID, child, queue.ModelTurn)
	e.must(err)
	second, err := q.Claim(ctx, queue.ModelTurn, time.Minute)
	e.must(err)
	if second == nil {
		t.Fatal("missing child claim")
	}
	e.start()
	status := make(chan int, 2)
	for _, it := range []*queue.Item{first, second} {
		go func() {
			res, _ := e.do("POST", "/v1/messages", `{"model":"meter","messages":[],"max_tokens":9}`, map[string]string{"x-api-key": it.InferenceToken})
			status <- res.StatusCode
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("both threads must reach upstream before settlement")
		}
	}
	close(release)
	for range 2 {
		select {
		case code := <-status:
			if code != 200 {
				t.Fatalf("admitted call = %d", code)
			}
		case <-ctx.Done():
			t.Fatal("calls did not settle")
		}
	}
	var cents string
	e.must(e.pool.QueryRow(ctx, `SELECT usage#>>'{list_cost,amount}' FROM sessions WHERE id=$1`, first.SessionID).Scan(&cents))
	if cents != "2" {
		t.Fatalf("sum of two in-flight calls = %s, want 2 cents", cents)
	}
	e.must(q.Complete(ctx, e.pool, first))
	_, err = q.Enqueue(ctx, e.pool, first.EnvironmentID, first.SessionID, queue.ModelTurn)
	e.must(err)
	next, err := q.Claim(ctx, queue.ModelTurn, time.Minute)
	e.must(err)
	if next == nil {
		t.Fatal("missing fresh claim after sibling settlement")
	}
	res, _ := e.do("POST", "/v1/messages", `{"model":"meter","messages":[],"max_tokens":9}`, map[string]string{"x-api-key": next.InferenceToken})
	if res.StatusCode != 400 || len(up.recorded()) != 2 {
		t.Fatalf("next admission = %d, %d upstream calls", res.StatusCode, len(up.recorded()))
	}
}

func TestSessionBudgetRefusalSettlesOnlyAdmittedAttempts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		attempts     int
		storageFault bool
	}{
		{"before_first_attempt", 0, false},
		{"after_overload", 1, false},
		{"after_two_overloads", 2, false},
		{"failed_first_quote", 0, true},
		{"failed_fallback_quote", 1, true},
		{"failed_third_quote", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			models := []string{"primary", "secondary", "last"}
			lastAdmitted := ""
			if tc.attempts > 0 {
				lastAdmitted = models[tc.attempts-1]
			}
			refuse := func(ctx context.Context, model string) {
				if tc.storageFault {
					// Fail the next quote without invalidating a previous quote.
					// Settlement can still mark that existing entry as settled.
					if _, err := e.pool.Exec(ctx, `ALTER TABLE session_cost_entries
            ADD CONSTRAINT fail_quote CHECK (kind <> 'model' OR settled) NOT VALID`); err != nil {
						t.Errorf("install quote failure: %v", err)
					}
					return
				}
				if tag, err := e.pool.Exec(ctx, `UPDATE modelgateway.deployments SET price_input=NULL WHERE upstream_model=$1`, model); err != nil || tag.RowsAffected() != 1 {
					t.Errorf("withdraw %s price: %v %v", model, tag, err)
				}
			}
			up := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
				if c.Model == lastAdmitted {
					refuse(r.Context(), models[tc.attempts])
				}
				writeBody(w, 529, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
			})
			p := e.provider(up.URL)
			e.credential(p, "sk-fallback", 1)
			price := func(d *store.Deployment) {
				d.PriceCurrency = "CNY"
				d.Prices = store.Prices{Input: priced(1), Output: priced(1), CacheRead: priced(0), CacheWrite: priced(0)}
			}
			var targets []store.Target
			for i, model := range models {
				targets = append(targets, target(e.deployment(p, model, price), i))
			}
			e.alias("meter", targets...)
			q, it := e.delegated("principal_pgtest")
			_, err := e.pool.Exec(e.ctx, `UPDATE sessions SET budget_minor='100' WHERE id=$1`, it.SessionID)
			e.must(err)
			status, errType := http.StatusBadRequest, "invalid_request_error"
			if tc.storageFault {
				limit := int64(100)
				_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
				e.must(err)
				status, errType = http.StatusInternalServerError, "api_error"
			}
			e.start()
			if tc.attempts == 0 {
				refuse(e.ctx, models[0])
			}
			res, raw := e.do("POST", "/v1/messages", `{"model":"meter","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`, map[string]string{"x-api-key": it.InferenceToken})
			if res.StatusCode != status || len(up.recorded()) != tc.attempts || strings.Contains(string(raw), "fail_quote") {
				t.Fatalf("status %d, attempts %d, response %s", res.StatusCode, len(up.recorded()), raw)
			}
			for i, call := range up.recorded() {
				if call.Model != models[i] {
					t.Errorf("attempt %d used %q, want %q", i+1, call.Model, models[i])
				}
			}
			rows := e.ledger()
			if len(rows) != 1 {
				t.Fatalf("gateway recorded %d requests", len(rows))
			}
			u := rows[0]
			if u.RequestID != res.Header.Get("request-id") || u.SessionID != it.SessionID.String() ||
				u.Status != res.StatusCode || u.ErrorType != errType || u.Tokens != nil || u.Cost != nil {
				t.Errorf("gateway recorded the wrong refusal: %+v", u)
			}
			days, _, err := e.s.ListDailyUsage(e.ctx, store.UsageFilter{PrincipalID: "principal_pgtest"}, u.CreatedAt, u.CreatedAt, 10)
			e.must(err)
			if len(days) != 1 || days[0].Requests != 1 || days[0].Errors != 1 {
				t.Errorf("daily usage = %+v, want one failed request", days)
			}
			e.must(q.Complete(e.ctx, e.pool, it))

			// Each 529 omitted usage. The request has at most one receipt,
			// priced at the last deployment that actually received it.
			var entries, settled, unknown int
			var orphan, unpriced bool
			e.must(e.pool.QueryRow(e.ctx, `SELECT count(*), count(*) FILTER (
        WHERE settled AND rates->>'model'=$2 AND quantities IS NULL AND units IS NULL)
        FROM session_cost_entries WHERE session_id=$1 AND kind='model'`, it.SessionID, lastAdmitted).Scan(&entries, &settled))
			e.must(e.pool.QueryRow(e.ctx, `SELECT budget_price_unknown, session_cost_has_orphan(id,''),
        COALESCE((SELECT unknown_count FROM session_cost_totals WHERE session_id=$1 AND scope_thread=''),0)
        FROM sessions WHERE id=$1`, it.SessionID).Scan(&unpriced, &orphan, &unknown))
			// A missing price before any attempt pauses the thread without
			// making its budget permanently unpriceable.
			wantUnpriced := !tc.storageFault && tc.attempts > 0
			want := min(tc.attempts, 1)
			if entries != want || settled != want || unknown != want || orphan || unpriced != wantUnpriced {
				t.Errorf("attempts=%d entries=%d settled=%d unknown=%d orphan=%t unpriced=%t", tc.attempts, entries, settled, unknown, orphan, unpriced)
			}
		})
	}
}
