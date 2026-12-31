//go:build linux || darwin

package rpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// TestParseByteSizeAndStdinWindow verifies human-readable size parsing and the
// configured stdin-window bounds.
func TestParseByteSizeAndStdinWindow(t *testing.T) {
	valid := []struct {
		in   string
		want int
	}{
		{"32768", 32768},
		{"32KiB", 32 << 10},
		{"32KB", 32 << 10},
		{"512KiB", 512 << 10},
		{"1MiB", 1 << 20},
		{"1mib", 1 << 20},
		{"2M", 2 << 20},
		{"4MiB", 4 << 20},
		{"64MiB", 64 << 20},
		{" 1 MiB ", 1 << 20},
	}
	for _, tc := range valid {
		got, err := ParseStdinWindow(tc.in)
		if err != nil {
			t.Errorf("ParseStdinWindow(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseStdinWindow(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
	invalid := []string{"", "0", "1", "31KiB", "65MiB", "1GiB", "-1", "+1", "1.5MiB", "abc", "1XiB", "1MiBB"}
	for _, in := range invalid {
		if _, err := ParseStdinWindow(in); err == nil {
			t.Errorf("ParseStdinWindow(%q) accepted invalid value", in)
		}
	}
}

// TestServerStdinWindowNegotiation verifies the handler advertises its
// configured window and rejects out-of-range configuration.
func TestServerStdinWindowNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config int
		want   int
	}{
		{name: "default", config: 0, want: DefaultStdinWindow},
		{name: "configured", config: 2 << 20, want: 2 << 20},
		{name: "minimum", config: MinStdinWindow, want: MinStdinWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRawPair(t, func(cfg *ServerConfig) { cfg.StdinWindow = tc.config })
			if err := p.clientConn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("set deadline: %v", err)
			}
			login := false
			writeHello(t, p.clientConn, helloPayload(t, helloMetadata{
				Protocol:         ProtocolVersion,
				Token:            testToken,
				Op:               OpStdio,
				Command:          "cat",
				LoginShell:       &login,
				StdinFlowControl: true,
			}))
			r := NewFrameReader(p.clientConn)
			typ, payload, err := r.ReadFrame()
			if err != nil {
				t.Fatalf("read ACK: %v", err)
			}
			if typ != FrameAck {
				t.Fatalf("frame type = %s, want ack", frameTypeName(typ))
			}
			var ack ackMetadata
			if err := decodeJSONObject(payload, &ack); err != nil {
				t.Fatalf("decode ACK: %v", err)
			}
			if ack.StdinWindow != tc.want {
				t.Fatalf("ACK stdin_window = %d, want %d", ack.StdinWindow, tc.want)
			}
		})
	}
	for _, bad := range []int{MinStdinWindow - 1, MaxStdinWindow + 1, -1} {
		cfg := ServerConfig{
			Token:            testToken,
			Build:            testBuild,
			Shell:            "/bin/sh",
			TerminateGrace:   500 * time.Millisecond,
			HandshakeTimeout: 2 * time.Second,
			StdinWindow:      bad,
		}
		if _, err := NewHandler(cfg); err == nil {
			t.Errorf("NewHandler accepted stdin window %d", bad)
		}
	}
}

// TestStdinQueueByteBoundedAndWraps verifies the helper's byte-bounded ring
// queue across wraparound, the byte limit, and the half-close marker.
func TestStdinQueueByteBoundedAndWraps(t *testing.T) {
	q := newStdinQueue(8)
	if !q.push([]byte("abcdefg")) {
		t.Fatal("queue rejected data within its byte limit")
	}
	buf := make([]byte, 3)
	n, eof, ok := q.take(buf)
	if !ok || eof || string(buf[:n]) != "abc" {
		t.Fatalf("first take = (%d, %v, %v, %q), want abc", n, eof, ok, buf[:n])
	}
	if !q.push([]byte("hij")) {
		t.Fatal("queue rejected wrapped data within its byte limit")
	}
	if !q.push([]byte("k")) {
		t.Fatal("queue rejected data exactly at its byte limit")
	}
	if q.push([]byte("l")) {
		t.Fatal("queue accepted data beyond its byte limit")
	}
	q.pushEOF()
	if !q.halfClosed() {
		t.Fatal("queue did not record half-close")
	}
	var got []byte
	for {
		n, eof, ok := q.take(buf)
		if !ok {
			t.Fatal("queue reported empty before EOF")
		}
		if eof {
			break
		}
		got = append(got, buf[:n]...)
	}
	if string(got) != "defghijk" {
		t.Fatalf("queue data = %q, want defghijk", got)
	}
}

// TestStdioWriteAfterCloseWriteRejected verifies that a half-closed stdin
// cannot accept more data, while CloseWrite remains idempotent.
func TestStdioWriteAfterCloseWriteRejected(t *testing.T) {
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

	if _, err := sess.Write([]byte("before")); err != nil {
		t.Fatalf("Write before half-close: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if _, err := sess.Write([]byte("after")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Write after CloseWrite error = %v, want ErrSessionClosed", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("second CloseWrite: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := sess.Wait(waitCtx)
	if err != nil || status.Code != 0 {
		t.Fatalf("Wait = %+v, %v; want code 0", status, err)
	}
	data, rerr := out.WaitDone(t, 5*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "before" {
		t.Fatalf("stdout = (%q, %v), want (before, io.EOF)", data, rerr)
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

// TestStdioCloseWriteWaitsForBlockedWrite verifies that CloseWrite is ordered
// after an in-flight credit-blocked Write, so EOF never overtakes data.
func TestStdioCloseWriteWaitsForBlockedWrite(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    "sleep 1; cat >/dev/null; printf done",
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	errOut := collect(sess.Stderr())

	payload := make([]byte, 2<<20)
	writeErr := make(chan error, 1)
	go func() {
		_, werr := sess.Write(payload)
		writeErr <- werr
	}()
	time.Sleep(150 * time.Millisecond)
	closeErr := make(chan error, 1)
	go func() { closeErr <- sess.CloseWrite() }()

	select {
	case err := <-writeErr:
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Write did not complete after the consumer started")
	}
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CloseWrite did not complete after Write")
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := sess.Wait(waitCtx)
	if err != nil || status.Code != 0 {
		t.Fatalf("Wait = %+v, %v; want code 0", status, err)
	}
	data, rerr := out.WaitDone(t, 5*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "done" {
		t.Fatalf("stdout = (%q, %v), want (done, io.EOF)", data, rerr)
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

// TestStdioRemoteClosesStdinWakesWrite verifies that a remote command closing
// its stdin wakes a client blocked on backpressure instead of hanging until
// process exit, while still delivering the process's remaining output.
func TestStdioRemoteClosesStdinWakesWrite(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	sess, err := p.client.OpenStdio(context.Background(), StdioRequest{
		Command:    "exec 0<&-; sleep 1; printf done",
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	errOut := collect(sess.Stderr())

	payload := make([]byte, 3<<20)
	writeErr := make(chan error, 1)
	go func() {
		_, werr := sess.Write(payload)
		writeErr <- werr
	}()
	select {
	case err := <-writeErr:
		if !errors.Is(err, ErrStdinClosed) {
			t.Fatalf("Write error = %v, want ErrStdinClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not fail after the remote closed stdin")
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := sess.Wait(waitCtx)
	if err != nil || status.Code != 0 {
		t.Fatalf("Wait = %+v, %v; want code 0", status, err)
	}
	data, rerr := out.WaitDone(t, 5*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "done" {
		t.Fatalf("stdout = (%q, %v), want (done, io.EOF)", data, rerr)
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

// TestServerLegacyClientNoStdinWindow verifies that a client that does not opt
// into stdin flow control receives an ACK without a window and no
// STDIN_WINDOW/STDIN_CLOSED frames on the wire.
func TestServerLegacyClientNoStdinWindow(t *testing.T) {
	p := newRawPair(t, nil)
	if err := p.clientConn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	w := NewFrameWriter(p.clientConn)
	r := NewFrameReader(p.clientConn)
	login := false
	writeHello(t, p.clientConn, helloPayload(t, helloMetadata{
		Protocol:   ProtocolVersion,
		Token:      testToken,
		Op:         OpStdio,
		Command:    "cat",
		LoginShell: &login,
	}))
	typ, payload, err := r.ReadFrame()
	if err != nil {
		t.Fatalf("read ACK: %v", err)
	}
	if typ != FrameAck {
		t.Fatalf("frame type = %s, want ack", frameTypeName(typ))
	}
	var ack ackMetadata
	if err := decodeJSONObject(payload, &ack); err != nil {
		t.Fatalf("decode ACK: %v", err)
	}
	if ack.StdinWindow != 0 {
		t.Fatalf("legacy ACK stdin_window = %d, want 0", ack.StdinWindow)
	}
	if err := w.WriteFrame(FrameStdin, []byte("legacy")); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	if err := w.WriteFrame(FrameStdioEOF, nil); err != nil {
		t.Fatalf("write EOF: %v", err)
	}
	var out bytes.Buffer
	for {
		typ, payload, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("read session frame: %v", err)
		}
		switch typ {
		case FrameStdout:
			out.Write(payload)
		case FrameStderr:
			// The command produces no stderr; ignore any empty frame.
		case FrameStdinWindow, FrameStdinClosed:
			t.Fatalf("legacy client received %s frame", frameTypeName(typ))
		case FrameExit:
			status, derr := decodeExit(payload)
			if derr != nil {
				t.Fatalf("decode exit: %v", derr)
			}
			if status.Code != 0 {
				t.Fatalf("exit status = %+v, want code 0", status)
			}
			if out.String() != "legacy" {
				t.Fatalf("stdout = %q, want legacy", out.String())
			}
			if err := p.waitServer(t); err != nil {
				t.Fatalf("Serve error = %v, want nil", err)
			}
			return
		default:
			t.Fatalf("unexpected frame %s", frameTypeName(typ))
		}
	}
}

// TestClientLegacyFallbackWithoutAckWindow verifies that a new client talking
// to a helper whose ACK omits stdin_window falls back to sending stdin without
// waiting for credit.
func TestClientLegacyFallbackWithoutAckWindow(t *testing.T) {
	conn := startFakeServer(t, func(conn net.Conn, r *FrameReader, w *FrameWriter) {
		typ, payload, err := r.ReadFrame()
		if err != nil {
			t.Errorf("fake server read stdin: %v", err)
			return
		}
		if typ != FrameStdin || string(payload) != "abc" {
			t.Errorf("fake server got %s %q, want stdin abc", frameTypeName(typ), payload)
			return
		}
		typ, _, err = r.ReadFrame()
		if err != nil {
			t.Errorf("fake server read EOF: %v", err)
			return
		}
		if typ != FrameStdioEOF {
			t.Errorf("fake server got %s, want stdin-eof", frameTypeName(typ))
			return
		}
		if err := w.WriteFrame(FrameStdout, []byte("ok")); err != nil {
			t.Errorf("fake server write stdout: %v", err)
			return
		}
		exitPayload, err := encodeExit(ExitStatus{Code: 0})
		if err != nil {
			t.Errorf("encode exit: %v", err)
			return
		}
		if err := w.WriteFrame(FrameExit, exitPayload); err != nil {
			t.Errorf("fake server write exit: %v", err)
		}
	})
	client := newFakeClient(t, conn, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := client.OpenStdio(ctx, StdioRequest{Command: "cat", LoginShell: false})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	errOut := collect(sess.Stderr())
	if _, err := sess.Write([]byte("abc")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	status, err := sess.Wait(ctx)
	if err != nil || status.Code != 0 {
		t.Fatalf("Wait = %+v, %v; want code 0", status, err)
	}
	data, rerr := out.WaitDone(t, 5*time.Second)
	if !errors.Is(rerr, io.EOF) || string(data) != "ok" {
		t.Fatalf("stdout = (%q, %v), want (ok, io.EOF)", data, rerr)
	}
	if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
		t.Fatalf("stderr = (%q, %v), want empty and io.EOF", data, rerr)
	}
}

// TestClientRejectsInvalidStdinWindow verifies ACK validation for malformed or
// inappropriate stdin_window values.
func TestClientRejectsInvalidStdinWindow(t *testing.T) {
	cases := []struct {
		name   string
		window int
		op     func(*Client) error
	}{
		{
			name:   "negative",
			window: -1,
			op: func(c *Client) error {
				_, err := c.OpenStdio(context.Background(), StdioRequest{Command: "cat", LoginShell: false})
				return err
			},
		},
		{
			name:   "over-max",
			window: MaxStdinWindow + 1,
			op: func(c *Client) error {
				_, err := c.OpenStdio(context.Background(), StdioRequest{Command: "cat", LoginShell: false})
				return err
			},
		},
		{
			name:   "exec-without-stdin",
			window: ChunkSize,
			op: func(c *Client) error {
				_, err := c.Exec(context.Background(), ExecRequest{Command: "true", LoginShell: false}, nil, nil)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ack := mustAck(t, ackMetadata{
				Protocol:     ProtocolVersion,
				Build:        testBuild,
				Capabilities: Capabilities(),
				StdinWindow:  tc.window,
			})
			conn := startFakeServerReply(t, FrameAck, ack, func(net.Conn, *FrameReader, *FrameWriter) {
				time.Sleep(100 * time.Millisecond)
			})
			client := newFakeClient(t, conn, nil)
			if err := tc.op(client); !errors.Is(err, ErrProtocol) {
				t.Fatalf("operation error = %v, want ErrProtocol", err)
			}
		})
	}
}
