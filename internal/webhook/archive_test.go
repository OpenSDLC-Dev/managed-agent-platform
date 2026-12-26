package webhook

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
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

func TestWebhookArchive(t *testing.T) {
	for _, when := range []string{"queued", "signing key", "TLS handshake", "request sent"} {
		t.Run(when, func(t *testing.T) {
			f := setup(t)
			f.exec(`INSERT INTO workspaces(id,public_id,name) VALUES('research','wrkspc_00000000000000000000000002','Research')`)
			f.subscribe("one", "research")
			f.exec(`INSERT INTO webhook_deliveries(endpoint_id,event_id,session_id,created_at)
				VALUES('one','whe_one','sesn_one',clock_timestamp())`)
			var calls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if when == "request sent" {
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
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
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
			f.step(when != "queued")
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
