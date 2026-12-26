package toolset_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
)

// The backstop for a fake no test reports itself: an exec any fake here
// refused for want of the platform's script preamble fails the run
// (sandboxtest.RefuseUnscripted).
func TestMain(m *testing.M) { os.Exit(sandboxtest.Main(m, (*testing.M).Run)) }

// fakeSandbox answers with whatever the test scripted, so the fault paths a real
// daemon will not produce on demand can be pinned.
type fakeSandbox struct {
	exec     sandbox.ExecResult
	execErr  error
	files    map[string]string
	readErr  error
	writeErr error
	commands []string
	timeouts []time.Duration
	reads    []string
	writes   []string
	// unscripted is every exec refused as a platform script without its
	// preamble — neither sandbox.ExecScript's, nor a framed search's, nor the
	// bash tool's (sandboxtest.Scripted).
	unscripted sandboxtest.ExecLedger
}

func (f *fakeSandbox) ID() string         { return "fake" }
func (f *fakeSandbox) Image() string      { return "" }
func (f *fakeSandbox) InstanceID() string { return f.ID() }

func (f *fakeSandbox) Exec(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	// A backend refuses a command too long to run before anything runs.
	if err := sandbox.CheckCommand(req.Command); err != nil {
		return sandbox.ExecResult{}, err
	}
	if err := sandboxtest.RefuseUnscripted(&f.unscripted, req.Command); err != nil {
		return sandbox.ExecResult{}, err
	}
	f.commands = append(f.commands, req.Command)
	f.timeouts = append(f.timeouts, req.Timeout)
	if f.execErr != nil {
		return sandbox.ExecResult{}, f.execErr
	}
	return framed(req.Command, f.exec), nil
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

func (f *fakeSandbox) ReadFile(_ context.Context, path string) ([]byte, error) {
	f.reads = append(f.reads, path)
	if f.readErr != nil {
		return nil, f.readErr
	}
	data, ok := f.files[path]
	if !ok {
		return nil, sandbox.ErrFileNotExist
	}
	return []byte(data), nil
}

func (f *fakeSandbox) WriteFile(_ context.Context, path string, data []byte) error {
	f.writes = append(f.writes, path)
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

func run(t *testing.T, sb sandbox.Sandbox, name, input string) (toolset.Result, error) {
	t.Helper()
	r := toolset.Runner{Sandbox: sb, Session: domain.NewID("sesn")}
	return r.Run(context.Background(), domain.NewID("sevt"), name, json.RawMessage(input))
}

// A backend fault is the executor's problem, not the model's: it comes back as
// an error, never as a tool result the model would try to reason about.
func TestBackendFaultIsNotAToolError(t *testing.T) {
	boom := errors.New("dial unix /var/run/docker.sock: connection refused")

	cases := []struct {
		name  string
		sb    *fakeSandbox
		tool  string
		input string
	}{
		{"bash exec", &fakeSandbox{execErr: boom}, "bash", `{"command":"echo hi"}`},
		{"glob exec", &fakeSandbox{execErr: boom}, "glob", `{"pattern":"*.go"}`},
		{"grep exec", &fakeSandbox{execErr: boom}, "grep", `{"pattern":"x"}`},
		{"read", &fakeSandbox{readErr: boom}, "read", `{"file_path":"a.txt"}`},
		{"write", &fakeSandbox{writeErr: boom}, "write", `{"file_path":"a.txt","content":"x"}`},
		{"edit read", &fakeSandbox{readErr: boom}, "edit", `{"file_path":"a.txt","old_string":"a","new_string":"b"}`},
		{"edit write", &fakeSandbox{
			files:    map[string]string{"/workspace/a.txt": "a"},
			writeErr: boom,
		}, "edit", `{"file_path":"a.txt","old_string":"a","new_string":"b"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := run(t, tc.sb, tc.tool, tc.input)
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the backend fault", err)
			}
		})
	}
}

// An answer the image's startup pushed out of the output
// (sandbox.StartupOutputError) is no backend fault, for any tool: every shell
// on that image prints the same, so a reclaim would meet it again and re-run
// a command that had already run. It is a tool error naming the image, and
// telling the model when the command ran.
func TestAStartupFloodIsAToolErrorForEveryTool(t *testing.T) {
	ran := &sandbox.StartupOutputError{What: "the command's exit record", Ran: true}
	read := fmt.Errorf("probe: %w", &sandbox.StartupOutputError{What: "the read of /workspace/a.txt"})
	cases := []struct {
		name  string
		sb    *fakeSandbox
		tool  string
		input string
		ran   bool
	}{
		{"bash", &fakeSandbox{execErr: ran}, "bash", `{"command":"echo hi"}`, true},
		{"glob", &fakeSandbox{execErr: ran}, "glob", `{"pattern":"*.go"}`, true},
		{"grep", &fakeSandbox{execErr: ran}, "grep", `{"pattern":"x"}`, true},
		{"read", &fakeSandbox{readErr: read}, "read", `{"file_path":"a.txt"}`, false},
		{"edit", &fakeSandbox{readErr: read}, "edit", `{"file_path":"a.txt","old_string":"a","new_string":"b"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := run(t, tc.sb, tc.tool, tc.input)
			if err != nil {
				t.Fatalf("err = %v, want a tool result", err)
			}
			if !res.IsError || !strings.HasPrefix(res.Content, tc.tool+": ") || !strings.Contains(res.Content, "startup file (BASH_ENV)") ||
				!strings.Contains(res.Content, "output cap") {
				t.Errorf("result = %+v, want an error result naming the image's startup and the output cap", res)
			}
			if got := strings.Contains(res.Content, "The command ran"); got != tc.ran {
				t.Errorf("result = %q; says the command ran: %v, want %v", res.Content, got, tc.ran)
			}
		})
	}
}

// A platform script the image's startup ended before it began
// (sandbox.StartupExitError) is no backend fault either, for any tool: every
// shell on that image ends the same way, so a reclaim would meet it again. It
// is a tool error naming the image's startup and the status it left, and
// telling the model when the command ran.
func TestAStartupExitIsAToolErrorForEveryTool(t *testing.T) {
	ran := &sandbox.StartupExitError{What: "the command's exit record", Status: 0, MayHaveRun: true}
	killed := &sandbox.StartupExitError{What: "the write of /workspace/a.txt", Status: 137}
	read := fmt.Errorf("probe: %w", &sandbox.StartupExitError{What: "the read of /workspace/a.txt", Status: 10})
	cases := []struct {
		name  string
		sb    *fakeSandbox
		tool  string
		input string
		ran   bool
	}{
		{"bash", &fakeSandbox{execErr: ran}, "bash", `{"command":"echo hi"}`, true},
		{"glob", &fakeSandbox{execErr: ran}, "glob", `{"pattern":"*.go"}`, true},
		{"read", &fakeSandbox{readErr: read}, "read", `{"file_path":"a.txt"}`, false},
		{"edit", &fakeSandbox{readErr: read}, "edit", `{"file_path":"a.txt","old_string":"a","new_string":"b"}`, false},
		{"write", &fakeSandbox{writeErr: killed}, "write", `{"file_path":"a.txt","content":"x"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := run(t, tc.sb, tc.tool, tc.input)
			if err != nil {
				t.Fatalf("err = %v, want a tool result", err)
			}
			if !res.IsError || !strings.HasPrefix(res.Content, tc.tool+": ") || !strings.Contains(res.Content, "startup file (BASH_ENV)") {
				t.Errorf("result = %+v, want an error result naming the image's startup", res)
			}
			if got := strings.Contains(res.Content, "The command may have run"); got != tc.ran {
				t.Errorf("result = %q; says the command may have run: %v, want %v", res.Content, got, tc.ran)
			}
			if signal := tc.tool == "write"; strings.Contains(res.Content, "killed by signal 9") != signal ||
				strings.Contains(res.Content, "running it again meets the same") == signal {
				t.Errorf("result = %q; want a signal named, and a retry that may meet the same, only for a status past 128", res.Content)
			}
		})
	}
}

// A destroyed sandbox is a backend fault too — the session survives, this tool
// call does not, and the executor decides what happens next.
func TestDestroyedSandboxIsABackendFault(t *testing.T) {
	sb := &fakeSandbox{execErr: sandbox.ErrNotFound}
	if _, err := run(t, sb, "bash", `{"command":"echo hi"}`); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("err = %v, want sandbox.ErrNotFound", err)
	}
}

// The file sentinels are the model's to see: a missing file, a directory, a path
// blocked by a file, an oversize read are all things the model can recover from by
// trying something else, so they are tool results and not errors.
func TestFileSentinelsAreToolErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"missing", sandbox.ErrFileNotExist, "no such file"},
		{"directory", sandbox.ErrIsDirectory, "not a regular file"},
		{"non-regular", sandbox.ErrNotRegularFile, "not a regular file"},
		{"not a directory", sandbox.ErrNotDirectory, "not a directory"},
		{"not replaceable", sandbox.ErrNotReplaceable, "only replace a file whole"},
		{"too large", sandbox.ErrFileTooLarge, "4194304"},
		// The unwritable-target refusal carries the sandbox's own strerror
		// text, normalized the way the reference's fsErrorMessage table is:
		// its one mapped case takes the reference's wording, everything else
		// passes through in Go's errno spelling (lowercase, the way the
		// reference has rendered an unmapped errno since anthropic-sdk-go
		// v1.63.0 — agenttoolset.go fsErrorMessage), and a bare sentinel falls
		// back to its own words (plan 23, #306).
		{"not writable", &sandbox.PathNotWritableError{Path: "a.txt", Reason: "Read-only file system"}, "read-only file system"},
		{"not writable normalized", &sandbox.PathNotWritableError{Path: "a.txt", Reason: "Permission denied"}, "permission denied"},
		// EPERM's spelling normalizes too: the reference's table matches
		// fs.ErrPermission, which Go answers for EACCES and EPERM alike.
		{"not writable eperm", &sandbox.PathNotWritableError{Path: "a.txt", Reason: "Operation not permitted"}, "permission denied"},
		{"not writable bare", sandbox.ErrNotWritable, "cannot be written"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, tool := range []struct{ name, input string }{
				{"read", `{"file_path":"a.txt"}`},
				{"edit", `{"file_path":"a.txt","old_string":"a","new_string":"b"}`},
			} {
				res, err := run(t, &fakeSandbox{readErr: tc.err}, tool.name, tool.input)
				if err != nil {
					t.Fatalf("%s: err = %v, want a tool result", tool.name, err)
				}
				if !res.IsError || !strings.Contains(res.Content, tc.want) {
					t.Fatalf("%s: result = %+v, want an error result mentioning %q", tool.name, res, tc.want)
				}
				wantNoBash(t, tool.name, res)
			}

			// The write side answers the same way. Two of these sentinels reach the
			// toolset only from a write — a path blocked by a file, and a target that
			// is a directory — and a write left unclassified is the one the executor
			// retries into a doomed loop (#71).
			res, err := run(t, &fakeSandbox{writeErr: tc.err}, "write", `{"file_path":"a.txt","content":"x"}`)
			if err != nil {
				t.Fatalf("write: err = %v, want a tool result", err)
			}
			if !res.IsError || !strings.Contains(res.Content, tc.want) {
				t.Fatalf("write: result = %+v, want an error result mentioning %q", res, tc.want)
			}
			wantNoBash(t, "write", res)

			// And through `edit`, whose write follows a read that worked: the file it
			// found is not the file it can replace.
			sb := &fakeSandbox{files: map[string]string{sandbox.DefaultWorkdir + "/a.txt": "a"}, writeErr: tc.err}
			res, err = run(t, sb, "edit", `{"file_path":"a.txt","old_string":"a","new_string":"b"}`)
			if err != nil {
				t.Fatalf("edit: err = %v, want a tool result", err)
			}
			if !res.IsError || !strings.Contains(res.Content, tc.want) {
				t.Fatalf("edit: result = %+v, want an error result mentioning %q", res, tc.want)
			}
			wantNoBash(t, "edit", res)
		})
	}
}

// wantNoBash fails a file-tool result that advises bash: a session may have
// bash disabled, and these results reach it all the same (#634).
func wantNoBash(t *testing.T, tool string, res toolset.Result) {
	t.Helper()
	if strings.Contains(strings.ToLower(res.Content), "bash") {
		t.Errorf("%s: result %q advises bash", tool, res.Content)
	}
}

// Relative tool paths resolve against the sandbox's workdir, and the default
// workdir is the sandbox's own.
func TestPathsResolveAgainstTheWorkdir(t *testing.T) {
	sb := &fakeSandbox{}
	r := toolset.Runner{Sandbox: sb, Session: domain.NewID("sesn")}
	if _, err := r.Run(context.Background(), domain.NewID("sevt"), "write",
		json.RawMessage(`{"file_path":"sub/a.txt","content":"x"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(sb.writes) != 1 || sb.writes[0] != sandbox.DefaultWorkdir+"/sub/a.txt" {
		t.Fatalf("writes = %v, want the workdir-rooted path", sb.writes)
	}

	custom := toolset.Runner{Sandbox: sb, Session: domain.NewID("sesn"), Workdir: "/srv/app"}
	if _, err := custom.Run(context.Background(), domain.NewID("sevt"), "read",
		json.RawMessage(`{"file_path":"a.txt"}`)); err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := sb.reads[len(sb.reads)-1]; got != "/srv/app/a.txt" {
		t.Fatalf("read %q, want it rooted at the configured workdir", got)
	}
}

// Every tool call carries a deadline into the sandbox: the one the model chose,
// clamped to MaxTimeout, or the package default. A model-chosen timeout is a
// lease the executor has to keep alive, so none of these may be unbounded — and
// a millisecond count big enough to overflow a Duration must not come out as an
// instant deadline.
func TestEveryCallIsDeadlined(t *testing.T) {
	cases := []struct {
		name  string
		tool  string
		input string
		want  time.Duration
	}{
		{"bash default", "bash", `{"command":"echo hi"}`, toolset.DefaultTimeout},
		{"bash honours timeout_ms", "bash", `{"command":"echo hi","timeout_ms":1500}`, 1500 * time.Millisecond},
		{"bash clamps a long timeout", "bash", `{"command":"echo hi","timeout_ms":86400000}`, toolset.MaxTimeout},
		{"bash clamps an overflowing timeout", "bash",
			`{"command":"echo hi","timeout_ms":9223372036854775807}`, toolset.MaxTimeout},
		{"bash ignores a negative timeout", "bash", `{"command":"echo hi","timeout_ms":-1}`, toolset.DefaultTimeout},
		{"glob", "glob", `{"pattern":"*.go"}`, toolset.DefaultTimeout},
		{"grep", "grep", `{"pattern":"x"}`, toolset.DefaultTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := &fakeSandbox{}
			if _, err := run(t, sb, tc.tool, tc.input); err != nil {
				t.Fatalf("%s: %v", tc.tool, err)
			}
			if len(sb.timeouts) != 1 || sb.timeouts[0] != tc.want {
				t.Fatalf("deadline = %v, want %v", sb.timeouts, tc.want)
			}
		})
	}
}

// A NUL byte in a model-supplied path or pattern is the model's malformed
// input, not the sandbox failing: it is a tool error, and it never reaches the
// sandbox (where a tar header or a truncated command would misclassify it as a
// backend fault). Pinned with a fake sandbox that would return a Go error if
// the byte got through.
func TestNULInAPathIsAToolError(t *testing.T) {
	boom := errors.New("archive/tar: header field contains a NUL byte")
	// json.Marshal escapes the NUL properly, so the JSON is valid and the tool's
	// own Unmarshal succeeds — the byte reaches badField, not the JSON decoder.
	bad := "a\x00b"
	mk := func(m map[string]any) string {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cases := []struct {
		tool, field, input string
	}{
		{"read", "file_path", mk(map[string]any{"file_path": bad})},
		{"write", "file_path", mk(map[string]any{"file_path": bad, "content": "x"})},
		{"edit", "file_path", mk(map[string]any{"file_path": bad, "old_string": "a", "new_string": "b"})},
		{"glob", "pattern", mk(map[string]any{"pattern": bad})},
		{"glob", "path", mk(map[string]any{"pattern": "*", "path": bad})},
		{"grep", "pattern", mk(map[string]any{"pattern": bad})},
		{"grep", "path", mk(map[string]any{"pattern": "x", "path": bad})},
	}
	for _, tc := range cases {
		t.Run(tc.tool+" "+tc.field, func(t *testing.T) {
			sb := &fakeSandbox{execErr: boom, writeErr: boom, readErr: boom}
			res, err := run(t, sb, tc.tool, tc.input)
			if err != nil {
				t.Fatalf("err = %v, want a tool result — the NUL must be caught before the sandbox", err)
			}
			if !res.IsError || !strings.Contains(res.Content, tc.field+" must not contain a NUL byte") {
				t.Fatalf("result = %+v, want a NUL tool error on %s", res, tc.field)
			}
			if len(sb.commands)+len(sb.writes)+len(sb.reads) != 0 {
				t.Fatalf("the bad input reached the sandbox: commands=%v writes=%v reads=%v",
					sb.commands, sb.writes, sb.reads)
			}
		})
	}
}

// An absolute glob pattern is rooted at "/", so a non-existent path argument is
// not turned into its search root (which would make it fail the directory
// check). Pinned against the rendered script rather than a container.
func TestAbsoluteGlobPatternIgnoresPath(t *testing.T) {
	sb := &fakeSandbox{}
	if _, err := run(t, sb, "glob", `{"pattern":"/etc/*.conf","path":"does-not-exist"}`); err != nil {
		t.Fatalf("glob: %v", err)
	}
	script := sb.commands[0]
	if !strings.Contains(script, "root='/'") {
		t.Fatalf("script does not root an absolute pattern at /:\n%s", script)
	}
	if strings.Contains(script, "does-not-exist") {
		t.Fatalf("the path argument leaked into an absolute pattern's script:\n%s", script)
	}
}

// A grep regex that happens to start with "/" is a regex, not an absolute root:
// it must still search the workdir, never the whole filesystem.
func TestGrepPatternStartingWithSlashSearchesTheWorkdir(t *testing.T) {
	sb := &fakeSandbox{}
	if _, err := run(t, sb, "grep", `{"pattern":"/usr/local"}`); err != nil {
		t.Fatalf("grep: %v", err)
	}
	script := sb.commands[0]
	if !strings.Contains(script, "'-e' '/usr/local' '--' '"+sandbox.DefaultWorkdir+"'") {
		t.Fatalf("grep did not root at the workdir:\n%s", script)
	}
}

// A search that outran its deadline is an error result, not an empty one: "no
// matches" from a command that never finished would be a lie.
func TestSearchTimeoutIsAnErrorResult(t *testing.T) {
	for _, tool := range []struct{ name, input string }{
		{"glob", `{"pattern":"**/*.go"}`},
		{"grep", `{"pattern":"x"}`},
	} {
		sb := &fakeSandbox{exec: sandbox.ExecResult{TimedOut: true, ExitCode: 137}}
		res, err := run(t, sb, tool.name, tool.input)
		if err != nil {
			t.Fatalf("%s: %v", tool.name, err)
		}
		if !res.IsError || !strings.Contains(res.Content, "timed out") {
			t.Fatalf("%s: result = %+v, want a timeout error result", tool.name, res)
		}
	}
}

// A failed search hands back what the command itself said, from inside its
// frame; a silent failure still names the tool and its exit code rather than
// reading as an empty result. Each stream's cut is said where it cut, by both
// tools alike (sandbox.ExecResult's per-stream flags): after the messages the
// cap cut, and in front where it cut the output, or took the messages whole,
// begin line and all — and nowhere where it cut only past the end lines.
func TestSearchFailure(t *testing.T) {
	for _, tool := range []string{"glob", "grep"} {
		sb := &fakeSandbox{exec: sandbox.ExecResult{ExitCode: 2, Stdout: scriptBegan, Stderr: "banner" + scriptBegan + "unmatched [\n"}}
		res, _ := run(t, sb, tool, `{"pattern":"[","path":"x"}`)
		if !res.IsError || res.Content != "unmatched [" {
			t.Fatalf("%s = %+v, want the command's own message alone", tool, res)
		}

		silent := &fakeSandbox{exec: sandbox.ExecResult{ExitCode: 9, Stdout: scriptBegan, Stderr: scriptBegan}}
		res, _ = run(t, silent, tool, `{"pattern":"*"}`)
		if !res.IsError || res.Content != tool+": failed with exit code 9" {
			t.Fatalf("%s = %+v, want the exit code", tool, res)
		}

		for _, tc := range []struct {
			exec sandbox.ExecResult
			want string
		}{
			{sandbox.ExecResult{ExitCode: 9, Stdout: scriptBegan, Stderr: scriptBegan + "err: a\nerr: b" + scriptNoEnd, StderrTruncated: true},
				"err: a\nerr: b\n[output truncated]"},
			{sandbox.ExecResult{ExitCode: 9, Stdout: scriptBegan, Stderr: "flood flood", StderrTruncated: true},
				"[output truncated]\n" + tool + ": failed with exit code 9"},
			{sandbox.ExecResult{ExitCode: 9, Stdout: scriptBegan + "partial" + scriptNoEnd, Stderr: scriptBegan + "err: a\n", StdoutTruncated: true},
				"[output truncated]\npartial\nerr: a"},
			// A cap that cut both streams only after their end lines — an
			// EXIT trap's flood — took nothing the command said.
			{sandbox.ExecResult{ExitCode: 9, Stdout: scriptBegan + "partial" + scriptEnded + "trap flood",
				Stderr: scriptBegan + "err: a\n" + scriptEnded + "trap flood", StdoutTruncated: true, StderrTruncated: true},
				"partial\nerr: a"},
		} {
			res, _ := run(t, &fakeSandbox{exec: tc.exec}, tool, `{"pattern":"*"}`)
			if !res.IsError || res.Content != tc.want {
				t.Errorf("%s over %+v = %+v, want the error %q", tool, tc.exec, res, tc.want)
			}
		}
	}
}

// glob reports at most globLimit paths, newest first — the sort is the shell's,
// so the cut is simply the head of what it printed.
func TestGlobLimit(t *testing.T) {
	var stdout strings.Builder
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&stdout, "1700000000.%09d /workspace/f%d.go\x00", i, i)
	}
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + stdout.String()}}
	res, err := run(t, sb, "glob", `{"pattern":"**/*.go"}`)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	lines := strings.Split(res.Content, "\n")
	if len(lines) != 200 {
		t.Fatalf("glob returned %d paths, want 200", len(lines))
	}
	if lines[0] != "/workspace/f0.go" {
		t.Fatalf("first path = %q, want the shell's own order preserved", lines[0])
	}
}

// A glob answer the output cap cut keeps only the records their NUL ends: a
// path the cap cut short is not a path, and the end line's start, which the
// cap may leave too, is none of the answer.
func TestGlobKeepsOnlyWholeRecords(t *testing.T) {
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + "2.000000000 /workspace/a.go\x001.000000000 /workspace/b-cut" + scriptCutInEnd,
		StdoutTruncated: true}}
	if res, err := run(t, sb, "glob", `{"pattern":"*.go"}`); err != nil || res.IsError || res.Content != "/workspace/a.go" {
		t.Fatalf("glob = %+v, %v; want the one whole record", res, err)
	}
	// A stderr flood beside a whole answer is no reason to doubt it.
	sb = &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + "2.000000000 /workspace/a.go\x00", Stderr: "flood",
		StderrTruncated: true}}
	if res, err := run(t, sb, "glob", `{"pattern":"*.go"}`); err != nil || res.IsError || res.Content != "/workspace/a.go" {
		t.Fatalf("glob = %+v, %v; want the answer", res, err)
	}
}

// An absolute pattern names its own root, so it is not hung off the search root.
func TestAbsoluteGlobPattern(t *testing.T) {
	sb := &fakeSandbox{}
	if _, err := run(t, sb, "glob", `{"pattern":"/etc/*.conf"}`); err != nil {
		t.Fatalf("glob: %v", err)
	}
	if !strings.Contains(sb.commands[0], "prefix=''") {
		t.Fatalf("script keeps a prefix for an absolute pattern:\n%s", sb.commands[0])
	}
}

// The tool result is what goes on the event log forever, so it is capped — and
// the cut backs off to a rune boundary rather than splitting a character.
func TestOutputIsCapped(t *testing.T) {
	// 3-byte runes: the cap is not a multiple of 3, so a raw byte slice
	// would split a rune — a 2-byte fixture against the even cap never
	// could, and proved nothing. writeErr keeps this fixture on the
	// plain-truncation path; the spill preview's own cut is pinned by
	// TestOversizedOutputSpillsToTheSandbox with the same rune width.
	long := strings.Repeat("€", toolset.MaxOutputBytes/2)
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: long, ExitCode: 0}, writeErr: errors.New("no spill")}
	res, err := run(t, sb, "grep", `{"pattern":"x"}`)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.HasSuffix(res.Content, "\n[output truncated]") {
		t.Fatalf("content does not report the truncation")
	}
	body := strings.TrimSuffix(res.Content, "\n[output truncated]")
	if len(body) > toolset.MaxOutputBytes {
		t.Fatalf("content is %d bytes, want at most %d", len(body), toolset.MaxOutputBytes)
	}
	if !utf8.ValidString(body) {
		t.Fatal("the cut split a rune")
	}
}

// bash's status trailer is the load-bearing signal — did the command fail — and
// must survive truncation of a huge output, not be lopped off the end of it.
func TestBashStatusTrailerSurvivesTruncation(t *testing.T) {
	huge := strings.Repeat("x", toolset.MaxOutputBytes+50_000)

	// Both failure arms spill before capping — the spill file must hold the
	// WHOLE output, not the capped preview, and the notice rides between the
	// truncated body and the status trailer. Explicit ids so the file's
	// content can be asserted, not just its existence.
	bash := func(t *testing.T, sb *fakeSandbox, input string) (toolset.Result, string) {
		t.Helper()
		r := toolset.Runner{Sandbox: sb, Session: domain.NewID("sesn")}
		id := domain.NewID("sevt")
		res, err := r.Run(context.Background(), id, "bash", json.RawMessage(input))
		if err != nil {
			t.Fatalf("bash: %v", err)
		}
		return res, "/tmp/tool_outputs/" + id.String() + ".txt"
	}

	t.Run("exit code", func(t *testing.T) {
		sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: huge, ExitCode: 7}}
		res, spillPath := bash(t, sb, `{"command":"big; exit 7"}`)
		if !res.IsError || !strings.HasSuffix(res.Content, "\nexit code: 7") {
			t.Fatalf("content tail = %q, want the exit code to survive", tail(res.Content))
		}
		if len(res.Content) > toolset.MaxOutputBytes {
			t.Fatalf("content is %d bytes, want it within the cap", len(res.Content))
		}
		if !strings.Contains(res.Content, "[output truncated; full output written to "+spillPath+"]") {
			t.Fatal("content does not report the truncation and the spill file")
		}
		if sb.files[spillPath] != huge {
			t.Fatalf("spill file holds %d bytes, want the full %d", len(sb.files[spillPath]), len(huge))
		}
	})

	t.Run("timeout", func(t *testing.T) {
		sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: huge, TimedOut: true}}
		res, spillPath := bash(t, sb, `{"command":"big","timeout_ms":500}`)
		if !res.IsError || !strings.HasSuffix(res.Content, "state changes were dropped") {
			t.Fatalf("content tail = %q, want the timeout notice to survive", tail(res.Content))
		}
		if len(res.Content) > toolset.MaxOutputBytes {
			t.Fatalf("content is %d bytes, want it within the cap", len(res.Content))
		}
		if !strings.Contains(res.Content, "[output truncated; full output written to "+spillPath+"]") {
			t.Fatal("content does not report the truncation and the spill file")
		}
		if sb.files[spillPath] != huge {
			t.Fatalf("spill file holds %d bytes, want the full %d", len(sb.files[spillPath]), len(huge))
		}
	})
}

func tail(s string) string {
	if len(s) > 60 {
		return "…" + s[len(s)-60:]
	}
	return s
}

// A file_path too long for Linux is refused before the sandbox is asked —
// no read, no write, no exec — and one at the bounds is handed to it. A write
// or an edit lands under a 27-byte temporary name in the file's directory
// first, so its directory is held to 4067 bytes too.
func TestFilePathsTooLongForLinuxAreRefusedBeforeTheSandbox(t *testing.T) {
	name := strings.Repeat("n", 255)
	atBound := "/" + strings.Repeat(name+"/", 15) + strings.Repeat("f", 4095-1-15*256)
	inputs := map[string]string{"read": `}`, "write": `,"content":"x"}`, "edit": `,"old_string":"x","new_string":"y"}`}
	for tool, rest := range inputs {
		in := func(p string) string { return `{"file_path":"` + p + `"` + rest }
		for p, want := range map[string]string{
			atBound + "f":               tool + ": file name too long: the file_path resolves to a 4096-byte path",
			"a/" + name + "n/b":         tool + ": file name too long: the file_path holds a 256-byte name",
			strings.Repeat("x/", 70000): tool + ": file name too long: the file_path resolves to a 140010-byte path",
		} {
			sb := &fakeSandbox{}
			res, err := run(t, sb, tool, in(p))
			if err != nil || !res.IsError || !strings.HasPrefix(res.Content, want) {
				t.Errorf("%s of a %d-byte path = %+v, %v; want %q", tool, len(p), res, err, want)
			}
			if n := len(sb.reads) + len(sb.writes) + len(sb.commands); n != 0 {
				t.Errorf("%s of a %d-byte path asked the sandbox %d times", tool, len(p), n)
			}
		}
		// The 4067-byte directory a write may land in, with the 27-byte
		// name that fills the path, and with one more byte of directory and
		// one less of name — a 4095-byte path that a write and an edit
		// refuse, for its temporary, and a read hands to the sandbox.
		tightest := "/" + strings.Repeat(name+"/", 15) + strings.Repeat("e", 226) + "/" + strings.Repeat("f", 27)
		oneOver := "/" + strings.Repeat(name+"/", 15) + strings.Repeat("e", 227) + "/" + strings.Repeat("f", 26)
		for _, p := range []string{atBound, tightest, "a/" + name} {
			sb := &fakeSandbox{files: map[string]string{atBound: "x", tightest: "x", "/workspace/a/" + name: "x"}}
			if res, err := run(t, sb, tool, in(p)); err != nil || res.IsError {
				t.Errorf("%s at the bounds = %+v, %v; want the sandbox's answer", tool, res, err)
			}
		}
		sb := &fakeSandbox{files: map[string]string{oneOver: "x"}}
		res, err := run(t, sb, tool, in(oneOver))
		if tool == "read" {
			if err != nil || res.IsError {
				t.Errorf("read of a 4095-byte path in a 4068-byte directory = %+v, %v; want the sandbox's answer", res, err)
			}
			continue
		}
		want := tool + ": file name too long: the file lands first under a 27-byte temporary name beside it, " +
			"and in the file_path's 4068-byte directory that is a 4096-byte path, over the 4095 bytes a Linux path can hold; shorten it"
		if err != nil || !res.IsError || res.Content != want {
			t.Errorf("%s of a 4095-byte path in a 4068-byte directory = %+v, %v; want %q", tool, res, err, want)
		}
		if n := len(sb.reads) + len(sb.writes) + len(sb.commands); n != 0 {
			t.Errorf("%s of a 4095-byte path in a 4068-byte directory asked the sandbox %d times", tool, n)
		}
	}
}

// A sandbox-level truncation says so, and stderr follows stdout whole rather
// than being run onto the end of its last line.
func TestCombine(t *testing.T) {
	sb := &fakeSandbox{exec: sandbox.ExecResult{
		Stdout: "out", Stderr: "err", StdoutTruncated: true, ExitCode: 1,
	}}
	res, err := run(t, sb, "bash", `{"command":"x"}`)
	if err != nil {
		t.Fatalf("bash: %v", err)
	}
	want := "[output truncated]\nout\nerr\nexit code: 1"
	if res.Content != want {
		t.Fatalf("content = %q, want %q", res.Content, want)
	}
}

// Malformed input is the model's mistake, not the sandbox's fault: every tool
// reports it as an error result it can correct.
func TestMalformedInput(t *testing.T) {
	for _, tc := range []struct{ tool, input, want string }{
		{"bash", `{"command":42}`, "invalid bash input"},
		{"read", `{"file_path":42}`, "invalid read input"},
		{"write", `{"file_path":42}`, "invalid write input"},
		{"edit", `{"file_path":42}`, "invalid edit input"},
		{"glob", `{"pattern":42}`, "invalid glob input"},
		{"grep", `{"pattern":42}`, "invalid grep input"},
	} {
		res, err := run(t, &fakeSandbox{}, tc.tool, tc.input)
		if err != nil {
			t.Fatalf("%s: %v", tc.tool, err)
		}
		if !res.IsError || !strings.Contains(res.Content, tc.want) {
			t.Fatalf("%s: result = %+v, want %q", tc.tool, res, tc.want)
		}
	}
}

// grep and glob never let a model-chosen pattern reach bash as code.
func TestSearchPatternsAreQuoted(t *testing.T) {
	sb := &fakeSandbox{}
	r := toolset.Runner{Sandbox: sb, Session: domain.NewID("sesn")}
	for _, tc := range []struct{ tool, input string }{
		{"glob", `{"pattern":"'; touch /pwned; '"}`},
		{"grep", `{"pattern":"'; touch /pwned; '"}`},
	} {
		if _, err := r.Run(context.Background(), domain.NewID("sevt"), tc.tool,
			json.RawMessage(tc.input)); err != nil {
			t.Fatalf("%s: %v", tc.tool, err)
		}
		script := sb.commands[len(sb.commands)-1]
		if strings.Contains(script, "; touch /pwned; ") && !strings.Contains(script, `'\''`) {
			t.Fatalf("%s: the pattern reached the script unquoted:\n%s", tc.tool, script)
		}
	}
}

// The spill (#226, docs/plan/18_spill-oversized-output.md): an output past
// MaxOutputBytes lands whole in a sandbox file and the preview names it. The
// fixture is 3-byte runes so the cap falls mid-rune — the preview's own cut
// must back off to a boundary, a property the fallback path pins separately.
func TestOversizedOutputSpillsToTheSandbox(t *testing.T) {
	full := strings.Repeat("€", 40_000) // 120000 bytes; 102400 % 3 != 0
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + full}}
	r := toolset.Runner{Sandbox: sb, Session: domain.NewID("sesn")}
	id := domain.NewID("sevt")
	res, err := r.Run(context.Background(), id, "grep", json.RawMessage(`{"pattern":"x"}`))
	if err != nil || res.IsError {
		t.Fatalf("grep: err=%v content=%s", err, tail(res.Content))
	}
	spillPath := "/tmp/tool_outputs/" + id.String() + ".txt"
	if sb.files[spillPath] != full {
		t.Errorf("spill file holds %d bytes, want the full %d", len(sb.files[spillPath]), len(full))
	}
	wantSuffix := "\n[output truncated; full output written to " + spillPath + "]"
	if !strings.HasSuffix(res.Content, wantSuffix) {
		t.Fatalf("content tail = %q, want it to end with %q", tail(res.Content), wantSuffix)
	}
	body := strings.TrimSuffix(res.Content, wantSuffix)
	if len(body) > toolset.MaxOutputBytes || !strings.HasPrefix(full, body) {
		t.Errorf("preview body is %d bytes, want the output's own head within the cap", len(body))
	}
	if !utf8.ValidString(body) {
		t.Error("the spill preview's cut split a rune")
	}
}

func TestOutputWithinTheCapDoesNotSpill(t *testing.T) {
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + "hello\n"}}
	res, err := run(t, sb, "grep", `{"pattern":"h"}`)
	if err != nil || res.Content != "hello" {
		t.Fatalf("grep: err=%v content=%q", err, res.Content)
	}
	for _, w := range sb.writes {
		if strings.HasPrefix(w, "/tmp/tool_outputs/") {
			t.Errorf("an under-cap output wrote a spill file: %s", w)
		}
	}
}

// A successful grep whose output hit the sandbox's own per-stream Exec cap
// arrives with ExecResult.StdoutTruncated set and no end line, and the marker
// must survive into the content — or the spill notice's "full output" would
// vouch for a result the sandbox itself already cut.
func TestExecTruncatedGrepCarriesTheUpstreamMarker(t *testing.T) {
	full := strings.Repeat("z", toolset.MaxOutputBytes+64)
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + full + scriptNoEnd, StdoutTruncated: true}}
	res, err := run(t, sb, "grep", `{"pattern":"z"}`)
	if err != nil || res.IsError {
		t.Fatalf("grep: err=%v", err)
	}
	if !strings.HasPrefix(res.Content, "[output truncated]\n") {
		t.Errorf("content head = %.40q, want the upstream truncation marker first", res.Content)
	}
}

// A valid formatted read can exceed the byte cap for other tools.
func TestReadNeverSpills(t *testing.T) {
	full := strings.Repeat("x", toolset.MaxOutputBytes+64)
	sb := &fakeSandbox{files: map[string]string{"/big.txt": full}}
	res, err := run(t, sb, "read", `{"file_path":"/big.txt"}`)
	if err != nil || res.IsError {
		t.Fatalf("read: err=%v", err)
	}
	if res.Content != "1\t"+full+"\n" {
		t.Errorf("content tail = %q, want the complete numbered line", tail(res.Content))
	}
	for _, w := range sb.writes {
		if strings.HasPrefix(w, "/tmp/tool_outputs/") {
			t.Errorf("read spilled a copy: %s", w)
		}
	}
}

// A failed spill write must cost the call nothing: the result caps exactly as
// it did before the spill existed — and the attempt must really have been
// made, or this fixture would also pass with the hook deleted.
func TestSpillWriteFailureFallsBackToPlainTruncation(t *testing.T) {
	full := strings.Repeat("y", toolset.MaxOutputBytes+64)
	sb := &fakeSandbox{exec: sandbox.ExecResult{Stdout: scriptBegan + full}, writeErr: errors.New("disk full")}
	res, err := run(t, sb, "grep", `{"pattern":"y"}`)
	if err != nil || res.IsError {
		t.Fatalf("grep: err=%v content=%s", err, tail(res.Content))
	}
	attempted := false
	for _, w := range sb.writes {
		if strings.HasPrefix(w, "/tmp/tool_outputs/") {
			attempted = true
		}
	}
	if !attempted {
		t.Error("no spill write was attempted")
	}
	if !strings.HasSuffix(res.Content, "\n[output truncated]") {
		t.Errorf("content tail = %q, want the plain truncation trailer", tail(res.Content))
	}
	if strings.Contains(res.Content, "/tmp/tool_outputs/") {
		t.Errorf("a failed spill still named a file: %s", tail(res.Content))
	}
}

func TestUnknownFileEffectStartsAfterTheEditRead(t *testing.T) {
	for _, fault := range []error{&sandbox.StartupExitError{What: "file"}, &sandbox.StartupOutputError{What: "file"}} {
		for _, preparing := range []bool{true, false} {
			sb := &fakeSandbox{files: map[string]string{"/workspace/a": "old"}, writeErr: fault}
			if preparing {
				sb.readErr = fault
			}
			got, err := run(t, sb, "edit", `{"file_path":"a","old_string":"old","new_string":"changed"}`)
			if err != nil || !got.IsError || got.OutcomeUnknown == preparing || strings.Contains(got.Content, "unknown") == preparing {
				t.Errorf("read failure=%v, fault %T: %+v, %v", preparing, fault, got, err)
			}
		}
	}
}

func TestUnknownShellStateWriteExcludesCommandStaging(t *testing.T) {
	for _, restart := range []bool{false, true} {
		sb := &fakeSandbox{writeErr: &sandbox.StartupExitError{What: "the shell file"}}
		got, err := run(t, sb, "bash", fmt.Sprintf(`{"restart":%t,"command":"true"}`, restart))
		if err != nil || !got.IsError || got.OutcomeUnknown != restart {
			t.Fatalf("restart=%v: %+v, %v", restart, got, err)
		}
	}
}

func (f *fakeSandbox) ReadFileRange(ctx context.Context, path string, lines sandbox.LineRange) ([]byte, error) {
	data, err := f.ReadFile(ctx, path)
	if err != nil {
		return nil, err
	}
	return lines.Read(ctx, bytes.NewReader(data))
}
