package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun/uidguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
)

func upgradeExec(t *testing.T, w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter) {
	t.Helper()
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		t.Fatal(err)
	}
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := rw.Flush(); err != nil {
		t.Fatal(err)
	}
	return conn, rw
}

func TestDockerWriteReportsAnEarlyExecExit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/abc/exec":
			var cfg execConfig
			if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
				t.Error(err)
			}
			if !cfg.AttachStdin { // best-effort cleanup after startup exits
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"Id":"early"}`)
		case "/exec/early/start":
			conn, rw := upgradeExec(t, w, r)
			defer conn.Close()
			_, _ = conn.Write(frame(streamStderr, "image startup\n"))
			_ = conn.(*net.TCPConn).CloseWrite()
			// The Docker output is complete while the caller still owns an open upload.
			_, _ = io.Copy(io.Discard, rw)
		case "/exec/early/json":
			io.WriteString(w, `{"Running":false,"ExitCode":7}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p, err := New(Config{Host: "tcp://" + strings.TrimPrefix(srv.URL, "http://"), StallTimeout: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	source, producer := io.Pipe()
	defer source.Close()
	defer producer.Close()
	c := p.attach("abc", "/workspace", "")
	err = c.WriteFileStream(context.Background(), "/workspace/target", source, 4<<20)
	var startup *sandbox.StartupExitError
	if !errors.As(err, &startup) || startup.Status != 7 {
		t.Fatalf("finished command with outstanding stdin: %v, want startup exit 7", err)
	}
}

// Only the three exec endpoints are served. A daemon filesystem write or an
// exec that bypasses gated UID admission fails this test.
func TestDockerFileWriteUsesGuardedExecStdin(t *testing.T) {
	data := bytes.Repeat([]byte{0, 0xff, 7}, 1<<17)
	frames := make(chan sandbox.Frame, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/abc/exec":
			var cfg execConfig
			if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
				t.Error(err)
				return
			}
			if !cfg.AttachStdin || !cfg.AttachStdout || !cfg.AttachStderr || len(cfg.Cmd) < 4 || cfg.Cmd[0] != uidguard.Path {
				t.Errorf("file exec bypassed guarded stdin: %+v", cfg)
				return
			}
			var f sandbox.Frame
			var ok bool
			for _, arg := range cfg.Cmd {
				if _, f, ok = sandboxtest.Unwrap(arg); ok {
					break
				}
			}
			if !ok {
				t.Error("file exec is missing its status frame")
			}
			frames <- f
			io.WriteString(w, `{"Id":"file"}`)
		case "/exec/file/start":
			if r.Header.Get("Upgrade") != "tcp" {
				t.Error("missing upgrade")
				return
			}
			conn, rw := upgradeExec(t, w, r)
			defer conn.Close()
			body, err := io.ReadAll(rw)
			if err != nil || !bytes.Equal(body, data) {
				t.Errorf("stdin received %d bytes: %v", len(body), err)
			}
			answer := sandboxtest.Framed(<-frames, sandbox.ExecResult{})
			conn.Write(frame(streamStdout, answer.Stdout))
			conn.Write(frame(streamStderr, answer.Stderr))
		case "/exec/file/json":
			io.WriteString(w, `{"Running":false,"ExitCode":0}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected endpoint", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	p, err := New(Config{Host: "tcp://" + strings.TrimPrefix(srv.URL, "http://")})
	if err != nil {
		t.Fatal(err)
	}
	c := p.attach("abc", "/workspace", "")
	c.guardVolume = "admitted"
	if err := c.WriteFile(context.Background(), "/workspace/file", data); err != nil {
		t.Fatal(err)
	}
}
