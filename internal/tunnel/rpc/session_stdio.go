package rpc

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// StdioSession is one full-duplex ssh-pipe command stream: Read returns the
// command's stdout, Stderr returns its stderr, Write sends stdin, CloseWrite
// half-closes stdin (delivering EOF to the remote process) without ending
// output, and Wait reports the exit status. It owns the RPC stream.
//
// Read and Stderr are backed by bounded pipes. Callers must consume both
// concurrently; unread output applies backpressure to the helper and the
// remote command. Close aborts the operation and unblocks any pending Read.
type StdioSession struct {
	c    *Client
	base *sessionBase

	outR *io.PipeReader
	outW *io.PipeWriter
	errR *io.PipeReader
	errW *io.PipeWriter

	closeOnce sync.Once

	cwMu   sync.Mutex
	cwDone bool
	cwErr  error
}

// newStdioSession starts the frame pump for an already-acknowledged stdio
// session. stdinWindow is the helper's initial stdin byte credit; zero selects
// legacy no-credit behavior.
func newStdioSession(c *Client, stdinWindow int) *StdioSession {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	s := &StdioSession{
		c:    c,
		base: newSessionBase(c, stdinWindow),
		outR: outR,
		outW: outW,
		errR: errR,
		errW: errW,
	}
	go s.pump()
	return s
}

// finish records the final result, propagates it to both output readers and
// releases the stream.
func (s *StdioSession) finish(status ExitStatus, err error) {
	// The session is over: later writes, resizes and half-closes report
	// ErrSessionClosed rather than touching a released stream.
	s.base.markClosed()
	s.base.markDone(status, err)
	if err != nil {
		_ = s.outW.CloseWithError(err)
		_ = s.errW.CloseWithError(err)
	} else {
		_ = s.outW.Close()
		_ = s.errW.Close()
	}
	_ = s.c.Close()
}

// pump reads frames until EXIT, ERROR, stream failure or session close.
func (s *StdioSession) pump() {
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
		case FrameStderr:
			if _, werr := s.errW.Write(payload); werr != nil {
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
			s.finish(ExitStatus{}, fmt.Errorf("%w: unexpected %s frame in stdio session", ErrProtocol, frameTypeName(typ)))
			return
		}
	}
}

// Read returns the remote command's stdout. It returns io.EOF after a clean
// exit, the session error after a failure and ErrSessionClosed after Close.
func (s *StdioSession) Read(p []byte) (int, error) {
	return pipeReader{s.outR}.Read(p)
}

// Stderr returns the remote command's stderr as a reader. It must be consumed
// concurrently with Read. It returns io.EOF after a clean exit and the session
// error (or ErrSessionClosed) after Close or failure.
func (s *StdioSession) Stderr() io.Reader {
	return pipeReader{s.errR}
}

// Write sends stdin to the remote command in bounded frames. It returns the
// number of bytes accepted into frames.
func (s *StdioSession) Write(p []byte) (int, error) {
	return s.base.writeStdin(p)
}

// CloseWrite half-closes stdin: the remote process sees EOF on its input while
// stdout/stderr and the exit status remain available. It is idempotent. The
// first call's error is returned by later calls as well; ErrSessionClosed is
// returned if the session was already aborted with Close.
func (s *StdioSession) CloseWrite() error {
	s.cwMu.Lock()
	defer s.cwMu.Unlock()
	if s.cwDone {
		return s.cwErr
	}
	s.cwDone = true
	s.cwErr = s.base.closeWrite()
	return s.cwErr
}

// Close aborts the operation: it marks the session closed, sends a best-effort
// CANCEL, closes the RPC stream and closes both local output pipes. It is
// idempotent. Use CloseWrite followed by Wait for a graceful stdin EOF.
func (s *StdioSession) Close() error {
	s.closeOnce.Do(func() {
		s.base.markClosed()
		s.base.sendCancel()
		_ = s.c.Close()
		_ = s.outR.Close()
		_ = s.errR.Close()
	})
	return nil
}

// Wait blocks until the remote command exits. A non-zero exit is a normal
// result with a nil error. A stream failure or ErrSessionClosed (Close before
// EXIT) is returned as the error.
//
// If ctx is cancelled first, Wait sends CANCEL and waits up to
// ClientConfig.CancelGrace for EXIT, returning the observed status together
// with ctx.Err(); when no EXIT arrives it closes the session and returns
// ctx.Err().
func (s *StdioSession) Wait(ctx context.Context) (ExitStatus, error) {
	return s.base.wait(ctx, s.base.sendCancel, func() { _ = s.Close() })
}

var (
	_ io.ReadWriteCloser = (*StdioSession)(nil)
	_ io.Reader          = pipeReader{}
)
