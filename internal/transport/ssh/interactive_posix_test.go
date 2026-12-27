//go:build linux || darwin

package ssh

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/GCS-ZHN/jms-cli/internal/console"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// setTestPTYSize sets the window size of a real PTY.
func setTestPTYSize(f *os.File, cols, rows int) error {
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
		Col: uint16(cols),
		Row: uint16(rows),
	})
}

func snapshotTermios(fd int) (unix.Termios, error) {
	state, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return unix.Termios{}, err
	}
	return *state, nil
}

// waitCond is like waitFor but reports failure instead of calling t.Fatal, so
// tests can restore swapped stdio before printing failure output.
func waitCond(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// localPTY owns a real pseudo-terminal pair. Tests redirect os.Stdin/os.Stdout
// to the slave so the production console.Relay path (which defaults to those
// handles) runs against a genuine local terminal, while the test drives the
// "user" side through the master.
type localPTY struct {
	master *os.File
	slave  *os.File

	mu       sync.Mutex
	output   bytes.Buffer
	readDone chan struct{}

	closeOnce sync.Once
	oldIn     *os.File
	oldOut    *os.File
	swapped   bool
}

func newLocalPTY(t *testing.T, cols, rows int) *localPTY {
	t.Helper()
	master, slave, err := openTestPTY()
	if err != nil {
		t.Fatalf("open real local PTY: %v", err)
	}
	if err := setTestPTYSize(slave, cols, rows); err != nil {
		_ = master.Close()
		_ = slave.Close()
		t.Fatalf("set real PTY size: %v", err)
	}
	p := &localPTY{master: master, slave: slave, readDone: make(chan struct{})}
	go p.readLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *localPTY) readLoop() {
	defer close(p.readDone)
	buf := make([]byte, 4096)
	for {
		n, err := p.master.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.output.Write(buf[:n])
			p.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (p *localPTY) outputBytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.output.Bytes()...)
}

// swapStdio points the process's stdin/stdout at the PTY slave. Call from the
// test goroutine before starting Interactive and restoreStdio afterwards.
func (p *localPTY) swapStdio() {
	p.oldIn, p.oldOut = os.Stdin, os.Stdout
	os.Stdin, os.Stdout = p.slave, p.slave
	p.swapped = true
}

func (p *localPTY) restoreStdio() {
	if p.swapped {
		os.Stdin, os.Stdout = p.oldIn, p.oldOut
		p.swapped = false
	}
}

func (p *localPTY) Close() {
	p.closeOnce.Do(func() {
		p.restoreStdio()
		_ = p.slave.Close()
		_ = p.master.Close()
		select {
		case <-p.readDone:
		case <-time.After(2 * time.Second):
		}
	})
}

// readShellInput reads raw bytes sent by the interactive client and appends
// them to the server-side record until the channel closes.
func readShellInput(sh *testShell) {
	buf := make([]byte, 1024)
	for {
		n, err := sh.ch.Read(buf)
		if n > 0 {
			sh.recordInput(append([]byte(nil), buf[:n]...))
		}
		if err != nil {
			return
		}
	}
}

// interactiveHarness starts Interactive with real local stdio redirected to a
// PTY and restores stdio before any fatal test output.
type interactiveHarness struct {
	t    *testing.T
	pty  *localPTY
	term *terminal

	cancel    context.CancelFunc
	done      chan error
	hasResult bool
	result    error
}

func newInteractiveHarness(t *testing.T, srv *testServer, cols, rows int) *interactiveHarness {
	t.Helper()
	pty := newLocalPTY(t, cols, rows)
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))
	return &interactiveHarness{
		t:    t,
		pty:  pty,
		term: term,
		done: make(chan error, 1),
	}
}

func (h *interactiveHarness) start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	h.cancel = cancel
	h.pty.swapStdio()
	go func() {
		h.done <- h.term.Interactive(ctx)
	}()
}

func (h *interactiveHarness) wait(what string, timeout time.Duration, cond func() bool) {
	h.t.Helper()
	if waitCond(cond, timeout) {
		return
	}
	h.fail("timed out waiting for %s", what)
}

func (h *interactiveHarness) awaitExit(what string, timeout time.Duration) error {
	h.t.Helper()
	select {
	case h.result = <-h.done:
		h.hasResult = true
		h.pty.restoreStdio()
		return h.result
	case <-time.After(timeout):
		h.fail("timed out waiting for %s", what)
		return nil
	}
}

// fail aborts the test after unblocking Interactive and restoring real stdio,
// so Go test output is never written into the PTY.
func (h *interactiveHarness) fail(format string, args ...any) {
	h.t.Helper()
	if h.cancel != nil {
		h.cancel()
	}
	if !h.hasResult {
		// Closing the terminal unblocks an active Execute/Interactive call.
		_ = h.term.Close()
		select {
		case h.result = <-h.done:
			h.hasResult = true
		case <-time.After(3 * time.Second):
		}
	}
	h.pty.restoreStdio()
	h.pty.Close()
	h.t.Fatalf(format, args...)
}

func hasWindowChange(records []windowChangeRecord, cols, rows int) bool {
	for _, record := range records {
		if record.cols == cols && record.rows == rows {
			return true
		}
	}
	return false
}

func TestInteractiveRejectsNonTTY(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})
	srv.setShellHandler(func(sh *testShell) {
		sh.write("shell must not start\r\n")
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	// A regular file is definitely not a terminal.
	notTTY, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatalf("create non-TTY stdin: %v", err)
	}
	if _, err := notTTY.WriteString("input\n"); err != nil {
		t.Fatalf("write non-TTY stdin: %v", err)
	}
	if _, err := notTTY.Seek(0, 0); err != nil {
		t.Fatalf("seek non-TTY stdin: %v", err)
	}
	oldStdin := os.Stdin
	os.Stdin = notTTY
	defer func() {
		os.Stdin = oldStdin
		_ = notTTY.Close()
	}()

	err = term.Interactive(context.Background())
	if err == nil {
		t.Fatal("Interactive succeeded with a non-TTY stdin")
	}
	if !errors.Is(err, console.ErrNotTerminal) {
		t.Errorf("errors.Is(err, console.ErrNotTerminal) = false; err = %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "tty") {
		t.Errorf("non-TTY error should clearly mention a TTY: %v", err)
	}
	// Rejection must happen before opening any remote session channel or shell.
	if got := srv.sessionCountValue(); got != 0 {
		t.Errorf("remote sessions opened = %d, want 0", got)
	}
	if got := srv.shellCountValue(); got != 0 {
		t.Errorf("remote shells started = %d, want 0", got)
	}

	// The terminal must remain usable after the rejected call.
	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute after non-TTY rejection: %v", err)
	}
	if string(res.Stdout) != "ok\n" {
		t.Errorf("Stdout = %q, want ok\\n", res.Stdout)
	}
}

func TestInteractiveAfterCloseReturnsErrClosed(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))
	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// No PTY is set up here: ErrClosed must win over the non-TTY check and no
	// remote session may be opened.
	err := term.Interactive(context.Background())
	if !errors.Is(err, ErrClosed) {
		t.Errorf("Interactive after Close = %v, want ErrClosed", err)
	}
	if got := srv.sessionCountValue(); got != 0 {
		t.Errorf("remote sessions opened = %d, want 0", got)
	}
}

func TestInteractiveRealPTY(t *testing.T) {
	const (
		initCols, initRows = 101, 37
		newCols, newRows   = 132, 43
	)

	shellDone := make(chan struct{})
	srv := newTestServer(t, acceptTokenCall(nil), nil)
	srv.setShellHandler(func(sh *testShell) {
		defer close(shellDone)
		sh.write("READY\r\n")
		readShellInput(sh)
	})

	h := newInteractiveHarness(t, srv, initCols, initRows)
	baseline, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot initial termios: %v", err)
	}

	h.start(context.Background())

	// Remote output must reach the local PTY master through the relay.
	h.wait("remote output on the local PTY", 5*time.Second, func() bool {
		return bytes.Contains(h.pty.outputBytes(), []byte("READY"))
	})
	h.wait("remote shell start", 3*time.Second, func() bool {
		return srv.shellCountValue() == 1 && len(srv.ptyRecordings()) == 1
	})

	ptyReqs := srv.ptyRecordings()
	if ptyReqs[0].term != "xterm-256color" {
		h.fail("PTY term = %q, want xterm-256color", ptyReqs[0].term)
	}
	if ptyReqs[0].cols != initCols || ptyReqs[0].rows != initRows {
		h.fail("PTY size = %dx%d, want %dx%d (cols x rows)",
			ptyReqs[0].cols, ptyReqs[0].rows, initCols, initRows)
	}
	// console.Relay also pushes the initial size via window-change.
	h.wait("initial window-change request", 3*time.Second, func() bool {
		return hasWindowChange(srv.windowChangeRecordings(), initCols, initRows)
	})

	// User input reaches the remote shell.
	if _, err := h.pty.master.Write([]byte("hello\r")); err != nil {
		h.fail("write input to PTY master: %v", err)
	}
	h.wait("user input reaching the remote shell", 3*time.Second, func() bool {
		return bytes.Contains(srv.shellInputBytes(), []byte("hello\r"))
	})

	// Ctrl+C must be relayed as a raw byte (raw mode disables local ISIG).
	if _, err := h.pty.master.Write([]byte{0x03}); err != nil {
		h.fail("write Ctrl+C to PTY master: %v", err)
	}
	h.wait("Ctrl+C byte reaching the remote shell", 3*time.Second, func() bool {
		return bytes.Contains(srv.shellInputBytes(), []byte{0x03})
	})

	// Resize: update the real PTY size and send SIGWINCH; the relay must call
	// Remote.Resize, which maps to WindowChange(rows, cols) on the server.
	if err := setTestPTYSize(h.pty.slave, newCols, newRows); err != nil {
		h.fail("resize local PTY: %v", err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		h.fail("send SIGWINCH: %v", err)
	}
	h.wait("window resize reaching the remote shell", 3*time.Second, func() bool {
		return hasWindowChange(srv.windowChangeRecordings(), newCols, newRows)
	})

	// Ctrl+] exits the relay and restores local terminal state.
	if _, err := h.pty.master.Write([]byte{0x1d}); err != nil {
		h.fail("write Ctrl+] to PTY master: %v", err)
	}
	interactiveErr := h.awaitExit("Interactive exit after Ctrl+]", 5*time.Second)
	if interactiveErr != nil {
		t.Fatalf("Interactive after Ctrl+] = %v, want nil", interactiveErr)
	}

	after, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot termios after Interactive: %v", err)
	}
	if !reflect.DeepEqual(baseline, after) {
		t.Errorf("local termios was not restored after Ctrl+]:\n before=%+v\n after=%+v", baseline, after)
	}

	select {
	case <-shellDone:
	case <-time.After(3 * time.Second):
		t.Error("remote shell channel did not close after Ctrl+]")
	}

	input := srv.shellInputBytes()
	if !bytes.Contains(input, []byte("hello\r")) {
		t.Errorf("remote shell did not receive user input; got %q", input)
	}
	if !bytes.Contains(input, []byte{0x03}) {
		t.Errorf("remote shell did not receive the Ctrl+C byte; got %q", input)
	}
	if bytes.Contains(input, []byte{0x1d}) {
		t.Errorf("Ctrl+] byte was forwarded to the remote shell; got %q", input)
	}
	if !bytes.Contains(h.pty.outputBytes(), []byte("READY")) {
		t.Errorf("local PTY output missing remote output; got %q", h.pty.outputBytes())
	}
}

func TestInteractiveRemoteCloseExits(t *testing.T) {
	shellDone := make(chan struct{})
	srv := newTestServer(t, acceptTokenCall(nil), nil)
	srv.setShellHandler(func(sh *testShell) {
		defer close(shellDone)
		sh.write("BYE\r\n")
		// Wait until the client has actually entered the interactive relay and
		// sent a byte, then close the remote shell channel.
		buf := make([]byte, 64)
		_, _ = sh.ch.Read(buf)
		_ = sh.ch.Close()
	})

	h := newInteractiveHarness(t, srv, 90, 30)
	baseline, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot initial termios: %v", err)
	}
	h.start(context.Background())

	h.wait("remote output on the local PTY", 5*time.Second, func() bool {
		return bytes.Contains(h.pty.outputBytes(), []byte("BYE"))
	})
	if _, err := h.pty.master.Write([]byte("x")); err != nil {
		h.fail("write input to PTY master: %v", err)
	}

	interactiveErr := h.awaitExit("Interactive exit after remote close", 5*time.Second)
	if interactiveErr != nil {
		t.Errorf("Interactive after remote channel close = %v, want nil", interactiveErr)
	}

	after, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot termios after Interactive: %v", err)
	}
	if !reflect.DeepEqual(baseline, after) {
		t.Errorf("local termios was not restored after remote close:\n before=%+v\n after=%+v", baseline, after)
	}
	select {
	case <-shellDone:
	case <-time.After(3 * time.Second):
		t.Error("remote shell handler did not finish after channel close")
	}
	if !bytes.Contains(h.pty.outputBytes(), []byte("BYE")) {
		t.Errorf("local PTY output missing remote output; got %q", h.pty.outputBytes())
	}
}

func TestInteractiveContextCancellation(t *testing.T) {
	shellDone := make(chan struct{})
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("exec-ok\n")
	})
	srv.setShellHandler(func(sh *testShell) {
		defer close(shellDone)
		sh.write("READY\r\n")
		readShellInput(sh)
	})

	h := newInteractiveHarness(t, srv, 80, 24)
	baseline, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot initial termios: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h.start(ctx)
	h.wait("remote output on the local PTY", 5*time.Second, func() bool {
		return bytes.Contains(h.pty.outputBytes(), []byte("READY"))
	})

	cancel()
	interactiveErr := h.awaitExit("Interactive exit after context cancellation", 5*time.Second)
	if interactiveErr == nil {
		t.Fatal("Interactive succeeded after context cancellation, want error")
	}
	if !errors.Is(interactiveErr, context.Canceled) {
		t.Errorf("errors.Is(err, context.Canceled) = false; err = %v", interactiveErr)
	}
	if !errors.Is(interactiveErr, ErrExec) {
		t.Errorf("errors.Is(err, ErrExec) = false; err = %v", interactiveErr)
	}
	if errors.Is(interactiveErr, ErrClosed) {
		t.Errorf("context cancellation misclassified as ErrClosed: %v", interactiveErr)
	}

	after, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot termios after cancellation: %v", err)
	}
	if !reflect.DeepEqual(baseline, after) {
		t.Errorf("local termios was not restored after cancellation:\n before=%+v\n after=%+v", baseline, after)
	}
	select {
	case <-shellDone:
	case <-time.After(3 * time.Second):
		t.Error("remote shell channel did not close after cancellation")
	}

	// Canceling an interactive session must not poison the SSH connection.
	res, err := h.term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute after canceled Interactive: %v", err)
	}
	if string(res.Stdout) != "exec-ok\n" {
		t.Errorf("Stdout = %q, want exec-ok\\n", res.Stdout)
	}
}

func TestInteractiveCloseUnblocksActiveRelay(t *testing.T) {
	shellDone := make(chan struct{})
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})
	srv.setShellHandler(func(sh *testShell) {
		defer close(shellDone)
		sh.write("READY\r\n")
		readShellInput(sh)
	})

	h := newInteractiveHarness(t, srv, 80, 24)
	baseline, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot initial termios: %v", err)
	}
	h.start(context.Background())
	h.wait("remote output on the local PTY", 5*time.Second, func() bool {
		return bytes.Contains(h.pty.outputBytes(), []byte("READY"))
	})

	// Close must unblock the active Interactive call rather than deadlock on
	// the operation mutex.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- h.term.Close()
	}()

	var closeErr error
	select {
	case closeErr = <-closeDone:
	case <-time.After(5 * time.Second):
		h.cancel()
		h.pty.restoreStdio()
		t.Fatal("terminal.Close did not return while Interactive was active")
	}
	if closeErr != nil {
		t.Errorf("terminal.Close: %v", closeErr)
	}

	interactiveErr := h.awaitExit("Interactive exit after terminal Close", 5*time.Second)
	if !errors.Is(interactiveErr, ErrClosed) {
		t.Errorf("Interactive error after terminal Close = %v, want ErrClosed", interactiveErr)
	}

	after, err := snapshotTermios(int(h.pty.slave.Fd()))
	if err != nil {
		t.Fatalf("snapshot termios after terminal Close: %v", err)
	}
	if !reflect.DeepEqual(baseline, after) {
		t.Errorf("local termios was not restored after terminal Close:\n before=%+v\n after=%+v", baseline, after)
	}
	select {
	case <-shellDone:
	case <-time.After(3 * time.Second):
		t.Error("remote shell channel did not close after terminal Close")
	}
	if _, err := h.term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second}); !errors.Is(err, ErrClosed) {
		t.Errorf("Execute after terminal Close error = %v, want ErrClosed", err)
	}
}

func TestInteractiveAndExecuteSerialize(t *testing.T) {
	shellDone := make(chan struct{})
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("exec-ok\n")
	})
	srv.setShellHandler(func(sh *testShell) {
		defer close(shellDone)
		sh.write("READY\r\n")
		readShellInput(sh)
	})

	h := newInteractiveHarness(t, srv, 80, 24)
	h.start(context.Background())
	h.wait("remote output on the local PTY", 5*time.Second, func() bool {
		return bytes.Contains(h.pty.outputBytes(), []byte("READY"))
	})

	type execOutcome struct {
		res transport.ExecResult
		err error
	}
	execDone := make(chan execOutcome, 1)
	go func() {
		res, err := h.term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 10 * time.Second})
		execDone <- execOutcome{res: res, err: err}
	}()

	// While Interactive is active, Execute must wait on the shared operation
	// mutex and must not open a remote exec channel.
	time.Sleep(150 * time.Millisecond)
	if got := srv.execCountValue(); got != 0 {
		h.fail("Execute ran concurrently with Interactive (remote exec count = %d)", got)
	}

	if _, err := h.pty.master.Write([]byte{0x1d}); err != nil {
		h.fail("write Ctrl+] to PTY master: %v", err)
	}
	interactiveErr := h.awaitExit("Interactive exit after Ctrl+]", 5*time.Second)
	if interactiveErr != nil {
		t.Fatalf("Interactive after Ctrl+] = %v, want nil", interactiveErr)
	}

	select {
	case outcome := <-execDone:
		if outcome.err != nil {
			t.Errorf("queued Execute error: %v", outcome.err)
		}
		if string(outcome.res.Stdout) != "exec-ok\n" {
			t.Errorf("queued Execute Stdout = %q, want exec-ok\\n", outcome.res.Stdout)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not run after Interactive ended")
	}
	if got := srv.execCountValue(); got != 1 {
		t.Errorf("remote exec count = %d, want 1", got)
	}
	select {
	case <-shellDone:
	case <-time.After(3 * time.Second):
		t.Error("remote shell channel did not close after Ctrl+]")
	}
}

func TestInteractiveSetupFailures(t *testing.T) {
	t.Run("pty request rejected", func(t *testing.T) {
		shellRan := make(chan struct{}, 1)
		srv := newTestServer(t, acceptTokenCall(nil), nil)
		srv.setRejectPTY(true)
		srv.setShellHandler(func(sh *testShell) {
			shellRan <- struct{}{}
		})

		h := newInteractiveHarness(t, srv, 80, 24)
		baseline, err := snapshotTermios(int(h.pty.slave.Fd()))
		if err != nil {
			t.Fatalf("snapshot initial termios: %v", err)
		}
		h.start(context.Background())

		interactiveErr := h.awaitExit("Interactive exit after pty rejection", 5*time.Second)
		if interactiveErr == nil {
			t.Fatal("Interactive succeeded when the server rejected pty-req")
		}
		if !errors.Is(interactiveErr, ErrExec) {
			t.Errorf("errors.Is(err, ErrExec) = false; err = %v", interactiveErr)
		}
		if got := srv.shellCountValue(); got != 0 {
			t.Errorf("remote shells started = %d, want 0", got)
		}
		select {
		case <-shellRan:
			t.Error("shell handler ran despite pty rejection")
		default:
		}
		after, err := snapshotTermios(int(h.pty.slave.Fd()))
		if err != nil {
			t.Fatalf("snapshot termios after pty rejection: %v", err)
		}
		if !reflect.DeepEqual(baseline, after) {
			t.Errorf("local termios changed despite pty failure:\n before=%+v\n after=%+v", baseline, after)
		}
	})

	t.Run("shell request rejected", func(t *testing.T) {
		shellRan := make(chan struct{}, 1)
		srv := newTestServer(t, acceptTokenCall(nil), nil)
		srv.setRejectShell(true)
		srv.setShellHandler(func(sh *testShell) {
			shellRan <- struct{}{}
		})

		h := newInteractiveHarness(t, srv, 80, 24)
		baseline, err := snapshotTermios(int(h.pty.slave.Fd()))
		if err != nil {
			t.Fatalf("snapshot initial termios: %v", err)
		}
		h.start(context.Background())

		interactiveErr := h.awaitExit("Interactive exit after shell rejection", 5*time.Second)
		if interactiveErr == nil {
			t.Fatal("Interactive succeeded when the server rejected shell")
		}
		if !errors.Is(interactiveErr, ErrExec) {
			t.Errorf("errors.Is(err, ErrExec) = false; err = %v", interactiveErr)
		}
		if got := srv.shellCountValue(); got != 0 {
			t.Errorf("remote shells started = %d, want 0", got)
		}
		select {
		case <-shellRan:
			t.Error("shell handler ran despite shell rejection")
		default:
		}
		after, err := snapshotTermios(int(h.pty.slave.Fd()))
		if err != nil {
			t.Fatalf("snapshot termios after shell rejection: %v", err)
		}
		if !reflect.DeepEqual(baseline, after) {
			t.Errorf("local termios changed despite shell failure:\n before=%+v\n after=%+v", baseline, after)
		}
	})
}
