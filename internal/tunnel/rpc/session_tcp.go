package rpc

import (
	"fmt"
	"io"
	"sync"
)

// TCPSession is one raw TCP stream to a target dialed by the helper. Read and
// Write carry arbitrary bytes. CloseWrite sends EOF only toward the target;
// EOF from Read means the target half-closed its output while the session can
// still send. Close aborts both directions. A clean end-of-stream is reported
// once both directions have ended.
type TCPSession struct {
	c    *Client
	base *sessionBase

	outR *io.PipeReader
	outW *io.PipeWriter

	outOnce   sync.Once
	closeOnce sync.Once
	cwMu      sync.Mutex
	cwDone    bool
	cwErr     error
}

func newTCPSession(c *Client, stdinWindow int) *TCPSession {
	outR, outW := io.Pipe()
	s := &TCPSession{
		c: c, base: newSessionBase(c, stdinWindow),
		outR: outR, outW: outW,
	}
	go s.pump()
	return s
}

func (s *TCPSession) closeOutput(err error) {
	s.outOnce.Do(func() {
		if err != nil {
			_ = s.outW.CloseWithError(err)
		} else {
			_ = s.outW.Close()
		}
	})
}

func (s *TCPSession) finish(status ExitStatus, err error) {
	s.base.markClosed()
	s.base.markDone(status, err)
	s.closeOutput(err)
	_ = s.c.Close()
}

func (s *TCPSession) pump() {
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
		case FrameStdoutEOF:
			// The target half-closed its output. Keep reading control frames
			// and keep accepting writes until the helper reports completion.
			s.closeOutput(nil)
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
		default:
			s.finish(ExitStatus{}, fmt.Errorf("%w: unexpected %s frame in tcp session", ErrProtocol, frameTypeName(typ)))
			return
		}
	}
}

// Read returns bytes from the target. It returns io.EOF after the target
// half-closes its output, even while Write remains available.
func (s *TCPSession) Read(p []byte) (int, error) {
	return pipeReader{s.outR}.Read(p)
}

// Write sends bytes toward the target.
func (s *TCPSession) Write(p []byte) (int, error) {
	return s.base.writeStdin(p)
}

// CloseWrite sends EOF toward the target without closing the other direction.
// It is idempotent.
func (s *TCPSession) CloseWrite() error {
	s.cwMu.Lock()
	defer s.cwMu.Unlock()
	if s.cwDone {
		return s.cwErr
	}
	s.cwDone = true
	s.cwErr = s.base.closeWrite()
	return s.cwErr
}

// Close aborts the TCP operation in both directions.
func (s *TCPSession) Close() error {
	s.closeOnce.Do(func() {
		s.base.markClosed()
		s.base.sendCancel()
		_ = s.c.Close()
		_ = s.outR.Close()
	})
	return nil
}

var _ io.ReadWriteCloser = (*TCPSession)(nil)
