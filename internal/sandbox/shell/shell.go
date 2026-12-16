// Package shell runs the built-in bash tool as a persistent per-session shell,
// on top of the sandbox's stateless Exec + file primitives — no new backend
// surface. cwd, exported variables, functions, aliases, and shell options
// survive across calls via a snapshot on the container's writable layer; the
// other five built-in tools use Exec/ReadFile/WriteFile directly and share
// nothing with the shell's state.
//
// Each call runs as its own exec process, so the sandbox's outside-the-container
// deadline applies to the command verbatim and cannot be forged from inside —
// the property a single always-running shell cannot keep, because with the
// command running AS the resident shell, foreground-versus-background is
// shell-internal state the command can rewrite.
//
// What this package does NOT do is decide whether a tool call may run twice. The
// snapshot lives in the sandbox, and a sandbox is cattle: its filesystem is
// agent-writable, and it can be reaped and re-provisioned under a retry, so it is
// neither a trustworthy nor a durable ledger. At-most-once belongs to the
// executor and the work queue, whose store is the event log.
//
// Divergences from a resident shell — all of them, each pinned by a test:
//   - The `jobs` table does not carry. A backgrounded process survives (it keeps
//     running, reachable by pid), but the next call is a new shell with an empty
//     job table.
//   - Plain (non-exported) variables do not carry; exported ones do. Nothing in
//     `declare` separates a user's plain variables from bash's own internals, so
//     the snapshot draws the line at `export`.
//   - Traps do not carry, and an EXIT trap fires at most once, within the call
//     that installed it. It fires only if the command exits THROUGH it; a command
//     that installs one and then returns normally has it discarded unfired,
//     because the template clears the trap to run its own save. There is no
//     session-long shell for a trap to fire at the end of either way. A command
//     that both installs its own EXIT trap and exits through it also skips that
//     call's snapshot — see the next divergence for what that costs.
//   - A RETURN trap the command sets fires once more, as the command itself
//     finishes: the template runs the command with `.`, and bash runs a RETURN
//     trap when a sourced file finishes. A resident shell has no file to finish.
//   - A call whose shell never finishes its snapshot keeps the PREVIOUS call's
//     state. Replacing the shell (`exec`), having it killed outright (`kill -9
//     $$`, an OOM kill), and exiting through an EXIT trap of one's own all skip
//     the save. Such a call drops its own mutations and the session carries on
//     from the last complete snapshot; a resident shell would have died with the
//     process instead.
//   - A timed-out call's mutations are dropped. A resident shell would keep the
//     ones made before the kill; a SIGKILL leaves no chance to snapshot them, so
//     dropping them is the only behaviour available consistently on both the
//     killed path and the dodged-the-kill-and-overran path.
//   - The timeout bounds the whole call — restore, command, snapshot — not the
//     command alone. The bracket is milliseconds, but a very short timeout pays
//     for it.
//   - xtrace (`set -x`) does not carry, though every other option does. A carried
//     xtrace would have the restore re-enable it and then trace the template's own
//     machinery — the internal state path, the tool-call id — into every later
//     call's stderr, including calls that never asked for it. The call that runs
//     `set -x` still traces its own prologue; the next call starts clean.
//   - A command that shadows the template's own machinery costs its own call, not
//     the session — with one architectural exception, a function named `builtin`.
//     Every name the template owns is `__map_*` and excluded from the snapshot;
//     every builtin it depends on — in the save AND in the restore — is reached
//     through `builtin`, which a shadowing function cannot intercept, and where an
//     alias could still reach the word (anything re-parsed at runtime) it is quoted
//     as well, which a shadowing alias cannot survive. But `builtin` is the one
//     word that routes around a function, so a function NAMED `builtin` is
//     unguardable: written to return 0 it spins the save until the deadline (its
//     own call only); written to break one builtin while delegating the rest it
//     can make the save write an empty snapshot, earn the marker, and reset the
//     command's OWN session (never another — head is per-session). No keyword can
//     enumerate and serialize the shell, so there is no builtin-free path to fall
//     back on. It is deliberate self-sabotage, contained like `rm -rf` of the
//     state dir by the sandbox boundary, not by the template.
//
// The snapshot is the agent's own shell state, not a security boundary: a command
// running as root in the container can rewrite or delete it, and only sabotages
// its own session by doing so. The guarantees that matter — the deadline, and
// at-most-once — are enforced outside the container, where it cannot reach them.
package shell

import (
	"context"
	_ "embed"
	"errors"
	"log/slog"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

//go:embed template.sh
var templateScript string

// stateRoot holds every session's shell state. It must live on the container's
// writable layer (not a tmpfs) so cwd/env survive a container restart; Destroy
// removes it with the container. It is sandbox.ShellStateRoot rather than a
// literal because a read-only-rootfs sandbox has to mount writable space over
// exactly this path, and a second copy of it would be a silent way for the
// shell to stop working.
const stateRoot = sandbox.ShellStateRoot

// snapPrefix names a snapshot directory. It is deliberately not one of domain's
// Prefix* constants: those mirror Anthropic's wire-facing resource ids, and this
// one never leaves the container — it is a directory name, and the value written
// to `head`.
const snapPrefix = "snap"

// Request is one bash tool call.
type Request struct {
	// BeforeEffect runs once, just before a reset or the command itself.
	// Staging the script alone is safe to repeat.
	BeforeEffect func(context.Context, domain.ID) error
	Command      string        // user command bytes, run verbatim
	Restart      bool          // reset the shell (cwd/env/functions/aliases/options) first
	Timeout      time.Duration // per-command; 0 means only the context bounds it
}

// Result is the command's sandbox.ExecResult, with the restart flag the tool
// reports back.
type Result struct {
	sandbox.ExecResult
	Restarted bool
}

// ErrStateUnconfirmed means a shell state change might have landed even
// though the sandbox returned no receipt. Staging the command has no such effect.
var ErrStateUnconfirmed = errors.New("shell state write not confirmed")

func setHead(ctx context.Context, sb sandbox.Sandbox, state string, head []byte) error {
	err := sb.WriteFile(ctx, state+"/head", head)
	if errors.Is(err, sandbox.ErrImageStartup) {
		return errors.Join(ErrStateUnconfirmed, err)
	}
	return err
}

// Run executes one bash tool call against sb, carrying the shell's state in the
// container between calls. session scopes the state; id names this call's command
// file.
func Run(ctx context.Context, sb sandbox.Sandbox, session, id domain.ID, req Request) (Result, error) {
	state := stateRoot + "/" + session.String()
	var res Result

	start := func() error {
		if req.BeforeEffect == nil {
			return nil
		}
		f := req.BeforeEffect
		req.BeforeEffect = nil
		return f(ctx, id)
	}

	if req.Restart {
		// Emptying the head pointer is the whole reset: the restore reads head with
		// `$(<head)`, so an empty file is no committed snapshot and the next call
		// starts from a fresh shell in the workdir. The container's other files are
		// untouched, as the reference's restart leaves them. This goes through the
		// sandbox's file API rather than a `rm` in the *session's* shell, which
		// carries whatever the agent has done to it — its PATH, its functions, its
		// aliases — so a call that dropped a program named `rm` earlier in that PATH
		// would make the reset exit 0 without removing anything: a restart that
		// reports success and resets nothing. WriteFile runs no session shell and is
		// gated on its own error rather than a command's exit code. It is not
		// immune, though: since #71 it renames a temporary file into place, so it
		// resolves `mv` against the container's PATH, and an agent that plants one
		// can fool its own restart the same way. Closing that would take a file API
		// that never shells out at all, which neither backend has.
		if err := start(); err != nil {
			return Result{}, err
		}
		if err := setHead(ctx, sb, state, nil); err != nil {
			return Result{}, err
		}
		res.Restarted = true
		if req.Command == "" {
			return res, nil
		}
	}

	// The snapshot gets a directory of its own, minted here rather than named
	// after the tool id: the executor may retry a tool call under the id it
	// already used, and a retry must not find the previous attempt's files — least
	// of all its `done` marker, which would let a re-save that failed part-way be
	// committed over the top of them.
	snap := state + "/snap/" + domain.NewID(snapPrefix).String()

	if err := sb.WriteFile(ctx, state+"/cmd/"+id.String(), []byte(req.Command)); err != nil {
		return Result{}, err
	}
	script := strings.NewReplacer(
		"__STATE__", shellSingleQuote(state),
		"__ID__", shellSingleQuote(id.String()),
		"__SNAP__", shellSingleQuote(snap),
	).Replace(templateScript)

	if err := start(); err != nil {
		return Result{}, err
	}
	er, err := sb.Exec(ctx, sandbox.ExecRequest{Command: script, Timeout: req.Timeout})
	if err != nil {
		return Result{}, err
	}
	res.ExecResult = er

	// Commit this call's snapshot only if the call finished inside its deadline
	// AND the snapshot is complete. Both halves are load-bearing.
	//
	// The deadline drops a timed-out call's mutations whether the watchdog's
	// SIGKILL landed or the command dodged the kill, overran, and exited on its
	// own terms — where the EXIT trap does run. It also means a command the
	// sandbox abandoned cannot reach a later call by writing its snapshot long
	// after Exec stopped waiting: that write lands in a directory of its own that
	// nothing will ever point at.
	//
	// The `done` marker — written by the template last, and only if every write
	// succeeded — is what stops a call that finished but never saved from
	// committing an empty or half-written snapshot. A command can end its shell
	// without ever reaching the save (`exec`, `kill -9 $$`, an OOM kill, an EXIT
	// trap of its own), and none of those is a timeout. Pointing `head` at what
	// such a call left behind would not merely drop that call's mutations: it
	// would move `head` off the last good snapshot and take every earlier call's
	// state with it. Leaving `head` alone costs the call its own mutations and
	// nothing more.
	//
	// A read of the marker that got no answer is the same "not saved": its
	// output lost on its way after the read began (sandbox.ErrOutputLost), or
	// an image's startup that ended the read's shell first, its status the
	// startup's (sandbox.ErrUnframedStatus). The command has run, and a fault
	// would leave the call for a reclaim that runs it again (#942).
	if res.TimedOut {
		return res, nil
	}
	done, err := sb.ReadFile(ctx, snap+"/done")
	if err != nil {
		if errors.Is(err, sandbox.ErrFileNotExist) || errors.Is(err, sandbox.ErrOutputLost) ||
			errors.Is(err, sandbox.ErrUnframedStatus) {
			return res, nil
		}
		return Result{}, err
	}
	if err := setHead(ctx, sb, state, []byte(path.Base(snap))); err != nil {
		return Result{}, err
	}
	// Only a confirmed command and head commit can reach this point.
	// The receipt lets the next observer ignore this invocation's background
	// jobs. A lost rename reply cannot undo the commit. A missing receipt
	// conservatively leaves those jobs blocking adoption until they exit.
	if group := completedGroup.FindSubmatch(done); group != nil {
		if err := sb.WriteFile(ctx, state+"/"+execgroup.BackgroundPrefix+string(group[1]), nil); err != nil {
			slog.WarnContext(ctx, "background receipt not confirmed after shell commit", "session_id", session, "err", err)
		}
	}
	return res, nil
}

var completedGroup = regexp.MustCompile("^" + regexp.QuoteMeta(execgroup.StatePrefix) + "([0-9a-f]{16}):[0-9]+$")

// shellSingleQuote wraps s so bash treats it as a single literal word. Session
// and tool ids carry no metacharacters, but quoting keeps the substitution
// unforgeable regardless of what an id ever becomes. This is the canonical POSIX
// single-quote escape, deliberately mirroring docker.shellQuote rather than
// sharing a symbol across the two sandbox packages; there is one correct
// implementation, so the copies cannot meaningfully drift.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
