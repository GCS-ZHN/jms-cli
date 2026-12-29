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

	stdinMu        sync.Mutex
	stdinCredit    int64
	stdinWindowMax int64
	stdinErr       error
	stdinFlow      bool
	stdinSignal    chan struct{}
	stdinStop      chan struct{}
	stdinStopOnce  sync.Once
	stdinWriteMu   sync.Mutex
	stdinEOF       bool
}

// newSessionBase returns a base bound to c. stdinWindow is the initial stdin
// byte credit the helper advertised in ACK; zero selects the legacy no-credit
// mode used by older helpers that do not negotiate flow control.
func newSessionBase(c *Client, stdinWindow int) *sessionBase {
	b := &sessionBase{
		c:         c,
		done:      make(chan struct{}),
		stdinStop: make(chan struct{}),
	}
	if stdinWindow > 0 {
		b.stdinFlow = true
		b.stdinCredit = int64(stdinWindow)
		b.stdinWindowMax = int64(stdinWindow)
		b.stdinSignal = make(chan struct{}, 1)
	}
	return b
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
	was := b.closed
	b.closed = true
	b.mu.Unlock()
	b.stdinStopOnce.Do(func() { close(b.stdinStop) })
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

// addStdinWindow decodes a STDIN_WINDOW frame and returns byte credit to a
// waiting stdin writer. A window frame is valid only after flow control was
// negotiated; malformed, non-positive, or over-limit credit is a protocol
// error.
func (b *sessionBase) addStdinWindow(payload []byte) error {
	if !b.stdinFlow {
		return fmt.Errorf("%w: unexpected stdin window frame", ErrProtocol)
	}
	var msg stdinWindowMetadata
	if err := decodeJSONObject(payload, &msg); err != nil {
		return err
	}
	if msg.Bytes <= 0 || msg.Bytes > MaxStdinWindow {
		return fmt.Errorf("%w: invalid stdin window update %d", ErrProtocol, msg.Bytes)
	}
	b.stdinMu.Lock()
	if int64(msg.Bytes) > b.stdinWindowMax-b.stdinCredit {
		b.stdinMu.Unlock()
		return fmt.Errorf("%w: stdin window credit exceeds the negotiated window", ErrProtocol)
	}
	b.stdinCredit += int64(msg.Bytes)
	b.stdinMu.Unlock()
	select {
	case b.stdinSignal <- struct{}{}:
	default:
	}
	return nil
}

// markStdinClosed records that the remote process closed its stdin and wakes a
// writer blocked on credit.
func (b *sessionBase) markStdinClosed() {
	b.stdinMu.Lock()
	if b.stdinErr == nil {
		b.stdinErr = ErrStdinClosed
	}
	b.stdinMu.Unlock()
	select {
	case b.stdinSignal <- struct{}{}:
	default:
	}
}

// takeStdinCredit waits until byte credit is available, takes up to limit
// bytes, and returns the session error when the session closes or the remote
// process closes stdin. It never holds a lock or the stream writer while
// waiting, so CANCEL/PING frames and Close can still make progress while the
// helper applies backpressure.
func (b *sessionBase) takeStdinCredit(limit int) (int, error) {
	for {
		b.stdinMu.Lock()
		if b.stdinErr != nil {
			err := b.stdinErr
			b.stdinMu.Unlock()
			return 0, err
		}
		if b.stdinCredit > 0 {
			take := limit
			if int64(take) > b.stdinCredit {
				take = int(b.stdinCredit)
			}
			b.stdinCredit -= int64(take)
			b.stdinMu.Unlock()
			return take, nil
		}
		b.stdinMu.Unlock()
		if b.isClosed() {
			return 0, ErrSessionClosed
		}
		select {
		case <-b.stdinSignal:
		case <-b.stdinStop:
			return 0, ErrSessionClosed
		case <-b.done:
			return 0, ErrSessionClosed
		}
	}
}

// writeStdin sends p in STDIN frames of at most ChunkSize bytes. When flow
// control was negotiated it first waits for helper credit, so a slow remote
// consumer applies backpressure instead of overflowing the helper queue. It
// returns the number of bytes sent before any error.
func (b *sessionBase) writeStdin(p []byte) (int, error) {
	b.stdinWriteMu.Lock()
	defer b.stdinWriteMu.Unlock()
	if b.isClosed() {
		return 0, ErrSessionClosed
	}
	if b.stdinEOF {
		return 0, fmt.Errorf("%w: stdin already half-closed", ErrSessionClosed)
	}
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > ChunkSize {
			n = ChunkSize
		}
		if b.stdinFlow {
			take, err := b.takeStdinCredit(n)
			if err != nil {
				return written, err
			}
			n = take
		}
		if b.isClosed() {
			return written, ErrSessionClosed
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

// closeWrite sends the stdin half-close frame after any in-flight Write
// completes. Session wrappers keep the idempotent first-error semantics.
func (b *sessionBase) closeWrite() error {
	b.stdinWriteMu.Lock()
	defer b.stdinWriteMu.Unlock()
	if b.stdinEOF {
		return nil
	}
	b.stdinEOF = true
	if b.isClosed() {
		return ErrSessionClosed
	}
	if err := b.c.writer.WriteFrame(FrameStdioEOF, nil); err != nil {
		if b.isClosed() {
			return ErrSessionClosed
		}
		return fmt.Errorf("%w: send stdin EOF: %v", ErrStreamClosed, err)
	}
	return nil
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
