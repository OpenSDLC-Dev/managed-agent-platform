package webhook

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const archiveResearch = `UPDATE workspaces SET archived_at=clock_timestamp() WHERE id='research'`

type archiveOnOpen struct {
	secrets.Cipher
	f *fixture
}

func (a archiveOnOpen) Decrypt(ctx context.Context, b []byte, id string) ([]byte, error) {
	a.f.exec(archiveResearch)
	return a.Cipher.Decrypt(ctx, b, id)
}

// Arm the underlying socket only after TLS and the final eligibility query.
type archiveAtDispatch struct {
	f         *fixture
	checked   atomic.Bool
	attempted atomic.Bool
	blocked   atomic.Bool
}

func (a *archiveAtDispatch) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "d.attempts=$5") {
		return context.WithValue(ctx, a, true)
	}
	return ctx
}

func (a *archiveAtDispatch) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryEndData) {
	if ctx.Value(a) != true || q.Err != nil {
		return
	}
	a.checked.Store(true)
}

type archiveConn struct {
	net.Conn
	trace *archiveAtDispatch
}

// Try to commit the archive on a second connection just before the first
// actual socket write. Releasing a lock at request serialization is too early.
func (c *archiveConn) Write(b []byte) (int, error) {
	a := c.trace
	if !a.checked.Load() || !a.attempted.CompareAndSwap(false, true) {
		return c.Conn.Write(b)
	}
	_, err := a.f.pool.Exec(a.f.t.Context(), `WITH target AS (
		SELECT id FROM workspaces WHERE id='research' FOR UPDATE NOWAIT
	) UPDATE workspaces w SET archived_at=clock_timestamp() FROM target WHERE w.id=target.id`)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		a.blocked.Store(true)
	} else if err != nil {
		a.f.t.Error(err)
	}
	return c.Conn.Write(b)
}

func TestWebhookArchive(t *testing.T) {
	for _, when := range []string{"queued", "signing key", "TLS handshake", "dispatch", "request sent"} {
		t.Run(when, func(t *testing.T) {
			f := setup(t)
			f.exec(`INSERT INTO workspaces(id,public_id,name) VALUES('research','wrkspc_00000000000000000000000002','Research')`)
			f.subscribe("one", "research")
			f.exec(`INSERT INTO webhook_deliveries(endpoint_id,event_id,session_id,created_at)
				VALUES('one','whe_one','sesn_one',clock_timestamp())`)
			var calls atomic.Int32
			trace := &archiveAtDispatch{f: f}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if when == "request sent" || trace.blocked.Load() {
					if _, err := f.pool.Exec(r.Context(), archiveResearch); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(503)
			}))
			defer srv.Close()
			tr := transport()
			tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				if err != nil || when != "dispatch" {
					return conn, err
				}
				return &archiveConn{Conn: conn, trace: trace}, nil
			}
			f.transport = tr
			original := f.cipher
			var want int32
			switch when {
			case "queued":
				f.exec(archiveResearch)
			case "signing key":
				f.cipher = archiveOnOpen{f.cipher, f}
			case "TLS handshake":
				tr.TLSClientConfig.VerifyConnection = func(tls.ConnectionState) error {
					_, err := f.pool.Exec(t.Context(), archiveResearch)
					return err
				}
			case "request sent":
				want = 1
			}
			if when == "dispatch" {
				config := f.pool.Config()
				config.ConnConfig.Tracer = trace
				pool, err := pgxpool.NewWithConfig(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				r := f.runner
				r.pool = pool
				if ok, err := r.step(t.Context()); !ok || err != nil {
					t.Fatalf("dispatch: %v %v", ok, err)
				}
				if !trace.attempted.Load() {
					t.Fatal("missed first application write")
				}
				if trace.blocked.Load() {
					want = 1
				}
			} else {
				f.step(when != "queued")
			}
			if got := calls.Load(); got != want {
				t.Errorf("POSTs=%d want %d", got, want)
			}
			f.count(0)
			f.step(false)
			f.checkEndpoint("disabled", "workspace archived", false)
			f.cipher = original
			f.subscribe("two", "default")
			f.emit("needs_revision")
			f.count(1)
			f.reply(204)
			f.step(true)
			f.count(0)
		})
	}
}
