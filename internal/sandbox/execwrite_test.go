package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestExecWriteDoesNotCommitOnSourceError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "file")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := ExecFileWriter{Backend: "test", Exec: func(ctx context.Context, argv []string, stdin io.Reader) (ExecResult, error) {
		var data []byte
		if stdin != nil {
			// A closed stdin on the receiving side carries the bytes but cannot
			// distinguish a source error from a clean EOF.
			data, _ = io.ReadAll(stdin)
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdin = bytes.NewReader(data)
		var out, msg bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &msg
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return ExecResult{}, err
		}
		return ExecResult{Stdout: out.String(), Stderr: msg.String(), ExitCode: cmd.ProcessState.ExitCode()}, nil
	}}
	fault := errors.New("storage read failed")
	for _, size := range []int{1, 8193} {
		data := strings.Repeat("x", size)
		src := iotest.DataErrReader(io.MultiReader(strings.NewReader(data), iotest.ErrReader(fault)))
		if err := w.WriteFileStream(context.Background(), target, src, int64(size)); err == nil {
			t.Fatal("an exact byte count followed by a source error reported success")
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "original" {
			t.Fatalf("target after source error: %q, %v", got, err)
		}
	}
}

func TestEmptyWriteBoundsItsSourceProbe(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	w := ExecFileWriter{Backend: "test", StallTimeout: 50 * time.Millisecond}
	err := w.WriteFileStream(context.Background(), "/tmp/test", pr, 0)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("blocked empty source: %v", err)
	}
}

func TestCancelledWriteReleasesBlockedSource(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	reading := make(chan struct{})
	exited := make(chan struct{})
	w := ExecFileWriter{Backend: "test", Exec: func(ctx context.Context, argv []string, stdin io.Reader) (ExecResult, error) {
		if stdin == nil { // detached cleanup
			return ExecResult{}, nil
		}
		go func() {
			close(reading)
			_, _ = io.Copy(io.Discard, stdin)
			close(exited)
		}()
		<-ctx.Done()
		return ExecResult{}, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- w.WriteFileStream(ctx, "/tmp/file", reader, 1) }()
	<-reading
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("upload still reads the source after the cancelled write returned")
	}
}

func TestBulkCleanupUsesOriginalTemporaryNames(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	b, err := NewBulkWrite(dir, []FileWrite{{Path: target, Data: []byte("new")}})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{target, b.tmps[0], b.DirList} {
		if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The archive transfer lost the on-disk manifest before cleanup.
	cmd := exec.Command("/bin/bash", "-c", bulkDiscardScript, "cleanup", b.Manifest, b.DirList)
	cmd.Stdin = bytes.NewReader(b.manifest)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cleanup: %s, %v", out, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "target" {
		t.Fatalf("files after cleanup: %v, %v", entries, err)
	}
}
