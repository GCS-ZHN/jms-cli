//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

// helloPayload builds a HELLO payload from metadata, defaulting the protocol.
func helloPayload(t *testing.T, meta helloMetadata) []byte {
	t.Helper()
	if meta.Protocol == 0 {
		meta.Protocol = ProtocolVersion
	}
	payload, err := encodeMetadata(meta)
	if err != nil {
		t.Fatalf("encode hello: %v", err)
	}
	return payload
}

// writeHello writes one HELLO frame to conn.
func writeHello(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	if err := conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set write deadline: %v", err)
	}
	if err := NewFrameWriter(conn).WriteFrame(FrameHello, payload); err != nil {
		t.Fatalf("write HELLO: %v", err)
	}
}

// expectErrorFrame reads one frame and requires it to be a decodable ERROR.
func expectErrorFrame(t *testing.T, conn net.Conn, r *FrameReader) *ServerError {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	typ, payload, err := r.ReadFrame()
	if err != nil {
		t.Fatalf("read ERROR frame: %v", err)
	}
	if typ != FrameError {
		t.Fatalf("frame type = %s, want error", frameTypeName(typ))
	}
	decoded := serverErrorFromPayload(payload)
	var se *ServerError
	if !errors.As(decoded, &se) {
		t.Fatalf("ERROR payload = %v, want *ServerError", decoded)
	}
	return se
}

func TestServerRejectsInvalidHello(t *testing.T) {
	cases := []struct {
		name     string
		payload  []byte
		wantCode string
		wantErr  error
		forbid   []string
	}{
		{
			name:     "malformed-json",
			payload:  []byte("not json at all"),
			wantCode: ErrorCodeBadRequest,
			wantErr:  ErrProtocol,
		},
		{
			name:     "non-object-json",
			payload:  []byte(`["hello"]`),
			wantCode: ErrorCodeBadRequest,
			wantErr:  ErrProtocol,
		},
		{
			name:     "wrong-protocol",
			payload:  helloPayload(t, helloMetadata{Protocol: 1, Token: testToken, Op: OpPing}),
			wantCode: ErrorCodeProtocol,
			wantErr:  ErrIncompatibleProtocol,
			forbid:   []string{testToken},
		},
		{
			name:     "missing-token",
			payload:  helloPayload(t, helloMetadata{Op: OpPing}),
			wantCode: ErrorCodeAuth,
			wantErr:  ErrAuth,
			forbid:   []string{testToken},
		},
		{
			name:     "wrong-token",
			payload:  helloPayload(t, helloMetadata{Token: strings.Repeat("b", 64), Op: OpPing}),
			wantCode: ErrorCodeAuth,
			wantErr:  ErrAuth,
			forbid:   []string{testToken, strings.Repeat("b", 64)},
		},
		{
			name:     "unknown-op",
			payload:  helloPayload(t, helloMetadata{Token: testToken, Op: "bogus-operation"}),
			wantCode: ErrorCodeUnknownOp,
			wantErr:  ErrProtocol,
			forbid:   []string{"bogus-operation", testToken},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newRawPair(t, nil)
			writeHello(t, p.clientConn, tc.payload)
			r := NewFrameReader(p.clientConn)
			se := expectErrorFrame(t, p.clientConn, r)
			if se.Code != tc.wantCode {
				t.Fatalf("ERROR code = %q, want %q (message %q)", se.Code, tc.wantCode, se.Message)
			}
			for _, forbidden := range tc.forbid {
				if strings.Contains(se.Message, forbidden) {
					t.Errorf("ERROR message leaks %q: %q", forbidden, se.Message)
				}
			}
			if err := p.waitServer(t); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Serve error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestServerRejectsNonHelloFirstFrame(t *testing.T) {
	p := newRawPair(t, nil)
	if err := p.clientConn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set write deadline: %v", err)
	}
	if err := NewFrameWriter(p.clientConn).WriteFrame(FramePing, nil); err != nil {
		t.Fatalf("write PING as first frame: %v", err)
	}
	se := expectErrorFrame(t, p.clientConn, NewFrameReader(p.clientConn))
	if se.Code != ErrorCodeBadRequest {
		t.Fatalf("ERROR code = %q, want bad_request", se.Code)
	}
	if err := p.waitServer(t); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Serve error = %v, want ErrProtocol", err)
	}
}

func TestServerRejectsUnknownOrOversizedFirstFrame(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "unknown-type", raw: []byte{0, 0, 0, 1, 0x7f}},
		{name: "zero-length", raw: []byte{0, 0, 0, 0}},
		{name: "oversized-length", raw: []byte{0xff, 0xff, 0xff, 0xff}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newRawPair(t, nil)
			if err := p.clientConn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatalf("set write deadline: %v", err)
			}
			if _, err := p.clientConn.Write(tc.raw); err != nil {
				t.Fatalf("write raw frame bytes: %v", err)
			}
			if err := p.waitServer(t); !errors.Is(err, ErrProtocol) {
				t.Fatalf("Serve error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestServerRejectsOperationBeforeTokenAuth(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	p := newRawPair(t, nil)
	login := false
	payload := helloPayload(t, helloMetadata{
		Token:      strings.Repeat("c", 64),
		Op:         OpExec,
		Command:    "touch " + shQuote(marker),
		LoginShell: &login,
	})
	writeHello(t, p.clientConn, payload)
	se := expectErrorFrame(t, p.clientConn, NewFrameReader(p.clientConn))
	if se.Code != ErrorCodeAuth {
		t.Fatalf("ERROR code = %q, want auth_failed", se.Code)
	}
	if strings.Contains(se.Message, shQuote(marker)) || strings.Contains(se.Message, "touch") {
		t.Errorf("ERROR message echoes the rejected command: %q", se.Message)
	}
	if err := p.waitServer(t); !errors.Is(err, ErrAuth) {
		t.Fatalf("Serve error = %v, want ErrAuth", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command ran before token authentication (stat marker: %v)", err)
	}
}

func TestServerHandshakeTimeout(t *testing.T) {
	p := newRawPair(t, func(cfg *ServerConfig) {
		cfg.HandshakeTimeout = 120 * time.Millisecond
	})
	select {
	case <-p.serverDone:
	case <-time.After(4 * time.Second):
		t.Fatal("Serve did not time out waiting for HELLO")
	}
	if !errors.Is(p.serverErr, ErrHandshake) {
		t.Fatalf("Serve error = %v, want ErrHandshake", p.serverErr)
	}
	// The handler must close the stream on timeout. A closed net.Pipe may
	// already report a closed pipe when setting the deadline; either way a
	// read must not succeed or hang.
	if err := p.clientConn.SetReadDeadline(time.Now().Add(2 * time.Second)); err == nil {
		var buf [1]byte
		if _, err := p.clientConn.Read(buf[:]); err == nil {
			t.Fatal("connection still open after handshake timeout")
		}
	}
}

func TestClientPingAndShutdown(t *testing.T) {
	t.Run("ping", func(t *testing.T) {
		p := newRPCPair(t, nil, nil)
		if err := p.client.Ping(context.Background()); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		if err := p.client.Ping(context.Background()); !errors.Is(err, ErrClientUsed) {
			t.Fatalf("second Ping error = %v, want ErrClientUsed", err)
		}
		if err := p.waitServer(t); err != nil {
			t.Fatalf("Serve error after ping = %v, want nil", err)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		called := make(chan struct{})
		p := newRPCPair(t, func(cfg *ServerConfig) {
			cfg.ShutdownRequested = func() { close(called) }
		}, nil)
		if err := p.client.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		select {
		case <-called:
		case <-time.After(3 * time.Second):
			t.Fatal("ShutdownRequested callback was not invoked")
		}
		if err := p.waitServer(t); err != nil {
			t.Fatalf("Serve error after shutdown = %v, want nil", err)
		}
	})
}

func TestClientHandshakeRejections(t *testing.T) {
	t.Run("wrong token", func(t *testing.T) {
		p := newRPCPair(t, nil, func(cfg *ClientConfig) {
			cfg.Token = strings.Repeat("b", 64)
		})
		err := p.client.Ping(context.Background())
		if !errors.Is(err, ErrAuth) {
			t.Fatalf("Ping error = %v, want ErrAuth", err)
		}
		if strings.Contains(err.Error(), strings.Repeat("b", 64)) || strings.Contains(err.Error(), testToken) {
			t.Fatalf("client error leaks a token: %v", err)
		}
		if serr := p.waitServer(t); !errors.Is(serr, ErrAuth) {
			t.Fatalf("Serve error = %v, want ErrAuth", serr)
		}
	})
	t.Run("build mismatch", func(t *testing.T) {
		p := newRPCPair(t, nil, func(cfg *ClientConfig) {
			cfg.Build = buildinfo.Info{Version: "9.9.9", Revision: "other"}
		})
		err := p.client.Ping(context.Background())
		if !errors.Is(err, ErrBuildMismatch) {
			t.Fatalf("Ping error = %v, want ErrBuildMismatch", err)
		}
	})
	t.Run("build mismatch in client config is rejected before use", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()
		_, err := NewClient(clientConn, ClientConfig{
			Token: testToken,
			Build: buildinfo.Info{Version: "dev"},
		})
		if err == nil {
			t.Fatal("NewClient accepted a bare dev build identity")
		}
	})
	t.Run("protocol mismatch in client config is rejected before use", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()
		_, err := NewClient(clientConn, ClientConfig{Token: testToken, Protocol: 1})
		if !errors.Is(err, ErrIncompatibleProtocol) {
			t.Fatalf("NewClient protocol error = %v, want ErrIncompatibleProtocol", err)
		}
	})
}

// startFakeServerWithAck runs a scripted server over net.Pipe: it reads one
// HELLO, writes ackPayload as ACK (when non-nil) and then calls handle. The
// returned conn is the client end.
func startFakeServerReply(t *testing.T, replyType FrameType, replyPayload []byte, handle func(conn net.Conn, r *FrameReader, w *FrameWriter)) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		r := NewFrameReader(serverConn)
		w := NewFrameWriter(serverConn)
		if _, _, err := r.ReadFrame(); err != nil {
			return
		}
		if replyPayload != nil {
			if err := w.WriteFrame(replyType, replyPayload); err != nil {
				return
			}
		}
		if handle != nil {
			handle(serverConn, r, w)
		}
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("fake server did not finish")
		}
	})
	return clientConn
}

// startFakeServer runs a scripted server that sends the normal ACK and then
// invokes handle.
func startFakeServer(t *testing.T, handle func(conn net.Conn, r *FrameReader, w *FrameWriter)) net.Conn {
	t.Helper()
	ack, err := encodeMetadata(ackMetadata{
		Protocol:     ProtocolVersion,
		Build:        testBuild,
		Capabilities: Capabilities(),
	})
	if err != nil {
		t.Fatalf("encode fake ACK: %v", err)
	}
	return startFakeServerReply(t, FrameAck, ack, handle)
}

func newFakeClient(t *testing.T, conn net.Conn, mutate func(*ClientConfig)) *Client {
	t.Helper()
	cfg := ClientConfig{
		Token:            testToken,
		Build:            testBuild,
		HandshakeTimeout: 2 * time.Second,
		CancelGrace:      300 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	client, err := NewClient(conn, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

func TestClientHandshakeTimeout(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		r := NewFrameReader(serverConn)
		if _, _, err := r.ReadFrame(); err != nil {
			return
		}
		// Read HELLO, never answer; return once the client closes.
		_, _ = io.Copy(io.Discard, serverConn)
	}()
	defer func() {
		_ = clientConn.Close()
		<-done
	}()
	client, err := NewClient(clientConn, ClientConfig{
		Token:            testToken,
		Build:            testBuild,
		HandshakeTimeout: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	err = client.Ping(context.Background())
	if !errors.Is(err, ErrHandshake) {
		t.Fatalf("Ping error = %v, want ErrHandshake", err)
	}
}

func TestClientHandshakeErrorFrames(t *testing.T) {
	cases := []struct {
		name    string
		ack     []byte
		op      func(*Client) error
		wantErr error
	}{
		{
			name:    "malformed ack",
			ack:     []byte("not json"),
			op:      func(c *Client) error { return c.Ping(context.Background()) },
			wantErr: ErrProtocol,
		},
		{
			name:    "ack protocol mismatch",
			ack:     mustAck(t, ackMetadata{Protocol: 1, Build: testBuild, Capabilities: Capabilities()}),
			op:      func(c *Client) error { return c.Ping(context.Background()) },
			wantErr: ErrIncompatibleProtocol,
		},
		{
			name:    "ack build mismatch",
			ack:     mustAck(t, ackMetadata{Protocol: ProtocolVersion, Build: buildinfo.Info{Version: "2.0.0", Revision: "zzz"}, Capabilities: Capabilities()}),
			op:      func(c *Client) error { return c.Ping(context.Background()) },
			wantErr: ErrBuildMismatch,
		},
		{
			name:    "ack missing capability",
			ack:     mustAck(t, ackMetadata{Protocol: ProtocolVersion, Build: testBuild, Capabilities: []string{CapExec}}),
			op:      func(c *Client) error { _, err := c.OpenSFTP(context.Background()); return err },
			wantErr: ErrProtocol,
		},
		{
			name:    "error frame auth",
			ack:     mustErrorAck(t, ErrorCodeAuth, "authentication failed"),
			op:      func(c *Client) error { return c.Ping(context.Background()) },
			wantErr: ErrAuth,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replyType := FrameAck
			if tc.name == "error frame auth" {
				replyType = FrameError
			}
			conn := startFakeServerReply(t, replyType, tc.ack, func(net.Conn, *FrameReader, *FrameWriter) {
				// Keep the connection open until the client gives up.
				time.Sleep(200 * time.Millisecond)
			})
			client := newFakeClient(t, conn, nil)
			if err := tc.op(client); !errors.Is(err, tc.wantErr) {
				t.Fatalf("operation error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// mustAck encodes ACK metadata.
func mustAck(t *testing.T, meta ackMetadata) []byte {
	t.Helper()
	payload, err := encodeMetadata(meta)
	if err != nil {
		t.Fatalf("encode ACK: %v", err)
	}
	return payload
}

// mustErrorAck builds an ERROR payload that is sent in place of ACK.
func mustErrorAck(t *testing.T, code, message string) []byte {
	t.Helper()
	payload, err := encodeServerError(code, message)
	if err != nil {
		t.Fatalf("encode ERROR: %v", err)
	}
	return payload
}

func TestClientStreamEndedBeforeExit(t *testing.T) {
	conn := startFakeServer(t, func(conn net.Conn, r *FrameReader, w *FrameWriter) {
		// Return immediately: the fake server closes without EXIT.
	})
	client := newFakeClient(t, conn, nil)
	status, err := client.Exec(context.Background(), ExecRequest{Command: "echo hi"}, nil, nil)
	if !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Exec error = %v, want ErrStreamClosed", err)
	}
	if status != (ExitStatus{}) {
		t.Fatalf("status = %+v, want zero", status)
	}
}

func TestClientUnexpectedFrameDuringExec(t *testing.T) {
	conn := startFakeServer(t, func(conn net.Conn, r *FrameReader, w *FrameWriter) {
		_ = w.WriteFrame(FrameResize, []byte(`{"width":10,"height":10}`))
	})
	client := newFakeClient(t, conn, nil)
	_, err := client.Exec(context.Background(), ExecRequest{Command: "echo hi"}, nil, nil)
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("Exec error = %v, want ErrProtocol", err)
	}
}

func TestClientExecInvalidExitMetadata(t *testing.T) {
	conn := startFakeServer(t, func(conn net.Conn, r *FrameReader, w *FrameWriter) {
		_ = w.WriteFrame(FrameExit, []byte(`{"code":0,"signal":9}`))
	})
	client := newFakeClient(t, conn, nil)
	_, err := client.Exec(context.Background(), ExecRequest{Command: "echo hi"}, nil, nil)
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("Exec error = %v, want ErrProtocol", err)
	}
}

func TestNewHandlerValidation(t *testing.T) {
	base := ServerConfig{Token: testToken, Build: testBuild}
	mods := []struct {
		name    string
		mutate  func(*ServerConfig)
		wantErr error
	}{
		{name: "short token", mutate: func(c *ServerConfig) { c.Token = "short" }},
		{name: "token with space", mutate: func(c *ServerConfig) { c.Token = "abcdefghijklmnop qrstuvwxyz" }},
		{name: "invalid build", mutate: func(c *ServerConfig) { c.Build = buildinfo.Info{Version: "dev"} }},
		{name: "unsupported protocol", mutate: func(c *ServerConfig) { c.Protocol = 1 }, wantErr: ErrIncompatibleProtocol},
		{name: "relative sftp override", mutate: func(c *ServerConfig) { c.SFTPPath = "bin/sftp-server" }},
		{name: "negative grace", mutate: func(c *ServerConfig) { c.TerminateGrace = -time.Second }},
		{name: "negative handshake", mutate: func(c *ServerConfig) { c.HandshakeTimeout = -time.Second }},
	}
	for _, tc := range mods {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			h, err := NewHandler(cfg)
			if err == nil {
				t.Fatalf("NewHandler succeeded (%v), want error", h)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewHandler error = %v, want %v", err, tc.wantErr)
			}
		})
	}
	// Zero protocol and zero timeouts select defaults.
	cfg := base
	cfg.Protocol = 0
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatalf("NewHandler defaults: %v", err)
	}
	if h.cfg.Protocol != ProtocolVersion || h.cfg.TerminateGrace != defaultTerminateGrace || h.cfg.HandshakeTimeout != defaultHandshakeTimeout {
		t.Fatalf("defaults not applied: %+v", h.cfg)
	}
}

func TestNewClientValidation(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	base := ClientConfig{Token: testToken, Build: testBuild}
	if _, err := NewClient(nil, base); err == nil {
		t.Fatal("NewClient(nil stream) succeeded")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*ClientConfig)
	}{
		{name: "short token", mutate: func(c *ClientConfig) { c.Token = "short" }},
		{name: "whitespace token", mutate: func(c *ClientConfig) { c.Token = strings.Repeat("a", 20) + " " }},
		{name: "bad protocol", mutate: func(c *ClientConfig) { c.Protocol = 1 }},
		{name: "invalid expected build", mutate: func(c *ClientConfig) { c.Build = buildinfo.Info{Version: "dev"} }},
		{name: "negative handshake", mutate: func(c *ClientConfig) { c.HandshakeTimeout = -time.Second }},
		{name: "negative cancel grace", mutate: func(c *ClientConfig) { c.CancelGrace = -time.Second }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if _, err := NewClient(clientConn, cfg); err == nil {
				t.Fatalf("NewClient accepted %+v", cfg)
			}
		})
	}
	// Zero Build and zero Protocol are valid defaults.
	cfg := ClientConfig{Token: testToken}
	c, err := NewClient(clientConn, cfg)
	if err != nil {
		t.Fatalf("NewClient defaults: %v", err)
	}
	if c.cfg.Protocol != ProtocolVersion || c.cfg.HandshakeTimeout != defaultClientHandshakeTimeout || c.cfg.CancelGrace != defaultCancelGrace {
		t.Fatalf("client defaults not applied: %+v", c.cfg)
	}
	// Close is idempotent.
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestClientSingleUse(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	if err := p.client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if _, err := p.client.Exec(context.Background(), ExecRequest{Command: "true"}, nil, nil); !errors.Is(err, ErrClientUsed) {
		t.Fatalf("Exec after Ping error = %v, want ErrClientUsed", err)
	}
	if err := p.client.Shutdown(context.Background()); !errors.Is(err, ErrClientUsed) {
		t.Fatalf("Shutdown after Ping error = %v, want ErrClientUsed", err)
	}
}

func TestClientValidationDoesNotSendOperation(t *testing.T) {
	p := newRPCPair(t, nil, nil)
	_, err := p.client.Exec(context.Background(), ExecRequest{Command: "   "}, nil, nil)
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Exec blank command error = %v, want ErrInvalidRequest", err)
	}
	if serr := p.waitServer(t); !errors.Is(serr, ErrHandshake) {
		t.Fatalf("Serve error = %v, want ErrHandshake (client closed before HELLO)", serr)
	}
}

func TestClientAlreadyCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := newRPCPair(t, nil, nil)
	_, err := p.client.Exec(ctx, ExecRequest{Command: "true"}, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Exec with canceled ctx error = %v, want context.Canceled", err)
	}
	if err := p.client.Ping(ctx); !errors.Is(err, ErrClientUsed) {
		t.Fatalf("Ping after used client error = %v, want ErrClientUsed", err)
	}
}
