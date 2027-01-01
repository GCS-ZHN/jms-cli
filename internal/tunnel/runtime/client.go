package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// Client is a connected handle to a live, compatible tunnel owner. It is safe
// for concurrent use: each Open, Status and Down call uses its own local
// control connection. A Client does not hold a persistent connection to the
// daemon.
type Client struct {
	target          Target
	targetKey       string
	socketPath      string
	buildInfo       buildinfo.Info
	protocolVersion int
	daemon          buildinfo.Info
	probeTimeout    time.Duration
	// renewMu serializes CLI-driven session renewal attempts so concurrent
	// pre-start rebuild failures do not prompt for MFA or hot-swap multiple times.
	renewMu         sync.Mutex
	renewGeneration atomic.Uint64

	// RenewSessionState, when set, supplies a freshly authenticated
	// in-memory session state (including optional refresh credentials) after
	// the owner reports that its session authentication expired before an
	// operation started. Open uses it at most once to hot-swap the owner's
	// session through RenewSession and then retries the open once. The
	// returned state is secret and must never be logged or persisted.
	RenewSessionState func(context.Context) (jumpserver.SessionState, error)
}

// Target returns the identity bound to the owner.
func (c *Client) Target() Target { return c.target }

// SocketPath returns the owner's local endpoint path: a Unix socket path on
// Linux and macOS, or the owner's endpoint descriptor file on Windows.
func (c *Client) SocketPath() string { return c.socketPath }

// DaemonInfo returns the build identity reported by the owner.
func (c *Client) DaemonInfo() buildinfo.Info { return c.daemon }

// Status returns the owner's structured status. It is read-only: it does not
// log in, create an asset session, count as a business operation or reset the
// idle timer.
func (c *Client) Status(ctx context.Context) (Status, error) {
	conn, hello, err := dialHello(ctx, c.socketPath, c.buildInfo, c.targetKey, kindStatus, c.probeTimeout)
	if err != nil {
		return Status{}, err
	}
	defer conn.Close()
	return readStatus(conn, hello, c.buildInfo, c.protocolVersion, c.targetKey)
}

// Down asks the owner to shut down, aborting active operations. It returns
// once the daemon has acknowledged the request; the daemon removes its local
// endpoint and stops in the background. Manager.Down additionally waits for
// the endpoint to disappear.
func (c *Client) Down(ctx context.Context) error {
	conn, _, err := dialHello(ctx, c.socketPath, c.buildInfo, c.targetKey, kindDown, c.probeTimeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	f, err := readFrame(conn)
	if err != nil {
		return fmt.Errorf("%w: read down acknowledgement: %v", ErrUnavailable, err)
	}
	switch f.typ {
	case frameDownOK:
		return nil
	case frameError:
		var msg errorMsg
		if err := decodeJSONFrame(f, &msg); err != nil {
			return err
		}
		return errForCode(msg.Code, msg.Message)
	default:
		return fmt.Errorf("%w: unexpected frame type %d for down", ErrProtocol, f.typ)
	}
}

// RenewSession hands the owner a freshly authenticated in-memory session
// state (including optional refresh credentials). The owner restores and
// revalidates the replacement before atomically swapping it in; the existing
// SSH link, active operations and port-forward mappings are preserved. A
// failed validation leaves the current session untouched.
//
// The state is secret: it is only written to the owner-only local endpoint
// and is never logged or included in errors.
func (c *Client) RenewSession(ctx context.Context, state jumpserver.SessionState) error {
	if c == nil {
		return fmt.Errorf("%w: nil client", ErrUnavailable)
	}
	conn, hello, err := dialHello(ctx, c.socketPath, c.buildInfo, c.targetKey, kindRenew, c.probeTimeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	if hello.ProtocolVersion != c.protocolVersion {
		return fmt.Errorf("%w: daemon protocol version %d, client %d", ErrIncompatible, hello.ProtocolVersion, c.protocolVersion)
	}
	if !hello.BuildInfo.Equal(c.buildInfo) {
		return fmt.Errorf("%w: daemon build %s, client build %s", ErrIncompatible, hello.BuildInfo, c.buildInfo)
	}
	if hello.TargetKey != c.targetKey || hello.Target.key() != c.targetKey {
		return fmt.Errorf("%w: daemon target does not match the requested target", ErrIncompatible)
	}
	payload, err := encodeJSONFrame(state)
	if err != nil {
		return fmt.Errorf("%w: encode renew request", ErrProtocol)
	}
	stopWatch := watchContextClose(ctx, conn)
	err = writeFrame(conn, frameRenew, payload)
	for i := range payload {
		payload[i] = 0
	}
	if err == nil {
		var f frame
		f, err = readFrame(conn)
		if err == nil {
			switch f.typ {
			case frameRenewOK:
				stopWatch()
				return nil
			case frameError:
				var msg errorMsg
				if derr := decodeJSONFrame(f, &msg); derr != nil {
					err = derr
				} else {
					err = errForCode(msg.Code, msg.Message)
				}
			default:
				err = fmt.Errorf("%w: unexpected frame type %d for renew", ErrProtocol, f.typ)
			}
		}
	}
	stopWatch()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w: %w", ErrCancelled, ctxErr)
	}
	if err != nil {
		if errors.Is(err, ErrProtocol) || errors.Is(err, ErrIncompatible) || errors.Is(err, ErrUnavailable) ||
			errors.Is(err, ErrAuthExpired) || errors.Is(err, ErrIdentityChanged) || errors.Is(err, ErrAssetNotFound) ||
			errors.Is(err, ErrCancelled) || errors.Is(err, ErrHelper) || errors.Is(err, ErrUnsupported) ||
			errors.Is(err, ErrClosed) || errors.Is(err, ErrInternal) || errors.Is(err, ErrForward) {
			return err
		}
		return fmt.Errorf("%w: renew session: %v", ErrUnavailable, err)
	}
	return fmt.Errorf("%w: renew session failed", ErrUnavailable)
}

// Open starts one operation on the owner. Open blocks until the daemon has
// started the asset-side operation, or until it returns an error. A healthy
// tunnel link is reused without contacting JumpServer; the daemon validates
// the bound asset only when it must establish or rebuild the link. Cancelling
// ctx while waiting closes the request before the operation starts; after Open
// returns an Operation, use Cancel or Close on it.
//
// If the daemon reports ErrAuthExpired before acknowledging the operation
// (nothing has started), RenewSessionState is set and ctx is still live, Open
// obtains a fresh session state, asks the owner to hot-swap it through
// RenewSession and retries the pre-start link rebuild/open request once.
// A failed renewal keeps the ErrAuthExpired classification. An operation that
// was already acknowledged is never retried or replayed.
//
// The caller must drain both Stdout and Stderr (see Operation).
func (c *Client) Open(ctx context.Context, spec OperationSpec) (*Operation, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("%w: nil client", ErrUnavailable)
	}
	generation := c.renewGeneration.Load()
	op, err := c.openOnce(ctx, spec)
	if err == nil || !errors.Is(err, ErrAuthExpired) || c.RenewSessionState == nil || ctx.Err() != nil {
		return op, err
	}
	return c.openAfterRenewal(ctx, spec, generation)
}

// openAfterRenewal serializes recovery across concurrent Open calls. A caller
// that waited for another renewal retries the pre-start open/rebuild once before
// prompting login itself, so healthy replacements are reused without a second
// MFA prompt.
func (c *Client) openAfterRenewal(ctx context.Context, spec OperationSpec, generation uint64) (*Operation, error) {
	c.renewMu.Lock()
	defer c.renewMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCancelled, err)
	}
	if c.renewGeneration.Load() != generation {
		if op, err := c.openOnce(ctx, spec); err == nil || !errors.Is(err, ErrAuthExpired) {
			return op, err
		}
	}
	state, err := c.RenewSessionState(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: renew session state: %w", ErrAuthExpired, err)
	}
	if err := c.RenewSession(ctx, state); err != nil {
		// Keep the authentication classification for callers while also
		// retaining the classified renewal failure (for example an identity
		// mismatch). Neither error includes the session state.
		state = jumpserver.SessionState{}
		return nil, fmt.Errorf("%w: renew session: %w", ErrAuthExpired, err)
	}
	c.renewGeneration.Add(1)
	// Drop the local reference to the secret-bearing state before retrying.
	state = jumpserver.SessionState{}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCancelled, err)
	}
	return c.openOnce(ctx, spec)
}

// openOnce performs one complete open request on a fresh local connection.
// It returns only after the daemon acknowledged the operation or rejected it
// before any operation started.
func (c *Client) openOnce(ctx context.Context, spec OperationSpec) (*Operation, error) {
	conn, err := dialLocalEndpoint(ctx, c.socketPath, c.probeTimeout)
	if err != nil {
		return nil, err
	}
	// The open request may legitimately take a long time when the daemon must
	// validate the asset and rebuild the link. Only the local connect above is
	// bounded by the probe timeout; honor the caller's ctx for the handshake and
	// open exchange.
	stopWatch := watchContextClose(ctx, conn)
	hello, err := helloExchange(conn, c.buildInfo, c.targetKey, kindOpen)
	if err != nil {
		stopWatch()
		_ = conn.Close()
		return nil, openContextError(ctx, err)
	}
	if hello.ProtocolVersion != c.protocolVersion {
		stopWatch()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: daemon protocol version %d, client %d", ErrIncompatible, hello.ProtocolVersion, c.protocolVersion)
	}
	if !hello.BuildInfo.Equal(c.buildInfo) {
		stopWatch()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: daemon build %s, client build %s", ErrIncompatible, hello.BuildInfo, c.buildInfo)
	}
	if hello.TargetKey != c.targetKey || hello.Target.key() != c.targetKey {
		stopWatch()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: daemon target does not match the requested target", ErrIncompatible)
	}
	if err := writeJSONFrame(conn, frameOpen, spec); err != nil {
		stopWatch()
		_ = conn.Close()
		return nil, openContextError(ctx, fmt.Errorf("%w: send open request: %v", ErrUnavailable, err))
	}
	f, err := readFrame(conn)
	stopWatch()
	if err != nil {
		_ = conn.Close()
		return nil, openContextError(ctx, fmt.Errorf("%w: read open response: %v", ErrUnavailable, err))
	}
	var ack openOKMsg
	switch f.typ {
	case frameOpenOK:
		if err := decodeJSONFrame(f, &ack); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if ack.Kind != spec.Kind {
			_ = conn.Close()
			return nil, fmt.Errorf("%w: open acknowledged %q, want %q", ErrProtocol, ack.Kind, spec.Kind)
		}
		if ack.StdinWindow < 0 || (spec.Kind != OpExec && ack.StdinWindow == 0) {
			_ = conn.Close()
			return nil, fmt.Errorf("%w: invalid stdin window %d for %s", ErrProtocol, ack.StdinWindow, spec.Kind)
		}
	case frameError:
		var msg errorMsg
		_ = conn.Close()
		if err := decodeJSONFrame(f, &msg); err != nil {
			return nil, err
		}
		return nil, errForCode(msg.Code, msg.Message)
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("%w: unexpected frame type %d for open", ErrProtocol, f.typ)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: clear connection deadline: %v", ErrUnavailable, err)
	}
	return newOperation(conn, spec, ack.StdinWindow), nil
}

// openContextError classifies an error that happened while honoring ctx: a
// cancelled ctx is reported as cancellation so callers can distinguish it
// from an owner failure.
func openContextError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, ErrProtocol) || errors.Is(err, ErrIncompatible) || errors.Is(err, ErrAuthExpired) ||
			errors.Is(err, ErrIdentityChanged) || errors.Is(err, ErrAssetNotFound) || errors.Is(err, ErrHelper) ||
			errors.Is(err, ErrUnsupported) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrCancelled, ctxErr)
	}
	return err
}

// watchContextClose closes conn when ctx ends, and returns a function that
// stops the watcher. It is used for blocking handshake exchanges.
func watchContextClose(ctx context.Context, conn net.Conn) func() {
	if ctx.Done() == nil {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

// helloExchange sends a hello frame and reads the daemon's acknowledgement.
func helloExchange(conn net.Conn, buildInfo buildinfo.Info, targetKey, kind string) (helloOKMsg, error) {
	if err := writeJSONFrame(conn, frameHello, helloMsg{
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       buildInfo,
		TargetKey:       targetKey,
		Kind:            kind,
	}); err != nil {
		return helloOKMsg{}, fmt.Errorf("%w: send hello: %v", ErrUnavailable, err)
	}
	f, err := readFrame(conn)
	if err != nil {
		return helloOKMsg{}, fmt.Errorf("%w: read hello acknowledgement: %v", ErrUnavailable, err)
	}
	switch f.typ {
	case frameHelloOK:
		var hello helloOKMsg
		if err := decodeJSONFrame(f, &hello); err != nil {
			return helloOKMsg{}, err
		}
		return hello, nil
	case frameError:
		var msg errorMsg
		if err := decodeJSONFrame(f, &msg); err != nil {
			return helloOKMsg{}, err
		}
		return helloOKMsg{}, errForCode(msg.Code, msg.Message)
	default:
		return helloOKMsg{}, fmt.Errorf("%w: unexpected frame type %d for hello", ErrProtocol, f.typ)
	}
}

// dialHello connects to a local endpoint, performs the hello exchange and
// returns the connection ready for the kind-specific frame. timeout bounds the
// local connect plus the whole exchange (or ctx's earlier deadline).
func dialHello(
	ctx context.Context,
	socketPath string,
	buildInfo buildinfo.Info,
	targetKey, kind string,
	timeout time.Duration,
) (net.Conn, helloOKMsg, error) {
	probeCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		probeCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	conn, err := dialLocalEndpoint(probeCtx, socketPath, timeout)
	if err != nil {
		return nil, helloOKMsg{}, err
	}
	if deadline, ok := probeCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopWatch := watchContextClose(probeCtx, conn)
	hello, err := helloExchange(conn, buildInfo, targetKey, kind)
	stopWatch()
	if err != nil {
		_ = conn.Close()
		return nil, helloOKMsg{}, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, helloOKMsg{}, fmt.Errorf("%w: clear connection deadline: %v", ErrUnavailable, err)
	}
	return conn, hello, nil
}

// readStatus reads the status frame after a status hello and validates that
// it describes the same daemon and (when targetKey is non-empty) target.
func readStatus(conn net.Conn, hello helloOKMsg, buildInfo buildinfo.Info, protocolVersion int, targetKey string) (Status, error) {
	f, err := readFrame(conn)
	if err != nil {
		return Status{}, fmt.Errorf("%w: read status: %v", ErrUnavailable, err)
	}
	switch f.typ {
	case frameStatusOK:
	case frameError:
		var msg errorMsg
		if err := decodeJSONFrame(f, &msg); err != nil {
			return Status{}, err
		}
		return Status{}, errForCode(msg.Code, msg.Message)
	default:
		return Status{}, fmt.Errorf("%w: unexpected frame type %d for status", ErrProtocol, f.typ)
	}
	var status Status
	if err := decodeJSONFrame(f, &status); err != nil {
		return Status{}, err
	}
	if status.ProtocolVersion != protocolVersion || hello.ProtocolVersion != protocolVersion {
		return Status{}, fmt.Errorf("%w: daemon protocol version %d, client %d", ErrIncompatible, status.ProtocolVersion, protocolVersion)
	}
	if !status.Daemon.Equal(hello.BuildInfo) || !hello.BuildInfo.Equal(status.Daemon) {
		return Status{}, fmt.Errorf("%w: inconsistent daemon build identity", ErrProtocol)
	}
	if key := status.Target.key(); key != hello.TargetKey {
		return Status{}, fmt.Errorf("%w: status target does not match hello target", ErrProtocol)
	}
	if targetKey != "" && hello.TargetKey != targetKey {
		return Status{}, fmt.Errorf("%w: owner target does not match requested target", ErrIncompatible)
	}
	status.Compatible = status.Daemon.Equal(buildInfo) && protocolVersion == ProtocolVersion
	return status, nil
}

// Operation is one running local operation backed by a daemon-owned
// asset-side operation. Stdin, Stdout and Stderr are streams; Wait returns the
// terminal exit status or error.
//
// Consumers must drain both Stdout and Stderr concurrently with Wait: stream
// delivery is bounded, so an unread stream blocks the daemon and eventually
// the helper. Close abandons the operation and makes Wait return ErrClosed.
type Operation struct {
	spec   OperationSpec
	conn   net.Conn
	stdin  io.WriteCloser
	stdout *io.PipeReader
	stderr *io.PipeReader

	stdoutW *io.PipeWriter
	stderrW *io.PipeWriter

	// stdinCredit is the remaining byte credit for stdin frames. The daemon
	// grants credit as it forwards stdin to the helper, so a blocked helper
	// never blocks the local frame reader that handles cancel and resize.
	stdinMu     sync.Mutex
	stdinCredit int64
	stdinSignal chan struct{}

	writeMu sync.Mutex

	cancelOnce      sync.Once
	finishOnce      sync.Once
	exit            ExitStatus
	waitErr         error
	finished        atomic.Bool
	cancelRequested atomic.Bool
	done            chan struct{}
}

// newOperation wires the pipe streams and starts the reader loop for an
// already acknowledged connection.
func newOperation(conn net.Conn, spec OperationSpec, stdinWindow int) *Operation {
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	op := &Operation{
		spec:        spec,
		conn:        conn,
		stdout:      stdoutR,
		stderr:      stderrR,
		stdoutW:     stdoutW,
		stderrW:     stderrW,
		stdinCredit: int64(stdinWindow),
		stdinSignal: make(chan struct{}, 1),
		done:        make(chan struct{}),
	}
	if spec.Kind != OpExec {
		op.stdin = &operationStdin{op: op, closeCh: make(chan struct{})}
	}
	go op.readLoop()
	return op
}

// Spec returns the operation specification this operation was opened with.
func (o *Operation) Spec() OperationSpec { return o.spec }

// Stdin returns the remote stdin writer. It returns nil for OpExec, which has
// no remote stdin. Closing the returned writer sends stdin EOF: it half-closes
// OpStdio and OpSFTP stdin and is ignored for OpPTY (a PTY is ended with
// Cancel or Close).
func (o *Operation) Stdin() io.WriteCloser { return o.stdin }

// Stdout returns the remote stdout reader. For OpPTY it yields merged output;
// for OpSFTP it yields raw SFTP bytes.
func (o *Operation) Stdout() io.Reader { return o.stdout }

// Stderr returns the remote stderr reader. For OpPTY it immediately returns
// EOF. For OpSFTP it yields the drained sftp-server stderr tail after the
// session ends.
func (o *Operation) Stderr() io.Reader { return o.stderr }

// Resize changes the PTY size. It returns ErrUnsupported unless the operation
// kind is OpPTY.
func (o *Operation) Resize(cols, rows int) error {
	if o.spec.Kind != OpPTY {
		return fmt.Errorf("%w: resize is only valid for pty operations", ErrUnsupported)
	}
	if cols < 0 || rows < 0 {
		return fmt.Errorf("%w: pty size must not be negative", ErrUnsupported)
	}
	if o.finished.Load() {
		return ErrClosed
	}
	if err := o.writeJSON(frameResize, resizeMsg{Cols: cols, Rows: rows}); err != nil {
		return fmt.Errorf("%w: send resize: %v", ErrClosed, err)
	}
	return nil
}

// Cancel asks the daemon to cancel the operation and terminate the
// asset-side process group. It returns immediately; Wait observes the
// outcome. Cancelling an already finished operation is a no-op.
func (o *Operation) Cancel() {
	o.cancelOnce.Do(func() {
		if o.finished.Load() {
			return
		}
		o.cancelRequested.Store(true)
		o.writeMu.Lock()
		err := writeFrame(o.conn, frameCancel, nil)
		o.writeMu.Unlock()
		if err != nil {
			// The daemon also cancels when the connection drops. Report a
			// cancellation result rather than hanging on a dead socket.
			o.finish(ExitStatus{}, fmt.Errorf("%w: cancel request could not be sent", ErrCancelled))
		}
	})
}

// Wait blocks until the operation exits or fails and returns its terminal
// status. A non-zero remote exit status is returned with a nil error. If ctx
// ends first, Wait returns ctx.Err() and the operation keeps running; call
// Cancel or Close to stop it. Wait may be called repeatedly; once the
// operation has finished every call returns the same result.
func (o *Operation) Wait(ctx context.Context) (ExitStatus, error) {
	select {
	case <-o.done:
		return o.exit, o.waitErr
	default:
	}
	select {
	case <-o.done:
		return o.exit, o.waitErr
	case <-ctx.Done():
		return ExitStatus{}, ctx.Err()
	}
}

// Close abandons the operation locally and asks the daemon to stop the
// asset-side process by closing the connection (the daemon cancels on caller
// loss). If the operation had not finished, Wait returns ErrClosed. It is safe
// to call more than once.
func (o *Operation) Close() error {
	o.finish(ExitStatus{}, ErrClosed)
	return nil
}

// writeFrame serializes one client-to-daemon control or stdin frame.
func (o *Operation) writeFrame(typ frameType, payload []byte) error {
	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	return writeFrame(o.conn, typ, payload)
}

// writeJSON serializes one JSON client-to-daemon frame.
func (o *Operation) writeJSON(typ frameType, v any) error {
	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	return writeJSONFrame(o.conn, typ, v)
}

// finish stores the terminal result once, closes the streams and the
// connection, and wakes Wait callers.
func (o *Operation) finish(status ExitStatus, err error) {
	o.finishOnce.Do(func() {
		o.exit = status
		o.waitErr = err
		// Wake any blocked stream writer before closing the connection.
		if err != nil {
			_ = o.stdoutW.CloseWithError(err)
			_ = o.stderrW.CloseWithError(err)
		} else {
			_ = o.stdoutW.Close()
			_ = o.stderrW.Close()
		}
		o.finished.Store(true)
		_ = o.conn.Close()
		close(o.done)
	})
}

// isFinished reports whether the terminal result was already recorded.
func (o *Operation) isFinished() bool { return o.finished.Load() }

// readLoop demultiplexes daemon frames into the pipes and terminal result.
// Writes into the pipes block until consumed, propagating backpressure to the
// daemon and helper.
func (o *Operation) readLoop() {
	for {
		f, err := readFrame(o.conn)
		if err != nil {
			if o.isFinished() {
				return
			}
			// A clean EOF means the daemon closed the connection without a
			// terminal frame (for example owner crash or shutdown).
			o.finish(ExitStatus{}, fmt.Errorf("%w: daemon connection closed before the operation finished", ErrUnavailable))
			return
		}
		switch f.typ {
		case frameStdout:
			if err := writeAll(o.stdoutW, f.payload); err != nil {
				o.finish(ExitStatus{}, fmt.Errorf("%w: stdout consumer closed: %v", ErrClosed, err))
				return
			}
		case frameStderr:
			if err := writeAll(o.stderrW, f.payload); err != nil {
				o.finish(ExitStatus{}, fmt.Errorf("%w: stderr consumer closed: %v", ErrClosed, err))
				return
			}
		case frameStdinWindow:
			var msg windowMsg
			if err := decodeJSONFrame(f, &msg); err != nil {
				o.finish(ExitStatus{}, err)
				return
			}
			if msg.Bytes <= 0 {
				o.finish(ExitStatus{}, fmt.Errorf("%w: invalid stdin window update %d", ErrProtocol, msg.Bytes))
				return
			}
			o.addStdinCredit(msg.Bytes)
		case frameExit:
			var msg exitMsg
			if err := decodeJSONFrame(f, &msg); err != nil {
				o.finish(ExitStatus{}, err)
				return
			}
			o.finish(msg.Status, nil)
			return
		case frameError:
			var msg errorMsg
			if err := decodeJSONFrame(f, &msg); err != nil {
				o.finish(ExitStatus{}, err)
				return
			}
			o.finish(ExitStatus{}, errForCode(msg.Code, msg.Message))
			return
		default:
			o.finish(ExitStatus{}, fmt.Errorf("%w: unexpected frame type %d during operation", ErrProtocol, f.typ))
			return
		}
	}
}

// addStdinCredit adds byte credit granted by the daemon and wakes a writer
// waiting for credit.
func (o *Operation) addStdinCredit(n int) {
	o.stdinMu.Lock()
	o.stdinCredit += int64(n)
	o.stdinMu.Unlock()
	select {
	case o.stdinSignal <- struct{}{}:
	default:
	}
}

// takeStdinCredit takes up to limit bytes from the available credit.
func (o *Operation) takeStdinCredit(limit int) int {
	o.stdinMu.Lock()
	defer o.stdinMu.Unlock()
	if o.stdinCredit <= 0 {
		return 0
	}
	take := limit
	if int64(take) > o.stdinCredit {
		take = int(o.stdinCredit)
	}
	o.stdinCredit -= int64(take)
	return take
}

// operationStdin adapts the client stdin stream to credit-limited binary
// frames and a half-close frame.
type operationStdin struct {
	op        *Operation
	writeMu   sync.Mutex
	closeCh   chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

// Write sends p as stdin frames in bounded chunks, waiting for daemon credit
// when the helper applies backpressure. Close unblocks a waiting Write.
func (s *operationStdin) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	written := 0
	for len(p) > 0 {
		if s.closed.Load() || s.op.finished.Load() {
			return written, ErrClosed
		}
		limit := streamChunkSize
		if len(p) < limit {
			limit = len(p)
		}
		take := s.op.takeStdinCredit(limit)
		if take == 0 {
			select {
			case <-s.op.stdinSignal:
				continue
			case <-s.closeCh:
				return written, ErrClosed
			case <-s.op.done:
				return written, ErrClosed
			}
		}
		chunk := p[:take]
		if err := s.op.writeFrame(frameStdin, chunk); err != nil {
			if s.op.isFinished() {
				return written, ErrClosed
			}
			return written, fmt.Errorf("%w: send stdin: %v", ErrUnavailable, err)
		}
		written += take
		p = p[take:]
	}
	return written, nil
}

// Close sends stdin EOF once. It does not close the output streams.
func (s *operationStdin) Close() error {
	s.closed.Store(true)
	s.closeOnce.Do(func() { close(s.closeCh) })
	// Serialize the EOF frame after any in-flight chunk so the remote sees
	// data before EOF. A blocked Write observes closeCh and releases writeMu.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.op.finished.Load() {
		return nil
	}
	if err := s.op.writeFrame(frameStdinEOF, nil); err != nil {
		if s.op.isFinished() {
			return nil
		}
		return fmt.Errorf("%w: send stdin EOF: %v", ErrUnavailable, err)
	}
	return nil
}

// Ensure the public client type satisfies the expected close semantics for
// its operations.
var _ io.WriteCloser = (*operationStdin)(nil)
