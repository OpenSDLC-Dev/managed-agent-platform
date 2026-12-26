package shell_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/shell"
)

// snapDir reads back the snapshot directory Go minted for a call, out of the
// template it substituted it into. The tests cannot predict it — that is the
// point of minting it per call rather than naming it after the tool id.
var snapDir = regexp.MustCompile(`__map_snap='([^']*)'`)

// fakeSandbox is an in-memory Sandbox. The commit rule — point `head` at this
// call's snapshot only when the call finished inside its deadline and the
// snapshot is complete — is a pure function of what Exec reported and whether
// the template left its `done` marker, so it needs no container. `saves` makes
// the fake template complete its snapshot; the *Err fields inject backend faults
// so the error paths are exercised without a real outage.
type fakeSandbox struct {
	files      map[string]string
	execs      []string
	snap       string // the directory the template was told to snapshot into
	saves      bool
	done       []byte
	execResult sandbox.ExecResult
	execErr    error
	readErr    error
	writeErr   error
}

func (f *fakeSandbox) ID() string         { return "fake" }
func (f *fakeSandbox) Image() string      { return "" }
func (f *fakeSandbox) InstanceID() string { return f.ID() }

func (f *fakeSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	f.execs = append(f.execs, req.Command)
	if m := snapDir.FindStringSubmatch(req.Command); m != nil {
		f.snap = m[1]
		if f.saves {
			_ = f.WriteFile(ctx, f.snap+"/done", f.done)
		}
	}
	return f.execResult, f.execErr
}

func (f *fakeSandbox) ReadFile(_ context.Context, path string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if v, ok := f.files[path]; ok {
		return []byte(v), nil
	}
	return nil, sandbox.ErrFileNotExist
}
func (f *fakeSandbox) ReadFileStream(ctx context.Context, path string, maxBytes int64) (io.ReadCloser, int64, error) {
	data, err := f.ReadFile(ctx, path)
	if err != nil {
		return nil, 0, err
	}
	if int64(len(data)) > maxBytes {
		return nil, 0, sandbox.ErrFileTooLarge
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (f *fakeSandbox) WriteFile(_ context.Context, path string, data []byte) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[path] = string(data)
	return nil
}

func (f *fakeSandbox) WriteFileStream(ctx context.Context, path string, src io.Reader, size int64) error {
	// The seam's own refusal, so the fake cannot be more permissive than the
	// backends it stands in for: a -1 read through the LimitReader below would
	// otherwise land an empty file and report success (#386).
	if err := sandbox.CheckWriteSize(size); err != nil {
		return fmt.Errorf("fake: write %s: %w", path, err)
	}
	data, err := io.ReadAll(io.LimitReader(src, size))
	if err != nil {
		return err
	}
	return f.WriteFile(ctx, path, data)
}

// WriteFiles is the batch every backend lands for a fixed couple of execs
// however many members it carries; the fake keeps the same observable semantics
// by writing the members in order and stopping at the first failure.
func (f *fakeSandbox) WriteFiles(ctx context.Context, files []sandbox.FileWrite) error {
	for _, w := range files {
		if err := f.WriteFile(ctx, w.Path, w.Data); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeSandbox) WaitIdle(context.Context) error { return nil }

func (f *fakeSandbox) Destroy(_ context.Context) error { return nil }

// committed reports the snapshot directory `head` names, or "" if nothing was
// committed.
func (f *fakeSandbox) committed(session domain.ID) string {
	return f.files["/var/lib/map-shell/"+session.String()+"/head"]
}

func statePaths(session, id domain.ID) (head, cmd string) {
	state := "/var/lib/map-shell/" + session.String()
	return state + "/head", state + "/cmd/" + id.String()
}

func TestCommit(t *testing.T) {
	session := domain.NewID("sesn")

	// The command reaches the container as a file, byte for byte, and the
	// template it execs carries the substituted (and quoted) ids.
	t.Run("CommandIsDeliveredAsAFileAndTheTemplateExeced", func(t *testing.T) {
		id := domain.NewID("sevt")
		_, cmdPath := statePaths(session, id)
		sb := &fakeSandbox{saves: true, execResult: sandbox.ExecResult{Stdout: "hi"}}
		res, err := shell.Run(context.Background(), sb, session, id, shell.Request{Command: "echo hi"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Stdout != "hi" {
			t.Errorf("Stdout = %q, want hi", res.Stdout)
		}
		if sb.files[cmdPath] != "echo hi" {
			t.Errorf("command file = %q, want the command bytes verbatim", sb.files[cmdPath])
		}
		if len(sb.execs) != 1 {
			t.Fatalf("execs = %d, want exactly one template run", len(sb.execs))
		}
		if !strings.Contains(sb.execs[0], "'"+id.String()+"'") {
			t.Error("template was not substituted with the quoted tool id")
		}
	})

	// A call that finished inside its deadline, having completed its snapshot,
	// commits it — and `head` names the directory that call actually wrote.
	t.Run("CleanExitCommitsTheSnapshot", func(t *testing.T) {
		id := domain.NewID("sevt")
		sb := &fakeSandbox{saves: true, execResult: sandbox.ExecResult{ExitCode: 3}}
		if _, err := shell.Run(context.Background(), sb, session, id, shell.Request{Command: "exit 3"}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if got, want := sb.committed(session), path.Base(sb.snap); got == "" || got != want {
			t.Errorf("head = %q, want %q — a non-zero exit is still a finished call", got, want)
		}
	})

	// The snapshot is a directory of the call's own, not the tool id's: an executor
	// retrying a tool call under the id it already used must not land on the
	// previous attempt's files, or its `done` marker.
	t.Run("EachCallSnapshotsIntoItsOwnDirectoryEvenUnderTheSameToolID", func(t *testing.T) {
		id := domain.NewID("sevt")
		first := &fakeSandbox{saves: true}
		if _, err := shell.Run(context.Background(), first, session, id, shell.Request{Command: "x"}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		second := &fakeSandbox{saves: true}
		if _, err := shell.Run(context.Background(), second, session, id, shell.Request{Command: "x"}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if first.snap == "" || first.snap == second.snap {
			t.Errorf("both attempts snapshotted into %q — a retry reuses the first attempt's directory", first.snap)
		}
	})

	// A timed-out call does not commit, even having completed its snapshot — which
	// is exactly the command that dodged the kill, overran, and ran its EXIT trap
	// on the way out. Its mutations are dropped either way.
	t.Run("TimedOutCallDoesNotCommitEvenACompleteSnapshot", func(t *testing.T) {
		id := domain.NewID("sevt")
		sb := &fakeSandbox{saves: true, execResult: sandbox.ExecResult{TimedOut: true}}
		res, err := shell.Run(context.Background(), sb, session, id, shell.Request{Command: "sleep 300"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !res.TimedOut {
			t.Fatal("TimedOut not reported")
		}
		if got := sb.committed(session); got != "" {
			t.Errorf("head = %q — a timed-out call committed its snapshot", got)
		}
	})

	// The other half of the rule. The call finished inside its deadline, but its
	// shell never reached the save — it was replaced by `exec`, killed outright,
	// or exited through an EXIT trap of its own — so there is no `done` marker.
	// Committing the empty directory it left behind would move `head` off the
	// last good snapshot and destroy every earlier call's state. `head` must not
	// move at all.
	t.Run("CallThatLeftNoSnapshotDoesNotCommit", func(t *testing.T) {
		id := domain.NewID("sevt")
		headPath, _ := statePaths(session, id)
		sb := &fakeSandbox{files: map[string]string{headPath: "snap_earlier"}}
		res, err := shell.Run(context.Background(), sb, session, id, shell.Request{Command: "exec echo replaced"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.TimedOut {
			t.Fatal("this is the not-timed-out path")
		}
		if got := sb.committed(session); got != "snap_earlier" {
			t.Errorf("head = %q, want it left on the last complete snapshot (snap_earlier)", got)
		}
	})

	// Restart empties the head pointer, which is the whole reset — and it goes
	// through the file API, not a container `rm` a shadowed binary could no-op. With
	// no command, that is the whole call: nothing is exec'd.
	t.Run("RestartClearsTheHeadPointer", func(t *testing.T) {
		id := domain.NewID("sevt")
		headPath, _ := statePaths(session, id)
		sb := &fakeSandbox{files: map[string]string{headPath: "snap_old"}}
		res, err := shell.Run(context.Background(), sb, session, id, shell.Request{Restart: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !res.Restarted {
			t.Error("Restarted not reported")
		}
		if len(sb.execs) != 0 {
			t.Fatalf("execs = %v, want nothing exec'd for a bare restart", sb.execs)
		}
		if got := sb.committed(session); got != "" {
			t.Errorf("head = %q, want it emptied by the restart", got)
		}
	})

	// A reset that could not be written is not a reset: the call fails rather than
	// reporting a shell reset that did not happen.
	t.Run("RestartThatFailedInTheContainerFailsTheCall", func(t *testing.T) {
		sb := &fakeSandbox{writeErr: errors.New("read-only file system")}
		_, err := shell.Run(context.Background(), sb, session, domain.NewID("sevt"),
			shell.Request{Restart: true, Command: "echo hi"})
		if err == nil || !strings.Contains(err.Error(), "read-only file system") {
			t.Fatalf("err = %v, want the reset's own failure surfaced", err)
		}
		if len(sb.execs) != 0 {
			t.Errorf("execs = %d, want the command not to have run after a failed reset", len(sb.execs))
		}
	})

	// Restart with a command resets, then runs the command in the same call: the
	// reset is a file write (no exec), so the only exec is the template, and the
	// committed head is the restarted call's own snapshot, not the seeded one.
	t.Run("RestartWithCommandResetsThenRuns", func(t *testing.T) {
		id := domain.NewID("sevt")
		headPath, _ := statePaths(session, id)
		sb := &fakeSandbox{saves: true, files: map[string]string{headPath: "snap_old"}}
		res, err := shell.Run(context.Background(), sb, session, id, shell.Request{Restart: true, Command: "echo hi"})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !res.Restarted {
			t.Error("Restarted not reported")
		}
		if len(sb.execs) != 1 {
			t.Fatalf("execs = %d, want just the template (the reset is a file write, not an exec)", len(sb.execs))
		}
		if got := sb.committed(session); got != path.Base(sb.snap) {
			t.Errorf("head = %q, want the restarted call's own snapshot %q", got, path.Base(sb.snap))
		}
	})

	// Every backend fault propagates rather than being swallowed.
	t.Run("BackendFaultsPropagate", func(t *testing.T) {
		boom := errors.New("backend down")

		t.Run("Reset", func(t *testing.T) {
			sb := &fakeSandbox{writeErr: boom}
			_, err := shell.Run(context.Background(), sb, session, domain.NewID("sevt"),
				shell.Request{Restart: true, Command: "x"})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the reset fault", err)
			}
			if len(sb.execs) != 0 {
				t.Errorf("execs = %d, want nothing exec'd after the failed reset", len(sb.execs))
			}
		})

		t.Run("CommandDelivery", func(t *testing.T) {
			sb := &fakeSandbox{writeErr: boom}
			_, err := shell.Run(context.Background(), sb, session, domain.NewID("sevt"),
				shell.Request{Command: "x"})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the write fault", err)
			}
			if len(sb.execs) != 0 {
				t.Errorf("execed after a failed command delivery: %v", sb.execs)
			}
		})

		t.Run("Exec", func(t *testing.T) {
			sb := &fakeSandbox{execErr: boom}
			_, err := shell.Run(context.Background(), sb, session, domain.NewID("sevt"),
				shell.Request{Command: "x"})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the exec fault", err)
			}
		})

		// A broken container must not read as "this call left no snapshot" — that
		// would silently drop the call's state instead of failing the call.
		t.Run("SnapshotProbe", func(t *testing.T) {
			sb := &fakeSandbox{readErr: boom}
			_, err := shell.Run(context.Background(), sb, session, domain.NewID("sevt"),
				shell.Request{Command: "x"})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the snapshot-probe fault", err)
			}
		})
	})
}

// A `done` read that got no answer — its output lost on its way after the
// read began (sandbox.ErrOutputLost), or an image's startup that ended the
// read's shell first (sandbox.StartupExitError) — says nothing of whether the
// snapshot is whole, and a fault would leave the call for a reclaim that runs
// the command again. It reads as not saved, as a missing marker does: the
// result comes back, and head stays where it was (#942).
func TestADoneReadWithNoAnswerIsNotSaved(t *testing.T) {
	session := domain.NewID("sesn")
	for name, readErr := range map[string]error{
		"a lost stream":      fmt.Errorf("the read of /done: %w", sandbox.ErrOutputLost),
		"the startup's exit": &sandbox.StartupExitError{What: "the read of /done", Status: 0},
	} {
		t.Run(name, func(t *testing.T) {
			sb := &failOnDone{fakeSandbox: fakeSandbox{saves: true, execResult: sandbox.ExecResult{Stdout: "ran", ExitCode: 3}}, err: readErr}
			res, err := shell.Run(context.Background(), sb, session, domain.NewID("sevt"), shell.Request{Command: "echo ran"})
			if err != nil || res.Stdout != "ran" || res.ExitCode != 3 {
				t.Fatalf("Run = %+v, %v; want the command's result", res, err)
			}
			if got := sb.committed(session); got != "" {
				t.Errorf("head = %q, want nothing committed", got)
			}
		})
	}
}

// failOnDone answers a read of the `done` marker with err.
type failOnDone struct {
	fakeSandbox
	err error
}

func (f *failOnDone) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if strings.HasSuffix(path, "/done") {
		return nil, f.err
	}
	return f.fakeSandbox.ReadFile(ctx, path)
}

// A head pointer that cannot be written is a broken container, not a silent
// loss of continuity: the call fails rather than reporting a result whose state
// the next call will not see.
func TestCommitFaultFailsTheCall(t *testing.T) {
	session, id := domain.NewID("sesn"), domain.NewID("sevt")
	boom := errors.New("disk full")
	sb := &failOnHead{fakeSandbox: fakeSandbox{saves: true}, err: boom, headSuffix: "/head"}
	_, err := shell.Run(context.Background(), sb, session, id, shell.Request{Command: "echo hi"})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the commit fault", err)
	}
}

// failOnHead fails a selected write before or after applying it.
type failOnHead struct {
	fakeSandbox
	err        error
	headSuffix string
	loseReply  bool
}

func (f *failOnHead) WriteFile(ctx context.Context, path string, data []byte) error {
	if strings.HasSuffix(path, f.headSuffix) {
		if f.loseReply {
			if err := f.fakeSandbox.WriteFile(ctx, path, data); err != nil {
				return err
			}
		}
		return f.err
	}
	return f.fakeSandbox.WriteFile(ctx, path, data)
}

func (f *fakeSandbox) ReadFileRange(ctx context.Context, path string, lines sandbox.LineRange) ([]byte, error) {
	data, err := f.ReadFile(ctx, path)
	if err != nil {
		return nil, err
	}
	return lines.Read(ctx, bytes.NewReader(data))
}

func TestBackgroundReceiptRequiresCommittedSnapshot(t *testing.T) {
	session, id := domain.NewID("sesn"), domain.NewID("sevt")
	const label = "/tmp/.map-exec-0123456789abcdef:42"
	const file = "/.background-0123456789abcdef"
	boom := errors.New("full")
	for _, tc := range []struct {
		name, marker, fail string
		timeout            bool
		wantErr            error
	}{
		{"committed", label, "", false, nil},
		{"normal", "", "", false, nil},
		{"invalid", label + "/../test", "", false, nil},
		{"timeout", label, "", true, nil},
		{"failed head", label, "/head", false, boom},
		{"failed receipt", label, file, false, nil},
		{"lost receipt reply", label, file, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &failOnHead{fakeSandbox: fakeSandbox{saves: true, done: []byte(tc.marker), execResult: sandbox.ExecResult{TimedOut: tc.timeout, Stdout: "result"}}, err: boom, headSuffix: "/never"}
			if tc.fail != "" {
				sb.headSuffix = tc.fail
				sb.loseReply = tc.name == "lost receipt reply"
			}
			res, err := shell.Run(t.Context(), sb, session, id, shell.Request{Command: "sleep 60 &"})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			_, saved := sb.files[sandbox.ShellStateRoot+"/"+session.String()+file]
			if tc.fail == file {
				if res.Stdout != "result" || len(sb.files[sandbox.ShellStateRoot+"/"+session.String()+"/head"]) == 0 {
					t.Fatal("a receipt fault discarded the committed command")
				}
			}
			if saved != (tc.name == "committed" || sb.loseReply) {
				t.Errorf("unexpected background receipt %v", saved)
			}
			if len(sb.execs) != 1 {
				t.Errorf("ran %d times", len(sb.execs))
			}
			for name := range sb.files {
				if strings.Contains(name, "..") {
					t.Errorf("used marker as a path: %q", name)
				}
			}
		})
	}
}
