package sandboxtest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

// Command cancellation must reach the process behind the transport. Observe
// the child from a second exec before cancelling, then use a fresh exec to
// check that neither closing a stream nor signalling just the shell sufficed.
func cancelRunningCommand(t *testing.T, h Harness) {
	ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
	defer stop()
	sid := domain.NewID("sesn")
	t.Cleanup(func() {
		if err := h.Provider.Reap(context.Background(), sid); err != nil {
			t.Error(err)
		}
	})
	sb, err := h.Provider.Provision(ctx, sandbox.Spec{
		SessionID: sid, Image: h.Image, Workdir: workdir,
		Networking: domain.Networking{Type: domain.NetUnrestricted},
		Env:        map[string]string{"PATH": "/tmp/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "BASH_ENV": "/tmp/hold-startup"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Hold the *real* upload commands at deterministic points even after the
	// transport closes stdin. An ordinary tar or tee might exit on EOF.
	setup, err := sb.Exec(ctx, sandbox.ExecRequest{Command: `
mkdir /tmp/bin &&
printf '#!/bin/bash\nexec sleep 987652\n' >/tmp/bin/tar &&
printf '#!/bin/bash\nexec sleep 987653\n' >/tmp/bin/tee &&
chmod +x /tmp/bin/{tar,tee} &&
cat >/tmp/hold-startup <<'EOF'
if [[ $0 == map-exec && $1 == 'sleep 987656 & wait' ]]; then
  : >/tmp/starting
  until [[ -f /tmp/release ]]; do sleep 0.02; done
fi
EOF`})
	if err != nil || setup.ExitCode != 0 {
		t.Fatalf("install upload barriers: %+v, %v", setup, err)
	}

	for _, tc := range []cancelCase{
		execCancellation(sb),
		{"PendingStart", "sleep 987656", false, func(c context.Context) (sandbox.ExecResult, error) {
			return sb.Exec(c, sandbox.ExecRequest{Command: "sleep 987656 & wait"})
		}},
		{"Deadline", "sleep 987651", true, func(c context.Context) (sandbox.ExecResult, error) {
			return sb.Exec(c, sandbox.ExecRequest{Command: "sleep 987651 & wait", Timeout: time.Hour})
		}},
		{"Bulk", "sleep 987652", false, func(c context.Context) (sandbox.ExecResult, error) {
			return sandbox.ExecResult{}, sb.WriteFiles(c, []sandbox.FileWrite{{Path: workdir + "/batch", Data: []byte("batch")}})
		}},
		{"Stream", "sleep 987653", false, func(c context.Context) (sandbox.ExecResult, error) {
			return sandbox.ExecResult{}, sb.WriteFileStream(c, workdir+"/stream", strings.NewReader("data"), 4)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, sb)
		})
	}
	t.Run("LeaderExited", func(t *testing.T) {
		// Exercise the late cleanup directly. Some runtimes return as soon
		// as the shell exits. Others block while a child holds the stream.
		// Redirect output so both reach the same point before cancellation.
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: `
setsid sleep 987658 </dev/null >/dev/null 2>&1 &
detached=$!
sleep 987657 </dev/null >/dev/null 2>&1 &
child=$!
# A fork is not a setsid. Wait until the control has actually left
# the original group before letting the leader exit.
for ((i=0; i<200; i++)); do
  read -r _ comm _ _ pg sid _ <"/proc/$detached/stat" || exit 4
  [[ $comm == '(sleep)' && $pg == "$detached" && $sid == "$detached" ]] && break
  sleep 0.01
done
(( i < 200 )) || exit 5
echo "$$ $child $detached" >/tmp/same-group
echo "${__map_exec_group%:*}"`})
		state := strings.TrimSpace(Unbanner(res.Stdout))
		if err != nil || res.ExitCode != 0 || !strings.HasPrefix(state, "/tmp/.map-exec-") {
			t.Fatalf("launch background children: %+v %v", res, err)
		}
		// Leave the exit record as the pod wrapper does before the
		// transport returns. The original session must still be identified.
		res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: `
read -r leader child detached </tmp/same-group || exit 1
read -r _ _ status _ group sid _ <"/proc/$detached/stat" || exit 6
[[ $group == "$detached" && $sid == "$detached" && $status != Z ]] || exit 7
read -r _ _ status parent group sid _ <"/proc/$child/stat" || exit 2
[[ $parent != "$leader" && $group == "$leader" && $sid == "$leader" && $status != Z ]] || exit 3
: > ` + shellArg(state+".exit") + `
` + stopCommand(ctx, state)})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("late cancellation: %+v %v", res, err)
		}
		if n := CountProcesses(t, sb, "sleep 987657"); n != 0 {
			t.Errorf("same-group children after leader exit: %d", n)
		}
		if n := CountProcesses(t, sb, "sleep 987658"); n != 1 {
			t.Errorf("children in independent sessions: %d", n)
		}
		assertNoExecResidue(t, sb)
	})
	t.Run("StalePID", func(t *testing.T) {
		// The previous command is gone. Point its stale PID record at
		// the inspecting command itself. No live label can match.
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		before := time.Now()
		res, err := sb.Exec(bounded, sandbox.ExecRequest{Command: `
echo "$$" >/tmp/.map-exec-gone.pid
` + stopCommand(ctx, "/tmp/.map-exec-gone") + `
test ! -e /tmp/.map-exec-gone.pid && echo survived`})
		if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "survived") {
			t.Fatalf("late cancellation targeted another command or left stale state: %+v, %v", res, err)
		}
		if time.Since(before) > 5*time.Second {
			t.Error("missing command exhausted the cleanup bound")
		}
	})
}

func shellArg(arg string) string { return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'" }

func stopCommand(ctx context.Context, state string) string {
	var argv []string
	execgroup.Cancel(ctx, state, func(_ context.Context, cmd []string) {
		for _, arg := range cmd {
			argv = append(argv, shellArg(arg))
		}
	})
	return strings.Join(argv, " ")
}

type cancelCase struct {
	name, marker string
	deadline     bool
	run          func(context.Context) (sandbox.ExecResult, error)
}

func execCancellation(sb sandbox.Sandbox) cancelCase {
	return cancelCase{"Exec", "sleep 987650", false, func(c context.Context) (sandbox.ExecResult, error) {
		return sb.Exec(c, sandbox.ExecRequest{Command: "sleep 987650 & wait"})
	}}
}

func (tc cancelCase) check(t *testing.T, sb sandbox.Sandbox) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	var run context.Context
	var cancel context.CancelFunc
	want := context.Canceled
	if tc.deadline {
		run, cancel = context.WithTimeout(ctx, 5*time.Second)
		want = context.DeadlineExceeded
	} else {
		run, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	type answer struct {
		result sandbox.ExecResult
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		res, err := tc.run(run)
		done <- answer{res, err}
	}()
	for until := time.Now().Add(15 * time.Second); ; {
		if tc.name == "PendingStart" {
			probe, err := sb.Exec(ctx, sandbox.ExecRequest{Command: "test -f /tmp/starting"})
			if err != nil {
				t.Fatal(err)
			}
			if probe.ExitCode == 0 {
				break
			}
		} else if CountProcesses(t, sb, tc.marker) > 0 && run.Err() == nil {
			break
		}
		select {
		case a := <-done:
			t.Fatalf("command returned before observing %q: %+v, %v", tc.marker, a.result, a.err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(until) || run.Err() != nil {
			t.Fatalf("never observed %q running before cancellation", tc.marker)
		}
	}
	if tc.name == "PendingStart" {
		// The image startup script is already live, even though the
		// command it will launch has no process group of its own yet.
		if err := sb.WaitIdle(ctx); !errors.Is(err, sandbox.ErrSandboxBusy) {
			t.Errorf("adopted during image startup: %v", err)
		}
	}
	if !tc.deadline {
		cancel()
	}
	<-run.Done()
	if tc.name == "PendingStart" {
		// On Kubernetes the accepted wrapper has not even called
		// setsid. Let the cancellation probe arrive before it does.
		time.Sleep(150 * time.Millisecond)
		release, err := sb.Exec(ctx, sandbox.ExecRequest{Command: ": >/tmp/release"})
		if err != nil || release.ExitCode != 0 {
			t.Fatalf("release: %+v %v", release, err)
		}
	}
	select {
	case a := <-done:
		if !errors.Is(a.err, want) || a.result.TimedOut {
			t.Errorf("cancellation yielded %+v, %v, want %v and TimedOut false", a.result, a.err, want)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("cancellation did not return promptly")
	}
	if tc.name == "PendingStart" {
		time.Sleep(100 * time.Millisecond)
	}
	if n := CountProcesses(t, sb, tc.marker); n != 0 {
		t.Errorf("after cancellation %d processes still running %q", n, tc.marker)
	}
	assertNoExecResidue(t, sb)
	if tc.name == "Bulk" || tc.name == "Stream" {
		assertNoWriteResidue(t, sb, workdir, "/tmp")
	}
}

// The inspecting command itself may still have a live Kubernetes PID record.
func assertNoExecResidue(t *testing.T, sb sandbox.Sandbox) {
	t.Helper()
	res, err := sb.Exec(t.Context(), sandbox.ExecRequest{Command: `
for f in /tmp/.map-exec-*.pid /tmp/.map-exec-*.exit /tmp/.map-exec-*.killed; do
  [ -e "$f" ] || continue
  if [[ $f == *.pid && $(cat "$f") == "$$" ]]; then continue; fi
  echo "$f"
  exit 1
done
exit 0`})
	if err != nil || res.ExitCode != 0 {
		t.Errorf("exec left state: %+v %v", res, err)
	}
}
