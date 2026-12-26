package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

func TestBackendCommand(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	sid, _ := pgtest.NewSession(t, pool, "cloud")
	token := gatetoken.Mint()
	if err := gatetoken.Ensure(ctx, pool, sid.String(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO executor_backend(backend_id) VALUES ('k8s:old:uid')`); err != nil {
		t.Fatal(err)
	}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected Docker mutation: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/networks/bridge":
			fmt.Fprintf(w, `{"Id":%q,"Name":"bridge","Driver":"bridge"}`, strings.Repeat("a", 64))
		case "/info":
			fmt.Fprint(w, `{"ID":"new"}`)
		case "/containers/json":
			fmt.Fprint(w, `[]`)
		case "/volumes":
			fmt.Fprint(w, `{"Volumes":[]}`)
		default:
			t.Errorf("unexpected endpoint: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer engine.Close()
	t.Setenv("DATABASE_URL", pool.Config().ConnString())
	t.Setenv("SANDBOX_BACKEND", "docker")
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(engine.URL, "http://"))
	t.Setenv("SANDBOX_DOCKER_GATE_NETWORK", "bridge")
	t.Setenv("SANDBOX_DOCKER_GATE_NETWORK_ID", "")
	t.Setenv("SANDBOX_DOCKER_GATE_REQUIRE_MEMBER", "")
	t.Setenv("SANDBOX_STALL_TIMEOUT", "")
	t.Setenv("DATABASE_HELM_RELEASE", "")
	t.Setenv("DATABASE_HELM_SHARED_ID", "")
	status := "backend status"
	change := "backend switch --from k8s:old:uid --to docker:new"
	call := func(args, want, refusal string) {
		t.Helper()
		var out bytes.Buffer
		err := backendCommand(ctx, strings.Fields(args), &out)
		if (err == nil) != (refusal == "") || err != nil && !strings.Contains(err.Error(), refusal) || out.String() != want {
			t.Fatalf("%s returned %q, %v", args, out.String(), err)
		}
	}
	check := func(want string) {
		t.Helper()
		if got, err := gatetoken.Authenticate(ctx, pool, token); err != nil || got != want {
			t.Fatalf("gate session %q, want %q: %v", got, want, err)
		}
	}
	call(status, "current=k8s:old:uid\ntarget=docker:new\n", "")
	t.Setenv("DATABASE_HELM_RELEASE", "ns/app")
	call(change, "", "no binding")
	// A normal migration establishes ownership. Neither command may
	// establish it or opt the release into sharing.
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_HELM_RELEASE", "other/app")
	call(status, "", "bound to Helm release")
	call(change, "", "bound to Helm release")
	t.Setenv("DATABASE_HELM_RELEASE", "ns/app")
	t.Setenv("DATABASE_HELM_SHARED_ID", "not-yet-enabled")
	call(change, "", "not configured for shared")
	t.Setenv("DATABASE_HELM_SHARED_ID", "")
	check(sid.String())
	call(change, "current=docker:new\nrevoked_cloud_gate_tokens=1\n", "")
	check("")
	call(status, "current=docker:new\ntarget=docker:new\n", "")
	call(change, "", "--from")
}
