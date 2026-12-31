//go:build linux || darwin

package rpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

type execResult struct {
	status ExitStatus
	err    error
	stdout bytes.Buffer
	stderr bytes.Buffer
}

// runExec starts Exec in a goroutine so the test can observe process state and
// cancel or close concurrently.
func runExec(p *rpcPair, ctx context.Context, req ExecRequest) <-chan execResult {
	ch := make(chan execResult, 1)
	go func() {
		var res execResult
		res.status, res.err = p.client.Exec(ctx, req, &res.stdout, &res.stderr)
		ch <- res
	}()
	return ch
}

// waitExecResult waits for an Exec goroutine to finish.
func waitExecResult(t *testing.T, ch <-chan execResult, timeout time.Duration) execResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(timeout):
		t.Fatal("timed out waiting for Exec to return")
		return execResult{}
	}
}

func TestExecSeparatesStreamsAndStatus(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	var stdout, stderr bytes.Buffer
	status, err := p.client.Exec(context.Background(), ExecRequest{
		Command:    `printf 'out-one'; printf 'err-one' >&2; printf 'out-two'; printf 'err-two' >&2; exit 3`,
		LoginShell: false,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if status != (ExitStatus{Code: 3}) {
		t.Fatalf("status = %+v, want code 3, signal 0", status)
	}
	if got := stdout.String(); got != "out-oneout-two" {
		t.Errorf("stdout = %q, want %q", got, "out-oneout-two")
	}
	if got := stderr.String(); got != "err-oneerr-two" {
		t.Errorf("stderr = %q, want %q", got, "err-oneerr-two")
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

func TestExecSignalStatus(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	status, err := p.client.Exec(context.Background(), ExecRequest{
		Command:    "kill -TERM $$",
		LoginShell: false,
	}, io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if status.Signal != 15 || status.Code != 128+15 {
		t.Fatalf("status = %+v, want signal 15 and code 143", status)
	}
}

func TestExecLoginShellSelection(t *testing.T) {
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
			var stdout bytes.Buffer
			status, err := p.client.Exec(context.Background(), ExecRequest{
				Command:    "ignored-by-test-shell",
				LoginShell: tc.login,
			}, &stdout, io.Discard)
			if err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if status.Code != 0 {
				t.Fatalf("status = %+v, want 0", status)
			}
			if stdout.String() != tc.want {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.want)
			}
		})
	}
}

func TestExecLargeOutputCrossesFrames(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	var stdout bytes.Buffer
	status, err := p.client.Exec(context.Background(), ExecRequest{
		Command:    `awk 'BEGIN{for(i=0;i<200000;i++)printf "a"}'`,
		LoginShell: false,
	}, &stdout, io.Discard)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if status.Code != 0 {
		t.Fatalf("status = %+v, want 0", status)
	}
	data := stdout.Bytes()
	if len(data) != 200000 {
		t.Fatalf("stdout length = %d, want 200000", len(data))
	}
	for i, b := range data {
		if b != 'a' {
			t.Fatalf("stdout byte %d = %q, want 'a'", i, b)
		}
	}
}

func TestExecCancelCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resCh := runExec(p, ctx, ExecRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	pids := waitPIDFiles(t, pidFile, childFile)
	cancel()
	res := waitExecResult(t, resCh, 10*time.Second)
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Exec error = %v, want context.Canceled", res.err)
	}
	if res.status.Code == 0 {
		t.Fatalf("cancelled command reported clean exit: %+v", res.status)
	}
	if res.status.Signal != 0 && res.status.Code != 128+res.status.Signal {
		t.Fatalf("inconsistent cancelled status: %+v", res.status)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after client cancel = %v, want nil", err)
	}
}

func TestExecClientLossCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	resCh := runExec(p, context.Background(), ExecRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	pids := waitPIDFiles(t, pidFile, childFile)
	// Simulate a vanished client: close the stream without CANCEL.
	if err := p.client.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}
	res := waitExecResult(t, resCh, 10*time.Second)
	if !errors.Is(res.err, ErrStreamClosed) {
		t.Fatalf("Exec error after client loss = %v, want ErrStreamClosed", res.err)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	if err := p.waitServer(t); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Serve error after client loss = %v, want ErrStreamClosed", err)
	}
}

func TestExecServerContextCancelCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	resCh := runExec(p, context.Background(), ExecRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	pids := waitPIDFiles(t, pidFile, childFile)
	p.cancel()
	res := waitExecResult(t, resCh, 10*time.Second)
	if res.err == nil && res.status.Code == 0 {
		t.Fatalf("Exec reported clean success after server shutdown: %+v", res.status)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	if err := p.waitServer(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve error after shutdown = %v, want context.Canceled", err)
	}
}

func TestExecCancelWithoutExitIsBounded(t *testing.T) {
	conn := startFakeServer(t, func(conn net.Conn, r *FrameReader, w *FrameWriter) {
		// Read frames (including CANCEL) but never send EXIT.
		for {
			if _, _, err := r.ReadFrame(); err != nil {
				return
			}
		}
	})
	client := newFakeClient(t, conn, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	status, err := client.Exec(ctx, ExecRequest{Command: "true"}, nil, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Exec error = %v, want context.DeadlineExceeded", err)
	}
	if status != (ExitStatus{}) {
		t.Fatalf("status = %+v, want zero", status)
	}
	// 120ms timeout + 300ms cancel grace + scheduling slack.
	if elapsed > 3*time.Second {
		t.Fatalf("Exec took %s after cancellation, want bounded by the cancel grace", elapsed)
	}
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestExecOutputWriteErrorCancelsProcess(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	writeErr := errors.New("local stdout is broken")
	command := "echo $$ > " + shQuote(pidFile) + "; sleep 30 & echo $! > " + shQuote(childFile) + "; printf x; sleep 30"
	p := newRPCPair(t, nil, nil)
	status, err := p.client.Exec(context.Background(), ExecRequest{
		Command:    command,
		LoginShell: false,
	}, failingWriter{err: writeErr}, io.Discard)
	if !errors.Is(err, writeErr) {
		t.Fatalf("Exec error = %v, want wrapped write error", err)
	}
	if status != (ExitStatus{}) {
		t.Fatalf("status = %+v, want zero", status)
	}
	pids := waitPIDFiles(t, pidFile, childFile)
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
}

func TestExecRejectsStdinFrame(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRawPair(t, nil)
	login := false
	writeHello(t, p.clientConn, helloPayload(t, helloMetadata{
		Token:      testToken,
		Op:         OpExec,
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: &login,
	}))
	r := NewFrameReader(p.clientConn)
	w := NewFrameWriter(p.clientConn)
	if err := p.clientConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	typ, payload, err := r.ReadFrame()
	if err != nil || typ != FrameAck {
		t.Fatalf("handshake reply = (%v, %v), want ACK", typ, err)
	}
	var ack ackMetadata
	if derr := decodeJSONObject(payload, &ack); derr != nil {
		t.Fatalf("decode ACK: %v", derr)
	}
	pids := waitPIDFiles(t, pidFile, childFile)
	if err := w.WriteFrame(FrameStdin, []byte("data")); err != nil {
		t.Fatalf("write stdin frame to exec: %v", err)
	}
	// Drain until the server closes; collect the ERROR code and any EXIT.
	var errorCode string
	var exitCode *int
	for {
		_ = p.clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		typ, payload, err := r.ReadFrame()
		if err != nil {
			break
		}
		switch typ {
		case FrameError:
			se := serverErrorFromPayload(payload)
			var serverErr *ServerError
			if errors.As(se, &serverErr) {
				errorCode = serverErr.Code
			}
		case FrameExit:
			if status, derr := decodeExit(payload); derr == nil {
				code := status.Code
				exitCode = &code
			}
		}
	}
	if errorCode != ErrorCodeBadRequest {
		t.Fatalf("ERROR code = %q, want bad_request", errorCode)
	}
	if exitCode == nil || *exitCode == 0 {
		t.Fatalf("EXIT = %v, want non-zero status after protocol abort", exitCode)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	if err := p.waitServer(t); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Serve error = %v, want ErrProtocol", err)
	}
}
