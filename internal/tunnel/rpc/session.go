package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// sessionBase holds the result and lifecycle state shared by the client
// session types. The pump goroutine records the final ExitStatus and error
// through markDone; Wait and Read observe them.
type sessionBase struct {
	c *Client

	done       chan struct{}
	finishOnce sync.Once

	mu     sync.Mutex
	status ExitStatus
	err    error
	closed bool
}

// newSessionBase returns a base bound to c.
func newSessionBase(c *Client) sessionBase {
	return sessionBase{c: c, done: make(chan struct{})}
}

// markDone records the final result exactly once and closes done.
func (b *sessionBase) markDone(status ExitStatus, err error) {
	b.finishOnce.Do(func() {
		b.mu.Lock()
		b.status = status
		b.err = err
		b.mu.Unlock()
		close(b.done)
	})
}

// result returns the recorded final result.
func (b *sessionBase) result() (ExitStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status, b.err
}

// isClosed reports whether Close has been called (or the pump failed because
// the session was closed).
func (b *sessionBase) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// markClosed records that Close was called and returns whether it was already
// closed.
func (b *sessionBase) markClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	was := b.closed
	b.closed = true
	return was
}

// sendCancel sends a best-effort CANCEL frame.
func (b *sessionBase) sendCancel() {
	_ = b.c.writer.WriteFrame(FrameCancel, nil)
}

// readFailure classifies a frame read failure: after Close it is an ordinary
// session close, otherwise a stream failure.
func (b *sessionBase) readFailure(err error) error {
	if b.isClosed() {
		return ErrSessionClosed
	}
	return streamReadError(err)
}

// outputWriteFailure classifies a failure while delivering output into a local
// pipe. Local readers are only closed by Close, so a closed pipe means the
// session was closed; any other error is a local pipe failure.
func (b *sessionBase) outputWriteFailure(err error) error {
	if b.isClosed() {
		return ErrSessionClosed
	}
	return fmt.Errorf("rpc: write session output: %w", err)
}

// writeStdin sends p in STDIN frames of at most ChunkSize bytes. It returns the
// number of bytes sent before any error.
func (b *sessionBase) writeStdin(p []byte) (int, error) {
	if b.isClosed() {
		return 0, ErrSessionClosed
	}
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > ChunkSize {
			n = ChunkSize
		}
		if err := b.c.writer.WriteFrame(FrameStdin, p[:n]); err != nil {
			if b.isClosed() {
				return written, ErrSessionClosed
			}
			return written, fmt.Errorf("%w: send stdin: %v", ErrStreamClosed, err)
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// wait blocks until the session finishes or ctx is done. On cancellation it
// sends CANCEL, waits up to ClientConfig.CancelGrace for EXIT, and closes the
// session if the helper does not respond in time. The returned error wraps
// ctx.Err() when the wait ended because of cancellation, with any observed
// exit status preserved.
func (b *sessionBase) wait(ctx context.Context, cancel func(), closeFn func()) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-b.done:
		return b.result()
	default:
	}
	select {
	case <-b.done:
		return b.result()
	case <-ctx.Done():
		cancel()
		timer := time.NewTimer(b.c.cfg.CancelGrace)
		defer timer.Stop()
		select {
		case <-b.done:
			status, err := b.result()
			if err == nil {
				return status, ctx.Err()
			}
			if errors.Is(err, ErrSessionClosed) {
				return status, ctx.Err()
			}
			return status, fmt.Errorf("%w: %v", ctx.Err(), err)
		case <-timer.C:
			closeFn()
			return ExitStatus{}, ctx.Err()
		}
	}
}

// pipeReader adapts an io.PipeReader so that a locally closed pipe (Close was
// called) reads as ErrSessionClosed rather than io.ErrClosedPipe. A clean
// remote exit reads as io.EOF and a remote failure reads as its own error.
type pipeReader struct {
	r *io.PipeReader
}

// Read implements io.Reader.
func (p pipeReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if errors.Is(err, io.ErrClosedPipe) {
		return n, ErrSessionClosed
	}
	return n, err
}
