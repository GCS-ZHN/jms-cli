//go:build darwin || linux

package ws

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	xterm "golang.org/x/term"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// swapStdioForRelay points os.Stdin at a real PTY slave and os.Stdout at a
// temporary file so the public Interactive method (which uses console.Relay's
// default streams) can be exercised end to end without touching the test
// process's real terminal. The originals are restored on cleanup.
func swapStdioForRelay(t *testing.T, slave *os.File) *os.File {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "relay-out-*")
	if err != nil {
		t.Fatalf("create relay output file: %v", err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = slave, out
	t.Cleanup(func() {
		os.Stdin, os.Stdout = oldIn, oldOut
		_ = out.Close()
	})
	return out
}

// relayOutput returns everything written to the temporary stdout file so far.
func relayOutput(out *os.File) string {
	data, err := os.ReadFile(out.Name())
	if err != nil {
		return ""
	}
	return string(data)
}

// startInteractive runs term.Interactive with a cancellable context and
// returns completion channels. Callers must wait for done in cleanup.
func startInteractive(ctx context.Context, term *terminal) (done <-chan struct{}, errCh <-chan error, cancel context.CancelFunc) {
	ctx, cancel = context.WithCancel(ctx)
	d := make(chan struct{})
	e := make(chan error, 1)
	go func() {
		defer close(d)
		e <- term.Interactive(ctx)
	}()
	return d, e, cancel
}

// waitRelay waits for Interactive to return and reports its error.
func waitRelay(t *testing.T, done <-chan struct{}, errCh <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case <-done:
		return <-errCh
	case <-time.After(timeout):
		t.Fatal("Interactive did not return in time")
		return nil
	}
}

func TestInteractiveWithRealPTYEndToEnd(t *testing.T) {
	master, slave, err := openTestPTY()
	if err != nil {
		t.Skipf("real PTY unavailable in this environment: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = slave.Close()
	})

	commandSeen := make(chan string, 1)
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			if strings.Contains(data, "hello") {
				_ = sc.sendBinary([]byte("world-from-remote\r\n"))
				select {
				case commandSeen <- data:
				default:
				}
			}
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())
	t.Cleanup(func() { _ = term.Close() })

	beforeState, err := xterm.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("capture initial PTY termios: %v", err)
	}
	out := swapStdioForRelay(t, slave)

	done, errCh, cancel := startInteractive(context.Background(), term)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})

	// Relay enters raw mode, starts the output copier and sends the initial
	// local terminal size through console.Remote.Resize.
	eventually(t, "initial TERMINAL_RESIZE from console.Relay", func() bool {
		return len(srv.resizeSnapshot()) >= 1
	})
	resize := srv.resizeSnapshot()[0]
	if resize.ID != "ws-session-uuid-1" || resize.Type != "TERMINAL_RESIZE" {
		t.Fatalf("resize frame = %+v", resize)
	}
	var size screenSize
	if err := json.Unmarshal([]byte(resize.Data), &size); err != nil {
		t.Fatalf("resize data is not a JSON string: %q (%v)", resize.Data, err)
	}
	if size.Cols <= 0 || size.Rows <= 0 {
		t.Fatalf("resize size = %+v, want positive columns and rows", size)
	}

	// Bytes typed on the local PTY reach the remote shell as TERMINAL_DATA.
	if _, err := master.Write([]byte("echo hello\r")); err != nil {
		t.Fatalf("write to PTY master: %v", err)
	}
	select {
	case data := <-commandSeen:
		if data != "echo hello\r" {
			t.Fatalf("remote input = %q, want %q", data, "echo hello\r")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("typed PTY input did not reach the remote WebSocket")
	}

	// Remote binary output is copied to the local terminal (temporary stdout).
	waitFor(t, 3*time.Second, "remote output written to local stdout", func() bool {
		return strings.Contains(relayOutput(out), "world-from-remote\r\n")
	})

	// PING/PONG keeps working while the relay is active.
	sc := srv.connSnapshot()[0]
	if err := sc.sendAppPing("relay-ping"); err != nil {
		t.Fatalf("send app PING: %v", err)
	}
	eventually(t, "PONG during the relay", func() bool {
		pongs := srv.appPongSnapshot()
		return len(pongs) >= 1 && pongs[0] == "ws-session-uuid-1"
	})

	// Ctrl+] is handled by console.Relay: Interactive returns nil, a CLOSE is
	// sent, the terminal is unusable afterwards and termios is restored.
	if _, err := master.Write([]byte{0x1d}); err != nil {
		t.Fatalf("write Ctrl+] to PTY master: %v", err)
	}
	if err := waitRelay(t, done, errCh, 3*time.Second); err != nil {
		t.Fatalf("Interactive after Ctrl+] = %v, want nil", err)
	}
	eventually(t, "CLOSE sent when the relay ends", func() bool {
		return srv.closeCount() == 1
	})
	if _, err := term.Execute(context.Background(), "echo after", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after an interactive session = %v, want ErrClosed", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("Terminal.Close: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("second Terminal.Close: %v", err)
	}
	afterState, err := xterm.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("capture final PTY termios: %v", err)
	}
	if !reflect.DeepEqual(beforeState, afterState) {
		t.Fatal("local PTY termios was not restored after Interactive returned")
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestInteractiveWithRealPTYEndsOnRemoteClose(t *testing.T) {
	master, slave, err := openTestPTY()
	if err != nil {
		t.Skipf("real PTY unavailable in this environment: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = slave.Close()
	})

	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())
	t.Cleanup(func() { _ = term.Close() })

	beforeState, err := xterm.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("capture initial PTY termios: %v", err)
	}
	out := swapStdioForRelay(t, slave)

	done, errCh, cancel := startInteractive(context.Background(), term)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})

	eventually(t, "initial TERMINAL_RESIZE", func() bool {
		return len(srv.resizeSnapshot()) >= 1
	})

	// The server writes some output and then ends the session with CLOSE.
	sc := srv.connSnapshot()[0]
	if err := sc.sendBinary([]byte("closing-soon\r\n")); err != nil {
		t.Fatalf("send binary: %v", err)
	}
	if err := sc.sendAppClose("ws-session-uuid-1"); err != nil {
		t.Fatalf("send app CLOSE: %v", err)
	}
	if err := waitRelay(t, done, errCh, 3*time.Second); err != nil {
		t.Fatalf("Interactive after remote CLOSE = %v, want nil", err)
	}
	waitFor(t, 2*time.Second, "remote output before CLOSE", func() bool {
		return strings.Contains(relayOutput(out), "closing-soon\r\n")
	})
	if _, err := term.Execute(context.Background(), "echo after", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after remote CLOSE = %v, want ErrClosed", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("Terminal.Close: %v", err)
	}
	afterState, err := xterm.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("capture final PTY termios: %v", err)
	}
	if !reflect.DeepEqual(beforeState, afterState) {
		t.Fatal("local PTY termios was not restored after remote CLOSE")
	}
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("client sent %d CLOSE messages after a server CLOSE, want 0", got)
	}
}

func TestInteractiveWithRealPTYCancelReturnsContextError(t *testing.T) {
	master, slave, err := openTestPTY()
	if err != nil {
		t.Skipf("real PTY unavailable in this environment: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = slave.Close()
	})

	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())
	t.Cleanup(func() { _ = term.Close() })

	beforeState, err := xterm.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("capture initial PTY termios: %v", err)
	}
	swapStdioForRelay(t, slave)

	done, errCh, cancel := startInteractive(context.Background(), term)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})

	eventually(t, "initial TERMINAL_RESIZE", func() bool {
		return len(srv.resizeSnapshot()) >= 1
	})

	start := time.Now()
	cancel()
	if err := waitRelay(t, done, errCh, 3*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("Interactive after cancellation = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Interactive took %s to return after cancellation", elapsed)
	}
	if _, err := term.Execute(context.Background(), "echo after", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after canceled Interactive = %v, want ErrClosed", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("Terminal.Close: %v", err)
	}
	eventually(t, "CLOSE sent on cancellation teardown", func() bool {
		return srv.closeCount() == 1
	})
	afterState, err := xterm.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatalf("capture final PTY termios: %v", err)
	}
	if !reflect.DeepEqual(beforeState, afterState) {
		t.Fatal("local PTY termios was not restored after cancellation")
	}
}
