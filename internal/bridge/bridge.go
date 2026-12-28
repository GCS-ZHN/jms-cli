// Package bridge implements the stdio bridge behind `jms ssh-pipe`.
//
// rsync and scp spawn an external program (via -e or -S) as their transport:
// that program must forward its own stdin/stdout to a remote command and must
// keep stdout byte-exact, because stdout carries the transfer protocol. Relay
// does exactly that over one SSH "exec" channel on an already-connected
// x/crypto/ssh client. RelayWith performs the same relay over a ProcessOpener,
// so a tunnel client can supply tunnel-backed command streams without changing
// any relay behavior. The bridge does not authenticate, load configuration,
// parse rsync arguments, wrap the command in a shell, request a PTY, or retry.
//
// This package writes no diagnostics of its own. The only bytes written to the
// supplied stdout writer are the remote command's stdout bytes, and the only
// bytes written to the supplied stderr writer are the remote command's stderr
// bytes.
package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	xssh "golang.org/x/crypto/ssh"
)

const (
	// copyBufferSize is the per-direction read buffer. It matches x/crypto/ssh's
	// maximum channel packet payload (32 KiB) and io.Copy's default buffer, so
	// one read normally drains at most one SSH packet.
	copyBufferSize = 32 * 1024

	// shutdownGrace bounds how long an aborted relay waits for the peer to
	// acknowledge the channel close and for the copy goroutines to stop.
	//
	// x/crypto/ssh closes a channel locally only when the peer's
	// SSH_MSG_CHANNEL_CLOSE arrives (or the whole transport dies); calling
	// Close merely sends the close message. Relay therefore cannot force a
	// blocked channel Read to return on its own, and it must not close the
	// caller-owned SSH client. If the grace expires, Relay detaches any pumps
	// that are still blocked and returns anyway.
	shutdownGrace = time.Second
)

// errDetached reports that a pump woke up after the relay gave up on it. It is
// internal: Relay has already returned its primary error at that point.
var errDetached = errors.New("bridge: relay aborted")

// Relay opens one SSH exec channel on client, runs remoteCommand verbatim, and
// relays bytes between stdin/stdout/stderr and that channel. It is RelayWith
// with an SSH ProcessOpener over client.
//
// Relay returns the remote command's exit status. A non-zero exit status is a
// normal result: the returned error is nil. A remote command killed by a signal
// is reported the way x/crypto/ssh reports it, as 128+signal, also with a nil
// error. Failures of the bridge itself return exit code 1 and a non-nil error:
// context cancellation or timeout, failure to open the session or start the
// command, a lost connection, local read/write errors, or a remote command
// that exits without an exit status (for example a channel dropped mid-command).
//
// The command is sent as the SSH "exec" request's command string without
// quoting or modification; it is not parsed, wrapped in a shell, or preceded by
// a PTY request.
//
// Stdin is copied to the channel's standard input. When stdin reaches EOF,
// Relay sends an SSH channel EOF (write shutdown) and keeps relaying output; it
// does not close the whole channel or session. Remote stdout and stderr are
// copied concurrently to stdout and stderr and are never mixed. The stdout
// writer is written only by the stdout pump and the stderr writer only by the
// stderr pump, so distinct writers need no synchronization; if the same writer
// is passed for both streams it must be safe for concurrent use. Writes are not
// buffered or flushed by Relay.
//
// Relay never closes or otherwise takes ownership of client, stdin, stdout or
// stderr. The caller keeps ownership of client and may use it for further
// sessions after Relay returns, whatever the outcome. A nil ctx is treated as
// context.Background. A nil stdin is treated as already closed (immediate
// EOF); nil stdout/stderr are treated as io.Discard.
//
// A nil client returns an error without sending anything. If ctx is already
// done when Relay is called, Relay returns an error matching ctx.Err() without
// opening a session or starting the remote command.
//
// Context cancellation closes the SSH channel and waits a bounded grace period
// (shutdownGrace) for the remote side to acknowledge the close. On a
// cooperative server the output pumps and the session waiter have exited when
// Relay returns. The input pump is the exception whenever it is blocked in a
// Read on the caller's stdin: Relay never closes stdin, so that goroutine
// lives until the pending Read returns, then exits without touching the channel
// or any caller writer. If the peer never acknowledges the close, Relay still
// returns after the grace; the remaining pumps discard any data they read
// afterwards instead of writing it. Relay does not close client to force
// either outcome.
//
// The same input-pump behavior applies when the remote command finishes while
// a Read on stdin is still blocked (for example rsync leaving its input pipe
// open while the remote side exits): Relay returns without waiting for that
// read. In the `jms ssh-pipe` process Relay's return ends the process, so the
// blocked read does not outlive the bridge.
func Relay(
	ctx context.Context,
	client *xssh.Client,
	remoteCommand string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) (int, error) {
	if client == nil {
		return 1, errors.New("bridge: nil SSH client")
	}
	return RelayWith(ctx, sshProcessOpener{client: client}, remoteCommand, stdin, stdout, stderr)
}

// RelayWith opens one remote command process on opener, runs remoteCommand
// verbatim, and relays bytes between stdin/stdout/stderr and that process.
//
// RelayWith is the transport-independent form of Relay. A tunnel client
// implements ProcessOpener and RemoteProcess and gets the same contract as the
// built-in SSH adapter: the remote exit status is returned as (code, nil);
// stdout and stderr are relayed separately and byte-exactly; stdin EOF is
// propagated as a half-close; cancellation closes only the opened process and
// returns within shutdownGrace; and bridge failures return exit code 1 with a
// non-nil error.
//
// The ownership and nil-handling rules documented on Relay apply unchanged:
// opener, stdin, stdout and stderr remain owned by the caller; a nil ctx is
// context.Background; nil stdout/stderr discard output; a nil stdin is an
// immediate EOF; and a nil opener (like a nil client for Relay) is an error.
// The process returned by opener is closed by RelayWith before it returns, and
// also if opening races with cancellation or returns after RelayWith already
// ended.
func RelayWith(
	ctx context.Context,
	opener ProcessOpener,
	remoteCommand string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) (int, error) {
	if opener == nil {
		return 1, errors.New("bridge: nil process opener")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if stdin == nil {
		stdin = emptyReader{}
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := ctx.Err(); err != nil {
		return 1, fmt.Errorf("bridge: relay: %w", err)
	}

	// Open the remote process and start the command in a goroutine so
	// cancellation during the open or start handshake can make Relay return
	// without waiting on an unresponsive peer. The SSH adapter and openProcess
	// check ctx themselves before sending the exec request and close anything
	// they opened on failure or cancellation.
	//
	// abandoned tells the setup goroutine that Relay has already returned and
	// nobody will consume its result. Checking it both before and after the
	// send closes the race between Relay's non-blocking receive and the send:
	// either Relay receives the process and closes it, or the setup goroutine
	// observes abandoned after sending and closes it itself.
	var abandoned atomic.Bool
	setupCh := make(chan relaySetup, 1)
	go func() {
		res := openProcess(ctx, opener, remoteCommand)
		if res.process != nil && abandoned.Load() {
			_ = res.process.Close()
			setupCh <- relaySetup{err: ctx.Err()}
			return
		}
		setupCh <- res
		if res.process != nil && abandoned.Load() {
			_ = res.process.Close()
		}
	}()

	var setup relaySetup
	select {
	case <-ctx.Done():
		abandoned.Store(true)
		// Pick up a process that setup completed concurrently so it is closed
		// here. If setup has not sent yet, its post-send check closes it.
		select {
		case setup = <-setupCh:
			if setup.process != nil {
				_ = setup.process.Close()
			}
		default:
		}
		return 1, fmt.Errorf("bridge: relay: %w", ctx.Err())
	case setup = <-setupCh:
	}
	if setup.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(setup.err, ctxErr) {
			return 1, fmt.Errorf("bridge: relay: %w: %w", ctxErr, setup.err)
		}
		return 1, setup.err
	}

	r := &relay{
		process: setup.process,
		stdin:   setup.stdin,
		stdout:  setup.stdout,
		stderr:  setup.stderr,
	}
	return r.run(ctx, stdin, stdout, stderr)
}

// emptyReader is an io.Reader that is always at EOF, used for a nil stdin.
type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, io.EOF }

// relaySetup is the outcome of opening a remote process and starting the
// command. process is non-nil only when err is nil.
type relaySetup struct {
	process RemoteProcess
	stdin   io.WriteCloser
	stdout  io.Reader
	stderr  io.Reader
	err     error
}

// setupErr formats a setup failure and keeps a concurrently-ended context
// discoverable through errors.Is.
func setupErr(ctx context.Context, msg string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("%s: %w: %w", msg, err, ctxErr)
	}
	return fmt.Errorf("%s: %w", msg, err)
}

// relay is the per-call state of one in-flight relay. Independent calls share
// nothing, so concurrent Relay calls on one SSH client use independent
// channels and state.
type relay struct {
	process RemoteProcess
	stdin   io.WriteCloser
	stdout  io.Reader
	stderr  io.Reader

	// detached is set when Relay stops waiting for pumps (during an abort whose
	// grace expired) or has returned. Pumps check it before every channel write
	// and every caller-writer write so late-waking goroutines discard their
	// data instead of touching the caller's writers.
	detached atomic.Bool

	closeInputOnce sync.Once
}

// run relays bytes until the remote command exits, a relay error occurs, or
// ctx ends.
func (r *relay) run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	// outCh and errCh carry each output pump's final error (nil for a clean
	// EOF). inCh carries a stdin read error; waitCh carries the process Wait's
	// result. All are buffered so a pump can never block sending after Relay
	// has moved on.
	outCh := make(chan error, 1)
	errCh := make(chan error, 1)
	inCh := make(chan error, 1)
	waitCh := make(chan error, 1)

	go r.pumpOutput(r.stdout, stdout, "stdout", outCh)
	go r.pumpOutput(r.stderr, stderr, "stderr", errCh)
	go r.pumpInput(stdin, inCh)
	go func() { waitCh <- r.process.Wait() }()

	defer func() {
		// Whatever path ended the relay, no goroutine that outlives it may
		// touch the channel or the caller's writers again. Closing the process
		// sends SSH_MSG_CHANNEL_CLOSE for an SSH session; the caller's SSH
		// client (or tunnel connection) is deliberately left open.
		r.detached.Store(true)
		_ = r.process.Close()
	}()

	var (
		outDone, errDone, waitDone bool
		waitErr                    error
	)

	// abort ends an in-flight relay because of cause. It closes the remote
	// process, then waits up to shutdownGrace for the output pumps and the
	// process waiter to finish. For a cooperative peer they all stop promptly.
	// If the grace expires, the remaining pumps are detached and Relay returns
	// anyway; a pump blocked in a caller's Write may finish that in-flight
	// write afterwards, but any data it reads later is discarded.
	abort := func(cause error) (int, error) {
		_ = r.process.Close()

		grace := time.NewTimer(shutdownGrace)
		defer grace.Stop()

		for !(outDone && errDone && waitDone) {
			select {
			case <-outCh:
				outDone = true
			case <-errCh:
				errDone = true
			case <-waitCh:
				waitDone = true
			case <-grace.C:
				r.detached.Store(true)
				return 1, cause
			}
		}
		return 1, cause
	}

	for !(outDone && errDone && waitDone) {
		select {
		case <-ctx.Done():
			return abort(fmt.Errorf("bridge: relay: %w", ctx.Err()))
		case err := <-outCh:
			outDone = true
			if err != nil {
				return abort(err)
			}
		case err := <-errCh:
			errDone = true
			if err != nil {
				return abort(err)
			}
		case err := <-inCh:
			if err != nil {
				return abort(err)
			}
			// Clean stdin EOF: the input pump already sent channel EOF. Keep
			// draining output until the remote command exits.
			inCh = nil
		case waitErr = <-waitCh:
			waitDone = true
		}
	}

	// Both output streams have been drained and the remote command has
	// finished. Classify its exit status only now so that buffered output is
	// never truncated by an early return.
	return remoteExit(waitErr)
}

// pumpInput copies stdin into the process's stdin and propagates EOF as a
// half-close (SSH channel EOF for an SSH session). A non-EOF read error is
// reported on failed; process write errors are not reported because they mean
// the remote side has stopped reading and completion/abort is driven
// elsewhere.
//
// Only this goroutine ever writes or closes process stdin (through closeInput),
// which is the contract RemoteProcess implementations may rely on. For SSH,
// x/crypto/ssh's CloseWrite writes the channel's sentEOF flag without a lock,
// so calling it concurrently with a channel Write would be a data race;
// keeping both on one goroutine avoids that.
func (r *relay) pumpInput(stdin io.Reader, failed chan<- error) {
	buf := make([]byte, copyBufferSize)
	for {
		n, rerr := stdin.Read(buf)
		if n > 0 {
			if r.detached.Load() {
				return
			}
			if err := writeAll(r.stdin, buf[:n], &r.detached); err != nil {
				// The remote side stopped accepting input (it exited, closed
				// the channel, or the relay is shutting down). There is
				// nothing to report here.
				return
			}
			if r.detached.Load() {
				// Relay already returned; do not start another stdin read.
				return
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				// Unblock the main loop so it aborts promptly instead of
				// waiting for a remote that may be waiting for input.
				failed <- fmt.Errorf("bridge: read stdin: %w", rerr)
			}
			r.closeInput()
			return
		}
	}
}

// closeInput sends SSH_MSG_CHANNEL_EOF on the channel's stdin, once.
func (r *relay) closeInput() {
	r.closeInputOnce.Do(func() {
		_ = r.stdin.Close()
	})
}

// pumpOutput copies one remote output stream (stdout or stderr) to dst and
// reports its final error on done (nil for a clean EOF).
//
// Reading and writing happen on the same goroutine per stream, but stdout and
// stderr have separate goroutines so neither can stall the other: the SSH
// channel's flow-control window is shared between the two streams, so a slow
// reader on one stream must not block the other from being drained.
func (r *relay) pumpOutput(src io.Reader, dst io.Writer, stream string, done chan<- error) {
	buf := make([]byte, copyBufferSize)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if err := writeAll(dst, buf[:n], &r.detached); err != nil {
				if errors.Is(err, errDetached) {
					done <- nil
					return
				}
				done <- fmt.Errorf("bridge: write remote %s: %w", stream, err)
				return
			}
			if r.detached.Load() {
				// Relay already returned; discard any remaining buffered data.
				done <- nil
				return
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				done <- nil
				return
			}
			done <- fmt.Errorf("bridge: read remote %s: %w", stream, rerr)
			return
		}
	}
}

// writeAll writes every byte of p to w, retrying after short writes, and stops
// between write calls if detached becomes set.
//
// io.Copy treats a Write that returns n < len(p) with a nil error as
// io.ErrShortWrite. A tty, pipe or other stream writer can legitimately accept
// a partial buffer, so Relay keeps feeding the remainder instead. A Write that
// returns no progress and no error is reported as io.ErrShortWrite rather than
// spinning.
func writeAll(w io.Writer, p []byte, detached *atomic.Bool) error {
	for len(p) > 0 {
		if detached.Load() {
			return errDetached
		}
		n, err := w.Write(p)
		if n < 0 || n > len(p) {
			return fmt.Errorf("invalid write count %d", n)
		}
		p = p[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
