//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// tcpTargetDialTimeout bounds the asset-side target connection before ACK.
const tcpTargetDialTimeout = 15 * time.Second

// serveTCP connects to a target from the asset and bridges arbitrary TCP bytes
// over framed RPC. KoKo does not reliably preserve SSH channel half-close, so
// directional EOF is explicit: STDIN_EOF closes only the target write half and
// STDOUT_EOF closes only the client read half. The target socket is always
// closed before this operation returns.
func (h *Handler) serveTCP(ctx context.Context, reader *FrameReader, writer *FrameWriter, hello *helloMetadata) error {
	target := TCPRequest{Host: hello.TargetHost, Port: hello.TargetPort}
	if err := validateTCPRequest(target); err != nil {
		_ = writeErrorFrame(writer, ErrorCodeBadRequest, "invalid TCP target")
		return err
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, tcpTargetDialTimeout)
	defer cancelDial()
	raw, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", net.JoinHostPort(target.Host, fmt.Sprintf("%d", target.Port)))
	if err != nil {
		_ = writeErrorFrame(writer, ErrorCodeTCPFailed, "cannot connect to TCP target")
		return fmt.Errorf("%w: connect target: %v", ErrStreamClosed, err)
	}
	conn, ok := raw.(*net.TCPConn)
	if !ok {
		_ = raw.Close()
		_ = writeErrorFrame(writer, ErrorCodeTCPFailed, "target is not a TCP connection")
		return fmt.Errorf("%w: target is not TCP", ErrProtocol)
	}
	defer conn.Close()

	stdinWindow := stdinFlowWindow(hello, true, h.cfg.StdinWindow)
	o := newOpState(ctx, h, reader, writer, stdinWindow > 0)
	if err := h.sendAck(writer, stdinWindow); err != nil {
		return err
	}
	defer o.stopStdin()
	return o.serveTCPConnection(ctx, conn)
}

func (o *opState) serveTCPConnection(ctx context.Context, conn *net.TCPConn) error {
	outDone := make(chan struct{})
	inDone := make(chan struct{})
	go func() {
		defer close(outDone)
		o.tcpOutput(conn)
	}()
	go func() {
		defer close(inDone)
		o.tcpInput(conn)
	}()
	go o.controlLoop(controlOptions{allowStdin: true, allowEOF: true})

	outFinished := false
	inFinished := false
	for !outFinished || !inFinished {
		select {
		case <-outDone:
			outFinished = true
		case <-inDone:
			inFinished = true
		case <-o.cancelCh:
			_ = conn.Close()
			return o.outcome(o.reason())
		case <-ctx.Done():
			o.cancel(ctx.Err())
			_ = conn.Close()
			return ctx.Err()
		}
	}
	_ = conn.Close()
	// Both TCP directions ended cleanly. EXIT is only a session terminator; it
	// is not a process exit status.
	return o.sendExit(ExitStatus{})
}

// tcpInput writes queued stdin bytes toward the target with backpressure.
func (o *opState) tcpInput(conn *net.TCPConn) {
	buf := make([]byte, ChunkSize)
	for {
		n, eof, ok := o.stdinQ.take(buf)
		if ok {
			if eof {
				if err := conn.CloseWrite(); err != nil {
					o.sendError(ErrorCodeTCPFailed, "cannot half-close TCP target input")
					o.cancel(fmt.Errorf("%w: close target write: %v", errProtocolViolation, err))
				}
				return
			}
			if err := writeFull(conn, buf[:n]); err != nil {
				o.sendError(ErrorCodeTCPFailed, "TCP target write failed")
				o.cancel(fmt.Errorf("%w: target write: %v", errProtocolViolation, err))
				return
			}
			if err := o.grantStdin(n); err != nil {
				o.cancel(err)
				return
			}
			continue
		}
		select {
		case <-o.stdinStop:
			return
		case <-o.cancelCh:
			return
		case <-o.stdinQ.signal:
		}
	}
}

// tcpOutput forwards target bytes and emits STDIO_EOF before returning on a
// clean target read EOF. The other direction and control reader remain live.
func (o *opState) tcpOutput(conn *net.TCPConn) {
	buf := make([]byte, ChunkSize)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if werr := o.writer.WriteFrame(FrameStdout, buf[:n]); werr != nil {
				o.cancel(fmt.Errorf("%w: %v", errClientLost, werr))
				return
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			if werr := o.writer.WriteFrame(FrameStdoutEOF, nil); werr != nil {
				o.cancel(fmt.Errorf("%w: %v", errClientLost, werr))
			}
			return
		}
		o.sendError(ErrorCodeTCPFailed, "TCP target read failed")
		o.cancel(fmt.Errorf("%w: target read: %v", errProtocolViolation, err))
		return
	}
}
