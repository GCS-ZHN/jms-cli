package rpc

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// PTYSession is an interactive pty shell driven over one RPC connection. It
// implements the transport shape required by console.Remote: Read returns
// merged stdout/stderr output, Write sends stdin, Resize updates the remote
// window, and Close ends the session. Wait reports the exit status.
//
// Output is delivered through a bounded pipe. Unread output applies
// backpressure to the helper and the remote shell; callers must consume Read
// or call Close to abort.
type PTYSession struct {
	c         *Client
	base      *sessionBase
	outR      *io.PipeReader
	outW      *io.PipeWriter
	closeOnce sync.Once
}

// newPTYSession starts the frame pump for an already-acknowledged pty session.
func newPTYSession(c *Client, stdinWindow int) *PTYSession {
	outR, outW := io.Pipe()
	s := &PTYSession{c: c, base: newSessionBase(c, stdinWindow), outR: outR, outW: outW}
	go s.pump()
	return s
}

// finish records the final result, propagates it to Read and releases the
// stream.
func (s *PTYSession) finish(status ExitStatus, err error) {
	// The session is over: later writes, resizes and half-closes report
	// ErrSessionClosed rather than touching a released stream.
	s.base.markClosed()
	s.base.markDone(status, err)
	if err != nil {
		_ = s.outW.CloseWithError(err)
	} else {
		_ = s.outW.Close()
	}
	_ = s.c.Close()
}

// pump reads frames until EXIT, ERROR, stream failure or session close.
func (s *PTYSession) pump() {
	for {
		typ, payload, err := s.c.reader.ReadFrame()
		if err != nil {
			s.finish(ExitStatus{}, s.base.readFailure(err))
			return
		}
		switch typ {
		case FrameStdout:
			if _, werr := s.outW.Write(payload); werr != nil {
				s.finish(ExitStatus{}, s.base.outputWriteFailure(werr))
				return
			}
		case FrameStdinWindow:
			if werr := s.base.addStdinWindow(payload); werr != nil {
				s.finish(ExitStatus{}, werr)
				return
			}
		case FrameStdinClosed:
			s.base.markStdinClosed()
		case FrameExit:
			status, derr := decodeExit(payload)
			if derr != nil {
				s.finish(ExitStatus{}, derr)
			} else {
				s.finish(status, nil)
			}
			return
		case FrameError:
			s.finish(ExitStatus{}, serverErrorFromPayload(payload))
			return
		case FramePing:
			_ = s.c.writer.WriteFrame(FramePong, nil)
		case FramePong:
			// Ignore stray PONG frames.
		default:
			s.finish(ExitStatus{}, fmt.Errorf("%w: unexpected %s frame in pty session", ErrProtocol, frameTypeName(typ)))
			return
		}
	}
}

// Read returns merged pty output. It returns io.EOF after a clean remote exit,
// the session error after a failure and ErrSessionClosed after Close.
func (s *PTYSession) Read(p []byte) (int, error) {
	return pipeReader{s.outR}.Read(p)
}

// Write sends input to the pty. Large writes are split into bounded STDIN
// frames. It returns the number of bytes accepted into frames.
func (s *PTYSession) Write(p []byte) (int, error) {
	return s.base.writeStdin(p)
}

// Resize reports a new terminal size (cols columns, rows lines). Zero values
// select the defaults; values outside 1..65535 are rejected locally.
func (s *PTYSession) Resize(cols, rows int) error {
	cols, rows, err := normalizeResize(cols, rows)
	if err != nil {
		return err
	}
	if s.base.isClosed() {
		return ErrSessionClosed
	}
	payload, err := encodeMetadata(resizeMetadata{Width: cols, Height: rows})
	if err != nil {
		return err
	}
	if err := s.c.writer.WriteFrame(FrameResize, payload); err != nil {
		if s.base.isClosed() {
			return ErrSessionClosed
		}
		return fmt.Errorf("%w: send resize: %v", ErrStreamClosed, err)
	}
	return nil
}

// Close ends the session: it marks the session closed, sends a best-effort
// CANCEL, closes the RPC stream and closes the local output pipe. It is
// idempotent and does not block waiting for the remote shell. If EXIT was
// already observed, Wait still returns that status.
func (s *PTYSession) Close() error {
	s.closeOnce.Do(func() {
		s.base.markClosed()
		s.base.sendCancel()
		_ = s.c.Close()
		_ = s.outR.Close()
	})
	return nil
}

// Wait blocks until the remote shell exits, then returns its exit status. A
// non-zero exit is a normal result with a nil error. A stream failure or
// ErrSessionClosed (Close before EXIT) is returned as the error.
//
// If ctx is cancelled first, Wait sends CANCEL and waits up to
// ClientConfig.CancelGrace for EXIT, returning the observed status together
// with ctx.Err(); when no EXIT arrives it closes the session and returns
// ctx.Err().
func (s *PTYSession) Wait(ctx context.Context) (ExitStatus, error) {
	return s.base.wait(ctx, s.base.sendCancel, func() { _ = s.Close() })
}
