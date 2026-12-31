//go:build windows

package console

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// windowsTestRemote is an in-memory Remote for tests that never reach a real
// console. Close must unblock Read so Relay can finish its shutdown path.
type windowsTestRemote struct {
	closed    chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	writes    [][]byte
}

func newWindowsTestRemote() *windowsTestRemote {
	return &windowsTestRemote{closed: make(chan struct{})}
}

func (r *windowsTestRemote) Read([]byte) (int, error) {
	<-r.closed
	return 0, io.EOF
}

func (r *windowsTestRemote) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (r *windowsTestRemote) Resize(int, int) error { return nil }

func (r *windowsTestRemote) Close() error {
	r.closeOnce.Do(func() { close(r.closed) })
	return nil
}

func (r *windowsTestRemote) isClosed() bool {
	select {
	case <-r.closed:
		return true
	default:
		return false
	}
}

// TestConsoleInputRecordLayout guards the hand-written INPUT_RECORD layout
// against the Windows SDK definition: 2-byte event type, 2-byte padding and a
// 16-byte union starting at offset 4, with KEY_EVENT_RECORD fields at the
// offsets ReadConsoleInputW fills.
func TestConsoleInputRecordLayout(t *testing.T) {
	if got := unsafe.Sizeof(consoleInputRecord{}); got != 20 {
		t.Fatalf("sizeof(INPUT_RECORD) = %d, want 20", got)
	}
	if got := unsafe.Sizeof(keyEventRecord{}); got != 16 {
		t.Fatalf("sizeof(KEY_EVENT_RECORD) = %d, want 16", got)
	}
	var record consoleInputRecord
	if got := unsafe.Offsetof(record.EventType); got != 0 {
		t.Errorf("EventType offset = %d, want 0", got)
	}
	if got := unsafe.Offsetof(record.KeyEvent); got != 4 {
		t.Errorf("event union offset = %d, want 4", got)
	}
	// unsafe.Offsetof on a nested selector reports the field offset within its
	// immediate struct, so check the KEY_EVENT_RECORD field offsets separately
	// from the union's 4-byte offset in INPUT_RECORD.
	if got := unsafe.Offsetof(record.KeyEvent.KeyDown); got != 0 {
		t.Errorf("KeyDown offset = %d, want 0", got)
	}
	if got := unsafe.Offsetof(record.KeyEvent.RepeatCount); got != 4 {
		t.Errorf("RepeatCount offset = %d, want 4", got)
	}
	if got := unsafe.Offsetof(record.KeyEvent.VirtualKeyCode); got != 6 {
		t.Errorf("VirtualKeyCode offset = %d, want 6", got)
	}
	if got := unsafe.Offsetof(record.KeyEvent.UnicodeChar); got != 10 {
		t.Errorf("UnicodeChar offset = %d, want 10", got)
	}
	if got := unsafe.Offsetof(record.KeyEvent.ControlKeyState); got != 12 {
		t.Errorf("ControlKeyState offset = %d, want 12", got)
	}
}

func TestReadConsoleInputRejectsNonConsoleHandle(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	done := make(chan error, 1)
	go func() {
		records := make([]consoleInputRecord, 1)
		_, err := readConsoleInput(windows.Handle(readEnd.Fd()), records)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ReadConsoleInputW on a pipe handle succeeded, want an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadConsoleInputW on a pipe handle blocked")
	}
}

func TestConsoleSizeRejectsNonConsoleHandle(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	if _, _, ok := consoleSize(windows.Handle(writeEnd.Fd())); ok {
		t.Fatal("consoleSize on a pipe handle succeeded, want not ok")
	}
}

func TestSaveConsoleStateRejectsNonConsole(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	if _, err := saveConsoleState(windows.Handle(readEnd.Fd()), windows.Handle(writeEnd.Fd())); err == nil {
		t.Fatal("saveConsoleState on pipe handles succeeded, want an error")
	}
}

func TestCheckInteractiveRejectsRedirectedStdin(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()

	err = checkInteractive(readEnd, os.Stdout)
	if !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("checkInteractive(pipe, stdout) = %v, want ErrNotTerminal", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "console") {
		t.Errorf("redirected stdin error should mention a console: %v", err)
	}
	if err := checkInteractive(nil, os.Stdout); !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("checkInteractive(nil, stdout) = %v, want ErrNotTerminal", err)
	}
}

func TestCheckInteractiveRequiresConsoleStdout(t *testing.T) {
	if !isConsole(os.Stdin) {
		t.Skip("test stdin is not a real console; redirected stdout cannot be isolated")
	}
	var buf bytes.Buffer
	err := checkInteractive(os.Stdin, &buf)
	if !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("checkInteractive(console stdin, buffer) = %v, want ErrNotTerminal", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "stdout") {
		t.Errorf("redirected stdout error should mention stdout: %v", err)
	}
	file, err := os.CreateTemp(t.TempDir(), "redirected-stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := checkInteractive(os.Stdin, file); !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("checkInteractive(console stdin, redirected file) = %v, want ErrNotTerminal", err)
	}
}

func TestRelayRejectsNonConsoleAndClosesRemote(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	remote := newWindowsTestRemote()

	err = Relay(context.Background(), remote, Options{In: readEnd, Out: writeEnd})
	if !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("Relay on pipes = %v, want ErrNotTerminal", err)
	}
	if !remote.isClosed() {
		t.Fatal("Relay did not close the remote on a non-console rejection")
	}
}

func TestRelayRejectsNonConsoleStdoutAndClosesRemote(t *testing.T) {
	if !isConsole(os.Stdin) {
		t.Skip("test stdin is not a real console")
	}
	out, err := os.CreateTemp(t.TempDir(), "redirected-stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	remote := newWindowsTestRemote()

	err = Relay(context.Background(), remote, Options{In: os.Stdin, Out: out})
	if !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("Relay with redirected stdout = %v, want ErrNotTerminal", err)
	}
	if !remote.isClosed() {
		t.Fatal("Relay did not close the remote when stdout was redirected")
	}
}

func TestRelayCanceledContextClosesRemote(t *testing.T) {
	if !isConsole(os.Stdin) || !isConsole(os.Stdout) {
		t.Skip("test process has no real console on stdin and stdout")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	remote := newWindowsTestRemote()
	if err := Relay(ctx, remote, Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Relay with canceled context = %v, want context.Canceled", err)
	}
	if !remote.isClosed() {
		t.Fatal("Relay did not close the remote on pre-canceled context")
	}
}

// TestRelayRealConsoleCtrlBracket would require simulating console input
// events; it is intentionally left to the manual Windows acceptance checklist
// (WIN-24..WIN-34). The test below only ensures the mode/state helpers exist
// on the Windows build and exercise the save/restore round trip when the test
// runner happens to own a console.
func TestConsoleStateRoundTrip(t *testing.T) {
	if !isConsole(os.Stdin) || !isConsole(os.Stdout) {
		t.Skip("test process has no real console on stdin and stdout")
	}
	state, err := saveConsoleState(windows.Handle(os.Stdin.Fd()), windows.Handle(os.Stdout.Fd()))
	if err != nil {
		t.Fatalf("saveConsoleState: %v", err)
	}
	restored := false
	t.Cleanup(func() {
		if !restored {
			if errs := state.restore(); len(errs) != 0 {
				t.Logf("cleanup after failed test could not restore console state: %v", errs)
			}
		}
	})
	if err := state.apply(); err != nil {
		t.Fatalf("apply console state: %v", err)
	}
	if errs := state.restore(); len(errs) != 0 {
		t.Fatalf("restore console state: %v", errs)
	}
	restored = true
	roundTrip, err := saveConsoleState(windows.Handle(os.Stdin.Fd()), windows.Handle(os.Stdout.Fd()))
	if err != nil {
		t.Fatalf("saveConsoleState after restore: %v", err)
	}
	if roundTrip.inMode != state.inMode || roundTrip.outMode != state.outMode {
		t.Fatalf("console state after restore = %+v, want original %+v", roundTrip, state)
	}
}
