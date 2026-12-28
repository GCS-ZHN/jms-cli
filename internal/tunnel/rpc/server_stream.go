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
	// stdinQueueFrames bounds the queued stdin frames for one operation. The
	// client chunks stdin at ChunkSize, so this is normally 1 MiB; a
	// hand-crafted peer sending maximum-sized frames can queue at most
	// stdinQueueFrames MiB before the operation is aborted with
	// stdin_overflow.
	stdinQueueFrames = 32
)

// Internal cancellation reasons recorded by the server operation state.
var (
	errClientCancelled   = errors.New("rpc: client cancelled the operation")
	errClientLost        = errors.New("rpc: client closed the RPC stream")
	errProtocolViolation = errors.New("rpc: protocol violation")
	errStdinOverflow     = errors.New("rpc: stdin queue overflow")
)

// stdinEvent is one queued stdin chunk or the half-close marker.
type stdinEvent struct {
	data []byte
	eof  bool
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

	stdinCh       chan stdinEvent
	stdinStop     chan struct{}
	stdinStopOnce sync.Once
	stdinEOF      atomic.Bool
}

// newOpState returns the per-operation state.
func newOpState(ctx context.Context, h *Handler, reader *FrameReader, writer *FrameWriter) *opState {
	return &opState{
		h:         h,
		ctx:       ctx,
		reader:    reader,
		writer:    writer,
		cancelCh:  make(chan struct{}),
		stdinCh:   make(chan stdinEvent, stdinQueueFrames),
		stdinStop: make(chan struct{}),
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
// returns false when the queue is full; the caller then aborts the operation
// with stdin_overflow instead of blocking cancellation.
func (o *opState) enqueueStdin(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	select {
	case o.stdinCh <- stdinEvent{data: data}:
		return true
	default:
		return false
	}
}

// enqueueStdinEOF queues the half-close marker once. Extra EOF frames are
// harmless no-ops.
func (o *opState) enqueueStdinEOF() bool {
	if !o.stdinEOF.CompareAndSwap(false, true) {
		return true
	}
	select {
	case o.stdinCh <- stdinEvent{eof: true}:
		return true
	default:
		return false
	}
}

// stdinWriter forwards queued stdin chunks to w. When closeOnEOF is true the
// half-close marker closes w (for pipes this delivers EOF without touching
// stdout/stderr); a pty master is never closed here. Write errors simply end
// the goroutine: the child may already have closed its stdin while still
// producing output, and the main loop decides the operation's outcome.
func (o *opState) stdinWriter(w io.Writer, closeOnEOF bool) {
	for {
		select {
		case ev := <-o.stdinCh:
			if ev.eof {
				if closeOnEOF {
					if c, ok := w.(io.Closer); ok {
						_ = c.Close()
					}
				}
				return
			}
			if err := writeFull(w, ev.data); err != nil {
				return
			}
		case <-o.stdinStop:
			return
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
	if ctl.allowStdin && stdinW != nil {
		go o.stdinWriter(stdinW, ctl.allowEOF)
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
	if err := o.sendExit(proc.status()); err != nil {
		return err
	}
	return nil
}
