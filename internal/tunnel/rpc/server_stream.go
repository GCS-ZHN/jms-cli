//go:build linux || darwin

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// defaultDrainGrace bounds how long the helper waits for output pumps to
	// drain a pipe or pty master after the process leader exits, and how long
	// it waits for output pumps to stop after closing their read ends.
	defaultDrainGrace = time.Second
)

// Internal cancellation reasons recorded by the server operation state.
var (
	errClientCancelled   = errors.New("rpc: client cancelled the operation")
	errClientLost        = errors.New("rpc: client closed the RPC stream")
	errProtocolViolation = errors.New("rpc: protocol violation")
	errStdinOverflow     = errors.New("rpc: stdin queue overflow")
)

// stdinQueue buffers stdin bytes and the half-close marker for one operation.
// It is byte-bounded rather than frame-bounded: a flow-controlled client may
// send many small frames (for example interactive keystrokes or small rsync
// protocol writes), so limiting queued frames would let a compliant client
// overflow long before it used its byte window. The byte limit equals the
// configured handler window (DefaultStdinWindow = 1 MiB by default), which
// also matches the old 32 x 32KiB frame budget for legacy clients. The
// half-close marker consumes no buffer space, so a client
// at its full window can still half-close stdin. The backing buffer is a ring
// that grows lazily up to the limit and is retained across chunks, so a large
// stream does not allocate once per 32 KiB frame.
type stdinQueue struct {
	mu     sync.Mutex
	buf    []byte
	head   int
	size   int
	eof    bool
	limit  int
	signal chan struct{}
}

// newStdinQueue returns an empty byte-bounded stdin queue.
func newStdinQueue(limit int) *stdinQueue {
	return &stdinQueue{limit: limit, signal: make(chan struct{}, 1)}
}

// growLocked grows the ring to at least need bytes, copying buffered data in
// logical order. The caller holds q.mu.
func (q *stdinQueue) growLocked(need int) {
	if len(q.buf) >= need {
		return
	}
	newCap := len(q.buf)
	if newCap == 0 {
		newCap = ChunkSize
		if newCap > q.limit {
			newCap = q.limit
		}
	}
	for newCap < need {
		newCap *= 2
		if newCap > q.limit {
			newCap = q.limit
		}
	}
	if newCap < need {
		newCap = need
	}
	nb := make([]byte, newCap)
	for i := 0; i < q.size; i++ {
		nb[i] = q.buf[(q.head+i)%len(q.buf)]
	}
	q.buf = nb
	q.head = 0
}

// push appends a copy of data to the ring unless doing so would exceed the
// byte limit. It never blocks the control loop.
func (q *stdinQueue) push(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	q.mu.Lock()
	if q.size+len(data) > q.limit {
		q.mu.Unlock()
		return false
	}
	q.growLocked(q.size + len(data))
	tail := (q.head + q.size) % len(q.buf)
	copied := copy(q.buf[tail:], data)
	if copied < len(data) {
		copy(q.buf, data[copied:])
	}
	q.size += len(data)
	q.mu.Unlock()
	q.notify()
	return true
}

// pushEOF records the half-close marker. It is idempotent.
func (q *stdinQueue) pushEOF() {
	q.mu.Lock()
	q.eof = true
	q.mu.Unlock()
	q.notify()
}

// take copies up to len(dst) buffered bytes into dst. With no buffered bytes
// it reports eof for a queued half-close, otherwise ok=false.
func (q *stdinQueue) take(dst []byte) (n int, eof, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.size > 0 {
		n = len(dst)
		if n > q.size {
			n = q.size
		}
		first := len(q.buf) - q.head
		if first > n {
			first = n
		}
		copied := copy(dst[:n], q.buf[q.head:q.head+first])
		if copied < n {
			copy(dst[copied:n], q.buf[:n-copied])
		}
		q.head += n
		if q.head >= len(q.buf) {
			q.head -= len(q.buf)
		}
		q.size -= n
		if q.size == 0 {
			q.head = 0
		}
		return n, false, true
	}
	if q.eof {
		return 0, true, true
	}
	return 0, false, false
}

// halfClosed reports whether a half-close marker was queued.
func (q *stdinQueue) halfClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.eof
}

// notify wakes a waiting stdin writer.
func (q *stdinQueue) notify() {
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

// outputStream pairs a parent-side read end with the frame type its bytes are
// sent as.
type outputStream struct {
	r     *os.File
	frame FrameType
}

// controlOptions selects which control frames an operation accepts.
type controlOptions struct {
	allowStdin bool
	allowEOF   bool
	onResize   func(cols, rows int)
}

// opState holds the shared state of one server-side operation: the frame
// writer, the cancellation latch and the bounded stdin queue.
type opState struct {
	h      *Handler
	ctx    context.Context
	reader *FrameReader
	writer *FrameWriter

	cancelOnce sync.Once
	cancelCh   chan struct{}
	cancelMu   sync.Mutex
	cancelErr  error

	stdinQ        *stdinQueue
	stdinStop     chan struct{}
	stdinStopOnce sync.Once
	stdinFlow     bool
	stdinClosed   atomic.Bool
}

// newOpState returns the per-operation state.
func newOpState(ctx context.Context, h *Handler, reader *FrameReader, writer *FrameWriter, stdinFlow bool) *opState {
	return &opState{
		h:         h,
		ctx:       ctx,
		reader:    reader,
		writer:    writer,
		cancelCh:  make(chan struct{}),
		stdinQ:    newStdinQueue(h.cfg.StdinWindow),
		stdinStop: make(chan struct{}),
		stdinFlow: stdinFlow,
	}
}

// cancel records the first cancellation reason and closes cancelCh.
func (o *opState) cancel(err error) {
	o.cancelOnce.Do(func() {
		o.cancelMu.Lock()
		o.cancelErr = err
		o.cancelMu.Unlock()
		close(o.cancelCh)
	})
}

// reason returns the recorded cancellation reason, or nil.
func (o *opState) reason() error {
	o.cancelMu.Lock()
	defer o.cancelMu.Unlock()
	return o.cancelErr
}

// stopStdin tells the stdin writer goroutine to stop.
func (o *opState) stopStdin() {
	o.stdinStopOnce.Do(func() { close(o.stdinStop) })
}

// sendExit writes one EXIT frame.
func (o *opState) sendExit(status ExitStatus) error {
	payload, err := encodeExit(status)
	if err != nil {
		return err
	}
	return o.writer.WriteFrame(FrameExit, payload)
}

// sendPong replies to a PING frame. Failures are ignored: the output pumps or
// the control reader will notice a dead stream and cancel the operation.
func (o *opState) sendPong() {
	_ = o.writer.WriteFrame(FramePong, nil)
}

// sendError writes one ERROR frame and ignores write failures.
func (o *opState) sendError(code, message string) {
	_ = writeErrorFrame(o.writer, code, message)
}

// enqueueStdin queues one stdin chunk without blocking the control loop. It
// returns false when the queue's byte limit would be exceeded. Flow-controlled
// clients never fill the queue because their outstanding bytes are bounded by
// the advertised window and the writer grants credit only after forwarding bytes,
// so the control loop stays responsive to CANCEL, PING and RESIZE. A legacy or
// noncompliant peer that exceeds the queue is still aborted with
// stdin_overflow.
func (o *opState) enqueueStdin(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	if o.stdinClosed.Load() && o.stdinFlow {
		// The remote process closed stdin; discard late bytes like writing to
		// a closed pipe while still letting the process finish and report
		// output. Legacy clients keep the old overflow behavior and never see
		// the negotiated STDIN_CLOSED frame.
		return true
	}
	return o.stdinQ.push(data)
}

// grantStdin returns stdin byte credit to a flow-controlled client after the
// stdin writer successfully forwarded n bytes to the child. It returns a
// client-lost error when the credit frame cannot be written.
func (o *opState) grantStdin(n int) error {
	if !o.stdinFlow || n <= 0 {
		return nil
	}
	select {
	case <-o.stdinStop:
		return nil
	default:
	}
	payload, err := encodeMetadata(stdinWindowMetadata{Bytes: n})
	if err != nil {
		return err
	}
	if err := o.writer.WriteFrame(FrameStdinWindow, payload); err != nil {
		return fmt.Errorf("%w: %v", errClientLost, err)
	}
	return nil
}

// enqueueStdinEOF queues the half-close marker once. Extra EOF frames are
// harmless no-ops. The marker needs no byte credit, so a flow-controlled
// client at its full window can always half-close.
func (o *opState) enqueueStdinEOF() bool {
	o.stdinQ.pushEOF()
	return true
}

// notifyStdinClosed tells a flow-controlled client that the remote process
// closed stdin, so a pending or future Write fails instead of waiting for
// credit that can never be consumed. Legacy clients do not receive this frame.
func (o *opState) notifyStdinClosed() {
	o.stdinClosed.Store(true)
	if !o.stdinFlow {
		return
	}
	select {
	case <-o.cancelCh:
		return
	default:
	}
	_ = o.writer.WriteFrame(FrameStdinClosed, nil)
}

// stdinWriter forwards queued stdin chunks to w. When closeOnEOF is true the
// half-close marker closes w (for pipes this delivers EOF without touching
// stdout/stderr); a pty master is never closed here. Write errors simply end
// the goroutine: the child may already have closed its stdin while still
// producing output, and the main loop decides the operation's outcome. For
// flow-controlled operations credit is returned only after the bytes were
// actually written to the child, so slow consumers backpressure the client.
func (o *opState) stdinWriter(w io.Writer, closeOnEOF bool) {
	buf := make([]byte, ChunkSize)
	for {
		n, eof, ok := o.stdinQ.take(buf)
		if ok {
			if eof {
				if closeOnEOF {
					if c, ok := w.(io.Closer); ok {
						_ = c.Close()
					}
				}
				return
			}
			if err := writeFull(w, buf[:n]); err != nil {
				o.notifyStdinClosed()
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
		case <-o.stdinQ.signal:
		}
	}
}

// pumpOutput reads r and sends each chunk as one data frame. A frame write
// error means the client vanished or stopped reading; the operation is
// cancelled so its process group is cleaned up. Read errors (EOF, EIO after a
// pty slave closes, or the read end being closed during drain) simply end the
// pump.
func (o *opState) pumpOutput(r *os.File, frame FrameType) {
	buf := make([]byte, ChunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if werr := o.writer.WriteFrame(frame, buf[:n]); werr != nil {
				o.cancel(fmt.Errorf("%w: %v", errClientLost, werr))
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// controlLoop reads client control frames for the lifetime of the operation.
// It ends when the stream fails or the operation is cancelled; the main loop
// closes the stream when it returns, which unblocks this reader.
func (o *opState) controlLoop(opts controlOptions) {
	for {
		typ, payload, err := o.reader.ReadFrame()
		if err != nil {
			if errors.Is(err, ErrProtocol) {
				o.cancel(fmt.Errorf("%w: %v", errProtocolViolation, err))
			} else {
				o.cancel(fmt.Errorf("%w: %v", errClientLost, err))
			}
			return
		}
		switch typ {
		case FrameCancel, FrameShutdown:
			o.cancel(errClientCancelled)
			return
		case FramePing:
			o.sendPong()
		case FrameStdin:
			if !opts.allowStdin {
				o.sendError(ErrorCodeBadRequest, "this operation does not accept stdin")
				o.cancel(errProtocolViolation)
				return
			}
			if o.stdinQ.halfClosed() {
				o.sendError(ErrorCodeBadRequest, "stdin is already half-closed")
				o.cancel(errProtocolViolation)
				return
			}
			if !o.enqueueStdin(payload) {
				o.sendError(ErrorCodeStdinOverflow, "stdin queue is full")
				o.cancel(errStdinOverflow)
				return
			}
		case FrameStdioEOF:
			if !opts.allowStdin || !opts.allowEOF {
				o.sendError(ErrorCodeBadRequest, "this operation does not accept stdin EOF")
				o.cancel(errProtocolViolation)
				return
			}
			if !o.enqueueStdinEOF() {
				o.sendError(ErrorCodeStdinOverflow, "stdin queue is full")
				o.cancel(errStdinOverflow)
				return
			}
		case FrameResize:
			if opts.onResize == nil {
				o.sendError(ErrorCodeBadRequest, "this operation does not accept terminal resizes")
				o.cancel(errProtocolViolation)
				return
			}
			var meta resizeMetadata
			if derr := decodeJSONObject(payload, &meta); derr != nil {
				o.sendError(ErrorCodeBadRequest, "invalid resize metadata")
				o.cancel(errProtocolViolation)
				return
			}
			cols, rows, nerr := normalizeResize(meta.Width, meta.Height)
			if nerr != nil {
				o.sendError(ErrorCodeBadRequest, "invalid terminal size")
				o.cancel(errProtocolViolation)
				return
			}
			opts.onResize(cols, rows)
		default:
			o.sendError(ErrorCodeBadRequest, "unexpected frame for this operation")
			o.cancel(errProtocolViolation)
			return
		}
	}
}

// waitPumps waits up to timeout for done to close.
func waitPumps(done <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// outcome maps the recorded cancellation reason to the error Serve returns.
// A client-requested cancel is a clean outcome (the client receives EXIT);
// protocol violations and stdin overflow are protocol errors; a lost client
// or stream write failure is ErrStreamClosed; context cancellation returns
// ctx.Err().
func (o *opState) outcome(reason error) error {
	if reason == nil {
		return nil
	}
	switch {
	case errors.Is(reason, errClientCancelled):
		return nil
	case errors.Is(reason, errProtocolViolation), errors.Is(reason, errStdinOverflow):
		return fmt.Errorf("%w: %v", ErrProtocol, reason)
	case errors.Is(reason, errClientLost):
		return fmt.Errorf("%w: %v", ErrStreamClosed, reason)
	default:
		return reason
	}
}

// runStream drives one started process until it exits, is cancelled or the
// client disappears. outputs are drained concurrently into STDOUT/STDERR
// frames; stdinW carries STDIN frames when ctl.allowStdin is set; stdinCloser,
// when non-nil, is closed on cleanup to unblock a pty/pipe writer.
//
// The process group is terminated on context cancellation, client request or
// client loss. On a normal exit only the leader is awaited: background
// children left behind intentionally are not killed, but their pipes are
// closed after a bounded drain so EXIT is never blocked indefinitely.
func (o *opState) runStream(proc *process, outputs []outputStream, stdinW *os.File, stdinCloser io.Closer, ctl controlOptions) error {
	var pumpWG sync.WaitGroup
	pumpWG.Add(len(outputs))
	for _, out := range outputs {
		out := out
		go func() {
			defer pumpWG.Done()
			o.pumpOutput(out.r, out.frame)
		}()
	}
	pumpsDone := make(chan struct{})
	go func() {
		pumpWG.Wait()
		close(pumpsDone)
	}()
	stdinDone := make(chan struct{})
	if ctl.allowStdin && stdinW != nil {
		go func() {
			defer close(stdinDone)
			o.stdinWriter(stdinW, ctl.allowEOF)
		}()
	} else {
		close(stdinDone)
	}
	go o.controlLoop(ctl)

	closeOutputs := func() {
		for _, out := range outputs {
			_ = out.r.Close()
		}
	}
	stopStdinWriter := func() {
		o.stopStdin()
		if stdinCloser != nil {
			_ = stdinCloser.Close()
		}
	}
	waitStdin := func() {
		stopStdinWriter()
		waitPumps(stdinDone, defaultDrainGrace)
	}
	defer func() {
		stopStdinWriter()
		closeOutputs()
	}()

	// abort terminates the whole process group and always sends EXIT when the
	// stream still works. Output frames already queued are written before EXIT
	// where possible.
	abort := func() error {
		reason := o.reason()
		stopStdinWriter()
		proc.terminate(o.h.cfg.TerminateGrace)
		closeOutputs()
		waitPumps(pumpsDone, defaultDrainGrace)
		waitStdin()
		_ = o.sendExit(proc.status())
		return o.outcome(reason)
	}

	select {
	case <-proc.done:
	case <-o.ctx.Done():
		o.cancel(o.ctx.Err())
		return abort()
	case <-o.cancelCh:
		return abort()
	}

	// The process leader exited. Wait for output pumps to drain so EXIT is
	// ordered after every output frame, but bound the wait for background
	// children that keep a pipe or the pty slave open.
	timer := time.NewTimer(defaultDrainGrace)
	defer timer.Stop()
	select {
	case <-pumpsDone:
	case <-o.ctx.Done():
		o.cancel(o.ctx.Err())
		return abort()
	case <-o.cancelCh:
		return abort()
	case <-timer.C:
		closeOutputs()
		if !waitPumps(pumpsDone, defaultDrainGrace) {
			return fmt.Errorf("%w: output could not be drained", ErrStreamClosed)
		}
	}
	waitStdin()
	if err := o.sendExit(proc.status()); err != nil {
		return err
	}
	return nil
}
