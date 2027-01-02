//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

const (
	defaultTerminateGrace   = 3 * time.Second
	defaultHandshakeTimeout = 10 * time.Second
)

// ServerConfig configures the asset-side RPC handler that the helper runs for
// every accepted loopback connection.
type ServerConfig struct {
	// Token is the per-tunnel RPC token. It must be MinTokenLength..
	// MaxTokenLength printable characters. It is compared in constant time and
	// never appears in errors or logs.
	Token string
	// Build is the helper's verified build identity. It is required and is
	// echoed in every ACK so the client can confirm it reached the expected
	// helper.
	Build buildinfo.Info
	// Protocol is the RPC protocol version to accept. Zero selects
	// ProtocolVersion; any other unsupported value is rejected by NewHandler.
	Protocol int
	// Shell optionally overrides the user shell used by exec, pty and stdio.
	// Empty selects $SHELL and then /bin/bash. The RPC client never chooses
	// the shell.
	Shell string
	// SFTPPath optionally overrides the trusted sftp-server executable. It
	// must be an absolute path; empty probes DefaultSFTPCandidates. No PATH
	// lookup or shell is ever used.
	SFTPPath string
	// StdinWindow is the stdin byte-credit window advertised to
	// flow-controlled clients and the byte bound of the legacy stdin queue.
	// Zero selects DefaultStdinWindow. Tunable via `jms serve --stdin-window`.
	StdinWindow int
	// TerminateGrace bounds the wait between SIGTERM and SIGKILL when a
	// process group is cleaned up after cancellation, client loss or helper
	// shutdown. Zero selects three seconds.
	TerminateGrace time.Duration
	// HandshakeTimeout bounds how long a new connection may take to send its
	// HELLO frame. Zero selects ten seconds.
	HandshakeTimeout time.Duration
	// ShutdownRequested, when non-nil, is called in its own goroutine after a
	// SHUTDOWN request has been acknowledged. The helper uses it to stop
	// accepting connections and cancel active operations. It must return
	// promptly.
	ShutdownRequested func()
	// Admission, when non-nil, reserves capacity after an authenticated HELLO
	// and before the ACK. Returning ok=false closes the stream without an ACK.
	// The returned release function, when non-nil, runs exactly once after the
	// connection handler ends. It lets the helper keep a reserved slot for a
	// short-lived PING outside its data-operation connection limit.
	Admission func(operation string) (release func(), ok bool)
}

// Handler serves the asset-side end of the tunnel RPC for every accepted
// connection. One Handler is shared by all connections; each call to Serve
// owns one stream and runs at most one operation on it.
type Handler struct {
	cfg ServerConfig
}

// NewHandler validates cfg and returns a Handler.
func NewHandler(cfg ServerConfig) (*Handler, error) {
	if !validTokenLength(cfg.Token) {
		return nil, fmt.Errorf("rpc: server token must be %d..%d printable characters", MinTokenLength, MaxTokenLength)
	}
	if err := cfg.Build.Validate(); err != nil {
		return nil, fmt.Errorf("rpc: invalid helper build identity: %w", err)
	}
	if cfg.Protocol == 0 {
		cfg.Protocol = ProtocolVersion
	}
	if err := CheckProtocol(cfg.Protocol); err != nil {
		return nil, err
	}
	if cfg.TerminateGrace < 0 || cfg.HandshakeTimeout < 0 {
		return nil, errors.New("rpc: timeouts must not be negative")
	}
	if cfg.TerminateGrace == 0 {
		cfg.TerminateGrace = defaultTerminateGrace
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = defaultHandshakeTimeout
	}
	if cfg.StdinWindow == 0 {
		cfg.StdinWindow = DefaultStdinWindow
	}
	if err := ValidateStdinWindow(cfg.StdinWindow); err != nil {
		return nil, fmt.Errorf("rpc: %w", err)
	}
	if cfg.SFTPPath != "" && !filepath.IsAbs(cfg.SFTPPath) {
		return nil, errors.New("rpc: sftp-server override must be an absolute path")
	}
	return &Handler{cfg: cfg}, nil
}

// readHello reads the first frame with the handshake timeout and context
// cancellation. The read runs in a goroutine so neither a silent peer nor a
// stream without deadlines can pin the handler; Serve closes the stream on
// every return, which unblocks it.
func (h *Handler) readHello(ctx context.Context, reader *FrameReader) (FrameType, []byte, error) {
	type result struct {
		typ     FrameType
		payload []byte
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		typ, payload, err := reader.ReadFrame()
		ch <- result{typ: typ, payload: payload, err: err}
	}()
	timer := time.NewTimer(h.cfg.HandshakeTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.typ, res.payload, res.err
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-timer.C:
		return 0, nil, fmt.Errorf("%w: timed out waiting for HELLO", ErrHandshake)
	}
}

// helloRejection carries the ERROR frame fields and the internal error for a
// rejected HELLO.
type helloRejection struct {
	code    string
	message string
	err     error
}

// parseHello decodes and authenticates HELLO metadata. Frame decoding errors
// and bad metadata map to bad_request, a wrong protocol to protocol_mismatch,
// a wrong token to auth_failed and an unknown operation to unknown_operation.
// Messages never echo the token or metadata content.
func (h *Handler) parseHello(payload []byte) (*helloMetadata, *helloRejection) {
	var meta helloMetadata
	if err := decodeJSONObject(payload, &meta); err != nil {
		return nil, &helloRejection{code: ErrorCodeBadRequest, message: "invalid HELLO metadata", err: err}
	}
	if err := CheckProtocol(meta.Protocol); err != nil {
		return nil, &helloRejection{code: ErrorCodeProtocol, message: "incompatible RPC protocol", err: err}
	}
	if !tokenMatches(meta.Token, h.cfg.Token) {
		return nil, &helloRejection{code: ErrorCodeAuth, message: "authentication failed", err: ErrAuth}
	}
	switch meta.Op {
	case OpPing, OpShutdown, OpExec, OpPTY, OpStdio, OpSFTP, OpTCP:
	default:
		return nil, &helloRejection{
			code:    ErrorCodeUnknownOp,
			message: "unknown tunnel operation",
			err:     fmt.Errorf("%w: unknown operation", ErrProtocol),
		}
	}
	return &meta, nil
}

// sendAck writes the ACK metadata for this handler. stdinWindow is the initial
// stdin byte credit when the client opted into stdin flow control; zero omits
// flow control from the ACK.
func (h *Handler) sendAck(writer *FrameWriter, stdinWindow int) error {
	payload, err := encodeMetadata(ackMetadata{
		Protocol:     h.cfg.Protocol,
		Build:        h.cfg.Build,
		Capabilities: Capabilities(),
		StdinWindow:  stdinWindow,
	})
	if err != nil {
		return err
	}
	return writer.WriteFrame(FrameAck, payload)
}

// writeErrorFrame writes one ERROR frame. The message must never contain the
// token, command input or output.
func writeErrorFrame(writer *FrameWriter, code, message string) error {
	payload, err := encodeServerError(code, message)
	if err != nil {
		return err
	}
	return writer.WriteFrame(FrameError, payload)
}

// Serve authenticates and serves one RPC connection. It reads exactly one
// HELLO, starts the requested operation, sends ACK or ERROR, streams output
// and sends EXIT, then closes stream.
//
// Serve returns nil after a completed operation (including a client-requested
// cancel), an error matching ctx.Err() when ctx was cancelled, an error
// matching ErrAuth/ErrIncompatibleProtocol/ErrProtocol for a rejected HELLO,
// or a stream error when the client vanished. In every case the started
// process group has been cleaned up before Serve returns.
func (h *Handler) Serve(ctx context.Context, stream io.ReadWriteCloser) error {
	if h == nil {
		if stream != nil {
			_ = stream.Close()
		}
		return errors.New("rpc: nil handler")
	}
	if stream == nil {
		return errors.New("rpc: nil stream")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		_ = stream.Close()
		return err
	}
	reader := NewFrameReader(stream)
	writer := NewFrameWriter(stream)
	defer func() { _ = stream.Close() }()

	typ, payload, err := h.readHello(ctx, reader)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: %v", ErrHandshake, err)
		}
		if errors.Is(err, ErrHandshake) || errors.Is(err, ErrProtocol) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: read HELLO: %v", ErrHandshake, err)
	}
	if typ != FrameHello {
		_ = writeErrorFrame(writer, ErrorCodeBadRequest, "first frame must be HELLO")
		return fmt.Errorf("%w: first frame is %s, want hello", ErrProtocol, frameTypeName(typ))
	}
	hello, rejection := h.parseHello(payload)
	if rejection != nil {
		_ = writeErrorFrame(writer, rejection.code, rejection.message)
		return rejection.err
	}
	if h.cfg.Admission != nil {
		release, ok := h.cfg.Admission(hello.Op)
		if !ok {
			return fmt.Errorf("%w: connection capacity is full", ErrHandshake)
		}
		if release != nil {
			defer release()
		}
	}
	switch hello.Op {
	case OpPing:
		if err := h.sendAck(writer, 0); err != nil {
			return err
		}
		return writer.WriteFrame(FramePong, nil)
	case OpShutdown:
		if err := h.sendAck(writer, 0); err != nil {
			return err
		}
		if h.cfg.ShutdownRequested != nil {
			go h.cfg.ShutdownRequested()
		}
		return nil
	default:
		return h.serveOperation(ctx, reader, writer, hello)
	}
}

// serveOperation dispatches an authenticated data operation.
func (h *Handler) serveOperation(ctx context.Context, reader *FrameReader, writer *FrameWriter, hello *helloMetadata) error {
	switch hello.Op {
	case OpExec:
		return h.serveExec(ctx, reader, writer, hello)
	case OpPTY:
		return h.servePTY(ctx, reader, writer, hello)
	case OpStdio:
		return h.serveStdio(ctx, reader, writer, hello)
	case OpSFTP:
		return h.serveSFTP(ctx, reader, writer, hello)
	case OpTCP:
		return h.serveTCP(ctx, reader, writer, hello)
	default:
		return fmt.Errorf("%w: unknown operation", ErrProtocol)
	}
}
