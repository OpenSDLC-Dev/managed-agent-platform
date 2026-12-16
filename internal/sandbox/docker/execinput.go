package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun/uidguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

func (c *container) createExec(ctx context.Context, argv []string, stdin bool, state string) (string, error) {
	// A client can disappear even when its context has no Done channel.
	if state != "" {
		argv = execgroup.Label(state, argv)
	}
	if c.guardVolume != "" {
		// Docker can resolve a named image user again when it starts an exec.
		argv = uidguard.Command(argv)
	}
	return c.api.execCreate(ctx, c.id, execConfig{
		AttachStdin: stdin, AttachStdout: true, AttachStderr: true,
		Cmd: argv, WorkingDir: c.workdir,
	})
}

func (c *container) fileExec(ctx context.Context, argv []string, stdin io.Reader) (sandbox.ExecResult, error) {
	return c.fileCommand(ctx, argv, stdin, execgroup.State())
}

func (c *container) fileCommand(ctx context.Context, argv []string, stdin io.Reader, state string) (res sandbox.ExecResult, err error) {
	id, err := c.createExec(ctx, argv, stdin != nil, state)
	if err != nil {
		return sandbox.ExecResult{}, c.wrap(err)
	}
	defer c.cancelOnError(ctx, state, &err)
	if stdin != nil {
		res, err = c.api.execInput(ctx, id, stdin)
	} else {
		var stream io.ReadCloser
		stream, err = c.api.execStart(ctx, id, true)
		if err == nil {
			defer stream.Close()
			res, err = readExecOutput(stream)
		}
	}
	if err != nil {
		return res, c.wrap(err)
	}
	res.ExitCode, err = c.exitCode(ctx, id)
	return res, err
}

// The daemon has no exec signal operation. Issue a fresh guarded exec in the
// same container, without the command label, and drain it before returning.
func (c *container) cancelOnError(ctx context.Context, state string, err *error) {
	if *err == nil || ctx.Err() == nil {
		return
	}
	*err = ctx.Err()
	execgroup.Cancel(ctx, state, func(cleanup context.Context, argv []string) {
		id, e := c.createExec(cleanup, argv, false, "")
		if e != nil {
			return
		}
		stream, e := c.api.execStart(cleanup, id, true)
		if e != nil {
			return
		}
		defer stream.Close()
		_, _ = io.Copy(io.Discard, stream)
	})
}

func readExecOutput(r io.Reader) (sandbox.ExecResult, error) {
	out, msg, cut, err := demux(r, sandbox.MaxOutputBytes)
	return sandbox.ExecResult{Stdout: string(out), Stderr: string(msg),
		StdoutTruncated: cut.stdout, StderrTruncated: cut.stderr}, err
}

// execInput starts a full-duplex Docker exec. Docker expects raw stdin on an
// HTTP upgrade and sends framed stdout/stderr back on the same socket. Closing
// only the write half delivers stdin EOF while the command is still producing output.
func (c *apiClient) execInput(ctx context.Context, id string, src io.Reader) (sandbox.ExecResult, error) {
	gctx, guard := sandbox.NewStallGuard(ctx, c.stallTimeout)
	defer guard.Stop()
	var conn net.Conn
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(gctx, trace), http.MethodPost,
		c.base+"/exec/"+id+"/start", strings.NewReader(`{"Detach":false,"Tty":false}`))
	if err != nil {
		return sandbox.ExecResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	resp, err := c.http.Do(req)
	if err != nil {
		return sandbox.ExecResult{}, guard.Cause(err)
	}
	defer resp.Body.Close()
	guard.Progress()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, err := io.ReadAll(io.LimitReader(sandbox.ProgressReadCloser(resp.Body, guard), 8<<10))
		if err != nil {
			return sandbox.ExecResult{}, guard.Cause(err)
		}
		var reply struct{ Message string }
		if json.Unmarshal(body, &reply) != nil || reply.Message == "" {
			reply.Message = strings.TrimSpace(string(body))
		}
		return sandbox.ExecResult{}, &apiError{Status: resp.StatusCode, Message: reply.Message}
	}
	peer, ok := conn.(interface{ CloseWrite() error })
	wire, writable := resp.Body.(io.Writer)
	if !ok || !writable {
		return sandbox.ExecResult{}, errors.New("docker: exec upgrade did not provide a duplex socket")
	}
	stop := context.AfterFunc(gctx, func() { _ = conn.Close() })
	defer stop()
	sent := make(chan error, 1)
	go func() {
		out := &progressWriter{w: wire, guard: guard}
		_, err := io.Copy(out, src)
		if out.err != nil {
			// The receiver can exit while stdin is still arriving. Its complete
			// output and inspected exit status supply the command's answer.
			err = nil
		}
		// Publish any source failure before EOF lets the command finish.
		sent <- err
		_ = peer.CloseWrite()
	}()
	res, err := readExecOutput(sandbox.ProgressReadCloser(resp.Body, guard))
	if err != nil {
		if gctx.Err() != nil {
			err = gctx.Err()
		}
		return res, guard.Cause(err)
	}
	if err := gctx.Err(); err != nil {
		return res, guard.Cause(err)
	}
	select {
	case err := <-sent:
		if err != nil {
			return res, fmt.Errorf("docker: send exec stdin: %w", err)
		}
	default:
		// Output reached a clean EOF before the source completed. Return to
		// fileExec to inspect the exited process and release the upload socket.
	}
	return res, nil
}

type progressWriter struct {
	w     io.Writer
	guard *sandbox.StallGuard
	err   error
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.err = err
	if n > 0 {
		w.guard.Progress()
	}
	return n, err
}
