package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockerhost"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
)

// fakeDaemon serves a scripted Docker API so the provider's error and race
// paths — a missing image, a lost create race, a daemon that refuses — can be
// exercised deterministically, where the real-daemon contract suite cannot.
func fakeDaemon(t *testing.T, handler http.HandlerFunc) *Provider {
	t.Helper()
	return startupEndsFakeDaemon(t, handler)
}

// startupEndsFakeDaemon serves handler as the daemon. The start of a framed
// platform script (sandbox.ExecStatus) is answered with what the handler
// writes inside the script's frame, as a real run prints what it printed: the
// handler writes the script's output, not the frame's lines. One the handler
// framed itself (framedOutput) passes as it is, and so does a start the
// handler refuses. A script whose frame carries one of the ended labels is
// answered with what the handler writes as it is, unframed: a shell the
// image's startup ended before the script began (#942).
func startupEndsFakeDaemon(t *testing.T, handler http.HandlerFunc, ended ...string) *Provider {
	t.Helper()
	var mu sync.Mutex
	var last sandbox.Frame
	var lastFramed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var cfg execConfig
			_ = json.Unmarshal(body, &cfg)
			mu.Lock()
			last, lastFramed = execFrame(cfg.Cmd)
			for _, label := range ended {
				lastFramed = lastFramed && !frameLabelled(last, label)
			}
			mu.Unlock()
			handler(w, r)
		case strings.HasPrefix(r.URL.Path, "/exec/") && strings.HasSuffix(r.URL.Path, "/start"):
			mu.Lock()
			f, framed := last, lastFramed
			mu.Unlock()
			if !framed {
				handler(w, r)
				return
			}
			rec := &startRecorder{header: w.Header()}
			handler(rec, r)
			if rec.status != 0 {
				w.WriteHeader(rec.status)
			}
			if rec.status != 0 && rec.status != http.StatusOK {
				w.Write(rec.body.Bytes())
				return
			}
			stdout, stderr, _, err := demux(bytes.NewReader(rec.body.Bytes()), sandbox.MaxOutputBytes)
			if err != nil {
				t.Errorf("the handler's answer to a framed script is no attach stream: %v", err)
			}
			if f.Began(string(stdout)) {
				w.Write(rec.body.Bytes())
				return
			}
			res := sandboxtest.Framed(f, sandbox.ExecResult{Stdout: string(stdout), Stderr: string(stderr)})
			w.Write(append(frame(streamStdout, res.Stdout), frame(streamStderr, res.Stderr)...))
		default:
			handler(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p, err := New(Config{Host: "tcp://" + strings.TrimPrefix(srv.URL, "http://")})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	return p
}

// frameLabelled says whether f is a frame NewFrame made for label.
func frameLabelled(f sandbox.Frame, label string) bool {
	begin, _ := f.Lines()
	return strings.HasPrefix(begin, "\nmap-"+label+"-begin-")
}

// startRecorder is a ResponseWriter that keeps what a handler answers an
// exec's start with, for the fake to frame.
type startRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *startRecorder) Header() http.Header         { return r.header }
func (r *startRecorder) WriteHeader(status int)      { r.status = status }
func (r *startRecorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *startRecorder) Flush()                      {}

func spec() sandbox.Spec {
	return sandbox.Spec{SessionID: domain.NewID("sesn"), Image: "img:1"}
}

// inspectJSON is what the daemon says about a container this platform created
// for s: the ownership label is what Provision checks before adopting it, and
// the fixed-at-create configuration (network mode, image, workdir) is what the
// adoption's spec check compares (#29).
func inspectJSON(id string, s sandbox.Spec, running bool) string {
	workdir := s.Workdir
	if workdir == "" {
		workdir = sandbox.DefaultWorkdir
	}
	return fmt.Sprintf(`{"Id":%q,"State":{"Running":%t},"Config":{"Labels":{%q:%q},"Image":%q,"WorkingDir":%q},"HostConfig":{"NetworkMode":%q}}`,
		id, running, sessionLabel, string(s.SessionID), s.Image, workdir, networkMode(s.Networking))
}

// fakeExec describes an exec the way a real daemon runs one: the exec's process
// and its output stream have separate lifetimes. A process the command
// backgrounds inherits the stream and holds it open after the command is dead,
// so streamFor may exceed aliveFor — and everything Exec concludes about the
// deadline has to come from the process, never from the stream.
type fakeExec struct {
	aliveFor   time.Duration // how long the exec's own process lives
	streamFor  time.Duration // how long its output stream stays open
	holdStream bool          // ignore streamFor; never close it
	code       int
	stdout     string
	inspects   *int          // optional: counts /exec/{id}/json calls
	topDelay   time.Duration // how long the daemon takes to answer /top
	// killed: the watchdog's mark is on the container's filesystem, as it is
	// after a kill it actually delivered. Absent by default, which is what every
	// command that was never killed by its watchdog looks like.
	killed bool
	// marks counts the reads of that mark, so a test can pin that the round trip
	// is only paid where the answer could still change the verdict.
	marks *int
}

const fakeExecPid = 4242

// wrapperCommand pulls the shell command out of an exec create body.
//
// Every exec this backend makes — a tool call, and equally the mkdir, rename and
// shed the write path runs — goes through Exec and so through the same wrapper,
// whose argv is `/bin/bash -c <wrapper> map-exec <command> <seconds> <state>`.
// The command therefore sits at a fixed index from the front. These tests used to
// read it from the *back*, which was correct only for as long as the wrapper's
// argument count never changed: #390 appended the state path and silently shifted
// every one of them onto the seconds string. Reading from the front is what makes
// the next argument a compile-or-fail question rather than a set of assertions
// that quietly begin describing the wrong thing.
//
// Every exec these fakes read the command of is the platform's own — the write
// path's scripts — so each must carry the platform's script preamble
// (sandbox.Script) or open a frame (sandboxtest.Scripted): what a fake reads
// is the script inside the frame or after the preamble, and a command without
// either fails the test, where stripping it silently would let a platform exec
// that lost it run under an image's errexit unnoticed (#860).
func wrapperCommand(t testing.TB, cmd []string) string {
	cmd = sandboxtest.Launched(cmd)
	const commandArg = 4
	if len(cmd) <= commandArg {
		return ""
	}
	if !sandboxtest.Scripted(cmd[commandArg]) {
		t.Errorf("a platform exec without the script preamble (sandbox.Script): %q", cmd[commandArg])
	}
	if script, _, ok := sandboxtest.Unwrap(cmd[commandArg]); ok {
		return script
	}
	return strings.TrimPrefix(cmd[commandArg], sandbox.ScriptPreamble)
}

// execFrame is the frame a framed platform exec's command carries
// (sandboxtest.Unwrap), and whether it carries one.
func execFrame(cmd []string) (sandbox.Frame, bool) {
	cmd = sandboxtest.Launched(cmd)
	const commandArg = 4
	if len(cmd) <= commandArg {
		return sandbox.Frame{}, false
	}
	_, f, ok := sandboxtest.Unwrap(cmd[commandArg])
	return f, ok
}

// wrapperState pulls the per-exec state path out of the same argv, so a fake
// daemon can hold Exec to the path it actually handed the wrapper rather than
// answering any archive HEAD it happens to receive.
func wrapperState(cmd []string) string {
	cmd = sandboxtest.Launched(cmd)
	const stateArg = 6
	if len(cmd) <= stateArg {
		return ""
	}
	return cmd[stateArg]
}

// execDaemon serves the endpoints Exec uses, with fe's timings.
func execDaemon(t *testing.T, fe fakeExec) *container {
	t.Helper()
	if fe.streamFor == 0 {
		fe.streamFor = fe.aliveFor
	}
	held := make(chan struct{})

	var mu sync.Mutex
	var startedAt time.Time
	// state is the path Exec handed this exec's wrapper, captured at create so the
	// archive HEAD can be held to it. Without that, the fake would answer *any*
	// mark path and the tests would pass an Exec that probed the wrong one.
	var state string
	// ran reports how long the exec has been going, and whether it started.
	ran := func() (time.Duration, bool) {
		mu.Lock()
		defer mu.Unlock()
		if startedAt.IsZero() {
			return 0, false
		}
		return time.Since(startedAt), true
	}

	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			var body execConfig
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode exec create: %v", err)
			}
			mu.Lock()
			state = wrapperState(body.Cmd)
			mu.Unlock()
			io.WriteString(w, `{"Id":"e1"}`)

		case r.URL.Path == "/exec/e1/start":
			mu.Lock()
			startedAt = time.Now()
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			if fe.stdout != "" {
				w.Write(frame(streamStdout, fe.stdout))
			}
			w.(http.Flusher).Flush()
			if fe.holdStream {
				<-held
				return
			}
			time.Sleep(fe.streamFor)

		case r.URL.Path == "/exec/e1/json":
			if fe.inspects != nil {
				*fe.inspects++
			}
			// Running tracks the stream, not the process — the real daemon's
			// quirk, and the reason Exec may not ask it about the deadline.
			elapsed, started := ran()
			running := !started || fe.holdStream || elapsed < fe.streamFor
			fmt.Fprintf(w, `{"Running":%t,"ExitCode":%d,"Pid":%d}`, running, fe.code, fakeExecPid)

		case r.URL.Path == "/containers/abc/archive" && r.Method == http.MethodHead:
			// The watchdog's mark, read out of band. A 404 is the honest answer
			// for every command whose watchdog never fired.
			mu.Lock()
			if fe.marks != nil {
				*fe.marks++
			}
			want := state + ".killed"
			mu.Unlock()
			// Held to the exact path this exec's wrapper was given. Answering any
			// path would let an Exec that probed the wrong one — a stale state, or
			// one missing the suffix — pass every test in this file.
			if got := r.URL.Query().Get("path"); got != want {
				t.Errorf("archive HEAD path = %q, want %q", got, want)
			}
			if !fe.killed {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)

		case strings.HasSuffix(r.URL.Path, "/top"):
			// A loaded daemon: `top` forks `ps` on the host, so the answer can
			// arrive well after the request did — or never, if the caller gives
			// up first.
			if fe.topDelay > 0 {
				select {
				case <-time.After(fe.topDelay):
				case <-r.Context().Done():
					return
				}
			}
			elapsed, started := ran()
			alive := !started || elapsed < fe.aliveFor
			rows := `["1","/sbin/docker-init"]`
			if alive {
				rows += fmt.Sprintf(`,["%d","bash"]`, fakeExecPid)
			}
			fmt.Fprintf(w, `{"Titles":["PID","COMMAND"],"Processes":[%s]}`, rows)

		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	// Registered after fakeDaemon's, so it runs before it: cleanups are LIFO,
	// and the test server will not shut down while a handler is still held.
	t.Cleanup(func() { close(held) })
	return p.attach("abc", "/workspace", "")
}

func TestNewResolvesDaemonAddress(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	p, err := New(Config{Host: "unix:///var/run/docker.sock"})
	if err != nil || p.api.base != "http://docker" {
		t.Errorf("unix: base=%q err=%v", p.api.base, err)
	}
	if p, err := New(Config{Host: "tcp://127.0.0.1:2375"}); err != nil || p.api.base != "http://127.0.0.1:2375" {
		t.Errorf("tcp: base=%q err=%v", p.api.base, err)
	}
	if _, err := New(Config{Host: "ssh://nope"}); err == nil {
		t.Error("unsupported address accepted")
	}

	// An empty Host follows DOCKER_HOST before the well-known socket.
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.1:2375")
	if p, err := New(Config{}); err != nil || p.api.base != "http://10.0.0.1:2375" {
		t.Errorf("DOCKER_HOST ignored: base=%q err=%v", p.api.base, err)
	}
}

// The address a test must hand the `docker` CLI so it cannot follow a `docker
// context` to a different daemon (#627). TestNewResolvesDaemonAddress cannot
// pin the last step: an unset DOCKER_HOST and an explicit unix host both leave
// the client's base at "http://docker", so only the resolved address separates
// them.
func TestDaemonHostFallsBackToTheWellKnownSocket(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.1:2375")
	if got := dockerhost.Resolve("unix:///explicit.sock"); got != "unix:///explicit.sock" {
		t.Errorf("explicit host: %q", got)
	}
	if got := dockerhost.Resolve(""); got != "tcp://10.0.0.1:2375" {
		t.Errorf("DOCKER_HOST: %q", got)
	}
	t.Setenv("DOCKER_HOST", "")
	if got := dockerhost.Resolve(""); got != "unix:///var/run/docker.sock" {
		t.Errorf("fallback: %q", got)
	}
}

func TestProvisionValidatesSpec(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to %s", r.URL.Path)
	})
	if _, err := p.Provision(context.Background(), sandbox.Spec{Image: "img:1"}); err == nil {
		t.Error("provision without a session id accepted")
	}
	if _, err := p.Provision(context.Background(), sandbox.Spec{SessionID: domain.NewID("sesn")}); err == nil {
		t.Error("provision without an image accepted")
	}
}

func TestProvisionReusesRunningContainer(t *testing.T) {
	s := spec()
	var created bool
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, inspectJSON("abc", s, true))
		case r.URL.Path == "/containers/create":
			created = true
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	sb, err := p.Provision(context.Background(), s)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if created {
		t.Error("a running container was re-created")
	}
	if sb.ID() != "abc" {
		t.Errorf("id = %q", sb.ID())
	}
}

func TestProvisionStartsStoppedContainer(t *testing.T) {
	s := spec()
	var started string
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, inspectJSON("abc", s, false))
		case strings.HasSuffix(r.URL.Path, "/start"):
			started = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	if _, err := p.Provision(context.Background(), s); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if started != "/containers/abc/start" {
		t.Errorf("stopped container not started (started=%q)", started)
	}
}

// A foreign container may match the generated name and look like a stale
// Gate pair. Only an owned workspace can trigger checkpoint and migration.
func TestProvisionRefusesAContainerItDoesNotOwn(t *testing.T) {
	for _, tc := range []struct{ name, labels string }{
		{"no labels at all", `{}`},
		{"null labels", `null`},
		{"another session's sandbox", `{"` + sessionLabel + `":"sesn_someone_else"}`},
		{"the label under a different key", `{"session-id":"whatever"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkUnownedContainer(t, tc.labels, false)
		})
	}
}

// The ownership label says the platform created the container for this session;
// it does not say the container was created from the spec this call asks for.
// Networking, image and workdir are fixed at create, so an owned container that
// mismatches any of them is refused — sandbox.ErrSpecMismatch, before it is
// started and with nothing run in it — rather than silently adopted with the
// wrong containment, and it is not removed: replacement is an explicit
// lifecycle the platform does not have (#29). The handler serves only the
// inspect, so any start, create, remove, or exec would fail the test.
func TestProvisionRefusesAdoptingAMismatchedContainer(t *testing.T) {
	for name, change := range map[string]func(*sandbox.Spec){
		"network mode": func(s *sandbox.Spec) { s.Networking = domain.Networking{Type: domain.NetLimited} },
		"image":        func(s *sandbox.Spec) { s.Image = "img:2" },
		"workdir":      func(s *sandbox.Spec) { s.Workdir = "/elsewhere" },
	} {
		t.Run(name, func(t *testing.T) {
			created := spec() // what the existing container was built from
			requested := created
			change(&requested)
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					io.WriteString(w, inspectJSON("abc", created, false))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			if _, err := p.Provision(context.Background(), requested); !errors.Is(err, sandbox.ErrSpecMismatch) {
				t.Fatalf("err = %v, want sandbox.ErrSpecMismatch", err)
			}
		})
	}
}

// The mismatch check must not refuse the container that does match: a limited
// session's own `none` container is adopted, exactly as a default session's
// `bridge` one is (#29).
func TestProvisionAdoptsAMatchingLimitedContainer(t *testing.T) {
	s := spec()
	s.Networking = domain.Networking{Type: domain.NetLimited}
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, inspectJSON("abc", s, true))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	sb, err := p.Provision(context.Background(), s)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if sb.ID() != "abc" {
		t.Errorf("id = %q", sb.ID())
	}
}

// A create conflict alone does not establish ownership. Check the label even
// when the winner appears after a delay.
func TestProvisionRefusesToAdoptAnUnownedRaceWinner(t *testing.T) {
	checkUnownedContainer(t, `{}`, true)
}

// Keep the image, workdir and ordinary network identical to a legitimate
// sandbox. A stale Gate must not change the reason for refusal either.
func checkUnownedContainer(t *testing.T, labels string, afterConflict bool) {
	t.Helper()
	s := spec()
	for _, mode := range []string{networkMode(s.Networking), "container:foreign-gate"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var step int
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				step++
				if afterConflict && step == 2 {
					if r.Method != http.MethodPost || r.URL.Path != "/containers/create" {
						t.Errorf("expected a create, got %s %s", r.Method, r.URL.Path)
					}
					w.WriteHeader(http.StatusConflict)
					io.WriteString(w, `{"message":"Conflict. The container name is already in use"}`)
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != "/containers/"+containerName(s.SessionID)+"/json" {
					t.Errorf("unexpected %s %s for unowned container", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if afterConflict && (step == 1 || step == 3) {
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `{"message":"No such container"}`)
					return
				}
				fmt.Fprintf(w, `{"Id":"squatter","State":{"Running":%t},"Config":{"Labels":%s,"Image":%q,"WorkingDir":%q},
					"HostConfig":{"NetworkMode":%q}}`, afterConflict, labels, s.Image, sandbox.DefaultWorkdir, mode)
			})
			_, err := p.Provision(t.Context(), s)
			if err == nil || errors.Is(err, sandbox.ErrGateShapeMismatch) ||
				!strings.Contains(err.Error(), "not this platform's sandbox") {
				t.Errorf("err = %v, want refusal on ownership alone", err)
			}
		})
	}
}

// The ownership guard holds on the read path too: Export serves the
// checkpoint engine, and a name-squatting container must not leak its
// filesystem into another session's checkpoint. The daemon answers the inspect
// with a foreign label; any archive request after that would be the leak.
func TestExportRefusesAContainerItDoesNotOwn(t *testing.T) {
	var touched []string
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		touched = append(touched, r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, `{"Id":"squatter","State":{"Running":true},"Config":{"Labels":{"`+sessionLabel+`":"sesn_someone_else"}}}`)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	_, err := p.Export(context.Background(), spec().SessionID, "docker:squatter", "/workspace")
	if err == nil || !strings.Contains(err.Error(), "not this platform's sandbox") {
		t.Fatalf("err = %v, want the ownership refusal", err)
	}
	for _, path := range touched {
		if strings.Contains(path, "/archive") {
			t.Error("exported from a container the platform does not own")
		}
	}
}

// A create that 404s means the image is not on this host: pull, then retry.
func TestPackageImageCreation(t *testing.T) {
	const candidate = "mirror.internal/packages@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct {
		name      string
		first     int
		pullFails bool
		want      []string
		result    string
	}{
		{"local", 200, false, []string{candidate}, candidate},
		{"pulled", 404, false, []string{candidate, "pull", candidate}, candidate},
		{"registry unavailable", 404, true, []string{candidate, "pull", "img:1"}, "img:1"},
		{"unknown create result", 500, false, []string{candidate}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []string
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == "/containers/create":
					var cfg containerConfig
					if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
						t.Error(err)
					}
					want := ""
					if cfg.Image == candidate {
						want = "pending"
					}
					if cfg.Labels[sandbox.PackageImageLabel] != want {
						t.Errorf("intent for %s: want %q", cfg.Image, want)
					}
					steps = append(steps, cfg.Image)
					if len(steps) == 1 && tc.first != 200 {
						w.WriteHeader(tc.first)
						return
					}
					io.WriteString(w, `{"Id":"sandbox"}`)
				case r.URL.Path == "/images/create":
					if q := r.URL.Query(); q.Get("fromImage") != candidate || q.Has("tag") {
						t.Errorf("unexpected pull: %v", q)
					}
					steps = append(steps, "pull")
					if tc.pullFails {
						io.WriteString(w, `{"error":"not available"}`)
					}
				case strings.HasSuffix(r.URL.Path, "/start"):
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			s := spec()
			s.PackageImage = candidate
			s.StartPackageImage = func(context.Context) (string, error) { return "pending", nil }
			sb, err := p.Provision(t.Context(), s)
			if !slices.Equal(steps, tc.want) {
				t.Fatalf("calls %v, want %v", steps, tc.want)
			}
			if tc.result == "" {
				if err == nil || sb != nil {
					t.Fatal("created a fallback after an ambiguous error")
				}
				return
			}
			if err != nil || sb.Image() != tc.result {
				t.Fatalf("provision did not report %q: %v", tc.result, err)
			}
			if got := sb.(sandbox.PreparedInstance).PackageImageIntent(); (tc.result == candidate) != (got == "pending") {
				t.Fatalf("incorrect intent %q for %s", got, tc.result)
			}
		})
	}
}

func TestPullConflictIsNotACreateRace(t *testing.T) {
	calls := 0
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			calls++
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/containers/create":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/images/create":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"message":"pull blocked"}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	if _, err := p.Provision(t.Context(), spec()); !statusIs(err, 409) || calls != 1 {
		t.Fatalf("pull conflict: %v, inspections %d", err, calls)
	}
}

func TestProvisionPullsMissingImage(t *testing.T) {
	var creates, pulls int
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"No such container: map-x"}`)
		case r.URL.Path == "/containers/create":
			creates++
			if creates == 1 {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"message":"No such image: img:1"}`)
				return
			}
			io.WriteString(w, `{"Id":"new"}`)
		case r.URL.Path == "/images/create":
			pulls++
			if got := r.URL.Query().Get("fromImage"); got != "img" {
				t.Errorf("fromImage = %q", got)
			}
			if got := r.URL.Query().Get("tag"); got != "1" {
				t.Errorf("tag = %q", got)
			}
			io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"status":"Done"}`)
		case strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	sb, err := p.Provision(context.Background(), spec())
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if pulls != 1 || creates != 2 || sb.ID() != "new" {
		t.Errorf("pulls=%d creates=%d id=%q", pulls, creates, sb.ID())
	}
}

// A pull failure arrives inside a 200 stream; ignoring it would surface as a
// confusing second create failure.
func TestProvisionSurfacesPullError(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"No such container"}`)
		case r.URL.Path == "/containers/create":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"No such image"}`)
		case r.URL.Path == "/images/create":
			io.WriteString(w, `{"error":"denied: requires authentication"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	_, err := p.Provision(context.Background(), spec())
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("err = %v, want the pull's own error", err)
	}
}

// Two executors provisioning one session: the create loser adopts the winner's
// container instead of failing the tool call.
func TestProvisionAdoptsRaceWinner(t *testing.T) {
	s := spec()
	var inspects, creates int
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			inspects++
			// The daemon reserves the name before the winner is visible.
			if inspects <= 3 {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"message":"No such container"}`)
				return
			}
			io.WriteString(w, inspectJSON("winner", s, true))
		case r.URL.Path == "/containers/create":
			creates++
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"message":"Conflict. The container name is already in use"}`)
		case strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	sb, err := p.Provision(context.Background(), s)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if creates != 1 || inspects != 4 {
		t.Fatalf("requests: %d creates, %d inspections", creates, inspects)
	}
	if sb.ID() != "winner" {
		t.Errorf("id = %q, want the winner's container", sb.ID())
	}
}

type missingWinner struct{ inspections int }

func (m *missingWinner) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.URL.Path != "/containers/winner/json" {
		return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}
	m.inspections++
	return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
}

func TestCreateWinnerLookupDeadline(t *testing.T) {
	// Set a deadline one millisecond into each successive wait. A late
	// return counts as a failure even if the next HTTP request is canceled.
	for i, ms := range []int{1, 26, 76, 176, 376} {
		t.Run(fmt.Sprintf("wait-%d", i+1), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &missingWinner{}
				api := apiClient{
					http:         &http.Client{Transport: transport},
					base:         "http://docker.invalid",
					stallTimeout: time.Minute,
				}
				budget := time.Duration(ms) * time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				start := time.Now()
				_, err := api.inspectCreateWinner(ctx, "winner")
				if elapsed := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || elapsed != budget || transport.inspections != i+1 {
					t.Fatalf("lookup after %s and %d inspections: %v, want deadline at %s after %d inspections", elapsed, transport.inspections, err, budget, i+1)
				}
			})
		})
	}
}

func TestProvisionCannotInspectCreateWinner(t *testing.T) {
	for code, wantInspects := range map[int]int{http.StatusNotFound: 7, http.StatusInternalServerError: 2} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var creates, inspects int
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					inspects++
					if inspects == 1 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.WriteHeader(code)
				case r.URL.Path == "/containers/create":
					creates++
					w.WriteHeader(http.StatusConflict)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sb, err := p.Provision(ctx, spec())
			if sb != nil || !statusIs(err, code) || creates != 1 {
				t.Fatalf("winner: %v, err %v, creates %d", sb, err, creates)
			}
			if inspects != wantInspects {
				t.Fatalf("inspections = %d, want %d", inspects, wantInspects)
			}
		})
	}
}

// The create-race loser applies the same fixed-at-create validation as the
// ordinary adoption path: a winner built from a different spec is refused, not
// adopted (#29).
func TestProvisionRefusesAMismatchedRaceWinner(t *testing.T) {
	created := spec()
	requested := created
	requested.Image = "img:2"
	var inspects int
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			inspects++
			if inspects == 1 {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"message":"No such container"}`)
				return
			}
			io.WriteString(w, inspectJSON("winner", created, true))
		case r.URL.Path == "/containers/create":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"message":"Conflict. The container name is already in use"}`)
		case strings.HasSuffix(r.URL.Path, "/start"):
			t.Error("a mismatched race winner was started")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	if _, err := p.Provision(context.Background(), requested); !errors.Is(err, sandbox.ErrSpecMismatch) {
		t.Errorf("err = %v, want sandbox.ErrSpecMismatch", err)
	}
}

func TestProvisionPropagatesDaemonFailure(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"message":"daemon is unwell"}`)
	})
	_, err := p.Provision(context.Background(), spec())
	if err == nil || !strings.Contains(err.Error(), "daemon is unwell") {
		t.Errorf("err = %v", err)
	}
	// A non-JSON body still yields the daemon's text rather than an empty error.
	p = fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, "proxy exploded")
	})
	_, err = p.Provision(context.Background(), spec())
	if err == nil || !strings.Contains(err.Error(), "proxy exploded") {
		t.Errorf("err = %v", err)
	}
}

// `limited` fails closed: no network at all until the egress proxy lands.
func TestNetworkModeFailsClosed(t *testing.T) {
	if got := networkMode(domain.Networking{Type: domain.NetLimited}); got != "none" {
		t.Errorf("limited → %q, want none", got)
	}
	if got := networkMode(domain.Networking{Type: domain.NetUnrestricted}); got != "bridge" {
		t.Errorf("unrestricted → %q, want bridge", got)
	}
	// An unset networking type is not a licence to open the network... but the
	// wire default IS unrestricted, so it must stay bridge and say so here.
	if got := networkMode(domain.Networking{}); got != "bridge" {
		t.Errorf("zero networking → %q, want bridge (the wire default)", got)
	}
}

func TestDestroyIsIdempotentAndSurfacesRealFailures(t *testing.T) {
	c := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"No such container: gone"}`)
	}).attach("gone", "/workspace", "")
	if err := c.Destroy(context.Background()); err != nil {
		t.Errorf("destroy of a missing container: %v, want nil", err)
	}

	c = fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"message":"removal in progress"}`)
	}).attach("busy", "/workspace", "")
	if err := c.Destroy(context.Background()); err == nil {
		t.Error("a failed removal reported success")
	}
}

// A destroyed sandbox must report ErrNotFound, not a raw HTTP error, so the
// executor can fail one tool call instead of the session.
func TestGoneContainerMapsToErrNotFound(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"No such container: gone"}`)
	})
	c := p.attach("gone", "/workspace", "")
	if _, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "true"}); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("exec: %v, want ErrNotFound", err)
	}
	if _, err := c.ReadFile(context.Background(), "/workspace/x"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("read: %v, want ErrNotFound", err)
	}
	if err := c.WriteFile(context.Background(), "/workspace/x", nil); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("write: %v, want ErrNotFound", err)
	}
}

// The daemon publishes an exec's code a moment after its output closes.
func TestExecWaitsForTheExitCode(t *testing.T) {
	var inspects int
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.WriteString(w, `{"Id":"e1"}`)
		case r.URL.Path == "/exec/e1/start":
			w.Write(frame(1, "hi\n"))
		case r.URL.Path == "/exec/e1/json":
			inspects++
			if inspects < 3 {
				io.WriteString(w, `{"Running":true}`)
				return
			}
			io.WriteString(w, `{"Running":false,"ExitCode":9}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	c := p.attach("abc", "/workspace", "")
	res, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "echo hi"})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.Stdout != "hi\n" || res.ExitCode != 9 || inspects != 3 {
		t.Errorf("res=%+v inspects=%d", res, inspects)
	}
}

// TimedOut needs both the watchdog's signal and a command that was alive to
// receive it — and the deadline it has to have been alive at is the watchdog's
// own, which is the caller's request rounded up to whole seconds.
func TestTimedOutNeedsTheWatchdogsDeadlineNotTheCallers(t *testing.T) {
	// A self-inflicted SIGKILL well inside the deadline is not a timeout.
	res, err := execDaemon(t, fakeExec{aliveFor: time.Millisecond, code: sigkillExit}).
		Exec(context.Background(), sandbox.ExecRequest{Command: "kill -9 $$", Timeout: time.Hour})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.TimedOut {
		t.Error("a SIGKILL well inside the deadline read as a timeout")
	}

	// With no deadline at all, 137 is just an exit code.
	if res, err := execDaemon(t, fakeExec{aliveFor: time.Millisecond, code: sigkillExit}).
		Exec(context.Background(), sandbox.ExecRequest{Command: "kill -9 $$"}); err != nil || res.TimedOut {
		t.Errorf("res=%+v err=%v", res, err)
	}

	// The watchdog can only sleep whole seconds. A 1.1s request makes it sleep
	// 2s, so a SIGKILL at 1.2s did not come from it — probing at the caller's
	// 1.1s would call this a timeout that never happened.
	res, err = execDaemon(t, fakeExec{aliveFor: 1200 * time.Millisecond, code: sigkillExit}).
		Exec(context.Background(), sandbox.ExecRequest{Command: "kill -9 $$", Timeout: 1100 * time.Millisecond})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.TimedOut {
		t.Error("a SIGKILL before the watchdog's rounded-up deadline read as a timeout")
	}

	// Alive when the watchdog fired, and killed by it: a timeout.
	res, err = execDaemon(t, fakeExec{aliveFor: 1200 * time.Millisecond, code: sigkillExit}).
		Exec(context.Background(), sandbox.ExecRequest{Command: "sleep 300", Timeout: time.Second})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !res.TimedOut {
		t.Error("a SIGKILL past the deadline did not read as a timeout")
	}

	// A command that drifts a hair past the deadline and exits on its own is
	// not accused of anything: that much is the sandbox's own measurement noise.
	res, err = execDaemon(t, fakeExec{aliveFor: 1100 * time.Millisecond, code: 0}).
		Exec(context.Background(), sandbox.ExecRequest{Command: "echo hi", Timeout: time.Second})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.TimedOut {
		t.Error("a command finishing within the slop read as a timeout")
	}
}

// The bypass that survived the first fix: kill the watchdog, overrun the
// deadline, then exit before Exec's own bound fires and report success. On the
// honest path a command cannot outlive its deadline and still choose its exit
// code — the watchdog would have killed it — so that is a timeout whatever it
// claims, whatever code it picks.
func TestOverrunningTheDeadlineIsATimeoutWhateverTheCommandClaims(t *testing.T) {
	for _, code := range []int{0, 124, 1} {
		c := execDaemon(t, fakeExec{aliveFor: 1500 * time.Millisecond, code: code})
		c.killGrace, c.overrunSlop = 3*time.Second, 200*time.Millisecond

		res, err := c.Exec(context.Background(), sandbox.ExecRequest{
			Command: "kill the watchdog; sleep 2; exit " + strconv.Itoa(code), Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		if !res.TimedOut {
			t.Errorf("a command that outran its deadline and exited %d hid the timeout: %+v", code, res)
		}
		if res.ExitCode != code {
			t.Errorf("exit code = %d, want the command's own %d", res.ExitCode, code)
		}
	}
}

// The straggler case, on a daemon whose behaviour can be dictated: the command
// dies at once, and something it backgrounded holds the output stream open well
// past the deadline. Timing the stream would report a timeout and a SIGKILL for
// a command that exited 0 in a millisecond.
func TestAStragglerHoldingTheStreamIsNotTheCommand(t *testing.T) {
	c := execDaemon(t, fakeExec{
		aliveFor:  time.Millisecond,
		streamFor: 2500 * time.Millisecond,
		code:      0,
		stdout:    "started",
	})
	res, err := c.Exec(context.Background(), sandbox.ExecRequest{
		Command: "sleep 300 & echo started", Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		t.Errorf("a command that exited at once was blamed for its straggler: %+v", res)
	}
	if res.Stdout != "started" {
		t.Errorf("stdout = %q", res.Stdout)
	}
}

// The wrapper writes exactly one thing inside the container — the watchdog's
// mark — and this test is the boundary of that permission.
//
// It used to assert the wrapper wrote *nothing*, and that was a deliberate
// property with a stated reason: the first design's marker "let a command forge
// a timeout it never hit or erase one it did" (docs/history/2026-07.md, whose
// review list names it the /tmp marker). #390 reversed the first half of it, and the reversal
// only holds because the mark is used differently than that first design used it.
// There, the mark was the evidence. Here it is one OR-term beside two
// host-measured ones, and `overran` — the term carrying the deadline's actual
// guarantee — never reads it, so no tampering lets a command outlive its deadline.
// Forging one still requires exiting 137 and buys a tenant a timeout label on its
// own tool call; erasing one costs that command its label and puts it back where
// it stood before the mark existed, which classifyTimeout states as the residual
// limitation rather than as harmlessness.
//
// So the invariant is narrowed rather than dropped, and these assertions are what
// keeps it narrow: no writable path is baked into the script (the state path
// arrives as argv, per-exec and random, so a tenant cannot pre-create a mark for
// an exec that has not started), and `mkdir` is the only write in it.
func TestExecWrapperWritesOnlyTheWatchdogsMark(t *testing.T) {
	for _, writable := range []string{"/tmp", "/var/tmp", "/dev/shm", "/run", "/workspace"} {
		if strings.Contains(execWrapper, writable) {
			t.Errorf("the exec wrapper bakes in %s, which the sandboxed command can write "+
				"and could then pre-create a mark under", writable)
		}
	}
	// One write, and it is the mark. Anything else appearing here is a new grant
	// of container-side state that has not been argued.
	for _, write := range []string{">>", "touch ", "cat >", "tee "} {
		if strings.Contains(execWrapper, write) {
			t.Errorf("the wrapper writes with %q; the mark is the only write it may make:\n%s",
				write, execWrapper)
		}
	}
	if n := strings.Count(execWrapper, "mkdir"); n != 1 {
		t.Errorf("mkdir appears %d times; the mark is the wrapper's one write", n)
	}
	if !strings.Contains(execWrapper, "set -m") {
		t.Error("the wrapper must enable job control so its watchdog runs in a process group of its own")
	}
	// ...and turn it off again before the exec: an image that sets SHELLOPTS
	// exports the shell's options, so a `set -m` still on reaches the command's
	// own bash as monitor, and its jobs leave the group the deadline kills (#866).
	on, off := strings.Index(execWrapper, "set -m"), strings.LastIndex(execWrapper, "set +m")
	if run := strings.Index(execWrapper, `exec /bin/bash -c "$1"`); off < on || run < off {
		t.Errorf("the wrapper must run `set +m` after `set -m` and before the exec (#866):\n%s", execWrapper)
	}
	// The command must BECOME the exec (exec /bin/bash -c "$1"), not run as a
	// child of a wrapper shell. Otherwise the pid Exec watches is a wrapper the
	// command can kill to look finished while it runs on — the bypass this
	// structure closes.
	if !strings.Contains(execWrapper, `exec /bin/bash -c "$1"`) {
		t.Error("the wrapper must exec the command so the exec's pid is the command's own")
	}
	// The watchdog must poll rather than sleep the whole deadline, so it exits
	// with a command that finishes early instead of leaving a stray sleep.
	if !strings.Contains(execWrapper, "kill -0") {
		t.Error("the watchdog must poll the command so it self-cleans on an early exit")
	}
}

// The in-container watchdog is a process the command can kill. The deadline
// must therefore be enforced outside the container too: once its own bound
// passes, Exec stops waiting and calls the timeout itself.
func TestExecStopsWaitingWhenTheSandboxsWatchdogDoesNot(t *testing.T) {
	var inspects int
	c := execDaemon(t, fakeExec{
		aliveFor:   time.Hour, // the command killed its watchdog and runs on
		holdStream: true,      // so nothing ever closes its output
		stdout:     "partial output",
		inspects:   &inspects,
	})
	c.killGrace, c.overrunSlop = 200*time.Millisecond, 50*time.Millisecond

	start := time.Now()
	res, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "kill the guard; sleep 300", Timeout: time.Second})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !res.TimedOut || res.ExitCode != sigkillExit {
		t.Errorf("result = %+v, want a timeout", res)
	}
	if res.Stdout != "partial output" {
		t.Errorf("stdout = %q — output that did arrive must survive the timeout", res.Stdout)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Exec waited %s past a 1s deadline", elapsed)
	}
	// One inspect, for the pid. A command that never finished must never be
	// asked for an exit code: the daemon holds the exec "running" for as long
	// as its stream is open, so the ask would spin until the budget ran out.
	if inspects != 1 {
		t.Errorf("%d exec inspects, want only the pid lookup", inspects)
	}
}

// The mirror image of a timeout: Exec gave up on the output stream, but the
// probes say the command itself died inside its deadline and a straggler is
// holding the stream open. There is no timeout to report, and the command's own
// exit code is there for the asking.
func TestAbandoningAStragglersStreamIsNotATimeout(t *testing.T) {
	c := execDaemon(t, fakeExec{
		aliveFor:  time.Millisecond,
		streamFor: 1400 * time.Millisecond,
		code:      7,
		stdout:    "done",
	})
	c.killGrace, c.overrunSlop = 200*time.Millisecond, 50*time.Millisecond

	res, err := c.Exec(context.Background(), sandbox.ExecRequest{
		Command: "sleep 300 & echo done", Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.TimedOut {
		t.Errorf("giving up on a straggler's stream was read as the command timing out: %+v", res)
	}
	if res.ExitCode != 7 || res.Stdout != "done" {
		t.Errorf("result = %+v, want the command's own exit code and output", res)
	}
}

// The caller's own cancellation is not a timeout — it is the caller's error,
// and reporting it as a clean "the command timed out" would hide a shutdown.
// The stream must already be open when the caller gives up, so that the
// cancellation lands where a sandbox deadline would: mid-read.
func TestCallerCancellationIsNotATimeout(t *testing.T) {
	var inspects int
	c := execDaemon(t, fakeExec{
		aliveFor:   time.Hour, // still running when the caller walks away
		holdStream: true,
		stdout:     "started",
		inspects:   &inspects,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// A generous sandbox deadline, so only the caller's context can fire.
	_, err := c.Exec(ctx, sandbox.ExecRequest{Command: "sleep 300", Timeout: time.Hour})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the caller's context error", err)
	}
	if inspects != 1 {
		t.Errorf("%d exec inspects, want only the pid lookup — a cancelled call asks for no exit code", inspects)
	}
}

// A 404 whose message merely mentions a container is not a missing container:
// the archive endpoints echo the requested path, and the path is the agent's.
func TestPathProseCannotFakeAMissingSandbox(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		// Verbatim from a real daemon, for a file literally named
		// "No such container".
		io.WriteString(w, `{"message":"Could not find the file /workspace/No such container/f in container abc"}`)
	})
	c := p.attach("abc", "/workspace", "")
	_, err := c.ReadFile(context.Background(), "/workspace/No such container/f")
	if !errors.Is(err, sandbox.ErrFileNotExist) {
		t.Errorf("read: %v, want ErrFileNotExist", err)
	}
}

// The exec endpoints are keyed by exec id, so they have a 404 of their own.
// A lost exec is not a lost sandbox, and telling the executor otherwise would
// have it tear down a live session's container.
func TestStaleExecIsNotAMissingSandbox(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exec") {
			io.WriteString(w, `{"Id":"e1"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"No such exec instance: e1"}`)
	})
	c := p.attach("abc", "/workspace", "")
	_, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "true"})
	if err == nil || errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("exec: %v, want the daemon's own error", err)
	}
	if !strings.Contains(err.Error(), "No such exec instance") {
		t.Errorf("exec: %v", err)
	}
}

func TestUnixTransportDialsTheSocket(t *testing.T) {
	s := spec()
	socket := filepath.Join(t.TempDir(), "d.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &httptest.Server{
		Listener: listener,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, inspectJSON("over-unix", s, true))
		})},
	}
	srv.Start()
	defer srv.Close()

	p, err := New(Config{Host: "unix://" + socket})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	sb, err := p.Provision(context.Background(), s)
	if err != nil {
		t.Fatalf("provision over unix socket: %v", err)
	}
	if sb.ID() != "over-unix" {
		t.Errorf("id = %q", sb.ID())
	}
}

func TestUnreachableDaemonIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close() // nothing is listening now
	p, err := New(Config{Host: "tcp://" + addr})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if _, err := p.Provision(context.Background(), spec()); err == nil {
		t.Error("provision against a dead daemon reported success")
	}
}

// A reply that is not the JSON we asked for must fail loudly rather than
// leave a zero-valued container id in play.
func TestGarbledDaemonRepliesFail(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<html>not docker</html>`)
	})
	if _, err := p.Provision(context.Background(), spec()); err == nil {
		t.Error("a non-JSON inspect reply was accepted")
	}

	// Same for a create reply, reached once inspect says "no such container".
	p = fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/json") {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"No such container"}`)
			return
		}
		io.WriteString(w, `<html>not docker</html>`)
	})
	if _, err := p.Provision(context.Background(), spec()); err == nil {
		t.Error("a non-JSON create reply was accepted")
	}

	// And for a pull stream, whose failures arrive inside a 200.
	p = fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"), r.URL.Path == "/containers/create":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"No such thing"}`)
		default:
			io.WriteString(w, `{"status":`)
		}
	})
	if _, err := p.Provision(context.Background(), spec()); err == nil {
		t.Error("a truncated pull stream was accepted")
	}
}

func TestProvisionSurfacesStartFailure(t *testing.T) {
	s := spec()
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, inspectJSON("abc", s, false))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"cannot start"}`)
		}
	})
	if _, err := p.Provision(context.Background(), s); err == nil ||
		!strings.Contains(err.Error(), "cannot start") {
		t.Errorf("err = %v", err)
	}
}

func TestProvisionDefaultsTheWorkdir(t *testing.T) {
	s := sandbox.Spec{SessionID: domain.NewID("sesn"), Image: "img:1"} // no Workdir
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, inspectJSON("abc", s, true))
	})
	sb, err := p.Provision(context.Background(), s)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if got := sb.(*container).workdir; got != sandbox.DefaultWorkdir {
		t.Errorf("workdir = %q, want %q", got, sandbox.DefaultWorkdir)
	}
}

func TestExecSurfacesStartAndInspectFailures(t *testing.T) {
	failing := func(path string) *container {
		p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == path {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"message":"daemon said no"}`)
				return
			}
			switch {
			case strings.HasSuffix(r.URL.Path, "/exec"):
				io.WriteString(w, `{"Id":"e1"}`)
			case r.URL.Path == "/exec/e1/json":
				io.WriteString(w, `{"Running":false,"ExitCode":0}`)
			}
		})
		return p.attach("abc", "/workspace", "")
	}
	for _, path := range []string{"/exec/e1/start", "/exec/e1/json"} {
		_, err := failing(path).Exec(context.Background(), sandbox.ExecRequest{Command: "true"})
		if err == nil || !strings.Contains(err.Error(), "daemon said no") {
			t.Errorf("%s: err = %v", path, err)
		}
	}
}

// An exec whose output closed but which the daemon still calls running is a
// stuck exec, not an exit code of zero.
// The pid is what every deadline probe asks about. A zero one would answer
// "gone" to each of them, disarming the deadline in silence — so Exec insists.
func TestExecFailsLoudlyWhenTheDaemonWillNotNameTheProcess(t *testing.T) {
	var pids []int
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.WriteString(w, `{"Id":"e1"}`)
		case r.URL.Path == "/exec/e1/start":
			w.(http.Flusher).Flush()
		case r.URL.Path == "/exec/e1/json":
			pid := 0
			if len(pids) > 0 {
				pid, pids = pids[0], pids[1:]
			}
			fmt.Fprintf(w, `{"Running":false,"ExitCode":0,"Pid":%d}`, pid)
		case strings.HasSuffix(r.URL.Path, "/top"):
			io.WriteString(w, `{"Titles":["PID"],"Processes":[]}`)
		}
	})
	c := p.attach("abc", "/workspace", "")
	c.exitBudget = 100 * time.Millisecond

	_, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "true", Timeout: time.Second})
	if err == nil || !strings.Contains(err.Error(), "never reported a pid") {
		t.Errorf("err = %v, want a refusal to run a deadline it cannot probe", err)
	}

	// A pid that only shows up on the second ask is fine.
	pids = []int{0, 4242}
	if _, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "true", Timeout: time.Second}); err != nil {
		t.Errorf("exec: %v, want the retried pid to be accepted", err)
	}
}

// If the daemon will not say whether the command is still running, Exec must
// guess in the direction that keeps the deadline's promise. A hidden overrun
// breaks the guarantee; a mislabelled command costs one tool call.
func TestAnUnreadableProcessListPrefersTheTimeout(t *testing.T) {
	for _, tc := range []struct{ name, top string }{
		{"the daemon refuses", ""},
		{"the process list has no pid column", `{"Titles":["USER","COMMAND"],"Processes":[["root","bash"]]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/exec"):
					io.WriteString(w, `{"Id":"e1"}`)
				case r.URL.Path == "/exec/e1/start":
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					time.Sleep(1200 * time.Millisecond)
				case r.URL.Path == "/exec/e1/json":
					io.WriteString(w, `{"Running":false,"ExitCode":0,"Pid":4242}`)
				case strings.HasSuffix(r.URL.Path, "/top"):
					if tc.top == "" {
						w.WriteHeader(http.StatusInternalServerError)
						io.WriteString(w, `{"message":"cannot ps"}`)
						return
					}
					io.WriteString(w, tc.top)
				}
			})
			c := p.attach("abc", "/workspace", "")
			c.overrunSlop = 100 * time.Millisecond

			res, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "exit 0", Timeout: time.Second})
			if err != nil {
				t.Fatalf("exec: %v", err)
			}
			if !res.TimedOut {
				t.Errorf("an unanswerable probe hid a possible overrun: %+v", res)
			}
		})
	}
}

func TestExecRefusesToInventAnExitCode(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.WriteString(w, `{"Id":"e1"}`)
		case r.URL.Path == "/exec/e1/start":
		case r.URL.Path == "/exec/e1/json":
			io.WriteString(w, `{"Running":true}`)
		}
	})
	c := p.attach("abc", "/workspace", "")
	c.exitBudget = 200 * time.Millisecond
	if _, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "true"}); err == nil ||
		!strings.Contains(err.Error(), "still running") {
		t.Errorf("err = %v, want a stuck-exec error", err)
	}

	// A caller that gives up mid-poll gets its own cancellation back.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := c.Exec(ctx, sandbox.ExecRequest{Command: "true"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's error", err)
	}
}

// The real-daemon proof that a command cannot kill the watchdog guarding it and
// outrun or hide its deadline now lives in the shared contract suite, as
// ExecCannotOutliveItsDeadlineUnreported. It binds every backend there, and this
// provider runs it in TestDockerProviderContract.

// One overrun the contract suite cannot stage against a real daemon: the
// command exits during its own overrun probe, so the probe's `top` request and
// the stream close race. Exec stops probing the instant the stream closes; if
// the overrun confirmation rode that cancellation, the daemon's answer would be
// read as "process gone" and a real overrun erased into a clean exit. Only a
// fake daemon can hold a `top` request open across the stream close on demand.
func TestOverrunSurvivesTheStreamClosingDuringItsProbe(t *testing.T) {
	closeStream := make(chan struct{})
	var closeOnce sync.Once
	releaseStream := func() { closeOnce.Do(func() { close(closeStream) }) }

	var mu sync.Mutex
	var topCalls int
	var streamClosed bool

	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.WriteString(w, `{"Id":"e1"}`)

		case r.URL.Path == "/exec/e1/start":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-closeStream // hold the command's stream open until the probe fires
			mu.Lock()
			streamClosed = true
			mu.Unlock()

		case r.URL.Path == "/exec/e1/json":
			// A pid while the stream is open (execPid), then the clean code the
			// command chose once it has closed (exitCode).
			mu.Lock()
			done := streamClosed
			mu.Unlock()
			fmt.Fprintf(w, `{"Running":%t,"ExitCode":0,"Pid":%d}`, !done, fakeExecPid)

		case strings.HasSuffix(r.URL.Path, "/top"):
			mu.Lock()
			topCalls++
			n := topCalls
			mu.Unlock()
			if n >= 2 {
				// The overrun probe. Close the command's stream so Exec stops
				// probing, then block so that stop races this very request. The
				// command was alive at this instant — it overran — so the honest
				// answer below is "alive"; a backend that lets the stream close
				// cancel this request never reaches it.
				releaseStream()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(300 * time.Millisecond):
				}
			}
			fmt.Fprintf(w, `{"Titles":["PID"],"Processes":[["1"],["%d"]]}`, fakeExecPid)

		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	// Registered after fakeDaemon's cleanup so it runs first (LIFO): the server
	// will not shut down while the start handler is still holding the stream.
	t.Cleanup(releaseStream)
	c := p.attach("abc", "/workspace", "")

	res, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "x", Timeout: time.Second})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !res.TimedOut {
		t.Errorf("a command that overran, then exited during its overrun probe, was reported finished: %+v", res)
	}
}

// The overrun's sibling: it is the *pre-deadline* probe that stalls. A prober
// that ran its two probes in sequence would still be waiting on that first `top`
// when a watchdog-killed command overran and exited; the stream's close would
// cancel the whole wait before the overrun instant was ever reached, and the
// overrun would go unmeasured. The probes must keep independent clocks.
func TestOverrunDetectedWhenTheFirstProbeStalls(t *testing.T) {
	closeStream := make(chan struct{})
	var closeOnce sync.Once
	releaseStream := func() { closeOnce.Do(func() { close(closeStream) }) }

	var mu sync.Mutex
	var topCalls int
	var streamClosed bool

	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.WriteString(w, `{"Id":"e1"}`)

		case r.URL.Path == "/exec/e1/start":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			// The command overruns: its stream stays open well past
			// deadline+overrunSlop, then closes as it exits.
			go func() {
				time.Sleep(1700 * time.Millisecond)
				releaseStream()
			}()
			<-closeStream
			mu.Lock()
			streamClosed = true
			mu.Unlock()

		case r.URL.Path == "/exec/e1/json":
			mu.Lock()
			done := streamClosed
			mu.Unlock()
			fmt.Fprintf(w, `{"Running":%t,"ExitCode":0,"Pid":%d}`, !done, fakeExecPid)

		case strings.HasSuffix(r.URL.Path, "/top"):
			mu.Lock()
			topCalls++
			n := topCalls
			gone := streamClosed
			mu.Unlock()
			if n == 1 {
				// The pre-deadline probe, stalled: it never answers on its own,
				// and is cancelled only when the stream finally closes. A
				// sequential prober is stuck here and never reaches the overrun
				// instant below.
				<-r.Context().Done()
				return
			}
			// The overrun probe. The command is listed while it is alive and gone
			// once it has exited (its stream closed). Independent scheduling
			// reaches this at deadline+overrunSlop, while the command still runs,
			// and sees it alive; a sequential prober only reaches it after the
			// stalled first probe is cancelled at stream-close, by which point
			// the command has exited and it sees gone — the sixth bug.
			if gone {
				fmt.Fprint(w, `{"Titles":["PID"],"Processes":[["1"]]}`)
				return
			}
			fmt.Fprintf(w, `{"Titles":["PID"],"Processes":[["1"],["%d"]]}`, fakeExecPid)

		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	t.Cleanup(releaseStream)
	c := p.attach("abc", "/workspace", "")

	res, err := c.Exec(context.Background(), sandbox.ExecRequest{Command: "x", Timeout: time.Second})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !res.TimedOut {
		t.Errorf("a command that overran while its pre-deadline probe stalled was reported finished: %+v", res)
	}
}

// The third probe race, and the one on the punctual-kill path: the watchdog's
// kill is itself what closes the command's stream and cancels the pre-deadline
// probe's `top`, so on a daemon slower to answer than the 50ms probe lead the
// probe never answers at all — and `aliveAtDeadline` is the only term that can
// fire when a command is killed on time. Reading that cancellation as "already
// finished" reported a real timeout as a plain `{137, TimedOut: false}` (#193).
//
// What tells a punctual kill from an early exit is *when* the stream closed,
// which Exec already knows host-side: a command that finished early cannot close
// its stream after the deadline. The rows below differ only in the daemon's `top`
// latency and in when the command died.
//
// Every row runs against a one-second deadline with the probe lead widened from
// the production 50ms to 800ms, so the probe fires at 200ms and each instant that
// matters — the probe, the command's death, the deadline — is hundreds of
// milliseconds from the next. The lead's own value is not what these rows pin
// (TestTimedOutNeedsTheWatchdogsDeadlineNotTheCallers covers the default), and at
// 50ms a row would turn on whether a loaded runner scheduled one goroutine inside
// a 50ms window.
func TestAPunctualKillSurvivesASlowPreDeadlineProbe(t *testing.T) {
	for _, tc := range []struct {
		name         string
		command      string
		aliveFor     time.Duration
		topDelay     time.Duration
		wantTimedOut bool
	}{
		// The control: the same kill on a daemon that answers at once, so the probe
		// carries the verdict itself.
		{
			name: "a fast top answers before the kill", command: "sleep 300",
			aliveFor: 1200 * time.Millisecond, wantTimedOut: true,
		},
		// The bug: the answer would not have come until 1.4s, so it is still in
		// flight when the kill closes the stream at 1.2s and the probe is cancelled
		// with nothing to say. That close is 200ms *past* the deadline, and seeing
		// it can only slip later — a command that finished early could not have
		// closed there at all.
		{
			name: "a slow top loses its answer to the kill", command: "sleep 300",
			aliveFor: 1200 * time.Millisecond, topDelay: 1200 * time.Millisecond, wantTimedOut: true,
		},
		// The other direction on that same slow daemon: a command that SIGKILLs
		// itself at 700ms closes its stream 300ms *before* the deadline, and no
		// answer is needed to know that is an early exit, not a timeout to invent.
		// This is the row that guards the discriminator — and if a stall did push
		// the probe past the close, or the daemon did answer, the verdict is the
		// same `false`, so the row cannot flake into a failure either way.
		{
			name: "a close before the deadline is still an early exit", command: "kill -9 $$",
			aliveFor: 700 * time.Millisecond, topDelay: 700 * time.Millisecond, wantTimedOut: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := execDaemon(t, fakeExec{aliveFor: tc.aliveFor, topDelay: tc.topDelay, code: sigkillExit})
			c.probeLead = 800 * time.Millisecond
			start := time.Now()
			res, err := c.Exec(context.Background(), sandbox.ExecRequest{
				Command: tc.command, Timeout: time.Second,
			})
			if err != nil {
				t.Fatalf("exec: %v", err)
			}
			if res.TimedOut != tc.wantTimedOut {
				t.Errorf("result = %+v after %s, want TimedOut=%t",
					res, time.Since(start), tc.wantTimedOut)
			}
		})
	}
}

func tarball(t *testing.T, header *tar.Header, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, body); err != nil {
		t.Fatal(err)
	}
	// Close is deliberately skipped: some cases declare a size they never
	// write, and the header block is all the reader under test gets to see.
	return buf.Bytes()
}

func TestReadFileRejectsWhatItCannotReturn(t *testing.T) {
	serve := func(archive []byte) *container {
		p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) { w.Write(archive) })
		return p.attach("abc", "/workspace", "")
	}

	// A symlink carries no contents; returning its (empty) body as the file
	// would silently hand the agent the wrong answer.
	link := tarball(t, &tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, "")
	if _, err := serve(link).ReadFile(context.Background(), "/workspace/l"); err == nil ||
		!strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("symlink: err = %v", err)
	}

	// The header's size is the allocation, so it is what must be checked.
	big := tarball(t, &tar.Header{
		Name: "big", Typeflag: tar.TypeReg, Size: sandbox.MaxFileBytes + 1,
	}, "")
	if _, err := serve(big).ReadFile(context.Background(), "/workspace/big"); !errors.Is(err, sandbox.ErrFileTooLarge) {
		t.Errorf("oversize: err = %v, want ErrFileTooLarge", err)
	}

	// An archive that ends early must not read back as a short file.
	if _, err := serve(nil).ReadFile(context.Background(), "/workspace/x"); err == nil {
		t.Error("an empty archive read back as a file")
	}
	cut := tarball(t, &tar.Header{Name: "f", Typeflag: tar.TypeReg, Size: 100}, strings.Repeat("z", 100))
	if _, err := serve(cut[:512+40]).ReadFile(context.Background(), "/workspace/f"); err == nil {
		t.Error("a truncated file body read back as a whole file")
	}
}

func TestWrapLeavesNonSandboxFailuresAlone(t *testing.T) {
	c := &container{id: "abc"}
	if err := c.wrap(nil); err != nil {
		t.Errorf("wrap(nil) = %v", err)
	}
	original := &apiError{Status: 500, Message: "boom"}
	if err := c.wrap(original); !errors.Is(err, original) {
		t.Errorf("wrap rewrote a non-404: %v", err)
	}
	if err := c.wrap(&apiError{Status: 404, Message: "No such container: abc"}); !errors.Is(err, sandbox.ErrNotFound) {
		t.Errorf("wrap(404) = %v, want ErrNotFound", err)
	}
}

func TestSplitImageRef(t *testing.T) {
	for _, tc := range []struct{ ref, name, tag string }{
		{"debian:stable-slim", "debian", "stable-slim"},
		{"debian", "debian", "latest"},
		{"registry.io:5000/team/img", "registry.io:5000/team/img", "latest"},
		{"registry.io:5000/team/img:v2", "registry.io:5000/team/img", "v2"},
		{"img@sha256:abc", "img@sha256:abc", ""},
	} {
		name, tag := splitImageRef(tc.ref)
		if name != tc.name || tag != tc.tag {
			t.Errorf("splitImageRef(%q) = %q, %q; want %q, %q", tc.ref, name, tag, tc.name, tc.tag)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/workspace":     `'/workspace'`,
		"/a b":           `'/a b'`,
		"/it's":          `'/it'\''s'`,
		"/x; rm -rf /":   `'/x; rm -rf /'`,
		"/$(whoami)/dir": `'/$(whoami)/dir'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func frame(stream byte, payload string) []byte {
	b := make([]byte, 8+len(payload))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(payload)))
	copy(b[8:], payload)
	return b
}

func TestDemuxSplitsStreams(t *testing.T) {
	raw := bytes.Join([][]byte{
		frame(1, "out1"), frame(2, "err1"), frame(1, "out2"),
	}, nil)
	stdout, stderr, cut, err := demux(bytes.NewReader(raw), 1024)
	if err != nil {
		t.Fatalf("demux: %v", err)
	}
	if string(stdout) != "out1out2" || string(stderr) != "err1" || cut.stdout || cut.stderr {
		t.Errorf("stdout=%q stderr=%q cut=%+v", stdout, stderr, cut)
	}
}

// Past the cap the payload is drained, not buffered — the command must be free
// to finish, and later frames on the other stream must still arrive. Each
// stream has a cap of its own, and the cut names the stream it cut.
func TestDemuxCapsEachStreamAndKeepsReading(t *testing.T) {
	raw := bytes.Join([][]byte{
		frame(1, strings.Repeat("a", 10)), frame(1, strings.Repeat("b", 10)), frame(2, "kept"),
	}, nil)
	stdout, stderr, cut, err := demux(bytes.NewReader(raw), 4)
	if err != nil {
		t.Fatalf("demux: %v", err)
	}
	if string(stdout) != "aaaa" || !cut.stdout {
		t.Errorf("stdout=%q cut=%+v", stdout, cut)
	}
	if string(stderr) != "kept" || cut.stderr {
		t.Errorf("stderr=%q cut=%+v — capping stdout lost or cut the other stream", stderr, cut)
	}

	raw = bytes.Join([][]byte{frame(1, "out"), frame(2, strings.Repeat("e", 10))}, nil)
	stdout, stderr, cut, err = demux(bytes.NewReader(raw), 4)
	if err != nil {
		t.Fatalf("demux: %v", err)
	}
	if string(stdout) != "out" || cut.stdout || string(stderr) != "eeee" || !cut.stderr {
		t.Errorf("stdout=%q stderr=%q cut=%+v; want stderr alone cut", stdout, stderr, cut)
	}
}

func TestDemuxRejectsTruncatedFrame(t *testing.T) {
	raw := frame(1, "hello")[:9] // header promises 5 bytes, one arrives
	if _, _, _, err := demux(bytes.NewReader(raw), 1024); err == nil {
		t.Error("a truncated frame decoded cleanly")
	}
	// A header cut in half is equally not a clean end of stream.
	if _, _, _, err := demux(bytes.NewReader(frame(1, "x")[:3]), 1024); err == nil {
		t.Error("a truncated header decoded cleanly")
	}
}

// Frame id 3 is the daemon talking about the exec, not the command talking.
// Folding it into stdout would hand the model a tool result assembled out of
// an infrastructure failure.
func TestDemuxSurfacesTheDaemonsOwnErrorFrame(t *testing.T) {
	raw := bytes.Join([][]byte{frame(1, "partial"), frame(3, "OCI runtime exec failed")}, nil)
	stdout, _, _, err := demux(bytes.NewReader(raw), 1024)
	if err == nil || !strings.Contains(err.Error(), "OCI runtime exec failed") {
		t.Errorf("err = %v, want the daemon's reason", err)
	}
	if string(stdout) != "partial" {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestDemuxRejectsUnknownStreamID(t *testing.T) {
	if _, _, _, err := demux(bytes.NewReader(frame(7, "?")), 1024); err == nil {
		t.Error("an unknown stream id was silently accepted as output")
	}
	// Id 0 is stdin; it never travels back and must not be read as stdout.
	if _, _, _, err := demux(bytes.NewReader(frame(0, "?")), 1024); err == nil {
		t.Error("a stdin frame was silently accepted as output")
	}
}

func TestDockerBackendID(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"ID":"engine-a","Name":"local"}`, "docker:engine-a"},
		{`{"Name":"local"}`, ""}, {`{"ID":" "}`, ""}, {`{"ID":"bad "}`, ""}, {"invalid", ""},
	} {
		p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/info" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, tc.body)
		})
		id, err := p.BackendID(t.Context())
		if id != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("engine %q: got %q, %v", tc.body, id, err)
		}
	}
}

func TestPackageImageFallbackRace(t *testing.T) {
	for _, winner := range []string{"img:1", "prepared", "other"} {
		t.Run(winner, func(t *testing.T) {
			s := spec()
			s.PackageImage = "prepared"
			other := s
			other.Image = winner
			var steps []string
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					if len(steps) == 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					io.WriteString(w, inspectJSON("winner", other, true))
				case r.URL.Path == "/containers/create":
					var cfg containerConfig
					if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
						t.Error(err)
					}
					steps = append(steps, cfg.Image)
					if len(steps) == 1 {
						w.WriteHeader(404)
						return
					}
					w.WriteHeader(409)
				case r.URL.Path == "/images/create":
					steps = append(steps, "pull")
					w.WriteHeader(409)
				case strings.HasSuffix(r.URL.Path, "/start"):
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			sb, err := p.Provision(t.Context(), s)
			if !slices.Equal(steps, []string{"prepared", "pull", "img:1"}) {
				t.Fatalf("calls %v, err %v", steps, err)
			}
			if winner == "other" {
				if sb != nil || !errors.Is(err, sandbox.ErrSpecMismatch) {
					t.Fatalf("adopted unrelated container: %v", err)
				}
			} else if err != nil || sb.Image() != winner || sb.InstanceID() != "docker:winner" {
				t.Fatalf("wrong race winner: %v", err)
			}
		})
	}
}

func TestPackageImageRetiredContainer(t *testing.T) {
	created := spec()
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/json") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return
		}
		io.WriteString(w, inspectJSON("abc", created, true))
	})
	requested := created
	requested.Image = "base"
	requested.PreviousPackageImage = sandbox.InstanceImage{InstanceID: "docker:abc", Image: created.Image}
	sb, err := p.Provision(t.Context(), requested)
	if err != nil || sb.InstanceID() != "docker:abc" || sb.Image() != created.Image {
		t.Fatalf("adopting a retired mapping: %v", err)
	}
	requested.PreviousPackageImage.InstanceID = "docker:other"
	if _, err := p.Provision(t.Context(), requested); !errors.Is(err, sandbox.ErrSpecMismatch) {
		t.Fatalf("wrong container ID: %v", err)
	}
}

func TestPackageImagePending(t *testing.T) {
	created := spec()
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/json") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return
		}
		io.WriteString(w, strings.Replace(inspectJSON("abc", created, true), `"Labels":{`, `"Labels":{"`+sandbox.PackageImageLabel+`":"first",`, 1))
	})
	requested := created
	requested.Image = "base"
	requested.PendingPackageImages = map[string]string{"first": created.Image}
	sb, err := p.Provision(t.Context(), requested)
	if err != nil || sb.InstanceID() != "docker:abc" || sb.(sandbox.PreparedInstance).PackageImageIntent() != "first" {
		t.Fatalf("matching selection: %v", err)
	}
	requested.PendingPackageImages = map[string]string{"other": created.Image}
	if _, err := p.Provision(t.Context(), requested); !errors.Is(err, sandbox.ErrSpecMismatch) {
		t.Fatalf("mismatched selection: %v", err)
	}
}
