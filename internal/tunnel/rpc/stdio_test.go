//go:build linux || darwin

package rpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestStdioEchoAndHalfClose(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    "cat",
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	errOut := collect(sess.Stderr())

	if _, err := sess.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	out.WaitFor(t, "hello\n", 5*time.Second)
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	// CloseWrite is idempotent.
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("second CloseWrite: %v", err)
	}
	status, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status != (ExitStatus{Code: 0}) {
		t.Fatalf("status = %+v, want 0", status)
	}
	if data, rerr := out.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || string(data) != "hello\n" {
		t.Fatalf("stdout = (%q, %v), want (%q, io.EOF)", data, rerr, "hello\n")
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

func TestStdioHalfCloseKeepsOutputAndSeparatesStderr(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    `cat; printf 'tail-out'; printf 'tail-err' >&2; exit 4`,
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	errOut := collect(sess.Stderr())

	if _, err := sess.Write([]byte("data")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	status, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status != (ExitStatus{Code: 4}) {
		t.Fatalf("status = %+v, want code 4", status)
	}
	if data, rerr := out.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || string(data) != "datatail-out" {
		t.Fatalf("stdout = (%q, %v), want (%q, io.EOF)", data, rerr, "datatail-out")
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || string(data) != "tail-err" {
		t.Fatalf("stderr = (%q, %v), want (%q, io.EOF)", data, rerr, "tail-err")
	}
}

func TestStdioLoginShellSelection(t *testing.T) {
	script := writeScript(t, "shell.sh", "#!/bin/sh\nprintf 'flag=%s argc=%s\\n' \"$1\" \"$#\"\n")
	for _, tc := range []struct {
		name  string
		login bool
		want  string
	}{
		{name: "non-login", login: false, want: "flag=-c argc=2\n"},
		{name: "login", login: true, want: "flag=-lc argc=2\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRPCPair(t, func(cfg *ServerConfig) {
				cfg.Shell = script
			}, nil)
			sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
				Command:    "ignored-by-test-shell",
				LoginShell: tc.login,
			})
			if err != nil {
				t.Fatalf("OpenStdio: %v", err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			out := collect(sess)
			// The script does not read stdin and may exit before a half-close
			// could be sent. This test covers shell selection only; dedicated
			// stdio tests cover stdin half-close.
			status, err := sess.Wait(context.Background())
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if status.Code != 0 {
				t.Fatalf("status = %+v, want 0", status)
			}
			data, rerr := out.WaitDone(t, 5*time.Second)
			if !errors.Is(rerr, io.EOF) {
				t.Fatalf("stdout read error = %v, want io.EOF", rerr)
			}
			if string(data) != tc.want {
				t.Fatalf("stdout = %q, want %q", data, tc.want)
			}
		})
	}
}

func TestStdioLargeFullDuplexEcho(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    "cat",
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	errOut := collect(sess.Stderr())

	payload := make([]byte, 200000)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	writeCh := make(chan error, 1)
	go func() {
		_, werr := sess.Write(payload)
		if werr == nil {
			werr = sess.CloseWrite()
		}
		writeCh <- werr
	}()
	select {
	case werr := <-writeCh:
		if werr != nil {
			t.Fatalf("Write/CloseWrite: %v", werr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out writing stdin payload")
	}
	status, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status.Code != 0 {
		t.Fatalf("status = %+v, want 0", status)
	}
	echoed, rerr := out.WaitDone(t, 15*time.Second)
	if !errors.Is(rerr, io.EOF) {
		t.Fatalf("stdout read error = %v, want io.EOF", rerr)
	}
	if !bytes.Equal(echoed, payload) {
		t.Fatalf("echoed payload differs: got %d bytes, want %d", len(echoed), len(payload))
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
}

func TestStdioWaitCancelCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	_ = collect(sess.Stderr())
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
		t.Fatal("stdio Wait did not return after cancellation")
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Wait error = %v, want context.Canceled", res.err)
	}
	if res.status.Code == 0 {
		t.Fatalf("cancelled stdio reported clean exit: %+v", res.status)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	_, _ = out.WaitDone(t, 5*time.Second)
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after stdio cancel = %v, want nil", err)
	}
}

func TestStdioCloseCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	out := collect(sess)
	errOut := collect(sess.Stderr())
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
	if _, rerr := out.WaitDone(t, 5*time.Second); rerr == nil {
		t.Fatal("stdout Read ended without an error after Close")
	}
	if _, rerr := errOut.WaitDone(t, 5*time.Second); rerr == nil {
		t.Fatal("stderr Read ended without an error after Close")
	}
	if _, err := sess.Write([]byte("x")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Write after Close error = %v, want ErrSessionClosed", err)
	}
	if err := sess.CloseWrite(); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("CloseWrite after Close error = %v, want ErrSessionClosed", err)
	}
	if status, err := sess.Wait(context.Background()); err == nil {
		t.Fatalf("Wait after Close returned (%+v, nil), want an error", status)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after stdio Close = %v, want nil", err)
	}
}

func TestStdioServerContextCancelCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	_ = collect(sess.Stderr())
	pids := waitPIDFiles(t, pidFile, childFile)
	p.cancel()

	waitCh := make(chan execResult, 1)
	go func() {
		var res execResult
		res.status, res.err = sess.Wait(context.Background())
		waitCh <- res
	}()
	var res execResult
	select {
	case res = <-waitCh:
	case <-time.After(10 * time.Second):
		t.Fatal("stdio Wait did not return after server shutdown")
	}
	if res.err == nil && res.status.Code == 0 {
		t.Fatalf("stdio reported clean success after server shutdown: %+v", res.status)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	_, _ = out.WaitDone(t, 5*time.Second)
	if err := p.waitServer(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve error after shutdown = %v, want context.Canceled", err)
	}
}

func TestStdioRejectsResizeFrame(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	p := newRawPair(t, nil)
	login := false
	writeHello(t, p.clientConn, helloPayload(t, helloMetadata{
		Token:      testToken,
		Op:         OpStdio,
		Command:    "echo $$ > " + shQuote(pidFile) + "; sleep 30",
		LoginShell: &login,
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
	pid := waitPIDFiles(t, pidFile)[0]
	if err := w.WriteFrame(FrameResize, []byte(`{"width":80,"height":24}`)); err != nil {
		t.Fatalf("write resize frame: %v", err)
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
	waitProcessGone(t, pid, 8*time.Second)
	if err := p.waitServer(t); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Serve error = %v, want ErrProtocol", err)
	}
}
