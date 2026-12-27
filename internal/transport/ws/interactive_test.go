package ws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	xterm "golang.org/x/term"

	"github.com/GCS-ZHN/jms-cli/internal/console"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// readUntil reads from r until it has seen want (returning immediately) or
// until Read returns an error, whichever comes first. A timeout is a test
// failure; the reading goroutine stays blocked until the caller closes the
// stream in cleanup.
func readUntil(t *testing.T, r io.Reader, want string, timeout time.Duration) (string, error) {
	t.Helper()
	type result struct {
		data string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				ch <- result{b.String(), err}
				return
			}
			if strings.Contains(b.String(), want) {
				ch <- result{b.String(), nil}
				return
			}
		}
	}()
	select {
	case out := <-ch:
		return out.data, out.err
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %q from remote", want)
		return "", nil
	}
}

// readAllUntilError reads from r until Read returns an error (normally io.EOF
// or a connection-loss error) and returns everything read plus that error.
func readAllUntilError(t *testing.T, r io.Reader, timeout time.Duration) (string, error) {
	t.Helper()
	type result struct {
		data string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				ch <- result{b.String(), err}
				return
			}
		}
	}()
	select {
	case out := <-ch:
		return out.data, out.err
	case <-time.After(timeout):
		t.Fatal("timed out waiting for the remote stream to end")
		return "", nil
	}
}

func TestInteractiveRemoteReadWriteResizePingAndClose(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			switch data {
			case "ls\r":
				_ = sc.sendBinary([]byte("file1\r\nfile2\r\n"))
			case "echo hi\r":
				_ = sc.sendBinary([]byte("hi\r\n"))
			}
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())
	remote := &interactiveRemote{t: term}
	t.Cleanup(func() { _ = term.Close() })

	// Resize sends TERMINAL_RESIZE with data as a JSON string.
	if err := remote.Resize(120, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	eventually(t, "TERMINAL_RESIZE", func() bool {
		return len(srv.resizeSnapshot()) == 1
	})
	resize := srv.resizeSnapshot()[0]
	if resize.ID != "ws-session-uuid-1" || resize.Type != "TERMINAL_RESIZE" {
		t.Fatalf("resize frame = %+v", resize)
	}
	var size screenSize
	if err := json.Unmarshal([]byte(resize.Data), &size); err != nil {
		t.Fatalf("resize data is not a JSON string: %q (%v)", resize.Data, err)
	}
	if size.Cols != 120 || size.Rows != 40 {
		t.Fatalf("resize size = %+v, want 120x40", size)
	}
	// Resize is not terminal input.
	if got := len(srv.commandSnapshot()); got != 0 {
		t.Fatalf("TERMINAL_DATA frames after Resize = %d, want 0", got)
	}

	// Write converts raw input into a TERMINAL_DATA text frame.
	n, err := remote.Write([]byte("ls\r"))
	if err != nil || n != 3 {
		t.Fatalf("Write = (%d, %v), want (3, nil)", n, err)
	}
	eventually(t, "TERMINAL_DATA ls", func() bool {
		return len(srv.commandSnapshot()) == 1
	})
	cmd := srv.commandSnapshot()[0]
	if cmd.ID != "ws-session-uuid-1" || cmd.Type != "TERMINAL_DATA" || cmd.Data != "ls\r" {
		t.Fatalf("input frame = %+v, want id=ws-session-uuid-1 type=TERMINAL_DATA data=ls\\r", cmd)
	}

	// Binary terminal output is returned by Read.
	data, err := readUntil(t, remote, "file1\r\nfile2\r\n", 2*time.Second)
	if err != nil {
		t.Fatalf("Read after ls: %v", err)
	}
	if data != "file1\r\nfile2\r\n" {
		t.Fatalf("Read data = %q, want file1\\r\\nfile2\\r\\n", data)
	}

	// A server PING is answered with PONG carrying our session id, without
	// the relay needing to read anything.
	sc := srv.connSnapshot()[0]
	if err := sc.sendAppPing("server-app-ping-id"); err != nil {
		t.Fatalf("send app PING: %v", err)
	}
	eventually(t, "PONG for server PING", func() bool {
		pongs := srv.appPongSnapshot()
		return len(pongs) == 1 && pongs[0] == "ws-session-uuid-1"
	})

	// Remote.Close is idempotent, sends CLOSE once and ends Read with EOF.
	if err := remote.Close(); err != nil {
		t.Fatalf("first Remote.Close: %v", err)
	}
	if err := remote.Close(); err != nil {
		t.Fatalf("second Remote.Close: %v", err)
	}
	eventually(t, "application-level CLOSE", func() bool {
		return srv.closeCount() == 1
	})
	if _, err := remote.Read(make([]byte, 16)); !errors.Is(err, io.EOF) {
		t.Fatalf("Read after Remote.Close error = %v, want io.EOF", err)
	}
	if _, err := remote.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write after Remote.Close error = %v, want ErrClosed", err)
	}
	if err := remote.Resize(80, 24); !errors.Is(err, ErrClosed) {
		t.Fatalf("Resize after Remote.Close error = %v, want ErrClosed", err)
	}
	// A terminal ended by Remote.Close stays joined and idempotent.
	if err := term.Close(); err != nil {
		t.Fatalf("Terminal.Close: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("second Terminal.Close: %v", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestInteractiveRemoteWriteSplitsUTF8Safely(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			// Record only; no shell response is needed for input framing tests.
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())
	remote := &interactiveRemote{t: term}
	t.Cleanup(func() { _ = term.Close() })

	count := func() int { return len(srv.commandSnapshot()) }
	write := func(t *testing.T, b ...byte) {
		t.Helper()
		n, err := remote.Write(b)
		if err != nil || n != len(b) {
			t.Fatalf("Write(%x) = (%d, %v), want (%d, nil)", b, n, err, len(b))
		}
	}
	settled := func(t *testing.T, want int) {
		t.Helper()
		// 30ms is well above local WebSocket delivery time; if an incomplete
		// prefix were sent early the frame count would already have grown.
		time.Sleep(30 * time.Millisecond)
		if got := count(); got != want {
			t.Fatalf("TERMINAL_DATA frames = %d, want %d (incomplete UTF-8 prefix must be buffered)", got, want)
		}
	}

	// Three-byte character split 1 + 2.
	write(t, 0xE4)
	settled(t, 0)
	write(t, 0xB8, 0xAD)
	eventually(t, "three-byte character frame", func() bool { return count() == 1 })

	// Two-byte character split.
	write(t, 0xC3)
	settled(t, 1)
	write(t, 0xA9)
	eventually(t, "two-byte character frame", func() bool { return count() == 2 })

	// Four-byte emoji split across three writes.
	write(t, 0xF0, 0x9F)
	settled(t, 2)
	write(t, 0x98)
	settled(t, 2)
	write(t, 0x80)
	eventually(t, "four-byte character frame", func() bool { return count() == 3 })

	// Invalid bytes become U+FFFD; surrounding valid text is preserved.
	write(t, []byte("ab\xffcd")...)
	eventually(t, "invalid-byte frame", func() bool { return count() == 4 })

	// A held prefix that turns out invalid becomes one U+FFFD; the ASCII byte
	// after it is preserved (maximal-subpart replacement, not per-byte).
	write(t, 0xE4, 0xB8)
	settled(t, 4)
	write(t, 'A')
	eventually(t, "truncated-prefix frame", func() bool { return count() == 5 })

	// A trailing incomplete prefix at Close is discarded, not flushed.
	write(t, 0xF0, 0x9F)
	settled(t, 5)
	if err := remote.Close(); err != nil {
		t.Fatalf("Remote.Close: %v", err)
	}
	if got := count(); got != 5 {
		t.Fatalf("TERMINAL_DATA frames after Close = %d, want 5", got)
	}

	want := []string{"中", "é", "😀", "ab\uFFFDcd", "\uFFFDA"}
	got := make([]string, 0, len(srv.commandSnapshot()))
	for _, record := range srv.commandSnapshot() {
		if record.ID != "ws-session-uuid-1" || record.Type != "TERMINAL_DATA" {
			t.Fatalf("input frame = %+v", record)
		}
		got = append(got, record.Data)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TERMINAL_DATA payloads = %q, want %q", got, want)
	}
}

func TestInteractiveRemoteServerCloseMapsToEOF(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())
	remote := &interactiveRemote{t: term}
	t.Cleanup(func() { _ = term.Close() })

	sc := srv.connSnapshot()[0]
	if err := sc.sendBinary([]byte("bye\r\n")); err != nil {
		t.Fatalf("send binary: %v", err)
	}
	if err := sc.sendAppClose("ws-session-uuid-1"); err != nil {
		t.Fatalf("send app CLOSE: %v", err)
	}

	data, err := readAllUntilError(t, remote, 2*time.Second)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Read error = %v, want io.EOF for a server CLOSE", err)
	}
	if data != "bye\r\n" {
		t.Fatalf("Read data = %q, want bye\\r\\n (buffered data before EOF)", data)
	}
	// The client must not answer a server-initiated CLOSE with its own CLOSE.
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("client sent %d CLOSE messages after server CLOSE, want 0", got)
	}
	// Remote.Close is still idempotent on the already-ended stream.
	if err := remote.Close(); err != nil {
		t.Fatalf("Remote.Close after server CLOSE: %v", err)
	}
	if _, err := term.Execute(context.Background(), "echo x", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after server CLOSE error = %v, want ErrClosed", err)
	}
}

func TestInteractiveRemoteConnectionLossIsError(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())
	remote := &interactiveRemote{t: term}
	t.Cleanup(func() { _ = term.Close() })

	sc := srv.connSnapshot()[0]
	if err := sc.sendBinary([]byte("partial")); err != nil {
		t.Fatalf("send binary: %v", err)
	}
	sc.shutdown()

	data, err := readAllUntilError(t, remote, 2*time.Second)
	if err == nil {
		t.Fatal("Read ended without error after an abrupt connection loss")
	}
	if errors.Is(err, io.EOF) {
		t.Fatalf("Read error = io.EOF, want a connection-loss error: %v", err)
	}
	if !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("Read error = %v, want ErrConnectionLost", err)
	}
	if data != "partial" {
		t.Fatalf("Read data = %q, want partial (buffered before loss)", data)
	}
	if err := remote.Close(); err != nil {
		t.Fatalf("Remote.Close after loss: %v", err)
	}
	if _, err := term.Execute(context.Background(), "echo x", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after loss error = %v, want ErrClosed", err)
	}
}

func TestInteractiveRemoteCloseUnblocksRead(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())
	remote := &interactiveRemote{t: term}
	t.Cleanup(func() { _ = term.Close() })

	type result struct {
		data string
		err  error
	}
	readDone := make(chan result, 1)
	go func() {
		buf := make([]byte, 64)
		n, err := remote.Read(buf)
		readDone <- result{string(buf[:n]), err}
	}()
	// Let Read block on the empty queue.
	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	if err := remote.Close(); err != nil {
		t.Fatalf("Remote.Close: %v", err)
	}
	select {
	case out := <-readDone:
		if !errors.Is(out.err, io.EOF) {
			t.Fatalf("blocked Read returned error %v, want io.EOF after Close", out.err)
		}
		if out.data != "" {
			t.Fatalf("blocked Read returned data %q, want none", out.data)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Read unblocked %s after Close", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Read did not unblock after Remote.Close")
	}
	eventually(t, "CLOSE sent by Remote.Close", func() bool {
		return srv.closeCount() == 1
	})
}

func TestInteractiveNonTTYReturnsConsoleErrorAndKeepsTerminalUsable(t *testing.T) {
	if xterm.IsTerminal(int(os.Stdin.Fd())) {
		t.Skip("test stdin is a TTY; the non-TTY path cannot be exercised here")
	}
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	err := term.Interactive(context.Background())
	if !errors.Is(err, console.ErrNotTerminal) {
		t.Fatalf("Interactive on non-TTY stdin = %v, want console.ErrNotTerminal", err)
	}
	// The non-TTY check happens before touching the WebSocket: the terminal
	// stays usable and no CLOSE is sent.
	res, err := term.Execute(context.Background(), "echo still-open", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute after rejected Interactive: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("server received %d CLOSE messages, want 0", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestInteractiveCanceledContextLeavesTerminalUsable(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := term.Interactive(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Interactive with canceled context = %v, want context.Canceled", err)
	}
	// Nothing was relayed or closed: the terminal remains usable.
	if _, err := term.Execute(context.Background(), "echo usable", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute after canceled Interactive: %v", err)
	}
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("server received %d CLOSE messages, want 0", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestInputDecoderDirect(t *testing.T) {
	var d inputDecoder
	if got := d.decode([]byte{0xE4}); got != "" {
		t.Fatalf("partial prefix decoded to %q, want empty", got)
	}
	if len(d.pending) != 1 {
		t.Fatalf("pending = %x, want one byte buffered", d.pending)
	}
	if got := d.decode([]byte{0xB8, 0xAD, 'x'}); got != "中x" {
		t.Fatalf("completed decode = %q, want 中x", got)
	}
	if len(d.pending) != 0 {
		t.Fatalf("pending = %x, want empty", d.pending)
	}
	if got := d.decode([]byte{0xFF, 0xC3}); got != "\uFFFD" {
		t.Fatalf("invalid + partial decode = %q, want U+FFFD only", got)
	}
	if got := d.decode([]byte{0xA9}); got != "é" {
		t.Fatalf("completed two-byte decode = %q, want é", got)
	}
}
