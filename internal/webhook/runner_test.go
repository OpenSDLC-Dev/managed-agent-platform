package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/local"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

type fixture struct {
	runner
	t       *testing.T
	session domain.ID
	secret  string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	db := pgtest.NewPool(t)
	id, _ := pgtest.NewSession(t, db, "cloud")
	cipher, err := local.New(local.Config{KeyID: "test", Key: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	var raw [32]byte
	rand.Read(raw[:])
	return &fixture{runner: runner{pool: db, cipher: cipher, now: time.Now}, t: t, session: id, secret: "whsec_" + base64.StdEncoding.EncodeToString(raw[:])}
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) subscribe(id, space string) {
	f.t.Helper()
	sealed, kid, err := f.cipher.Encrypt(f.t.Context(), []byte(f.secret))
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO webhook_endpoints(id,workspace_id,url,name,description,signing_secret,key_id)
        VALUES($1,$2,'https://example.com/notify?test=1','Evaluation','',$3,$4)`, id, space, sealed, kid)
}

func (f *fixture) emit(status string) domain.Event {
	f.t.Helper()
	evs, err := events.NewLog(f.pool).Append(f.t.Context(), f.session, []events.NewEvent{
		{Type: domain.EventSpanOutcomeEvalEnd, Payload: json.RawMessage(`{"result":{"type":"` + status + `"},"private":"transcript text"}`)},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs[0]
}

func (f *fixture) count(want int) {
	f.t.Helper()
	var got int
	if err := f.pool.QueryRow(f.t.Context(), `SELECT count(*) FROM webhook_deliveries`).Scan(&got); err != nil || got != want {
		f.t.Fatalf("queued %d, want %d: %v", got, want, err)
	}
}

func (f *fixture) step(want bool) {
	f.t.Helper()
	if ok, err := f.runner.step(f.t.Context()); err != nil || ok != want {
		f.t.Fatalf("step %v, want %v: %v", ok, want, err)
	}
}

func (f *fixture) ready() {
	f.exec(`UPDATE webhook_deliveries SET ready_at=clock_timestamp()`)
}

func TestOutcomeSubscriptionsAtCommit(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	f.emit("max_iterations_reached")
	f.subscribe("one", "default")
	f.subscribe("two", "default")
	f.exec(`INSERT INTO workspaces(id,public_id,name) VALUES('research','wrkspc_00000000000000000000000002','Research')`)
	f.subscribe("other", "research")
	f.count(0)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = events.NewLog(f.pool).AppendInTx(ctx, tx, f.session, []events.NewEvent{{Type: domain.EventSpanOutcomeEvalEnd, Payload: json.RawMessage(`{}`)}}, events.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM webhook_deliveries`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("same transaction: %d %v", n, err)
	}
	f.count(0)
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	f.count(0)
	if _, err = events.NewLog(f.pool).Append(ctx, f.session, []events.NewEvent{{Type: domain.EventSpanOutcomeEvalStart, Payload: json.RawMessage(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	f.count(0)
	for _, status := range []string{"needs_revision", "interrupted", "max_iterations_reached"} {
		f.emit(status)
	}
	f.count(6)
	var correct bool
	if err = f.pool.QueryRow(ctx, `SELECT count(DISTINCT event_id)=3 AND bool_and(endpoint_id IN ('one','two'))
       AND bool_and(session_id=$1) FROM webhook_deliveries`, f.session).Scan(&correct); err != nil || !correct {
		t.Fatalf("wrong event fanout: %v", err)
	}
	f.exec(`UPDATE webhook_endpoints SET state='disabled' WHERE id='one'`)
	f.count(3)
	f.emit("interrupted")
	f.count(4)
	f.exec(`UPDATE webhook_endpoints SET state='enabled' WHERE id='one'`)
	f.count(4)
	f.exec(`DELETE FROM webhook_endpoints WHERE id='two'`)
	f.count(0)
}

func TestSignedOutcomeRetry(t *testing.T) {
	f := setup(t)
	f.subscribe("one", "default")
	event := f.emit("max_iterations_reached")
	type receipt struct {
		header http.Header
		body   []byte
	}
	receipts := make(chan receipt, 4)
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.RequestURI != "/notify?test=1" || r.Host != "example.com" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("User-Agent") != "Claude-Platform" {
			t.Errorf("wrong request: %v", err)
		}
		receipts <- receipt{r.Header.Clone(), body}
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(200)
		}
	}))
	defer srv.Close()
	tr := transport()
	if tr.Proxy != nil || !tr.DisableKeepAlives {
		t.Fatal("delivery must resolve each attempt without a proxy")
	}
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "example.com:443" {
			t.Errorf("target %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	f.transport = tr
	signed := time.Now().Add(-32 * time.Second)
	f.now = func() time.Time { return signed }
	f.step(true)
	f.count(1)
	f.step(false)
	f.ready()
	signed = signed.Add(32 * time.Second)
	f.step(true)
	f.count(0)
	f.step(false)
	if calls.Load() != 2 {
		t.Fatalf("%d calls", calls.Load())
	}
	first, second := <-receipts, <-receipts
	if !bytes.Equal(first.body, second.body) || first.header.Get("webhook-id") != second.header.Get("webhook-id") ||
		first.header.Get("webhook-signature") == second.header.Get("webhook-signature") ||
		second.header.Get("webhook-timestamp") != strconv.FormatInt(signed.Unix(), 10) {
		t.Fatal("retry must reuse only the event, not the signature or timestamp")
	}
	client := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithWebhookKey(f.secret))
	for _, got := range []receipt{first, second} {
		ev, err := client.Beta.Webhooks.Unwrap(got.body, got.header)
		if err != nil {
			t.Fatal(err)
		}
		data := ev.Data.AsSessionOutcomeEvaluationEnded()
		if !strings.HasPrefix(ev.ID, "whe_") || ev.ID != got.header.Get("webhook-id") || !ev.CreatedAt.Equal(event.CreatedAt) || data.ID != f.session.String() ||
			data.WorkspaceID != workspace.DefaultPublicID || data.OrganizationID != clioauth.OrganizationID || string(data.Type) != OutcomeEnded {
			t.Fatal("SDK decoded a different event")
		}
		var body map[string]any
		if json.Unmarshal(got.body, &body) != nil || body["type"] != "event" || len(body) != 4 || len(body["data"].(map[string]any)) != 4 || bytes.Contains(got.body, []byte("private")) || bytes.Contains(got.body, []byte(f.secret)) {
			t.Fatal("unexpected event data")
		}
		if _, err := client.Beta.Webhooks.Unwrap(append(got.body, ' '), got.header); err == nil {
			t.Fatal("SDK accepted changed payload")
		}
	}
	if _, err := client.Beta.Webhooks.Unwrap(second.body, http.Header{}); err == nil {
		t.Fatal("SDK accepted missing headers")
	}
}
