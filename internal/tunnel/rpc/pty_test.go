//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// normalizePTYOutput converts CRLF from the pty line discipline to LF so
// assertions can match whole lines.
func normalizePTYOutput(data []byte) string {
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func requirePTYLine(t *testing.T, output, line string) {
	t.Helper()
	if !strings.Contains(output, line+"\n") {
		t.Errorf("pty output missing line %q\n--- output ---\n%s", line, output)
	}
}

func TestPTYLoginShellEnvironmentSizeAndResize(t *testing.T) {
	// Inherited terminal variables from the helper environment must never leak
	// into a pty child; the per-session request is authoritative.
	t.Setenv("TERM", "inherited-term")
	t.Setenv("COLORTERM", "inherited-color")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLICOLOR", "1")
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("TERM_PROGRAM", "inherited-terminal")
	t.Setenv("COLORFGBG", "15;0")

	script := writeScript(t, "pty-probe.sh", ptyProbeScript)
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.Shell = script
	}, nil)

	sess, err := p.client.OpenPTY(context.Background(), PTYRequest{
		Term: "xterm-256color",
		Cols: 30,
		Rows: 12,
		Env: map[string]string{
			"COLORTERM":            "truecolor",
			"NO_COLOR":             "", // present but empty
			"CLICOLOR_FORCE":       "1",
			"TERM_PROGRAM":         "jms-test",
			"TERM_PROGRAM_VERSION": "9.9",
		},
	})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)

	data := out.WaitFor(t, "probe-ready", 8*time.Second)
	text := normalizePTYOutput(data)
	requirePTYLine(t, text, "argv=-l")
	requirePTYLine(t, text, "term=xterm-256color")
	requirePTYLine(t, text, "colorterm=truecolor")
	requirePTYLine(t, text, "nocolor=")
	requirePTYLine(t, text, "clicolorforce=1")
	requirePTYLine(t, text, "forcecolor=<unset>")
	requirePTYLine(t, text, "termprogram=jms-test")
	requirePTYLine(t, text, "size=12 30")
	requirePTYLine(t, text, "pgleader=yes")
	requirePTYLine(t, text, "tty=yes")
	for _, leaked := range []string{"inherited-term", "inherited-color", "inherited-terminal", "colorterm=<unset>", "nocolor=<unset>"} {
		if strings.Contains(text, leaked) {
			t.Errorf("pty output contains %q; inherited terminal environment leaked or request ignored\n%s", leaked, text)
		}
	}

	// Resize after start; the fake shell reports stty size on demand.
	if err := sess.Resize(40, 20); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if _, err := sess.Write([]byte("SIZE\n")); err != nil {
		t.Fatalf("Write SIZE: %v", err)
	}
	out.WaitFor(t, "size=20 40", 5*time.Second)

	if _, err := sess.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write hello: %v", err)
	}
	out.WaitFor(t, "echo:hello", 5*time.Second)

	if _, err := sess.Write([]byte("EXIT\n")); err != nil {
		t.Fatalf("Write EXIT: %v", err)
	}
	status, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status != (ExitStatus{Code: 7}) {
		t.Fatalf("status = %+v, want code 7", status)
	}
	_, readErr := out.WaitDone(t, 8*time.Second)
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("pty Read error after clean exit = %v, want io.EOF", readErr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

func TestPTYResizeValidation(t *testing.T) {
	script := writeScript(t, "pty-probe.sh", ptyProbeScript)
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.Shell = script
	}, nil)
	sess, err := p.client.OpenPTY(context.Background(), PTYRequest{Term: "xterm", Cols: 20, Rows: 10})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	out.WaitFor(t, "probe-ready", 8*time.Second)
	for _, bad := range [][2]int{{-1, 10}, {10, -1}, {MaxDimension + 1, 10}, {10, MaxDimension + 1}} {
		if err := sess.Resize(bad[0], bad[1]); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("Resize(%d,%d) error = %v, want ErrInvalidRequest", bad[0], bad[1], err)
		}
	}
	// Zero selects defaults, which the server accepts.
	if err := sess.Resize(0, 0); err != nil {
		t.Fatalf("Resize(0,0): %v", err)
	}
	if _, err := sess.Write([]byte("SIZE\n")); err != nil {
		t.Fatalf("Write SIZE: %v", err)
	}
	out.WaitFor(t, "size=24 80", 5*time.Second)
	if _, err := sess.Write([]byte("EXIT\n")); err != nil {
		t.Fatalf("Write EXIT: %v", err)
	}
	status, err := sess.Wait(context.Background())
	if err != nil || status.Code != 7 {
		t.Fatalf("Wait = (%+v, %v), want code 7", status, err)
	}
}

func TestPTYWaitCancelCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	script := writeScript(t, "pty-group.sh", ptyGroupScript(pidFile, childFile))
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.Shell = script
	}, nil)
	sess, err := p.client.OpenPTY(context.Background(), PTYRequest{Term: "xterm-256color", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	out.WaitFor(t, "group-ready", 8*time.Second)
	pids := waitPIDFiles(t, pidFile, childFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		status ExitStatus
		err    error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		status, err := sess.Wait(ctx)
		waitCh <- waitResult{status: status, err: err}
	}()
	cancel()
	var res waitResult
	select {
	case res = <-waitCh:
	case <-time.After(10 * time.Second):
		t.Fatal("PTY Wait did not return after cancellation")
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Wait error = %v, want context.Canceled", res.err)
	}
	if res.status.Code == 0 {
		t.Fatalf("cancelled pty reported clean exit: %+v", res.status)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close after cancel: %v", err)
	}
	out.WaitDone(t, 5*time.Second)
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after pty cancel = %v, want nil", err)
	}
}

func TestPTYCloseCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	script := writeScript(t, "pty-group.sh", ptyGroupScript(pidFile, childFile))
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.Shell = script
	}, nil)
	sess, err := p.client.OpenPTY(context.Background(), PTYRequest{Term: "xterm-256color", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	out := collect(sess)
	out.WaitFor(t, "group-ready", 8*time.Second)
	pids := waitPIDFiles(t, pidFile, childFile)

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	_, readErr := out.WaitDone(t, 5*time.Second)
	if readErr == nil {
		t.Fatal("pty Read ended without an error after Close")
	}
	if _, err := sess.Write([]byte("x")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Write after Close error = %v, want ErrSessionClosed", err)
	}
	if err := sess.Resize(80, 24); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Resize after Close error = %v, want ErrSessionClosed", err)
	}
	if status, err := sess.Wait(context.Background()); err == nil {
		t.Fatalf("Wait after Close returned (%+v, nil), want an error", status)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after pty Close = %v, want nil", err)
	}
}

func TestPTYRejectsMalformedResizeAndStdinEOF(t *testing.T) {
	script := writeScript(t, "pty-probe.sh", ptyProbeScript)
	cases := []struct {
		name string
		typ  FrameType
		data []byte
	}{
		{name: "malformed-resize-json", typ: FrameResize, data: []byte("not json")},
		{name: "out-of-range-resize", typ: FrameResize, data: []byte(`{"width":-5,"height":10}`)},
		{name: "stdin-eof-not-supported", typ: FrameStdioEOF, data: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newRawPair(t, func(cfg *ServerConfig) {
				cfg.Shell = script
			})
			writeHello(t, p.clientConn, helloPayload(t, helloMetadata{
				Token:  testToken,
				Op:     OpPTY,
				Term:   "xterm-256color",
				Width:  80,
				Height: 24,
			}))
			r := NewFrameReader(p.clientConn)
			w := NewFrameWriter(p.clientConn)
			if err := p.clientConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("set read deadline: %v", err)
			}
			typ, _, err := r.ReadFrame()
			if err != nil || typ != FrameAck {
				t.Fatalf("handshake reply = (%v, %v), want ACK", typ, err)
			}
			if err := w.WriteFrame(tc.typ, tc.data); err != nil {
				t.Fatalf("write bad control frame: %v", err)
			}
			var errorCode string
			for {
				_ = p.clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
				typ, payload, err := r.ReadFrame()
				if err != nil {
					break
				}
				if typ == FrameError {
					var se *ServerError
					if errors.As(serverErrorFromPayload(payload), &se) {
						errorCode = se.Code
					}
				}
			}
			if errorCode != ErrorCodeBadRequest {
				t.Fatalf("ERROR code = %q, want bad_request", errorCode)
			}
			if err := p.waitServer(t); !errors.Is(err, ErrProtocol) {
				t.Fatalf("Serve error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestPTYWriteEmptyIsNoop(t *testing.T) {
	script := writeScript(t, "pty-probe.sh", ptyProbeScript)
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.Shell = script
	}, nil)
	sess, err := p.client.OpenPTY(context.Background(), PTYRequest{Term: "xterm", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	out.WaitFor(t, "probe-ready", 8*time.Second)
	if n, err := sess.Write(nil); n != 0 || err != nil {
		t.Fatalf("Write(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := sess.Write([]byte("EXIT\n")); err != nil {
		t.Fatalf("Write EXIT: %v", err)
	}
	if _, err := sess.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}
