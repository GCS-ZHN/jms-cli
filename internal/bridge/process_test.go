package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProcess is an in-memory RemoteProcess. A background goroutine drains
// stdin until the input side is closed (half-close), records that EOF, writes
// the configured stdout/stderr bytes, closes those streams, and reports the
// configured Wait result. Close aborts everything and unblocks Wait and reads.
type fakeProcess struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter

	waitCh    chan error
	closed    chan struct{}
	closeOnce sync.Once
	closeN    atomic.Int32
	inputEOF  atomic.Bool
}

func newFakeProcess(exit error, stdout, stderr []byte) *fakeProcess {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	p := &fakeProcess{
		stdinR:  stdinR,
		stdinW:  stdinW,
		stdoutR: stdoutR,
		stdoutW: stdoutW,
		stderrR: stderrR,
		stderrW: stderrW,
		waitCh:  make(chan error, 1),
		closed:  make(chan struct{}),
	}
	go func() {
		// The remote side only finishes after the caller's input is
		// half-closed, so output arrives after stdin EOF.
		_, _ = io.Copy(io.Discard, p.stdinR)
		p.inputEOF.Store(true)
		select {
		case <-p.closed:
			return
		default:
		}
		if len(stdout) > 0 {
			_, _ = p.stdoutW.Write(stdout)
		}
		_ = p.stdoutW.Close()
		if len(stderr) > 0 {
			_, _ = p.stderrW.Write(stderr)
		}
		_ = p.stderrW.Close()
		p.waitCh <- exit
	}()
	return p
}

func (p *fakeProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *fakeProcess) Stdout() io.Reader     { return p.stdoutR }
func (p *fakeProcess) Stderr() io.Reader     { return p.stderrR }

func (p *fakeProcess) Wait() error {
	select {
	case err := <-p.waitCh:
		return err
	case <-p.closed:
		return errors.New("fake process: closed")
	}
}

func (p *fakeProcess) Close() error {
	p.closeN.Add(1)
	p.closeOnce.Do(func() {
		close(p.closed)
		// Close the output pipes before unblocking the stdin reader. The fake
		// remote wakes from stdin EOF, so closing stdin first lets it write its
		// configured output before the output pipes are closed, leaking bytes
		// to the relay after cancellation.
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		_ = p.stdinW.Close()
		_ = p.stdinR.Close()
	})
	return nil
}

// fakeOpener records OpenProcess calls and delegates to open.
type fakeOpener struct {
	mu       sync.Mutex
	commands []string
	open     func(ctx context.Context, command string) (RemoteProcess, error)
}

func (o *fakeOpener) OpenProcess(ctx context.Context, command string) (RemoteProcess, error) {
	o.mu.Lock()
	o.commands = append(o.commands, command)
	o.mu.Unlock()
	if o.open == nil {
		return nil, errors.New("fake opener: no open function configured")
	}
	return o.open(ctx, command)
}

func (o *fakeOpener) recordedCommands() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.commands...)
}

// bytesWriter records writes to a relay output stream. It has no Close method,
// matching a caller-owned writer such as os.Stdout.
type bytesWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *bytesWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *bytesWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func relayWithWithin(
	t *testing.T,
	timeout time.Duration,
	ctx context.Context,
	opener ProcessOpener,
	remoteCommand string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) relayOutcome {
	t.Helper()
	results := make(chan relayOutcome, 1)
	go func() {
		code, err := RelayWith(ctx, opener, remoteCommand, stdin, stdout, stderr)
		results <- relayOutcome{code: code, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-results:
		return res
	case <-timer.C:
		t.Fatalf("RelayWith did not return within %v", timeout)
		return relayOutcome{}
	}
}

// TestRelayWithProcessSeam drives the transport-independent relay with an
// in-memory RemoteProcess, covering stdout/stderr separation, verbatim command
// delivery, stdin half-close, exit-status mapping, missing status, wait
// failures and process cleanup.
func TestRelayWithProcessSeam(t *testing.T) {
	cases := []struct {
		name        string
		exit        error
		wantCode    int
		wantErr     error
		wantMessage string
	}{
		{name: "zero", exit: nil, wantCode: 0},
		{name: "nonzero", exit: &ExitError{Code: 7}, wantCode: 7},
		{name: "signal encoding", exit: &ExitError{Code: 143}, wantCode: 143},
		{
			name:        "missing status sentinel",
			exit:        fmt.Errorf("tunnel: stream closed: %w", ErrNoExitStatus),
			wantCode:    1,
			wantErr:     ErrNoExitStatus,
			wantMessage: "remote command exited without a status",
		},
		{
			name:        "negative status",
			exit:        &ExitError{Code: -1},
			wantCode:    1,
			wantErr:     nil,
			wantMessage: "invalid exit status -1",
		},
		{
			name:        "wait failure",
			exit:        errors.New("tunnel: transport lost"),
			wantCode:    1,
			wantErr:     nil,
			wantMessage: "wait for remote command: tunnel: transport lost",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const remoteCommand = `rsync --server -logDtpre.iLsfxC . /tmp/'quoted path'`
			const payload = "upload payload\n"
			out := []byte("remote stdout bytes\x00\xff")
			errOut := []byte("remote stderr line\n")
			proc := newFakeProcess(tc.exit, out, errOut)
			opener := &fakeOpener{open: func(context.Context, string) (RemoteProcess, error) {
				return proc, nil
			}}
			stdout := &bytesWriter{}
			stderr := &bytesWriter{}

			res := relayWithWithin(t, 10*time.Second, context.Background(), opener,
				remoteCommand, strings.NewReader(payload), stdout, stderr)
			if res.code != tc.wantCode {
				t.Errorf("code = %d, want %d (err=%v)", res.code, tc.wantCode, res.err)
			}
			if tc.wantErr != nil {
				if !errors.Is(res.err, tc.wantErr) {
					t.Errorf("err = %v, want one matching %v", res.err, tc.wantErr)
				}
			}
			if tc.wantMessage != "" {
				if res.err == nil || !strings.Contains(res.err.Error(), tc.wantMessage) {
					t.Errorf("err = %v, want message containing %q", res.err, tc.wantMessage)
				}
			}
			if tc.wantErr == nil && tc.wantMessage == "" && res.err != nil {
				t.Errorf("err = %v, want nil for a normal exit status", res.err)
			}
			if got := stdout.String(); got != string(out) {
				t.Errorf("stdout = %q, want %q", got, out)
			}
			if got := stderr.String(); got != string(errOut) {
				t.Errorf("stderr = %q, want %q", got, errOut)
			}
			if !proc.inputEOF.Load() {
				t.Error("remote process never saw stdin EOF (half-close not propagated)")
			}
			if got := opener.recordedCommands(); len(got) != 1 || got[0] != remoteCommand {
				t.Errorf("opened commands = %q, want [%q] verbatim", got, remoteCommand)
			}
			if proc.closeN.Load() == 0 {
				t.Error("RelayWith returned without closing the process")
			}
		})
	}
}

// TestRelayWithNilAndInvalidProcess covers defensive validation of the opener
// and the process it returns.
func TestRelayWithNilAndInvalidProcess(t *testing.T) {
	t.Run("nil opener", func(t *testing.T) {
		stdout := &bytesWriter{}
		code, err := RelayWith(context.Background(), nil, "cmd", strings.NewReader("x"), stdout, &bytesWriter{})
		if code != 1 || err == nil || !strings.Contains(err.Error(), "nil process opener") {
			t.Fatalf("RelayWith(nil opener) = (%d, %v), want (1, nil process opener error)", code, err)
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
	})

	t.Run("opener error", func(t *testing.T) {
		openErr := errors.New("tunnel: open failed")
		opener := &fakeOpener{open: func(context.Context, string) (RemoteProcess, error) {
			return nil, openErr
		}}
		res := relayWithWithin(t, 5*time.Second, context.Background(), opener, "cmd",
			strings.NewReader("x"), &bytesWriter{}, &bytesWriter{})
		if res.code != 1 || !errors.Is(res.err, openErr) {
			t.Fatalf("RelayWith = (%d, %v), want (1, %v)", res.code, res.err, openErr)
		}
	})

	t.Run("nil process", func(t *testing.T) {
		opener := &fakeOpener{open: func(context.Context, string) (RemoteProcess, error) {
			return nil, nil
		}}
		res := relayWithWithin(t, 5*time.Second, context.Background(), opener, "cmd",
			strings.NewReader("x"), &bytesWriter{}, &bytesWriter{})
		if res.code != 1 || res.err == nil || !strings.Contains(res.err.Error(), "opener returned no process") {
			t.Fatalf("RelayWith(nil process) = (%d, %v), want (1, no-process error)", res.code, res.err)
		}
	})

	for _, missing := range []string{"stdin", "stdout", "stderr"} {
		t.Run("nil "+missing, func(t *testing.T) {
			proc := &streamlessProcess{missing: missing}
			opener := &fakeOpener{open: func(context.Context, string) (RemoteProcess, error) {
				return proc, nil
			}}
			res := relayWithWithin(t, 5*time.Second, context.Background(), opener, "cmd",
				strings.NewReader("x"), &bytesWriter{}, &bytesWriter{})
			if res.code != 1 || res.err == nil || !strings.Contains(res.err.Error(), "no "+missing+" stream") {
				t.Fatalf("RelayWith(no %s) = (%d, %v), want (1, validation error)", missing, res.code, res.err)
			}
			if proc.closeN.Load() == 0 {
				t.Errorf("invalid process was not closed")
			}
		})
	}
}

// streamlessProcess implements RemoteProcess with one nil stream.
type streamlessProcess struct {
	missing string
	closeN  atomic.Int32
}

func (p *streamlessProcess) Stdin() io.WriteCloser {
	if p.missing == "stdin" {
		return nil
	}
	return nopWriteCloser{}
}

func (p *streamlessProcess) Stdout() io.Reader {
	if p.missing == "stdout" {
		return nil
	}
	return strings.NewReader("")
}

func (p *streamlessProcess) Stderr() io.Reader {
	if p.missing == "stderr" {
		return nil
	}
	return strings.NewReader("")
}

func (p *streamlessProcess) Wait() error  { return nil }
func (p *streamlessProcess) Close() error { p.closeN.Add(1); return nil }

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// TestRelayWithPreCanceledContext checks that a pre-cancelled context returns
// without calling the opener and preserves ctx.Err().
func TestRelayWithPreCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	opener := &fakeOpener{open: func(context.Context, string) (RemoteProcess, error) {
		t.Error("opener called for a pre-cancelled relay")
		return nil, errors.New("unexpected")
	}}
	code, err := RelayWith(ctx, opener, "cmd", strings.NewReader("x"), &bytesWriter{}, &bytesWriter{})
	if code != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("RelayWith = (%d, %v), want (1, context.Canceled)", code, err)
	}
	if got := opener.recordedCommands(); len(got) != 0 {
		t.Errorf("opened commands = %q, want none", got)
	}
}

// TestRelayWithCancellationClosesProcess checks that cancellation closes the
// tunnel-style process, returns promptly with the context error, and leaves
// the caller's input reader alone.
func TestRelayWithCancellationClosesProcess(t *testing.T) {
	proc := newFakeProcess(nil, []byte("never"), []byte("never"))
	opened := make(chan struct{})
	opener := &fakeOpener{open: func(context.Context, string) (RemoteProcess, error) {
		close(opened)
		return proc, nil
	}}
	stdinR, stdinW := io.Pipe()
	defer func() { _ = stdinW.Close() }()
	stdout := &bytesWriter{}
	stderr := &bytesWriter{}

	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan relayOutcome, 1)
	go func() {
		code, err := RelayWith(ctx, opener, "cmd", stdinR, stdout, stderr)
		results <- relayOutcome{code: code, err: err}
	}()
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("opener was not called")
	}
	start := time.Now()
	cancel()
	select {
	case res := <-results:
		if res.code != 1 {
			t.Errorf("code = %d, want 1", res.code)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", res.err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("cancellation took %v, want prompt return", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RelayWith did not return after cancellation")
	}
	if proc.closeN.Load() == 0 {
		t.Error("process was not closed on cancellation")
	}
	if got := stdout.String(); got != "" {
		t.Errorf("stdout = %q, want empty", got)
	}
	if got := stderr.String(); got != "" {
		t.Errorf("stderr = %q, want empty", got)
	}
}

// TestRelayWithAbandonedOpenClosesLateProcess checks the cancellation race
// where OpenProcess ignores ctx and returns a process only after RelayWith has
// already returned: the late process must still be closed.
func TestRelayWithAbandonedOpenClosesLateProcess(t *testing.T) {
	proc := newFakeProcess(nil, nil, nil)
	opened := make(chan struct{})
	release := make(chan struct{})
	opener := &fakeOpener{open: func(ctx context.Context, _ string) (RemoteProcess, error) {
		close(opened)
		<-release
		return proc, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan relayOutcome, 1)
	go func() {
		code, err := RelayWith(ctx, opener, "cmd", strings.NewReader("x"), &bytesWriter{}, &bytesWriter{})
		results <- relayOutcome{code: code, err: err}
	}()
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("opener was not called")
	}
	cancel()
	select {
	case res := <-results:
		if res.code != 1 || !errors.Is(res.err, context.Canceled) {
			t.Fatalf("RelayWith = (%d, %v), want (1, context.Canceled)", res.code, res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RelayWith waited for the blocked opener after cancellation")
	}
	// Release the opener; whichever path observes the abandoned process must
	// close it.
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for proc.closeN.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if proc.closeN.Load() == 0 {
		t.Fatal("late process returned after RelayWith returned was not closed")
	}
}
