package rpc

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// sftpStderrLimit bounds the sftp-server stderr tail kept for diagnostics.
const sftpStderrLimit = 32 * 1024

// SFTPSession is one raw SFTP byte stream: Read returns the sftp-server's
// stdout, Write sends its stdin, CloseWrite half-closes stdin and Close aborts
// the server. It owns the RPC stream and is designed to be passed to
// sftp.NewClientPipe(session, session).
//
// sftp-server stderr is drained by the client pump and never mixed with the raw
// SFTP stream; the most recent bytes (at most sftpStderrLimit) are available
// through StderrTail for diagnostics.
type SFTPSession struct {
	c    *Client
	base *sessionBase

	outR *io.PipeReader
	outW *io.PipeWriter

	closeOnce sync.Once

	cwMu   sync.Mutex
	cwDone bool
	cwErr  error

	stderrMu  sync.Mutex
	stderrBuf []byte
}

// newSFTPSession starts the frame pump for an already-acknowledged sftp
// session. stdinWindow is the helper's initial stdin byte credit; zero selects
// legacy no-credit behavior.
func newSFTPSession(c *Client, stdinWindow int) *SFTPSession {
	outR, outW := io.Pipe()
	s := &SFTPSession{
		c:    c,
		base: newSessionBase(c, stdinWindow),
		outR: outR,
		outW: outW,
	}
	go s.pump()
	return s
}

// appendStderr records stderr bytes, keeping only the trailing window.
func (s *SFTPSession) appendStderr(data []byte) {
	s.stderrMu.Lock()
	defer s.stderrMu.Unlock()
	if len(data) >= sftpStderrLimit {
		s.stderrBuf = append([]byte(nil), data[len(data)-sftpStderrLimit:]...)
		return
	}
	s.stderrBuf = append(s.stderrBuf, data...)
	if over := len(s.stderrBuf) - sftpStderrLimit; over > 0 {
		s.stderrBuf = append([]byte(nil), s.stderrBuf[over:]...)
	}
}

// finish records the final result, propagates it to Read and releases the
// stream.
func (s *SFTPSession) finish(status ExitStatus, err error) {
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

// pump reads frames until EXIT, ERROR, stream failure or session close. Raw
// SFTP bytes go to the output pipe; stderr is drained into a bounded tail and
// never enters that pipe.
func (s *SFTPSession) pump() {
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
			s.appendStderr(payload)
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
			s.finish(ExitStatus{}, fmt.Errorf("%w: unexpected %s frame in sftp session", ErrProtocol, frameTypeName(typ)))
			return
		}
	}
}

// Read returns raw SFTP bytes from sftp-server stdout. It returns io.EOF after
// a clean exit, the session error after a failure and ErrSessionClosed after
// Close.
func (s *SFTPSession) Read(p []byte) (int, error) {
	return pipeReader{s.outR}.Read(p)
}

// Write sends raw SFTP bytes to sftp-server stdin in bounded frames. It
// returns the number of bytes accepted into frames.
func (s *SFTPSession) Write(p []byte) (int, error) {
	return s.base.writeStdin(p)
}

// CloseWrite half-closes sftp-server stdin so the server sees EOF and exits
// after flushing. It is idempotent and returns ErrSessionClosed if the session
// was aborted with Close.
func (s *SFTPSession) CloseWrite() error {
	s.cwMu.Lock()
	defer s.cwMu.Unlock()
	if s.cwDone {
		return s.cwErr
	}
	s.cwDone = true
	s.cwErr = s.base.closeWrite()
	return s.cwErr
}

// Close aborts the sftp-server: it marks the session closed, sends a
// best-effort CANCEL, closes the RPC stream and closes the local output pipe.
// It is idempotent. For a graceful shutdown, call CloseWrite and Wait instead.
func (s *SFTPSession) Close() error {
	s.closeOnce.Do(func() {
		s.base.markClosed()
		s.base.sendCancel()
		_ = s.c.Close()
		_ = s.outR.Close()
	})
	return nil
}

// Wait blocks until sftp-server exits. A non-zero exit is a normal result with
// a nil error. A stream failure or ErrSessionClosed (Close before EXIT) is
// returned as the error.
//
// If ctx is cancelled first, Wait sends CANCEL and waits up to
// ClientConfig.CancelGrace for EXIT, returning the observed status together
// with ctx.Err(); when no EXIT arrives it closes the session and returns
// ctx.Err().
func (s *SFTPSession) Wait(ctx context.Context) (ExitStatus, error) {
	return s.base.wait(ctx, s.base.sendCancel, func() { _ = s.Close() })
}

// StderrTail returns a copy of the most recent sftp-server stderr bytes, up to
// 32 KiB. It is safe to call concurrently with the session pump.
func (s *SFTPSession) StderrTail() []byte {
	s.stderrMu.Lock()
	defer s.stderrMu.Unlock()
	return append([]byte(nil), s.stderrBuf...)
}

var (
	_ io.ReadWriteCloser = (*SFTPSession)(nil)
	_ io.ReadWriteCloser = (*PTYSession)(nil)
)
