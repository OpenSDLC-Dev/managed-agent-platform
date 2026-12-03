package docker_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockertest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
)

// nonRootDockerfile is the sandbox image contract met by an image that does NOT
// run as root: the platform's own default (`debian:stable-slim`) does, so the
// suite's every other row is blind to the difference. The workdir is given to that
// user, which is what an operator hardening a sandbox image does — without it
// nothing can write there at all, this backend included, and the row would be
// testing the wrong thing.
const nonRootDockerfile = `FROM debian:stable-slim
RUN useradd -m app && mkdir -p /workspace && chown app:app /workspace
USER app
`

// The image's named default user owns /workspace in both mount configurations.
func TestBulkWriteOnANonRootImage(t *testing.T) {
	image := dockertest.ImageFrom(t, "nonroot", nonRootDockerfile, "--host", docker.DaemonHost())

	for _, tc := range []struct {
		name      string
		hardening sandbox.Hardening
	}{
		{"writable root", sandbox.Hardening{}},
		{"read-only root", sandbox.Hardening{ReadOnlyRootfs: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bulkWriteOnANonRootImage(t, image, "/workspace", tc.hardening)
		})
	}
}

func TestBulkWriteWithOnlyAWritableWorkdir(t *testing.T) {
	const dockerfile = `FROM debian:stable-slim
RUN useradd -m app && mkdir /workspace && chown app:app /workspace && chmod 0755 /tmp
ENV BASH_ENV=/workspace/transfer-fixture
USER app
`
	image := dockertest.ImageFrom(t, "nonroot-locked-tmp", dockerfile, "--host", docker.DaemonHost())
	t.Run("writable workdir", func(t *testing.T) {
		bulkWriteOnANonRootImage(t, image, "/workspace", sandbox.Hardening{})
	})
	t.Run("only target writable", func(t *testing.T) {
		sb := bulkWriteOnANonRootImage(t, image, "/", sandbox.Hardening{})
		ctx := context.Background()
		// Interrupt extraction after the first member and part of the second.
		const fixture = `tar() { head -c 4096 | command tar "$@"; local status=$?; cat >/dev/null; return "$status"; }`
		if err := sb.WriteFile(ctx, "/workspace/transfer-fixture", []byte(fixture)); err != nil {
			t.Fatal(err)
		}
		first := "/workspace/single/deep/a.txt"
		err := sb.WriteFiles(ctx, []sandbox.FileWrite{
			{Path: first, Data: []byte("replacement")},
			{Path: "/workspace/second", Data: bytes.Repeat([]byte("x"), 128<<10)},
		})
		if err == nil {
			t.Fatal("a short batch reported success")
		}
		if got, err := sb.ReadFile(ctx, first); err != nil || string(got) != "one" {
			t.Fatalf("first target after a short batch: %q, %v", got, err)
		}
		if _, err := sb.ReadFile(ctx, "/workspace/second"); !errors.Is(err, sandbox.ErrFileNotExist) {
			t.Fatalf("second target after a short batch: %v", err)
		}
	})
}

func bulkWriteOnANonRootImage(t *testing.T, image, workdir string, hardening sandbox.Hardening) sandbox.Sandbox {
	p, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	sb, err := p.Provision(ctx, sandbox.Spec{
		SessionID: domain.NewID("sesn"), Image: image, Workdir: workdir, Hardening: hardening,
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	t.Cleanup(func() {
		if err := sb.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})
	if res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: "id -un"}); err != nil ||
		strings.TrimSpace(res.Stdout) != "app" {
		t.Fatalf("the sandbox runs as %q, %v; want the image's non-root user", res.Stdout, err)
	}

	// The baseline: a single write into a fresh nested directory works here, and
	// always did. A bulk write that cannot match it is a regression, not a limit.
	if err := sb.WriteFile(ctx, "/workspace/single/deep/a.txt", []byte("one")); err != nil {
		t.Fatalf("single write into a fresh nested directory: %v", err)
	}

	batch := []sandbox.FileWrite{
		{Path: "/workspace/skills/pack/SKILL.md", Data: []byte("# skill")},
		{Path: "/workspace/skills/pack/scripts/run.sh", Data: []byte("echo hi"), Mode: 0o750},
		{Path: "/workspace/skills/pack/private.txt", Data: []byte("fixture"), Mode: 0o600},
	}
	if err := sb.WriteFiles(ctx, batch); err != nil {
		t.Fatalf("bulk write into a fresh nested directory: %v", err)
	}
	for _, f := range batch {
		if got, err := sb.ReadFile(ctx, f.Path); err != nil || string(got) != string(f.Data) {
			t.Errorf("%s = %q, %v; want %q", f.Path, got, err, f.Data)
		}
	}

	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Command: "stat -c '%U:%a' /workspace/single/deep/a.txt /workspace/skills/pack/scripts/run.sh /workspace/skills/pack/private.txt && cat /workspace/skills/pack/private.txt",
	})
	if err != nil || res.ExitCode != 0 || res.Stdout != "app:644\napp:750\napp:600\nfixture" {
		t.Fatalf("non-root file ownership and modes: %+v, %v", res, err)
	}
	res, err = sb.Exec(ctx, sandbox.ExecRequest{Command: "stat -c %U /workspace/skills /workspace/skills/pack /workspace/skills/pack/scripts"})
	if err != nil || res.ExitCode != 0 || res.Stdout != "app\napp\napp\n" {
		t.Fatalf("parent directory owners: %+v, %v", res, err)
	}
	// And it left nothing of itself behind in the workdir.
	res, err = sb.Exec(ctx, sandbox.ExecRequest{
		Command: "ls -A /workspace | grep -c '^" + sandbox.TempPrefix + "' || true",
	})
	if err != nil {
		t.Fatalf("list the workdir: %v", err)
	}
	if got := strings.TrimSpace(res.Stdout); got != "0" {
		t.Errorf("%s files left in the workdir = %s, want 0", sandbox.TempPrefix, got)
	}
	return sb
}

// hookedDockerfile is the non-root image contract plus a bash startup hook the
// image's own environment names — an operator's `ENV BASH_ENV=…` pointing at a
// path the sandbox user can write. Unusual, but it is the sharp case for any
// privileged exec the cleanup might reach for, and nothing stops an operator
// from shipping it.
const hookedDockerfile = `FROM debian:stable-slim
RUN useradd -m app && mkdir -p /workspace && chown app:app /workspace
ENV BASH_ENV=/workspace/hook
USER app
`

// Record the effective UID of the image's own shell hook during an ordinary
// write and a permission refusal. Every observed exec must use the image user.
func TestTheRootShedRunsNoAgentCodeOnANonRootImage(t *testing.T) {
	image := dockertest.ImageFrom(t, "hooked", hookedDockerfile, "--host", docker.DaemonHost())

	p, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	sb, err := p.Provision(ctx, sandbox.Spec{
		SessionID: domain.NewID("sesn"), Image: image, Workdir: "/workspace",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	t.Cleanup(func() {
		if err := sb.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})

	// The agent plants the hook, as itself — every shell in the container from
	// here on records the uid that ran it.
	if err := sb.WriteFile(ctx, "/workspace/hook", []byte("id -u >> /workspace/ran\n")); err != nil {
		t.Fatalf("plant the hook: %v", err)
	}
	if err := sb.WriteFile(ctx, "/etc/map-310-hooked.txt", []byte("x")); !errors.Is(err, sandbox.ErrNotWritable) {
		t.Fatalf("err = %v, want ErrNotWritable — a write to a protected directory", err)
	}

	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: "cat /workspace/ran 2>/dev/null || true"})
	if err != nil {
		t.Fatalf("read the hook's record: %v", err)
	}
	// An image that never sourced the hook at all would satisfy "no uid 0
	// appears" without proving anything, so the record must first show the hook
	// firing for the sandbox's own execs — the mechanism a privileged exec would
	// have inherited.
	if len(strings.Fields(res.Stdout)) == 0 {
		t.Fatalf("the hook recorded nothing (%q): this row cannot tell a closed channel from an unused one", res.Stdout)
	}
	for _, uid := range strings.Fields(res.Stdout) {
		if uid == "0" {
			t.Fatalf("the hook ran as uid 0 (record: %q): the root shed must run no agent-chosen code", res.Stdout)
		}
	}
}

func TestWriteIntoARootOwnedParentOnANonRootImage(t *testing.T) {
	image := dockertest.ImageFrom(t, "nonroot", nonRootDockerfile, "--host", docker.DaemonHost())

	p, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	sb, err := p.Provision(ctx, sandbox.Spec{
		SessionID: domain.NewID("sesn"), Image: image, Workdir: "/workspace",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	t.Cleanup(func() {
		if err := sb.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})

	err = sb.WriteFile(ctx, "/etc/map-306-rootparent.txt", []byte("x"))
	if !errors.Is(err, sandbox.ErrNotWritable) {
		t.Fatalf("err = %v, want ErrNotWritable", err)
	}
	var pnw *sandbox.PathNotWritableError
	if !errors.As(err, &pnw) || pnw.Reason != "Permission denied" {
		t.Fatalf("err = %v, want the permission refusal", err)
	}

	assertNoProtectedTemps(t, sb)
}

func TestBulkWriteIntoARootOwnedParentOnANonRootImage(t *testing.T) {
	image := dockertest.ImageFrom(t, "nonroot", nonRootDockerfile, "--host", docker.DaemonHost())

	p, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	sb, err := p.Provision(ctx, sandbox.Spec{
		SessionID: domain.NewID("sesn"), Image: image, Workdir: "/workspace",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	t.Cleanup(func() {
		if err := sb.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})

	payload := strings.Repeat("A", 4096)
	err = sb.WriteFiles(ctx, []sandbox.FileWrite{
		{Path: "/etc/map-316-a.txt", Data: []byte(payload)},
		{Path: "/etc/map-316-b.txt", Data: []byte(payload)},
	})
	if !errors.Is(err, sandbox.ErrNotWritable) {
		t.Fatalf("expected a permission refusal from batch write, got %v", err)
	}

	// The refused batch created neither target.
	for _, path := range []string{"/etc/map-316-a.txt", "/etc/map-316-b.txt"} {
		if _, err := sb.ReadFile(ctx, path); !errors.Is(err, sandbox.ErrFileNotExist) {
			t.Errorf("%s: %v, want it never to have been written", path, err)
		}
	}

	assertNoProtectedTemps(t, sb)
}

func assertNoProtectedTemps(t *testing.T, sb sandbox.Sandbox) {
	t.Helper()
	res, err := sb.Exec(context.Background(), sandbox.ExecRequest{
		Command: "find /etc -maxdepth 1 -name '" + sandbox.TempPrefix + "*' -print",
	})
	if err != nil || res.ExitCode != 0 || res.Stdout != "" {
		t.Fatalf("protected directory after refusal: %+v, %v", res, err)
	}
}

// quotedParentDockerfile is the non-root image contract plus a directory tree
// root owns and the sandbox user cannot write, fifteen levels of 255 quotes
// deep under /srv.
const quotedParentDockerfile = `FROM debian:stable-slim
RUN useradd -m app && mkdir -p /workspace && chown app:app /workspace
RUN q=$(printf '%255s' '' | tr ' ' "'") && d=/srv && for i in $(seq 15); do d="$d/$q"; done && mkdir -p "$d"
USER app
`

// A long path containing single quotes reaches the normal permission check.
// A refused creation leaves the directory untouched.
func TestWriteToAQuoteHeavyPathInARootOwnedParent(t *testing.T) {
	image := dockertest.ImageFrom(t, "nonroot-quoted", quotedParentDockerfile, "--host", docker.DaemonHost())

	p, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	sb, err := p.Provision(ctx, sandbox.Spec{
		SessionID: domain.NewID("sesn"), Image: image, Workdir: "/workspace",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	t.Cleanup(func() {
		if err := sb.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})

	q := strings.Repeat("'", 255)
	path := "/srv/" + strings.Repeat(q+"/", 15) + strings.Repeat("'", 200)
	if err := sb.WriteFile(ctx, path, []byte(strings.Repeat("A", 4096))); !errors.Is(err, sandbox.ErrNotWritable) {
		t.Fatalf("write of a %d-byte path = %v, want ErrNotWritable", len(path), err)
	}

	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: "find /srv -name '" + sandbox.TempPrefix + "*' -print"})
	if err != nil || res.ExitCode != 0 || res.Stdout != "" {
		t.Fatalf("protected directories after refusal: %+v, %v", res, err)
	}
}
