//go:build linux || darwin

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// opCloseGrace bounds how long an operation's Close waits for its waiter
// goroutine after the RPC stream has been closed.
const opCloseGrace = 3 * time.Second

// normalizeRPCError classifies an rpc package error into runtime sentinels.
// Messages come from the helper and are documented to be secret-free.
func normalizeRPCError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %w", ErrCancelled, err)
	}
	if errors.Is(err, rpc.ErrInvalidRequest) || errors.Is(err, rpc.ErrSFTPUnavailable) || errors.Is(err, rpc.ErrUnsupportedPlatform) {
		return fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	if errors.Is(err, rpc.ErrAuth) || errors.Is(err, rpc.ErrBuildMismatch) || errors.Is(err, rpc.ErrIncompatibleProtocol) ||
		errors.Is(err, rpc.ErrHandshake) || errors.Is(err, rpc.ErrStreamClosed) || errors.Is(err, rpc.ErrSessionClosed) ||
		errors.Is(err, rpc.ErrProtocol) || errors.Is(err, rpc.ErrFrameTooLarge) || errors.Is(err, rpc.ErrClientUsed) {
		return fmt.Errorf("%w: %w", ErrHelper, err)
	}
	var serverErr *rpc.ServerError
	if errors.As(err, &serverErr) {
		if errors.Is(err, rpc.ErrSFTPUnavailable) {
			return fmt.Errorf("%w: %w", ErrUnsupported, err)
		}
		return fmt.Errorf("%w: %w", ErrHelper, err)
	}
	return fmt.Errorf("%w: %w", ErrHelper, err)
}

// fromRPCStatus converts an rpc exit status to the runtime's public shape.
func fromRPCStatus(st rpc.ExitStatus) ExitStatus {
	return ExitStatus{Code: st.Code, Signal: st.Signal}
}

// ignoreEndedSession treats a stdin write/close error caused by an RPC
// session that already ended as benign: the session's terminal result (clean
// EXIT or its own failure) is reported by Wait. Without this, a process that
// exits before the client half-closes stdin could race a session-closed error
// into a spurious cancellation.
func ignoreEndedSession(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, rpc.ErrSessionClosed) || errors.Is(err, rpc.ErrStreamClosed) {
		return nil
	}
	return err
}

// emptyReader is the stderr stream of PTY operations (merged into stdout).
type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, io.EOF }

// writeCloseStdin adapts a Write function plus a half-close function to
// io.WriteCloser. A nil closeWrite makes Close a no-op (PTY stdin).
type writeCloseStdin struct {
	write      func([]byte) (int, error)
	closeWrite func() error
}

func (s *writeCloseStdin) Write(p []byte) (int, error) { return s.write(p) }
func (s *writeCloseStdin) Close() error {
	if s.closeWrite == nil {
		return nil
	}
	return s.closeWrite()
}

// rpcOpBase holds the shared waiter state for pty/stdio/sftp operations.
type rpcOpBase struct {
	opCancel context.CancelFunc
	done     chan struct{}
	mu       sync.Mutex
	status   ExitStatus
	tail     []byte // sftp stderr tail
	err      error
}

// result returns the stored terminal result once done is closed.
func (b *rpcOpBase) result() (ExitStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status, b.err
}

// wait blocks until the operation finishes or ctx ends. ctx ending does not
// cancel the operation; callers use Cancel or Close for that.
func (b *rpcOpBase) wait(ctx context.Context) (ExitStatus, error) {
	select {
	case <-b.done:
		return b.result()
	default:
	}
	select {
	case <-b.done:
		return b.result()
	case <-ctx.Done():
		return ExitStatus{}, ctx.Err()
	}
}

// store records the terminal result once and closes done.
func (b *rpcOpBase) store(status ExitStatus, err error, tail []byte) {
	b.mu.Lock()
	b.status = status
	b.err = err
	b.tail = tail
	b.mu.Unlock()
	close(b.done)
}

// closeWait closes the session and waits a bounded time for the waiter
// goroutine to observe the closed stream.
func closeWait(base *rpcOpBase, closeFn func() error) {
	base.opCancel()
	_ = closeFn()
	select {
	case <-base.done:
	case <-time.After(opCloseGrace):
	}
}

// execOp adapts rpc.Client.Exec to AssetOperation. Exec has no remote stdin,
// so Stdin returns nil.
type execOp struct {
	base    rpcOpBase
	client  *rpc.Client
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter
	once    sync.Once
}

// newExecOp starts an exec operation over client.
func newExecOp(ctx context.Context, client *rpc.Client, spec OperationSpec) *execOp {
	opCtx, cancel := context.WithCancel(ctx)
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	op := &execOp{
		base:    rpcOpBase{opCancel: cancel, done: make(chan struct{})},
		client:  client,
		stdoutR: outR, stdoutW: outW,
		stderrR: errR, stderrW: errW,
	}
	go func() {
		st, err := client.Exec(opCtx, rpc.ExecRequest{Command: spec.Command, LoginShell: spec.LoginShell}, outW, errW)
		normErr := normalizeRPCError(err)
		if normErr != nil {
			_ = outW.CloseWithError(normErr)
			_ = errW.CloseWithError(normErr)
		} else {
			_ = outW.Close()
			_ = errW.Close()
		}
		op.base.store(fromRPCStatus(st), normErr, nil)
	}()
	return op
}

func (o *execOp) Stdin() io.WriteCloser { return nil }
func (o *execOp) Stdout() io.Reader     { return o.stdoutR }
func (o *execOp) Stderr() io.Reader     { return o.stderrR }
func (o *execOp) Resize(int, int) error {
	return fmt.Errorf("%w: resize is only valid for pty operations", ErrUnsupported)
}
func (o *execOp) Cancel() { o.base.opCancel() }
func (o *execOp) Wait(ctx context.Context) (ExitStatus, error) {
	return o.base.wait(ctx)
}
func (o *execOp) Close() error {
	o.once.Do(func() {
		o.base.opCancel()
		_ = o.client.Close()
		select {
		case <-o.base.done:
		case <-time.After(opCloseGrace):
			// Unblock any blocked output write so Exec can finish.
			_ = o.stdoutR.CloseWithError(ErrClosed)
			_ = o.stderrR.CloseWithError(ErrClosed)
			select {
			case <-o.base.done:
			case <-time.After(time.Second):
			}
		}
	})
	return nil
}

// ptyOp adapts rpc.PTYSession to AssetOperation. Output is merged on Stdout;
// Stderr is empty. Closing stdin is ignored because a PTY is ended with
// Cancel or Close.
type ptyOp struct {
	base    rpcOpBase
	session *rpc.PTYSession
	stdin   io.WriteCloser
	once    sync.Once
}

// newPTYOp starts a pty operation.
func newPTYOp(ctx context.Context, session *rpc.PTYSession) *ptyOp {
	opCtx, cancel := context.WithCancel(ctx)
	op := &ptyOp{
		base:    rpcOpBase{opCancel: cancel, done: make(chan struct{})},
		session: session,
	}
	op.stdin = &writeCloseStdin{write: func(p []byte) (int, error) {
		n, err := session.Write(p)
		return n, ignoreEndedSession(err)
	}}
	go func() {
		st, err := session.Wait(opCtx)
		op.base.store(fromRPCStatus(st), normalizeRPCError(err), nil)
	}()
	return op
}

func (o *ptyOp) Stdin() io.WriteCloser { return o.stdin }
func (o *ptyOp) Stdout() io.Reader     { return o.session }
func (o *ptyOp) Stderr() io.Reader     { return emptyReader{} }
func (o *ptyOp) Resize(cols, rows int) error {
	return o.session.Resize(cols, rows)
}
func (o *ptyOp) Cancel() { o.base.opCancel() }
func (o *ptyOp) Wait(ctx context.Context) (ExitStatus, error) {
	return o.base.wait(ctx)
}
func (o *ptyOp) Close() error {
	o.once.Do(func() {
		o.base.opCancel()
		_ = o.session.Close()
		select {
		case <-o.base.done:
		case <-time.After(opCloseGrace):
		}
	})
	return nil
}

// stdioOp adapts rpc.StdioSession to AssetOperation with stdin half-close,
// separate stdout/stderr and an exit status.
type stdioOp struct {
	base    rpcOpBase
	session *rpc.StdioSession
	stdin   io.WriteCloser
	once    sync.Once
}

// newStdioOp starts a stdio operation.
func newStdioOp(ctx context.Context, session *rpc.StdioSession) *stdioOp {
	opCtx, cancel := context.WithCancel(ctx)
	op := &stdioOp{
		base:    rpcOpBase{opCancel: cancel, done: make(chan struct{})},
		session: session,
	}
	op.stdin = &writeCloseStdin{
		write: func(p []byte) (int, error) {
			n, err := session.Write(p)
			return n, ignoreEndedSession(err)
		},
		closeWrite: func() error { return ignoreEndedSession(session.CloseWrite()) },
	}
	go func() {
		st, err := session.Wait(opCtx)
		op.base.store(fromRPCStatus(st), normalizeRPCError(err), nil)
	}()
	return op
}

func (o *stdioOp) Stdin() io.WriteCloser { return o.stdin }
func (o *stdioOp) Stdout() io.Reader     { return o.session }
func (o *stdioOp) Stderr() io.Reader     { return o.session.Stderr() }
func (o *stdioOp) Resize(int, int) error {
	return fmt.Errorf("%w: resize is only valid for pty operations", ErrUnsupported)
}
func (o *stdioOp) Cancel() { o.base.opCancel() }
func (o *stdioOp) Wait(ctx context.Context) (ExitStatus, error) {
	return o.base.wait(ctx)
}
func (o *stdioOp) Close() error {
	o.once.Do(func() {
		o.base.opCancel()
		_ = o.session.Close()
		select {
		case <-o.base.done:
		case <-time.After(opCloseGrace):
		}
	})
	return nil
}

// sftpOp adapts rpc.SFTPSession to AssetOperation. Stdout carries raw SFTP
// bytes; Stderr yields the bounded sftp-server stderr tail once the session
// ends.
type sftpOp struct {
	base    rpcOpBase
	session *rpc.SFTPSession
	stdin   io.WriteCloser
	once    sync.Once
}

// newSFTPOp starts an SFTP operation.
func newSFTPOp(ctx context.Context, session *rpc.SFTPSession) *sftpOp {
	opCtx, cancel := context.WithCancel(ctx)
	op := &sftpOp{
		base:    rpcOpBase{opCancel: cancel, done: make(chan struct{})},
		session: session,
	}
	op.stdin = &writeCloseStdin{
		write: func(p []byte) (int, error) {
			n, err := session.Write(p)
			return n, ignoreEndedSession(err)
		},
		closeWrite: func() error { return ignoreEndedSession(session.CloseWrite()) },
	}
	go func() {
		st, err := session.Wait(opCtx)
		// The stderr tail is only complete after Wait returns.
		tail := session.StderrTail()
		op.base.store(fromRPCStatus(st), normalizeRPCError(err), tail)
	}()
	return op
}

func (o *sftpOp) Stdin() io.WriteCloser { return o.stdin }
func (o *sftpOp) Stdout() io.Reader     { return o.session }
func (o *sftpOp) Stderr() io.Reader     { return &sftpStderr{op: o} }
func (o *sftpOp) Resize(int, int) error {
	return fmt.Errorf("%w: resize is only valid for pty operations", ErrUnsupported)
}
func (o *sftpOp) Cancel() { o.base.opCancel() }
func (o *sftpOp) Wait(ctx context.Context) (ExitStatus, error) {
	return o.base.wait(ctx)
}
func (o *sftpOp) Close() error {
	o.once.Do(func() {
		o.base.opCancel()
		_ = o.session.Close()
		select {
		case <-o.base.done:
		case <-time.After(opCloseGrace):
		}
	})
	return nil
}

// sftpStderr yields the drained sftp-server stderr tail once the operation has
// finished. It blocks until the operation ends, matching the daemon's
// concurrent stderr pump.
type sftpStderr struct {
	op  *sftpOp
	off int
	buf []byte
}

func (r *sftpStderr) Read(p []byte) (int, error) {
	<-r.op.base.done
	if r.buf == nil {
		r.op.base.mu.Lock()
		r.buf = append([]byte(nil), r.op.base.tail...)
		r.op.base.mu.Unlock()
	}
	if r.off >= len(r.buf) {
		return 0, io.EOF
	}
	n := copy(p, r.buf[r.off:])
	r.off += n
	return n, nil
}
