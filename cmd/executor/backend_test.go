package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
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

// Run the real binary. The server loop treats context cancellation as a
// clean shutdown, but automation must distinguish that from a committed switch.
func TestBackendSwitchCancellation(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "executor")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build executor: %v\n%s", err, out)
	}
	pool := pgtest.NewPool(t)
	sid, _ := pgtest.NewSession(t, pool, "cloud")
	token := gatetoken.Mint()
	if err := gatetoken.Ensure(t.Context(), pool, sid.String(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO executor_backend(backend_id) VALUES ('docker:old')`); err != nil {
		t.Fatal(err)
	}
	scanning := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/networks/bridge":
			fmt.Fprintf(w, `{"Id":%q,"Name":"bridge","Driver":"bridge"}`, strings.Repeat("b", 64))
		case "/info":
			fmt.Fprint(w, `{"ID":"new"}`)
		case "/containers/json":
			// The transaction has provisionally changed both binding and tokens.
			close(scanning)
			<-r.Context().Done()
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer engine.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "backend", "switch", "--from", "docker:old", "--to", "docker:new")
	cmd.Env = []string{
		"DATABASE_URL=" + pool.Config().ConnString(),
		"SANDBOX_BACKEND=docker", "SANDBOX_DOCKER_GATE_NETWORK=bridge",
		"DOCKER_HOST=tcp://" + strings.TrimPrefix(engine.URL, "http://"),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-scanning:
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("executor exited before the scan: %v, %s", err, stderr.String())
	}
	err := <-done
	id, readErr := executor.CurrentBackend(t.Context(), pool)
	if readErr != nil || id != "docker:old" {
		t.Fatalf("binding after cancellation %q, %v", id, readErr)
	}
	if got, err := gatetoken.Authenticate(t.Context(), pool, token); err != nil || got != sid.String() {
		t.Fatalf("lost gate for %q: %v", got, err)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "backend status") {
		t.Fatalf("interrupted switch: %v, stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}
