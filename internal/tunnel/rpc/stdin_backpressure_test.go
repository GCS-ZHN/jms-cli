//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"
)

// TestStdioSlowConsumerBackpressure checks that a large stdin stream is
// delivered to a remote command that stalls before reading, instead of the
// helper aborting the operation with stdin_overflow.
func TestStdioSlowConsumerBackpressure(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    "sleep 1; cat >/dev/null; printf done",
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	// Drain both output streams so only stdin backpressure is under test.
	out := collect(sess)
	errOut := collect(sess.Stderr())

	payload := make([]byte, 3<<20)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	type writeResult struct {
		n        int
		writeErr error
		closeErr error
	}
	writeCh := make(chan writeResult, 1)
	go func() {
		var res writeResult
		res.n, res.writeErr = sess.Write(payload)
		if res.writeErr == nil {
			res.closeErr = sess.CloseWrite()
		}
		writeCh <- res
	}()

	var wr writeResult
	select {
	case wr = <-writeCh:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out writing stdin payload")
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelWait()
	status, waitErr := sess.Wait(waitCtx)

	// Report every failure before asserting the clean-exit details: on the
	// fixed-queue helper the write and Wait both surface stdin_overflow.
	if wr.writeErr != nil || wr.n != len(payload) {
		t.Errorf("Write(%d bytes) = (%d, %v), want (%d, nil)", len(payload), wr.n, wr.writeErr, len(payload))
	}
	if wr.closeErr != nil {
		t.Errorf("CloseWrite: %v", wr.closeErr)
	}
	if waitErr != nil {
		t.Errorf("Wait: %v", waitErr)
	}
	if t.Failed() {
		t.Fatalf("stdin backpressure failed: status=%+v stdout=%q stderr=%q", status, out.Bytes(), errOut.Bytes())
	}
	if status != (ExitStatus{Code: 0}) {
		t.Fatalf("status = %+v, want 0", status)
	}
	data, rerr := out.WaitDone(t, 20*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "done" {
		t.Fatalf("stdout = (%q, %v), want (%q, io.EOF)", data, rerr, "done")
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

// TestStdioCancelWhileStdinBlocked cancels Wait while a large stdin Write is
// blocked by backpressure and checks that cancellation is prompt and cleans up
// the remote process group.
func TestStdioCancelWhileStdinBlocked(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	p := newRPCPair(t, nil, nil)
	// The shell records its own PID and a sleeping child, waits for that child,
	// and only then reads stdin: stdin therefore backs up for 10s.
	command := fmt.Sprintf("echo $$ > %s; sleep 10 & echo $! > %s; wait; cat >/dev/null",
		shQuote(pidFile), shQuote(childFile))
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    command,
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	// Drain both output streams so only stdin backpressure is under test.
	out := collect(sess)
	errOut := collect(sess.Stderr())
	pids := waitPIDFiles(t, pidFile, childFile)

	payload := make([]byte, 3<<20)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	type writeResult struct {
		n   int
		err error
	}
	writeCh := make(chan writeResult, 1)
	go func() {
		n, werr := sess.Write(payload)
		if werr == nil {
			werr = sess.CloseWrite()
		}
		writeCh <- writeResult{n: n, err: werr}
	}()

	// Let the write fill the helper's bounded stdin window and block. On the
	// unfixed helper the fixed 1 MiB queue overflows and the operation aborts
	// with stdin_overflow, so the write returns before any cancellation.
	var wr writeResult
	writeFinished := false
	select {
	case wr = <-writeCh:
		writeFinished = true
	case <-time.After(time.Second):
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		status ExitStatus
		err    error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		status, werr := sess.Wait(ctx)
		waitCh <- waitResult{status: status, err: werr}
	}()
	cancel()
	var res waitResult
	select {
	case res = <-waitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("stdio Wait did not return promptly after cancellation")
	}
	if writeFinished {
		t.Fatalf("stdin Write finished before cancellation (no backpressure): wrote %d bytes, err=%v; Wait=(%+v, %v)",
			wr.n, wr.err, res.status, res.err)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Wait error = %v, want context.Canceled (status=%+v)", res.err, res.status)
	}
	if res.status.Code == 0 {
		t.Fatalf("cancelled stdio reported clean exit: %+v", res.status)
	}
	select {
	case wr = <-writeCh:
		if wr.err == nil {
			t.Fatalf("stdin Write succeeded after cancellation: wrote %d bytes", wr.n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stdin Write did not unblock after cancellation")
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	_, _ = out.WaitDone(t, 5*time.Second)
	_, _ = errOut.WaitDone(t, 5*time.Second)
	if err := p.waitServer(t); err != nil &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, ErrSessionClosed) &&
		!errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Serve error after stdio cancel = %v, want nil or a clean cancellation error", err)
	}
}

// TestStdioManySmallWritesSlowConsumer checks that stdin flow control is
// byte-based rather than frame-based: thousands of tiny Write calls must be
// queued while the remote consumer stalls, without overflowing on frame count.
func TestStdioManySmallWritesSlowConsumer(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    "sleep 1; cat >/dev/null; printf done",
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	// Drain both output streams so only stdin backpressure is under test.
	out := collect(sess)
	errOut := collect(sess.Stderr())

	const payloadSize = 4096
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	type writeResult struct {
		n        int
		writeErr error
		closeErr error
	}
	writeCh := make(chan writeResult, 1)
	go func() {
		var res writeResult
		for _, b := range payload {
			n, werr := sess.Write([]byte{b})
			res.n += n
			if werr != nil {
				res.writeErr = werr
				break
			}
		}
		if res.writeErr == nil {
			res.closeErr = sess.CloseWrite()
		}
		writeCh <- res
	}()

	var wr writeResult
	select {
	case wr = <-writeCh:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out writing stdin payload")
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelWait()
	status, waitErr := sess.Wait(waitCtx)

	// Report every failure before asserting the clean-exit details: the old
	// 32-frame queue overflows after a few dozen one-byte writes.
	if wr.writeErr != nil || wr.n != len(payload) {
		t.Errorf("Write one byte x%d = (%d, %v), want (%d, nil)", len(payload), wr.n, wr.writeErr, len(payload))
	}
	if wr.closeErr != nil {
		t.Errorf("CloseWrite: %v", wr.closeErr)
	}
	if waitErr != nil {
		t.Errorf("Wait: %v", waitErr)
	}
	if t.Failed() {
		t.Fatalf("many small writes failed: status=%+v stdout=%q stderr=%q", status, out.Bytes(), errOut.Bytes())
	}
	if status != (ExitStatus{Code: 0}) {
		t.Fatalf("status = %+v, want 0", status)
	}
	data, rerr := out.WaitDone(t, 20*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "done" {
		t.Fatalf("stdout = (%q, %v), want (%q, io.EOF)", data, rerr, "done")
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}
