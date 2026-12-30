package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

const (
	defaultClientHandshakeTimeout = 10 * time.Second
	defaultCancelGrace            = 2 * time.Second
)

// ClientConfig configures an RPC client for one connection.
type ClientConfig struct {
	// Token is the per-tunnel RPC token from the tunnel helper. It is sent
	// only in the HELLO frame and is never logged or included in errors.
	Token string
	// Protocol is the RPC protocol the client speaks. Zero selects
	// ProtocolVersion; any unsupported value is rejected by NewClient.
	Protocol int
	// Build, when non-zero, requires the helper's ACK build identity to
	// equal it (buildinfo.Info.Equal). The helper startup announcement should
	// already have been checked before the token was sent; this is defense in
	// depth for the RPC connection itself.
	Build buildinfo.Info
	// HandshakeTimeout bounds how long the client waits for the ACK or ERROR
	// reply to HELLO. Zero selects ten seconds.
	HandshakeTimeout time.Duration
	// CancelGrace bounds how long a cancelled operation waits for the
	// helper's EXIT frame before the client gives up and closes the stream.
	// Zero selects two seconds.
	CancelGrace time.Duration
}

// Client speaks the tunnel RPC over one already-established stream (normally
// an SSH direct-tcpip channel). A Client is single-use: it performs exactly
// one operation, because one connection carries one HELLO and one operation.
// It owns the stream; Exec, Ping and Shutdown close it when they return, and
// Open* methods close it on failure and return a session that owns it.
//
// The zero value is not usable; call NewClient.
type Client struct {
	stream io.ReadWriteCloser
	cfg    ClientConfig
	reader *FrameReader
	writer *FrameWriter

	claimMu sync.Mutex
	used    bool

	closeOnce sync.Once
	closeErr  error
}

// NewClient validates cfg and returns a single-use client over stream. On
// error the caller keeps ownership of stream.
func NewClient(stream io.ReadWriteCloser, cfg ClientConfig) (*Client, error) {
	if stream == nil {
		return nil, errors.New("rpc: nil stream")
	}
	if !validTokenLength(cfg.Token) {
		return nil, fmt.Errorf("rpc: token must be %d..%d printable characters", MinTokenLength, MaxTokenLength)
	}
	if cfg.Protocol == 0 {
		cfg.Protocol = ProtocolVersion
	}
	if err := CheckProtocol(cfg.Protocol); err != nil {
		return nil, err
	}
	if cfg.Build != (buildinfo.Info{}) {
		if err := cfg.Build.Validate(); err != nil {
			return nil, fmt.Errorf("rpc: invalid expected helper build identity: %w", err)
		}
	}
	if cfg.HandshakeTimeout < 0 || cfg.CancelGrace < 0 {
		return nil, errors.New("rpc: timeouts must not be negative")
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = defaultClientHandshakeTimeout
	}
	if cfg.CancelGrace == 0 {
		cfg.CancelGrace = defaultCancelGrace
	}
	return &Client{
		stream: stream,
		cfg:    cfg,
		reader: NewFrameReader(stream),
		writer: NewFrameWriter(stream),
	}, nil
}

// Close releases the owned stream. It is idempotent and safe to call from any
// goroutine; closing the stream unblocks a pending read or write.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		if c.stream != nil {
			c.closeErr = c.stream.Close()
		}
	})
	return c.closeErr
}

// claim marks the single operation as used.
func (c *Client) claim() error {
	c.claimMu.Lock()
	defer c.claimMu.Unlock()
	if c.used {
		return ErrClientUsed
	}
	c.used = true
	return nil
}

// isDataOperation reports whether op is one of the capability-bearing data
// operations.
func isDataOperation(op string) bool {
	switch op {
	case OpExec, OpPTY, OpStdio, OpSFTP, OpTCP:
		return true
	}
	return false
}

// handshake sends HELLO and waits for the ACK or ERROR reply. It owns the
// single handshake read; the caller must not start another reader until this
// returns. On timeout or context cancellation it closes the stream so the
// reader goroutine cannot stay blocked.
func (c *Client) handshake(ctx context.Context, hello helloMetadata) (*ackMetadata, error) {
	payload, err := encodeMetadata(hello)
	if err != nil {
		return nil, err
	}
	if err := c.writer.WriteFrame(FrameHello, payload); err != nil {
		return nil, fmt.Errorf("%w: send HELLO: %v", ErrStreamClosed, err)
	}
	type result struct {
		ack *ackMetadata
		err error
	}
	ch := make(chan result, 1)
	go func() {
		ack, err := c.readHandshakeReply(hello.Op)
		ch <- result{ack: ack, err: err}
	}()
	timer := time.NewTimer(c.cfg.HandshakeTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.ack, res.err
	case <-ctx.Done():
		_ = c.Close()
		return nil, ctx.Err()
	case <-timer.C:
		_ = c.Close()
		return nil, fmt.Errorf("%w: timed out waiting for ACK", ErrHandshake)
	}
}

// readHandshakeReply reads frames until ACK or ERROR. PINGs are answered;
// PONGs are ignored (they can only come from a peer that raced an earlier
// keepalive). Anything else is a protocol error.
func (c *Client) readHandshakeReply(op string) (*ackMetadata, error) {
	for {
		typ, payload, err := c.reader.ReadFrame()
		if err != nil {
			if errors.Is(err, ErrProtocol) {
				return nil, err
			}
			return nil, streamReadError(err)
		}
		switch typ {
		case FrameAck:
			var ack ackMetadata
			if derr := decodeJSONObject(payload, &ack); derr != nil {
				return nil, derr
			}
			if perr := CheckProtocol(ack.Protocol); perr != nil {
				return nil, perr
			}
			if ack.StdinWindow < 0 || ack.StdinWindow > MaxStdinWindow {
				return nil, fmt.Errorf("%w: invalid stdin window %d", ErrProtocol, ack.StdinWindow)
			}
			if ack.StdinWindow != 0 && op != OpPTY && op != OpStdio && op != OpSFTP && op != OpTCP {
				return nil, fmt.Errorf("%w: stdin window for operation without stdin", ErrProtocol)
			}
			if c.cfg.Build != (buildinfo.Info{}) && !c.cfg.Build.Equal(ack.Build) {
				return nil, fmt.Errorf("%w: helper build %s, client requires %s",
					ErrBuildMismatch, ack.Build.String(), c.cfg.Build.String())
			}
			if isDataOperation(op) && !hasCapability(ack.Capabilities, op) {
				return nil, fmt.Errorf("%w: helper does not advertise capability %q", ErrProtocol, op)
			}
			return &ack, nil
		case FrameError:
			return nil, serverErrorFromPayload(payload)
		case FramePing:
			_ = c.writer.WriteFrame(FramePong, nil)
		case FramePong:
			continue
		default:
			return nil, fmt.Errorf("%w: unexpected %s frame during handshake", ErrProtocol, frameTypeName(typ))
		}
	}
}

// streamReadError wraps a frame read failure in ErrStreamClosed. A protocol
// error is preserved as ErrProtocol.
func streamReadError(err error) error {
	if errors.Is(err, ErrProtocol) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrStreamClosed, err)
}

// frameEvent is one frame delivered by pumpFrames, or a read error.
type frameEvent struct {
	typ     FrameType
	payload []byte
	err     error
}

// pumpFrames reads frames from reader into out until a read error, which is
// delivered as a final error event before out is closed. stop lets the owner
// end the pump when it abandons the operation early: the pump may be blocked
// delivering into a full out channel or blocked in ReadFrame (the caller also
// closes the stream to unblock that read). Without stop, abandoning out would
// leak the goroutine.
func pumpFrames(reader *FrameReader, out chan<- frameEvent, stop <-chan struct{}) {
	defer close(out)
	for {
		typ, payload, err := reader.ReadFrame()
		if err != nil {
			select {
			case out <- frameEvent{err: err}:
			case <-stop:
			}
			return
		}
		select {
		case out <- frameEvent{typ: typ, payload: payload}:
		case <-stop:
			return
		}
	}
}

// cancelDetail combines a cancellation context error with an optional detail so
// errors.Is(err, context.Canceled/DeadlineExceeded) still matches.
func cancelDetail(ctx context.Context, detail error) error {
	cerr := ctx.Err()
	if cerr == nil {
		if detail == nil {
			return ErrSessionClosed
		}
		return detail
	}
	if detail == nil {
		return cerr
	}
	return fmt.Errorf("%w: %v", cerr, detail)
}

// Ping verifies that the helper endpoint is alive and that the token and
// protocol are accepted. It sends a ping HELLO, waits for ACK and then PONG,
// and releases the stream before returning.
func (c *Client) Ping(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := c.handshake(ctx, helloMetadata{
		Protocol: c.cfg.Protocol,
		Token:    c.cfg.Token,
		Op:       OpPing,
	}); err != nil {
		return err
	}
	events := make(chan frameEvent, 4)
	stop := make(chan struct{})
	defer close(stop)
	go pumpFrames(c.reader, events, stop)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return fmt.Errorf("%w: stream closed before PONG", ErrStreamClosed)
			}
			if ev.err != nil {
				return streamReadError(ev.err)
			}
			switch ev.typ {
			case FramePong:
				return nil
			case FramePing:
				_ = c.writer.WriteFrame(FramePong, nil)
			case FrameError:
				return serverErrorFromPayload(ev.payload)
			default:
				return fmt.Errorf("%w: unexpected %s frame after ping", ErrProtocol, frameTypeName(ev.typ))
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Shutdown asks the helper endpoint to stop. The helper acknowledges before it
// begins shutting down; Shutdown returns after the ACK and closes its stream.
// It is best-effort during teardown.
func (c *Client) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.handshake(ctx, helloMetadata{
		Protocol: c.cfg.Protocol,
		Token:    c.cfg.Token,
		Op:       OpShutdown,
	})
	return err
}

// Exec runs one command without a pty and streams its output to stdout and
// stderr. A nil writer discards that stream. The command is run by the
// helper's user shell (-lc when req.LoginShell, else -c); stdin is /dev/null.
//
// A non-zero remote exit status is a normal result: Exec returns the status
// and a nil error. If ctx is cancelled first, Exec sends CANCEL, waits up to
// ClientConfig.CancelGrace for the helper's EXIT, and returns the observed
// exit status together with an error wrapping ctx.Err(); if no EXIT arrives it
// closes the stream and returns ctx.Err(). A helper ERROR frame returns
// *ServerError; a stream that ends before EXIT returns an error matching
// ErrStreamClosed.
//
// Exec owns the stream and releases it before returning.
func (c *Client) Exec(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return ExitStatus{}, err
	}
	defer func() { _ = c.Close() }()
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := validateCommand(req.Command); err != nil {
		return ExitStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return ExitStatus{}, err
	}
	login := req.LoginShell
	if _, err := c.handshake(ctx, helloMetadata{
		Protocol:   c.cfg.Protocol,
		Token:      c.cfg.Token,
		Op:         OpExec,
		Command:    req.Command,
		LoginShell: &login,
	}); err != nil {
		return ExitStatus{}, err
	}
	events := make(chan frameEvent, 8)
	stop := make(chan struct{})
	defer close(stop)
	go pumpFrames(c.reader, events, stop)

	var status ExitStatus
	cancelled := false
	var cancelTimer <-chan time.Time
	// After the first cancellation, stop selecting on ctx.Done: it stays ready
	// forever and would otherwise win the next select and abandon the wait for
	// the helper's EXIT frame.
	ctxDone := ctx.Done()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				if cancelled {
					return status, cancelDetail(ctx, nil)
				}
				return status, fmt.Errorf("%w: event stream ended", ErrStreamClosed)
			}
			if ev.err != nil {
				if cancelled || ctx.Err() != nil {
					return status, cancelDetail(ctx, streamReadError(ev.err))
				}
				return status, streamReadError(ev.err)
			}
			switch ev.typ {
			case FrameStdout:
				if werr := writeFull(stdout, ev.payload); werr != nil {
					_ = c.writer.WriteFrame(FrameCancel, nil)
					return status, fmt.Errorf("rpc: write stdout: %w", werr)
				}
			case FrameStderr:
				if werr := writeFull(stderr, ev.payload); werr != nil {
					_ = c.writer.WriteFrame(FrameCancel, nil)
					return status, fmt.Errorf("rpc: write stderr: %w", werr)
				}
			case FrameExit:
				decoded, derr := decodeExit(ev.payload)
				if derr != nil {
					return status, derr
				}
				status = decoded
				if cancelled || ctx.Err() != nil {
					return status, cancelDetail(ctx, nil)
				}
				return status, nil
			case FrameError:
				return status, serverErrorFromPayload(ev.payload)
			case FramePing:
				_ = c.writer.WriteFrame(FramePong, nil)
			case FramePong:
				// Ignore stray PONG frames.
			default:
				return status, fmt.Errorf("%w: unexpected %s frame during exec", ErrProtocol, frameTypeName(ev.typ))
			}
		case <-ctxDone:
			ctxDone = nil
			cancelled = true
			_ = c.writer.WriteFrame(FrameCancel, nil)
			cancelTimer = time.After(c.cfg.CancelGrace)
		case <-cancelTimer:
			_ = c.Close()
			return status, fmt.Errorf("%w: helper did not exit after cancel", ctx.Err())
		}
	}
}

// OpenPTY starts a login shell on a real pty. The returned session owns the
// stream. ctx bounds the HELLO/ACK handshake only; after OpenPTY returns,
// cancellation is through PTYSession.Close or PTYSession.Wait(ctx).
func (c *Client) OpenPTY(ctx context.Context, req PTYRequest) (*PTYSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	norm, err := normalizePTYRequest(req)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	ack, err := c.handshake(ctx, helloMetadata{
		Protocol:         c.cfg.Protocol,
		Token:            c.cfg.Token,
		Op:               OpPTY,
		Term:             norm.Term,
		Width:            norm.Cols,
		Height:           norm.Rows,
		Env:              norm.Env,
		StdinFlowControl: true,
	})
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return newPTYSession(c, ack.StdinWindow), nil
}

// OpenStdio starts a command for ssh-pipe with full-duplex stdin, separate
// stdout/stderr and shell -c semantics. The returned session owns the stream.
// ctx bounds the HELLO/ACK handshake only; after OpenStdio returns,
// cancellation is through StdioSession.Close or StdioSession.Wait(ctx).
func (c *Client) OpenStdio(ctx context.Context, req StdioRequest) (*StdioSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := validateCommand(req.Command); err != nil {
		_ = c.Close()
		return nil, err
	}
	login := req.LoginShell
	ack, err := c.handshake(ctx, helloMetadata{
		Protocol:         c.cfg.Protocol,
		Token:            c.cfg.Token,
		Op:               OpStdio,
		Command:          req.Command,
		LoginShell:       &login,
		StdinFlowControl: true,
	})
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return newStdioSession(c, ack.StdinWindow), nil
}

// OpenSFTP starts the helper's trusted sftp-server and bridges its raw stdio
// over the RPC stream. The returned session owns the stream. ctx bounds the
// HELLO/ACK handshake only; after OpenSFTP returns, cancellation is through
// SFTPSession.Close or SFTPSession.Wait(ctx).
func (c *Client) OpenSFTP(ctx context.Context) (*SFTPSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	ack, err := c.handshake(ctx, helloMetadata{
		Protocol:         c.cfg.Protocol,
		Token:            c.cfg.Token,
		Op:               OpSFTP,
		StdinFlowControl: true,
	})
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return newSFTPSession(c, ack.StdinWindow), nil
}

// OpenTCP asks the helper to connect to targetHost:targetPort from the asset
// and returns a bidirectional TCP session with independent half-close. The
// helper sends ACK only after the target connection succeeds. ctx bounds the
// connection and HELLO/ACK handshake only; after OpenTCP returns, use the
// session's Close or CloseWrite.
func (c *Client) OpenTCP(ctx context.Context, target TCPRequest) (*TCPSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.claim(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := validateTCPRequest(target); err != nil {
		_ = c.Close()
		return nil, err
	}
	ack, err := c.handshake(ctx, helloMetadata{
		Protocol:         c.cfg.Protocol,
		Token:            c.cfg.Token,
		Op:               OpTCP,
		TargetHost:       target.Host,
		TargetPort:       target.Port,
		StdinFlowControl: true,
	})
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return newTCPSession(c, ack.StdinWindow), nil
}
