package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"
)

// relayOutcome is the result of one Relay call.
type relayOutcome struct {
	code int
	err  error
}

// dialTestClient connects a real x/crypto/ssh client to the in-process test
// server over loopback TCP. The client is closed when the test finishes.
func dialTestClient(t *testing.T, srv *testSSHServer) *xssh.Client {
	t.Helper()
	return dialTestClientAddr(t, srv.addr())
}

// relayWithin runs Relay in its own goroutine and fails the test if it does not
// return within timeout, so a bridge deadlock fails fast with a useful message
// instead of hanging the whole test binary.
func relayWithin(
	t *testing.T,
	timeout time.Duration,
	ctx context.Context,
	client *xssh.Client,
	remoteCommand string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) relayOutcome {
	t.Helper()
	results := make(chan relayOutcome, 1)
	go func() {
		code, err := Relay(ctx, client, remoteCommand, stdin, stdout, stderr)
		results <- relayOutcome{code: code, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-results:
		return res
	case <-timer.C:
		t.Fatalf("Relay did not return within %v", timeout)
		return relayOutcome{}
	}
}

// waitForGoroutines waits up to timeout for the process goroutine count to
// drop to limit or below, returning the last observed count.
func waitForGoroutines(limit int, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	n := runtime.NumGoroutine()
	for n > limit && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		n = runtime.NumGoroutine()
	}
	return n
}

// capture is a real temporary file used as a stdout/stderr writer, so large
// relayed streams go through the filesystem rather than a test buffer.
type capture struct {
	t *testing.T
	f *os.File
}

func newCapture(t *testing.T, name string) *capture {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), name+"-*")
	if err != nil {
		t.Fatalf("create %s capture file: %v", name, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return &capture{t: t, f: f}
}

func (c *capture) Write(p []byte) (int, error) {
	return c.f.Write(p)
}

func (c *capture) Bytes() []byte {
	c.t.Helper()
	if _, err := c.f.Seek(0, io.SeekStart); err != nil {
		c.t.Fatalf("seek capture file: %v", err)
	}
	data, err := io.ReadAll(c.f)
	if err != nil {
		c.t.Fatalf("read capture file: %v", err)
	}
	return data
}

// newInputStream creates a real OS pipe and fills it from a goroutine, closing
// the write end afterwards so Relay sees a genuine streaming EOF on the read
// end. The read end is closed when the test finishes.
func newInputStream(t *testing.T, payload []byte) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	go func() {
		defer w.Close()
		for len(payload) > 0 {
			const chunk = 16 * 1024
			n := len(payload)
			if n > chunk {
				n = chunk
			}
			if _, err := w.Write(payload[:n]); err != nil {
				return
			}
			payload = payload[n:]
		}
	}()
	return r
}

// patternedBytes returns n deterministic bytes that include every byte value,
// so byte-order and binary-safety mistakes show up in comparisons.
func patternedBytes(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*7 + int(seed)*31 + i/251) % 256)
	}
	return b
}

// readerFunc adapts a function to io.Reader for injecting read failures.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// shortReader returns at most limit bytes per Read, exercising partial reads
// from stdin.
type shortReader struct {
	data  []byte
	limit int
}

func (r *shortReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.limit {
		n = r.limit
	}
	if n > len(r.data) {
		n = len(r.data)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// shortWriter accepts at most limit bytes per Write and reports the short count
// with a nil error, exercising Relay's partial-write handling.
type shortWriter struct {
	limit int
	buf   bytes.Buffer
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		p = p[:w.limit]
	}
	return w.buf.Write(p)
}

// failingWriter accepts limit bytes and then fails, optionally returning a
// partial count together with the error.
type failingWriter struct {
	limit   int
	written int
	err     error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.written >= w.limit {
		return 0, w.err
	}
	remain := w.limit - w.written
	if len(p) > remain {
		w.written = w.limit
		return remain, w.err
	}
	w.written += len(p)
	return len(p), nil
}

// zeroWriter reports no progress and no error, which io.Writer does not allow.
type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, nil }

// slowWriter delays every write to dst, so the remote command can finish and
// close its channel while Relay still has buffered output left to write.
type slowWriter struct {
	dst   io.Writer
	delay time.Duration
}

func (w slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.dst.Write(p)
}

// TestRelayRoundTrip covers an echo/cat-style remote command: real SSH exec
// channel, real stdin pipe, real temp-file outputs, binary-exact round trip,
// verbatim command delivery without a PTY, and separate stderr.
func TestRelayRoundTrip(t *testing.T) {
	const command = `rsync --server --sender -logDtpre.iLsfxC . "/srv/data dir/$(not-a-shell)"`
	payload := append([]byte{0x00, 0xff, '\n', '\r', '"', '\''}, patternedBytes(200*1024, 1)...)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		// Echo stdin to stdout until the client half-closes its input.
		_, _ = io.Copy(ec.channel, ec.channel)
		_ = writeAllTo(ec.channel.Stderr(), []byte("remote cat: done\n"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 15*time.Second, context.Background(), client, command, newInputStream(t, payload), stdout, stderr)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	if got := stdout.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
	}
	if got, want := string(stderr.Bytes()), "remote cat: done\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
	if got := srv.receivedCommands(); len(got) != 1 || got[0] != command {
		t.Fatalf("server commands = %q, want [%q] verbatim", got, command)
	}
	if got := srv.receivedRequests(); len(got) != 1 || got[0] != "exec" {
		t.Fatalf("session requests = %q, want only [exec] (no pty-req or wrapper)", got)
	}
}

// TestRelaySimultaneousLargeBidirectional pushes several megabytes in both
// directions at the same time through an echoing remote command. The SSH
// channel window is shared by both directions, so this deadlocks if the bridge
// fails to service input and output concurrently.
func TestRelaySimultaneousLargeBidirectional(t *testing.T) {
	payload := patternedBytes(3*1024*1024, 17)
	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_, _ = io.Copy(ec.channel, ec.channel)
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 30*time.Second, context.Background(), client, "transfer", newInputStream(t, payload), stdout, stderr)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	if got := stdout.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
	}
	if got := stderr.Bytes(); len(got) != 0 {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestRelaySeparatesStdoutAndStderr interleaves substantial stdout and stderr
// writes from the remote command and checks that each writer receives exactly
// its own stream, with no crossing.
func TestRelaySeparatesStdoutAndStderr(t *testing.T) {
	const (
		rounds    = 256
		chunkSize = 2048
	)

	chunksOut := make([][]byte, rounds)
	chunksErr := make([][]byte, rounds)
	var wantOut, wantErr bytes.Buffer
	for i := 0; i < rounds; i++ {
		out := append([]byte(fmt.Sprintf("STDOUT-%04d:", i)), patternedBytes(chunkSize, byte(i))...)
		errChunk := append([]byte(fmt.Sprintf("STDERR-%04d:", i)), patternedBytes(chunkSize, byte(255-i))...)
		chunksOut[i] = out
		chunksErr[i] = errChunk
		wantOut.Write(out)
		wantErr.Write(errChunk)
	}

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		for i := 0; i < rounds; i++ {
			if err := writeAllTo(ec.channel, chunksOut[i]); err != nil {
				return sessionResult{exitStatus: 0}
			}
			if err := writeAllTo(ec.channel.Stderr(), chunksErr[i]); err != nil {
				return sessionResult{exitStatus: 0}
			}
		}
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 20*time.Second, context.Background(), client, "interleave", newInputStream(t, nil), stdout, stderr)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	if got := stdout.Bytes(); !bytes.Equal(got, wantOut.Bytes()) {
		t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), wantOut.Len())
	}
	if got := stderr.Bytes(); !bytes.Equal(got, wantErr.Bytes()) {
		t.Fatalf("stderr = %d bytes, want %d bytes byte-for-byte equal", len(got), wantErr.Len())
	}
}

// TestRelayRemoteExitStatus verifies the exit-code contract:
//   - zero and non-zero exit-status are normal results (error nil);
//   - exit-signal is reported as 128+signal with a nil error, matching how
//     x/crypto/ssh reports it and how this repository's SSH backend reports it;
//   - a channel closed without any exit status is an error with code 1.
func TestRelayRemoteExitStatus(t *testing.T) {
	cases := []struct {
		name              string
		result            sessionResult
		wantCode          int
		wantMissingStatus bool
	}{
		{name: "zero", result: sessionResult{exitStatus: 0}, wantCode: 0},
		{name: "nonzero", result: sessionResult{exitStatus: 7}, wantCode: 7},
		{name: "high status", result: sessionResult{exitStatus: 255}, wantCode: 255},
		{name: "signal TERM", result: sessionResult{signal: "TERM"}, wantCode: 143},
		{name: "exit without status", result: sessionResult{omitStatus: true}, wantCode: 1, wantMissingStatus: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := tc.result
			srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
				_ = writeAllTo(ec.channel, []byte("out"))
				_ = writeAllTo(ec.channel.Stderr(), []byte("err"))
				return result
			})
			client := dialTestClient(t, srv)
			stdout := newCapture(t, "stdout")
			stderr := newCapture(t, "stderr")

			res := relayWithin(t, 10*time.Second, context.Background(), client, "cmd", newInputStream(t, nil), stdout, stderr)
			if res.code != tc.wantCode {
				t.Errorf("Relay code = %d, want %d", res.code, tc.wantCode)
			}
			if tc.wantMissingStatus {
				if res.err == nil {
					t.Fatal("Relay error = nil, want missing-exit-status error")
				}
				var missing *xssh.ExitMissingError
				if !errors.As(res.err, &missing) {
					t.Fatalf("Relay error = %v, want one wrapping *ssh.ExitMissingError", res.err)
				}
			} else if res.err != nil {
				t.Fatalf("Relay error = %v, want nil (a remote exit status is not a Go error)", res.err)
			}
			if got := string(stdout.Bytes()); got != "out" {
				t.Errorf("stdout = %q, want %q", got, "out")
			}
			if got := string(stderr.Bytes()); got != "err" {
				t.Errorf("stderr = %q, want %q", got, "err")
			}
		})
	}
}

// TestRelayUploadCompletesAfterStdinEOF simulates an upload-style command that
// waits for its input to end before producing any output. It only completes if
// local stdin EOF is propagated as an SSH channel EOF (write shutdown) while
// the output direction stays open.
func TestRelayUploadCompletesAfterStdinEOF(t *testing.T) {
	payload := patternedBytes(768*1024, 3)
	wantSum := sha256.Sum256(payload)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		// Blocks until the client half-closes stdin.
		data, err := io.ReadAll(ec.channel)
		if err != nil {
			_ = writeAllTo(ec.channel.Stderr(), []byte("server read error\n"))
			return sessionResult{exitStatus: 2}
		}
		sum := sha256.Sum256(data)
		// Written only after EOF was observed: the remote is still allowed to
		// send output after the client's write side has ended.
		line := fmt.Sprintf("size=%d sha256=%x\n", len(data), sum)
		_ = writeAllTo(ec.channel, []byte(line))
		_ = writeAllTo(ec.channel.Stderr(), []byte("upload complete\n"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(
		t, 20*time.Second, context.Background(), client,
		"rsync --server -logDtpre.iLsfxC . /srv/upload",
		newInputStream(t, payload), stdout, stderr,
	)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	wantOut := fmt.Sprintf("size=%d sha256=%x\n", len(payload), wantSum)
	if got := string(stdout.Bytes()); got != wantOut {
		t.Fatalf("stdout = %q, want %q", got, wantOut)
	}
	if got, want := string(stderr.Bytes()), "upload complete\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

// TestRelayUploadWithNoRemoteOutputAfterEOF covers the other upload shape: the
// remote command consumes stdin to EOF and exits without producing any output
// or diagnostics. The bridge must still finish promptly rather than waiting for
// output that will never come.
func TestRelayUploadWithNoRemoteOutputAfterEOF(t *testing.T) {
	payload := patternedBytes(256*1024, 29)
	received := make(chan []byte, 1)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		data, _ := io.ReadAll(ec.channel)
		received <- data
		// No stdout and no stderr after EOF.
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(
		t, 15*time.Second, context.Background(), client,
		"rsync --server -logDtpre.iLsfxC . /srv/upload",
		newInputStream(t, payload), stdout, stderr,
	)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	select {
	case got := <-received:
		if !bytes.Equal(got, payload) {
			t.Fatalf("server received %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe the upload")
	}
	if got := stdout.Bytes(); len(got) != 0 {
		t.Fatalf("stdout = %q, want empty", got)
	}
	if got := stderr.Bytes(); len(got) != 0 {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestRelayDrainsOutputBeforeReturningOnFastRemoteExit makes the remote command
// write a large payload and exit immediately while the stdout writer is slow.
// Relay must not return as soon as the remote exit status arrives: it has to
// drain the channel into the caller's writer first, or buffered protocol bytes
// would be truncated.
func TestRelayDrainsOutputBeforeReturningOnFastRemoteExit(t *testing.T) {
	payload := patternedBytes(1024*1024+123, 41)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_ = writeAllTo(ec.channel, payload)
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	dst := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")
	slow := slowWriter{dst: dst, delay: 2 * time.Millisecond}

	res := relayWithin(t, 20*time.Second, context.Background(), client, "fast-exit-with-output", newInputStream(t, nil), slow, stderr)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	if got := dst.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
	}
	if got := stderr.Bytes(); len(got) != 0 {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestRelayReceivesRemoteOutputAfterStdinEOF characterizes the Go side of a
// download-style flow: local stdin reaches EOF first (the bridge sends SSH
// channel EOF), and the remote command then sends several megabytes. x/crypto's
// channel EOF is directional and the bridge keeps draining output, so all data
// arrives and the exit status is clean.
//
// This verifies the bridge and x/crypto/ssh only. It does NOT prove that KoKo
// or another bastion tolerates a client channel EOF while the remote still
// sends data; see TestRelayServerDroppingChannelOnStdinEOFIsAnError for what the
// bridge reports if the peer instead drops the channel.
func TestRelayReceivesRemoteOutputAfterStdinEOF(t *testing.T) {
	payload := patternedBytes(2*1024*1024, 23)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		// Wait for the client's channel EOF, then send a large download.
		_, _ = io.Copy(io.Discard, ec.channel)
		_ = writeAllTo(ec.channel, payload)
		_ = writeAllTo(ec.channel.Stderr(), []byte("download complete\n"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(
		t, 20*time.Second, context.Background(), client,
		"rsync --server --sender -logDtpre.iLsfxC . /srv/download/",
		newInputStream(t, nil), stdout, stderr,
	)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	if got := stdout.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
	}
	if got, want := string(stderr.Bytes()), "download complete\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

// TestRelayServerDroppingChannelOnStdinEOFIsAnError characterizes the failure
// the bridge observes when a server/bastion reacts to the client's channel EOF
// by closing the channel while the remote command is still producing output.
// This is the Go-side shape of the known rsync download limitation: the local
// bridge cannot recover output the peer discarded, and it must surface the
// missing exit status as an error rather than pretending the transfer worked.
func TestRelayServerDroppingChannelOnStdinEOFIsAnError(t *testing.T) {
	partial := append([]byte("delivered-before-drop:"), patternedBytes(4096, 5)...)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		// Simulates KoKo/Paramiko dropping the channel on the client's EOF.
		_, _ = io.Copy(io.Discard, ec.channel)
		_ = writeAllTo(ec.channel, partial)
		return sessionResult{omitStatus: true}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(
		t, 10*time.Second, context.Background(), client,
		"rsync --server --sender . /srv/big/",
		newInputStream(t, nil), stdout, stderr,
	)
	if res.err == nil {
		t.Fatal("Relay error = nil, want an error when the server drops the channel")
	}
	if res.code != 1 {
		t.Fatalf("Relay code = %d, want 1", res.code)
	}
	var missing *xssh.ExitMissingError
	if !errors.As(res.err, &missing) {
		t.Fatalf("Relay error = %v, want one wrapping *ssh.ExitMissingError", res.err)
	}
	// Bytes the server managed to send before closing still reach stdout; the
	// rest never arrives, and the error is the caller's signal that the run was
	// not a clean success.
	if got := stdout.Bytes(); !bytes.Equal(got, partial) {
		t.Fatalf("stdout = %d bytes, want the %d bytes sent before the drop", len(got), len(partial))
	}
	if got := stderr.Bytes(); len(got) != 0 {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestRelayCancellationDuringBlockedRelay cancels the context while the remote
// command is blocked reading input, the local stdin pipe is open but idle, and
// output pumps are waiting on the channel. Relay must return promptly with an
// error matching context.Canceled, close the channel so the remote handler
// ends, and leave the caller's SSH client usable.
func TestRelayCancellationDuringBlockedRelay(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		if ec.command == "block" {
			close(started)
			// Returns when the bridge closes the channel.
			_, _ = io.Copy(io.Discard, ec.channel)
			close(handlerDone)
			return sessionResult{exitStatus: 0}
		}
		_ = writeAllTo(ec.channel, []byte("pong"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan relayOutcome, 1)
	go func() {
		code, err := Relay(ctx, client, "block", inR, stdout, stderr)
		done <- relayOutcome{code: code, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("remote command did not start")
	}

	// Let the relay settle into its blocked state: input pump blocked on the
	// idle pipe, output pumps blocked reading the channel.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	cancel()

	select {
	case res := <-done:
		if res.code != 1 {
			t.Errorf("Relay code = %d, want 1 after cancellation", res.code)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("Relay error = %v, want one matching context.Canceled", res.err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("Relay took %v to return after cancellation", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Relay did not return after context cancellation")
	}

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("remote handler did not observe the channel close after cancellation")
	}

	// Relay must not close the caller's client: a fresh relay works on it.
	pingOut := newCapture(t, "ping-stdout")
	pingErr := newCapture(t, "ping-stderr")
	ping := relayWithin(t, 10*time.Second, context.Background(), client, "ping", newInputStream(t, nil), pingOut, pingErr)
	if ping.err != nil || ping.code != 0 {
		t.Fatalf("Relay after cancellation: code=%d err=%v, want 0 and nil", ping.code, ping.err)
	}
	if got := string(pingOut.Bytes()); got != "pong" {
		t.Fatalf("ping stdout = %q, want %q", got, "pong")
	}

	// Release the local stdin read that Relay deliberately did not wait for.
	_ = inW.Close()
}

// TestRelayDeadlineDuringBlockedRelay is the context-deadline variant of the
// cancellation test.
func TestRelayDeadlineDuringBlockedRelay(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		close(started)
		_, _ = io.Copy(io.Discard, ec.channel)
		close(handlerDone)
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	done := make(chan relayOutcome, 1)
	go func() {
		code, err := Relay(ctx, client, "block", inR, stdout, stderr)
		done <- relayOutcome{code: code, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("remote command did not start")
	}

	select {
	case res := <-done:
		if res.code != 1 {
			t.Errorf("Relay code = %d, want 1 after deadline", res.code)
		}
		if !errors.Is(res.err, context.DeadlineExceeded) {
			t.Errorf("Relay error = %v, want one matching context.DeadlineExceeded", res.err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("Relay did not return after its context deadline")
	}

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("remote handler did not observe the channel close after deadline")
	}

	_ = inW.Close()
}

// TestRelayCancellationDuringSetup cancels the context while the remote server
// never confirms the SSH channel-open request. Relay must still return promptly
// (bounded by its shutdown grace) with context.Canceled and leave no output or
// diagnostic on the supplied writers.
func TestRelayCancellationDuringSetup(t *testing.T) {
	srv := newStallChannelServer(t)
	client := dialTestClientAddr(t, srv.addr())

	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan relayOutcome, 1)
	go func() {
		code, err := Relay(ctx, client, "blocked-in-channel-open", newInputStream(t, nil), stdout, stderr)
		done <- relayOutcome{code: code, err: err}
	}()

	// Let Relay send its channel-open request and block waiting for a
	// confirmation the stall server never sends.
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case res := <-done:
		if res.code != 1 {
			t.Errorf("Relay code = %d, want 1 after cancellation during setup", res.code)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("Relay error = %v, want one matching context.Canceled", res.err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("Relay took %v to return after cancellation during setup", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Relay did not return after cancellation during channel open")
	}

	if got := stdout.Bytes(); len(got) != 0 {
		t.Errorf("stdout = %q, want empty", got)
	}
	if got := stderr.Bytes(); len(got) != 0 {
		t.Errorf("stderr = %q, want empty", got)
	}

	// Closing the client releases the setup goroutine that was blocked in
	// NewSession; the test server's cleanup then completes.
	_ = client.Close()
	srv.Close()
}

// TestRelayConcurrentCallsOnOneClient runs several independent relays at the
// same time over one caller-owned SSH client and checks each channel's data and
// exit status for cross-talk.
func TestRelayConcurrentCallsOnOneClient(t *testing.T) {
	const workers = 6

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		var id int
		if _, err := fmt.Sscanf(ec.command, "transfer %d", &id); err != nil {
			_ = writeAllTo(ec.channel.Stderr(), []byte("bad command\n"))
			return sessionResult{exitStatus: 99}
		}
		data, _ := io.ReadAll(ec.channel)
		_ = writeAllTo(ec.channel, []byte(fmt.Sprintf("id:%d\n", id)))
		_ = writeAllTo(ec.channel, data)
		_ = writeAllTo(ec.channel.Stderr(), []byte(fmt.Sprintf("stderr:%d\n", id)))
		return sessionResult{exitStatus: id}
	})
	client := dialTestClient(t, srv)

	payloads := make([][]byte, workers)
	stdins := make([]*os.File, workers)
	stdouts := make([]*capture, workers)
	stderrs := make([]*capture, workers)
	for i := 0; i < workers; i++ {
		payloads[i] = patternedBytes(256*1024+i*1021, byte(i+1))
		stdins[i] = newInputStream(t, payloads[i])
		stdouts[i] = newCapture(t, fmt.Sprintf("worker-%d-stdout", i))
		stderrs[i] = newCapture(t, fmt.Sprintf("worker-%d-stderr", i))
	}

	outcomes := make([]relayOutcome, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, err := Relay(
				context.Background(), client, fmt.Sprintf("transfer %d", i),
				stdins[i], stdouts[i], stderrs[i],
			)
			outcomes[i] = relayOutcome{code: code, err: err}
		}(i)
	}

	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent Relay calls did not finish")
	}

	for i := 0; i < workers; i++ {
		if outcomes[i].err != nil {
			t.Errorf("worker %d: Relay error = %v, want nil", i, outcomes[i].err)
		}
		if outcomes[i].code != i {
			t.Errorf("worker %d: Relay code = %d, want %d", i, outcomes[i].code, i)
		}
		wantOut := append([]byte(fmt.Sprintf("id:%d\n", i)), payloads[i]...)
		if got := stdouts[i].Bytes(); !bytes.Equal(got, wantOut) {
			t.Errorf("worker %d: stdout = %d bytes, want %d bytes byte-for-byte equal", i, len(got), len(wantOut))
		}
		if got, want := string(stderrs[i].Bytes()), fmt.Sprintf("stderr:%d\n", i); got != want {
			t.Errorf("worker %d: stderr = %q, want %q", i, got, want)
		}
	}

	// The shared client is still usable afterwards.
	stdout := newCapture(t, "final-stdout")
	stderr := newCapture(t, "final-stderr")
	final := relayWithin(t, 10*time.Second, context.Background(), client, "transfer 0", newInputStream(t, nil), stdout, stderr)
	if final.err != nil || final.code != 0 {
		t.Fatalf("Relay after concurrent calls: code=%d err=%v, want 0 and nil", final.code, final.err)
	}
}

// TestRelayNilClient checks the defensive nil-client behavior.
func TestRelayNilClient(t *testing.T) {
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")
	code, err := Relay(context.Background(), nil, "echo", strings.NewReader("x"), stdout, stderr)
	if code != 1 {
		t.Fatalf("Relay code = %d, want 1", code)
	}
	if err == nil {
		t.Fatal("Relay error = nil, want an error for a nil client")
	}
	if got := stdout.Bytes(); len(got) != 0 {
		t.Fatalf("stdout = %q, want empty", got)
	}
	if got := stderr.Bytes(); len(got) != 0 {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestRelayPreCanceledContext checks that an already-cancelled or expired
// context returns an error matching ctx.Err() without starting the remote
// command.
func TestRelayPreCanceledContext(t *testing.T) {
	cases := []struct {
		name    string
		makeCtx func() (context.Context, context.CancelFunc)
		want    error
	}{
		{
			name: "canceled",
			makeCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			want: context.Canceled,
		},
		{
			name: "deadline exceeded",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			want: context.DeadlineExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
				return sessionResult{exitStatus: 0}
			})
			client := dialTestClient(t, srv)
			ctx, cancel := tc.makeCtx()
			defer cancel()

			stdout := newCapture(t, "stdout")
			stderr := newCapture(t, "stderr")
			code, err := Relay(ctx, client, "should-not-run", newInputStream(t, nil), stdout, stderr)
			if code != 1 {
				t.Errorf("Relay code = %d, want 1", code)
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("Relay error = %v, want one matching %v", err, tc.want)
			}
			if got := srv.receivedCommands(); len(got) != 0 {
				t.Errorf("server commands = %q, want none for a pre-cancelled context", got)
			}
			srv.waitIdle(t)
		})
	}
}

// TestRelayExecRejected checks failure to start the remote command and that
// the caller's client survives the error.
func TestRelayExecRejected(t *testing.T) {
	srv := newRejectingTestSSHServer(t)
	client := dialTestClient(t, srv)

	for attempt := 0; attempt < 2; attempt++ {
		stdout := newCapture(t, fmt.Sprintf("stdout-%d", attempt))
		stderr := newCapture(t, fmt.Sprintf("stderr-%d", attempt))
		res := relayWithin(t, 10*time.Second, context.Background(), client, "rsync --server", newInputStream(t, nil), stdout, stderr)
		if res.err == nil {
			t.Fatalf("attempt %d: Relay error = nil, want exec-rejected error", attempt)
		}
		if res.code != 1 {
			t.Errorf("attempt %d: Relay code = %d, want 1", attempt, res.code)
		}
		if got := stdout.Bytes(); len(got) != 0 {
			t.Errorf("attempt %d: stdout = %q, want empty", attempt, got)
		}
		if got := stderr.Bytes(); len(got) != 0 {
			t.Errorf("attempt %d: stderr = %q, want empty", attempt, got)
		}
	}

	// Both attempts reached the server over the same client, so Relay did not
	// close it when start failed.
	if got := srv.receivedCommands(); len(got) != 2 {
		t.Fatalf("server commands = %q, want 2 rejected commands", got)
	}
	if got := srv.receivedRequests(); len(got) != 2 || got[0] != "exec" || got[1] != "exec" {
		t.Fatalf("session requests = %q, want [exec exec]", got)
	}
}

// TestRelayStdinReadError checks that a local stdin read failure aborts the
// relay promptly, is reported as an error, and leaves the client usable.
func TestRelayStdinReadError(t *testing.T) {
	errBoom := errors.New("stdin exploded")

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		if ec.command == "sink" {
			_, _ = io.Copy(io.Discard, ec.channel)
			return sessionResult{exitStatus: 0}
		}
		_ = writeAllTo(ec.channel, []byte("pong"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	stdin := io.MultiReader(
		bytes.NewReader([]byte("partial input")),
		readerFunc(func([]byte) (int, error) { return 0, errBoom }),
	)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 10*time.Second, context.Background(), client, "sink", stdin, stdout, stderr)
	if res.err == nil {
		t.Fatal("Relay error = nil, want the stdin read error")
	}
	if !errors.Is(res.err, errBoom) {
		t.Fatalf("Relay error = %v, want one wrapping %v", res.err, errBoom)
	}
	if res.code != 1 {
		t.Fatalf("Relay code = %d, want 1", res.code)
	}
	if !strings.Contains(res.err.Error(), "read stdin") {
		t.Errorf("Relay error = %q, want it to mention reading stdin", res.err)
	}

	srv.waitIdle(t)

	// Client remains usable after the aborted relay.
	pingOut := newCapture(t, "ping-stdout")
	pingErr := newCapture(t, "ping-stderr")
	ping := relayWithin(t, 10*time.Second, context.Background(), client, "ping", newInputStream(t, nil), pingOut, pingErr)
	if ping.err != nil || ping.code != 0 {
		t.Fatalf("Relay after stdin error: code=%d err=%v, want 0 and nil", ping.code, ping.err)
	}
	if got := string(pingOut.Bytes()); got != "pong" {
		t.Fatalf("ping stdout = %q, want %q", got, "pong")
	}
}

// TestRelayOutputWriteError checks that a failure writing remote stdout or
// remote stderr aborts the relay promptly (closing the channel instead of
// draining an endless remote stream), reports the local error, and leaves the
// caller's client usable.
func TestRelayOutputWriteError(t *testing.T) {
	errWriter := errors.New("writer exploded")

	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
				if ec.command == "ping" {
					_ = writeAllTo(ec.channel, []byte("pong"))
					return sessionResult{exitStatus: 0}
				}
				// Flood both streams far beyond the failing writer's limit.
				chunk := bytes.Repeat([]byte{'x'}, 4096)
				for i := 0; i < 2048; i++ {
					if err := writeAllTo(ec.channel, chunk); err != nil {
						return sessionResult{exitStatus: 0}
					}
					if err := writeAllTo(ec.channel.Stderr(), chunk); err != nil {
						return sessionResult{exitStatus: 0}
					}
				}
				return sessionResult{exitStatus: 0}
			})
			client := dialTestClient(t, srv)

			outWriter := io.Writer(newCapture(t, "stdout"))
			errOutWriter := io.Writer(newCapture(t, "stderr"))
			fw := &failingWriter{limit: 64 * 1024, err: errWriter}
			if stream == "stdout" {
				outWriter = fw
			} else {
				errOutWriter = fw
			}

			res := relayWithin(t, 10*time.Second, context.Background(), client, "flood", newInputStream(t, nil), outWriter, errOutWriter)
			if res.err == nil {
				t.Fatal("Relay error = nil, want the writer error")
			}
			if !errors.Is(res.err, errWriter) {
				t.Fatalf("Relay error = %v, want one wrapping %v", res.err, errWriter)
			}
			if res.code != 1 {
				t.Errorf("Relay code = %d, want 1", res.code)
			}
			if want := "write remote " + stream; !strings.Contains(res.err.Error(), want) {
				t.Errorf("Relay error = %q, want it to contain %q", res.err, want)
			}

			// The aborted remote command must have been closed, not left to
			// finish flooding.
			srv.waitIdle(t)

			pingOut := newCapture(t, "ping-stdout")
			pingErr := newCapture(t, "ping-stderr")
			ping := relayWithin(t, 10*time.Second, context.Background(), client, "ping", newInputStream(t, nil), pingOut, pingErr)
			if ping.err != nil || ping.code != 0 {
				t.Fatalf("Relay after write error: code=%d err=%v, want 0 and nil", ping.code, ping.err)
			}
			if got := string(pingOut.Bytes()); got != "pong" {
				t.Fatalf("ping stdout = %q, want %q", got, "pong")
			}
		})
	}
}

// TestRelayConnectionDropped checks that losing the SSH transport mid-command
// returns an error (not a clean exit) and that no retry is attempted.
func TestRelayConnectionDropped(t *testing.T) {
	const partial = "partial-before-drop"

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_ = writeAllTo(ec.channel, []byte(partial))
		// Let the bytes reach the client before tearing down the transport so
		// the partial-delivery assertion is deterministic.
		time.Sleep(100 * time.Millisecond)
		return sessionResult{dropConn: true}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 10*time.Second, context.Background(), client, "rsync --server . /srv", newInputStream(t, nil), stdout, stderr)
	if res.err == nil {
		t.Fatal("Relay error = nil, want an error when the transport drops")
	}
	if res.code != 1 {
		t.Fatalf("Relay code = %d, want 1", res.code)
	}
	if got := string(stdout.Bytes()); got != partial {
		t.Fatalf("stdout = %q, want %q delivered before the drop", got, partial)
	}

	// The command was sent once and never retried.
	time.Sleep(50 * time.Millisecond)
	if got := srv.receivedCommands(); len(got) != 1 {
		t.Fatalf("server commands = %q, want exactly 1 (no retry after exec)", got)
	}
}

// TestRelayRemoteExitsWhileLocalStdinStaysOpen checks that a remote command
// that finishes while local stdin is still open (and blocked) does not hold up
// Relay. This is the shape of an rsync transfer whose local side keeps its
// transport stdin open until the bridge exits.
func TestRelayRemoteExitsWhileLocalStdinStaysOpen(t *testing.T) {
	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_ = writeAllTo(ec.channel, []byte("bye"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")
	srv.waitIdle(t)
	baseline := runtime.NumGoroutine()

	done := make(chan relayOutcome, 1)
	start := time.Now()
	go func() {
		code, err := Relay(context.Background(), client, "fast-exit", inR, stdout, stderr)
		done <- relayOutcome{code: code, err: err}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("Relay error = %v, want nil", res.err)
		}
		if res.code != 0 {
			t.Fatalf("Relay code = %d, want 0", res.code)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Relay waited %v for a blocked local stdin read; want a prompt return", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Relay did not return while local stdin had no data")
	}

	if got := string(stdout.Bytes()); got != "bye" {
		t.Fatalf("stdout = %q, want %q", got, "bye")
	}

	// Releasing the local read lets the one input goroutine exit; Relay must
	// not have left anything else behind.
	_ = inW.Close()
	srv.waitIdle(t)
	if got := waitForGoroutines(baseline+2, 3*time.Second); got > baseline+2 {
		t.Fatalf("goroutine count after remote-first exit = %d, baseline = %d; possible leak", got, baseline)
	}
}

// TestRelayPartialWritesAndShortReads exercises short reads from stdin and
// short (non-error) writes to both output writers through a real SSH echo.
func TestRelayPartialWritesAndShortReads(t *testing.T) {
	payload := patternedBytes(128*1024, 9)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_, _ = io.Copy(ec.channel, ec.channel)
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	stdin := &shortReader{data: payload, limit: 7}
	stdout := &shortWriter{limit: 5}
	stderr := &shortWriter{limit: 3}

	res := relayWithin(t, 15*time.Second, context.Background(), client, "cat", stdin, stdout, stderr)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 0 {
		t.Fatalf("Relay code = %d, want 0", res.code)
	}
	if got := stdout.buf.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
	}
	if got := stderr.buf.Bytes(); len(got) != 0 {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestRelayNoProgressWriterFails checks that a writer which neither accepts
// bytes nor returns an error produces io.ErrShortWrite instead of spinning.
func TestRelayNoProgressWriterFails(t *testing.T) {
	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_ = writeAllTo(ec.channel, []byte("some output"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)
	stdout := zeroWriter{}
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 10*time.Second, context.Background(), client, "cmd", newInputStream(t, nil), stdout, stderr)
	if res.err == nil {
		t.Fatal("Relay error = nil, want io.ErrShortWrite")
	}
	if !errors.Is(res.err, io.ErrShortWrite) {
		t.Fatalf("Relay error = %v, want one wrapping io.ErrShortWrite", res.err)
	}
	if res.code != 1 {
		t.Fatalf("Relay code = %d, want 1", res.code)
	}
	if want := "write remote stdout"; !strings.Contains(res.err.Error(), want) {
		t.Errorf("Relay error = %q, want it to contain %q", res.err, want)
	}
}

// TestRelayStderrOnlyNeverPollutesStdout checks that remote diagnostics reach
// only the stderr writer and never the protocol stdout writer.
func TestRelayStderrOnlyNeverPollutesStdout(t *testing.T) {
	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_ = writeAllTo(ec.channel.Stderr(), []byte("rsync: diagnostic only\n"))
		return sessionResult{exitStatus: 5}
	})
	client := dialTestClient(t, srv)
	stdout := newCapture(t, "stdout")
	stderr := newCapture(t, "stderr")

	res := relayWithin(t, 10*time.Second, context.Background(), client, "fail", newInputStream(t, nil), stdout, stderr)
	if res.err != nil {
		t.Fatalf("Relay error = %v, want nil", res.err)
	}
	if res.code != 5 {
		t.Fatalf("Relay code = %d, want 5", res.code)
	}
	if got := stdout.Bytes(); len(got) != 0 {
		t.Fatalf("stdout = %q, want empty (diagnostics must not reach stdout)", got)
	}
	if got, want := string(stderr.Bytes()), "rsync: diagnostic only\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

// TestRelayNilStreams checks documented nil handling: nil stdin behaves as an
// immediately closed input, nil stdout/stderr are discarded, and a nil context
// behaves like context.Background.
func TestRelayNilStreams(t *testing.T) {
	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		// Reading stdin must observe immediate EOF for a nil stdin.
		data, _ := io.ReadAll(ec.channel)
		if len(data) != 0 {
			return sessionResult{exitStatus: 9}
		}
		_ = writeAllTo(ec.channel, []byte("discarded stdout"))
		_ = writeAllTo(ec.channel.Stderr(), []byte("discarded stderr"))
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	for _, ctx := range []context.Context{context.Background(), nil} {
		res := relayWithin(t, 10*time.Second, ctx, client, "noop", nil, nil, nil)
		if res.err != nil {
			t.Fatalf("Relay error = %v, want nil", res.err)
		}
		if res.code != 0 {
			t.Fatalf("Relay code = %d, want 0", res.code)
		}
	}

	if got := srv.receivedCommands(); len(got) != 2 {
		t.Fatalf("server commands = %q, want 2", got)
	}
}

// TestRelayNoGoroutineLeakAcrossCalls runs many successful relays and checks
// that the client and server goroutine counts return to their baseline.
func TestRelayNoGoroutineLeakAcrossCalls(t *testing.T) {
	payload := patternedBytes(8*1024, 13)

	srv := newTestSSHServer(t, func(ec *execContext) sessionResult {
		_, _ = io.Copy(ec.channel, ec.channel)
		return sessionResult{exitStatus: 0}
	})
	client := dialTestClient(t, srv)

	runOnce := func() {
		t.Helper()
		stdout := newCapture(t, "stdout")
		stderr := newCapture(t, "stderr")
		res := relayWithin(t, 10*time.Second, context.Background(), client, "echo", newInputStream(t, payload), stdout, stderr)
		if res.err != nil || res.code != 0 {
			t.Fatalf("Relay: code=%d err=%v, want 0 and nil", res.code, res.err)
		}
		if got := stdout.Bytes(); !bytes.Equal(got, payload) {
			t.Fatalf("stdout = %d bytes, want %d bytes byte-for-byte equal", len(got), len(payload))
		}
	}

	// Warm up so lazily started runtime/client/server goroutines are already
	// counted in the baseline.
	runOnce()
	srv.waitIdle(t)
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		runOnce()
	}
	srv.waitIdle(t)

	if got := waitForGoroutines(baseline+2, 3*time.Second); got > baseline+2 {
		t.Fatalf("goroutine count after 21 relays = %d, baseline = %d; possible goroutine leak", got, baseline)
	}
}
