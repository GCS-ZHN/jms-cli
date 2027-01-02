//go:build linux || darwin

package console

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/term"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// relayRemote is an in-memory backend adapter for testing the real local PTY
// relay; it is not a substitute for backend protocol tests.
type relayRemote struct {
	out      chan []byte
	in       chan []byte
	sizes    chan [2]int
	ready    chan struct{}
	closed   chan struct{}
	closeOne sync.Once
	pending  []byte
}

type guardedRelayRemote struct {
	*relayRemote
	suppress atomic.Bool
}

func (r *guardedRelayRemote) SuppressExitByte() bool {
	return r.suppress.Load()
}

func newRelayRemote() *relayRemote {
	return &relayRemote{
		out:    make(chan []byte, 8),
		in:     make(chan []byte, 8),
		sizes:  make(chan [2]int, 8),
		ready:  make(chan struct{}),
		closed: make(chan struct{}),
	}
}

func (r *relayRemote) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		select {
		case data := <-r.out:
			r.pending = data
		case <-r.closed:
			select {
			case data := <-r.out:
				r.pending = data
			default:
				return 0, io.EOF
			}
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *relayRemote) Write(p []byte) (int, error) {
	chunk := append([]byte(nil), p...)
	select {
	case r.in <- chunk:
		return len(p), nil
	case <-r.closed:
		return 0, io.ErrClosedPipe
	}
}

func (r *relayRemote) Resize(cols, rows int) error {
	select {
	case r.sizes <- [2]int{cols, rows}:
	default:
	}
	select {
	case <-r.ready:
	default:
		close(r.ready)
	}
	return nil
}

func (r *relayRemote) Close() error {
	r.closeOne.Do(func() { close(r.closed) })
	return nil
}

func awaitRelayReady(t *testing.T, r *relayRemote) [2]int {
	t.Helper()
	select {
	case <-r.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not enter raw mode / send initial resize")
	}
	select {
	case size := <-r.sizes:
		return size
	case <-time.After(time.Second):
		t.Fatal("relay did not call Remote.Resize")
		return [2]int{}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func relayResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(4 * time.Second):
		t.Fatal("relay did not return")
		return nil
	}
}

func startRelay(t *testing.T, ctx context.Context, r *relayRemote, out io.Writer) (*term.State, *os.File, *os.File, <-chan error) {
	t.Helper()
	master, slave, err := openPTY()
	if err != nil {
		t.Skipf("real PTY unavailable on this host: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = slave.Close()
	})
	// Capture the baseline before Relay can enter raw mode: the relay goroutine
	// and the test body run concurrently.
	before, err := term.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- Relay(ctx, r, Options{In: slave, Out: out})
	}()
	return before, master, slave, done
}

func TestRelayInputOutputCtrlCAndRestore(t *testing.T) {
	master, slave, err := openPTY()
	if err != nil {
		t.Skipf("real PTY unavailable: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	if err := setPTYSize(slave, 101, 37); err != nil {
		t.Fatal(err)
	}
	before, err := term.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	r := newRelayRemote()
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- Relay(context.Background(), r, Options{In: slave, Out: out}) }()
	if got := awaitRelayReady(t, r); got != [2]int{101, 37} {
		t.Fatalf("initial size = %v, want [101 37]", got)
	}
	if _, err := master.Write([]byte("abc\x03")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-r.in:
		if string(got) != "abc\x03" {
			t.Fatalf("remote input = %q, want raw abc + Ctrl+C", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("input never reached remote")
	}
	r.out <- []byte("hello-from-remote")
	waitFor(t, "remote output", func() bool { return strings.Contains(out.String(), "hello-from-remote") })

	// Ctrl+] is the local disconnect byte and must not reach the remote.
	if _, err := master.Write([]byte("xy\x1dzz")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-r.in:
		if string(got) != "xy" {
			t.Fatalf("prefix before Ctrl+] = %q, want %q", got, "xy")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prefix before Ctrl+] never reached remote")
	}
	if err := relayResult(t, done); err != nil {
		t.Fatalf("relay result = %v", err)
	}
	after, err := term.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("terminal state was not restored after Ctrl+]")
	}
}

func TestRelayDefersExitByteWhileGuarded(t *testing.T) {
	master, slave, err := openPTY()
	if err != nil {
		t.Skipf("real PTY unavailable on this host: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = slave.Close()
	})
	base := newRelayRemote()
	remote := &guardedRelayRemote{relayRemote: base}
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- Relay(context.Background(), remote, Options{In: slave, Out: out}) }()
	awaitRelayReady(t, base)

	remote.suppress.Store(true)
	if _, err := master.Write([]byte("a\x1db")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-base.in:
		if string(got) != "a" {
			t.Fatalf("guarded input = %q, want only the prefix before Ctrl+]", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("guarded input never reached remote")
	}
	select {
	case got := <-base.in:
		t.Fatalf("unexpected input after deferred Ctrl+]: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case err := <-done:
		t.Fatalf("relay exited before the guard cleared: %v", err)
	default:
	}

	// Repeated Ctrl+] presses while exit is pending are coalesced into the
	// same request. The exit byte and its suffix still do not reach the remote.
	if _, err := master.Write([]byte("b\x1dignored")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-base.in:
		if string(got) != "b" {
			t.Fatalf("repeated guarded input = %q, want only the prefix before Ctrl+]", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prefix before repeated Ctrl+] never reached remote")
	}
	select {
	case got := <-base.in:
		t.Fatalf("unexpected input after repeated Ctrl+]: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case err := <-done:
		t.Fatalf("relay exited after repeated Ctrl+] before the guard cleared: %v", err)
	default:
	}

	// Other input remains usable while waiting, so Ctrl+C can still cancel an
	// in-progress transfer.
	if _, err := master.Write([]byte("c\x03")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-base.in:
		if string(got) != "c\x03" {
			t.Fatalf("pending-exit input = %q, want Ctrl+C", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Ctrl+C did not reach remote while exit was pending")
	}
	remote.suppress.Store(false)
	if err := relayResult(t, done); err != nil {
		t.Fatalf("relay result = %v", err)
	}
}

func TestRelayRemoteCloseAndContextCancel(t *testing.T) {
	t.Run("remote_close", func(t *testing.T) {
		r := newRelayRemote()
		_, _, _, done := startRelay(t, context.Background(), r, &lockedBuffer{})
		awaitRelayReady(t, r)
		_ = r.Close()
		if err := relayResult(t, done); err != nil {
			t.Fatalf("normal remote close returned error: %v", err)
		}
	})
	t.Run("context_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		r := newRelayRemote()
		before, _, slave, done := startRelay(t, ctx, r, &lockedBuffer{})
		awaitRelayReady(t, r)
		cancel()
		if err := relayResult(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("relay result = %v, want context.Canceled", err)
		}
		after, err := term.GetState(int(slave.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatal("terminal state was not restored after cancellation")
		}
	})
}

func TestRelayResizeSignal(t *testing.T) {
	master, slave, err := openPTY()
	if err != nil {
		t.Skipf("real PTY unavailable: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	r := newRelayRemote()
	done := make(chan error, 1)
	go func() { done <- Relay(context.Background(), r, Options{In: slave, Out: &lockedBuffer{}}) }()
	awaitRelayReady(t, r)
	if err := setPTYSize(slave, 120, 40); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	select {
	case size := <-r.sizes:
		if size != [2]int{120, 40} {
			t.Fatalf("resized = %v, want [120 40]", size)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SIGWINCH was not relayed as a resize")
	}
	_ = master.Close()
	if err := relayResult(t, done); err != nil {
		t.Fatalf("relay after master close = %v", err)
	}
}

func TestRelayRejectsNonTTY(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	r := newRelayRemote()
	err = Relay(context.Background(), r, Options{In: readEnd, Out: &lockedBuffer{}})
	if !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("relay on pipe = %v, want ErrNotTerminal", err)
	}
}
