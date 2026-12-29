//go:build windows

package runtime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// openDaemonReadiness connects to the parent-created readiness pipe named in
// ReadinessPipeEnv and verifies that the pipe server is the same user and the
// waiting parent process. The environment carries only the non-secret random
// pipe name; startup configuration and session credentials stay on stdin.
func openDaemonReadiness() (io.WriteCloser, error) {
	name := strings.TrimSpace(os.Getenv(ReadinessPipeEnv))
	if name == "" {
		return nil, fmt.Errorf("%w: readiness pipe %s is not set", ErrStartup, ReadinessPipeEnv)
	}
	if err := validateReadinessPipeName(name); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStartup, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := winio.DialPipeContext(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("%w: connect to readiness pipe: %v", ErrStartup, err)
	}
	if err := verifyNamedPipeServerPID(conn, os.Getppid()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: verify readiness pipe: %v", ErrStartup, err)
	}
	return conn, nil
}

// daemonSignalContext registers the termination signals available on Windows.
// A detached owner is normally stopped by an explicit down request or its idle
// timeout; console interrupts are turned into the same graceful shutdown.
func daemonSignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt)
}

// windowsReadinessChannel is the parent side of the readiness named pipe. The
// parent creates the pipe with an owner-only DACL and first-instance
// semantics, then passes its random name to the child through the
// environment.
type windowsReadinessChannel struct {
	listener net.Listener
	name     string
	once     sync.Once
}

// newDaemonReadinessChannel creates the parent-created readiness pipe, passes
// its name to the child via ReadinessPipeEnv and configures the child to run
// detached from the CLI console and process group.
func newDaemonReadinessChannel(cmd *exec.Cmd) (daemonReadinessChannel, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate readiness pipe name: %w", err)
	}
	name, err := readinessPipeName(nonce)
	if err != nil {
		return nil, err
	}
	sddl, err := privatePipeSDDLFromCurrentUser()
	if err != nil {
		return nil, err
	}
	listener, err := winio.ListenPipe(name, &winio.PipeConfig{SecurityDescriptor: sddl})
	if err != nil {
		return nil, fmt.Errorf("create readiness pipe: %w", err)
	}
	env := make([]string, 0, len(os.Environ())+1)
	prefix := strings.ToUpper(ReadinessPipeEnv) + "="
	for _, entry := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(entry), prefix) {
			continue
		}
		env = append(env, entry)
	}
	cmd.Env = append(env, ReadinessPipeEnv+"="+name)
	// CREATE_NEW_PROCESS_GROUP keeps console Ctrl+C away from the detached
	// owner; DETACHED_PROCESS gives it no console at all. It still inherits
	// the explicit stdin config pipe and optional stderr writer.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		HideWindow:    true,
	}
	return &windowsReadinessChannel{listener: listener, name: name}, nil
}

// daemonProcessHandle holds an open handle to the freshly spawned daemon's
// process object. Windows keeps the process object (and its token) alive
// while a handle is open, so the readiness channel can verify the connecting
// client's user SID even after the daemon has exited and cmd.Wait has reaped
// its own handle.
type daemonProcessHandle struct {
	pid     uint32
	process windows.Handle
}

// openDaemonProcessHandle opens the daemon's process object. It must be called
// after cmd.Start and before the goroutine that calls cmd.Wait, so the process
// cannot be reaped (or its PID reused) before the handle is acquired.
func openDaemonProcessHandle(pid int) (*daemonProcessHandle, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid daemon process id %d", pid)
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil, fmt.Errorf("open daemon process %d: %w", pid, err)
	}
	return &daemonProcessHandle{pid: uint32(pid), process: handle}, nil
}

// Close releases the process handle. It is safe to call more than once.
func (h *daemonProcessHandle) Close() {
	if h == nil || h.process == 0 || h.process == windows.InvalidHandle {
		return
	}
	handle := h.process
	h.process = 0
	_ = windows.CloseHandle(handle)
}

// verifySameUserProcessHandle checks the token user SID of an already-open
// process handle without reopening the PID. The process may have exited; the
// open handle keeps its token queryable.
func verifySameUserProcessHandle(process windows.Handle) error {
	if process == 0 || process == windows.InvalidHandle {
		return errors.New("daemon process handle is unavailable")
	}
	want, err := currentUserSID()
	if err != nil {
		return err
	}
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return fmt.Errorf("open daemon token: %w", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("read daemon token user: %w", err)
	}
	if user == nil || user.User.Sid == nil || !user.User.Sid.Equals(want) {
		return errors.New("daemon process belongs to a different user")
	}
	return nil
}

// verifyReadinessClient verifies that the named-pipe client is the spawned
// daemon and runs as the current user. It uses the held process handle so the
// check survives the daemon exiting immediately after writing readiness.
func verifyReadinessClient(conn net.Conn, wantPID int, proc *daemonProcessHandle) error {
	handle, err := pipeHandle(conn)
	if err != nil {
		return err
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(handle, &pid); err != nil {
		return fmt.Errorf("read named-pipe client pid: %w", err)
	}
	if wantPID > 0 && int(pid) != wantPID {
		return fmt.Errorf("named-pipe client pid %d is not expected pid %d", pid, wantPID)
	}
	if proc == nil || proc.process == 0 || proc.pid != pid {
		return errors.New("daemon process reference is unavailable")
	}
	return verifySameUserProcessHandle(proc.process)
}

// afterStart has nothing to release on Windows: the listener belongs to the
// parent for the whole handoff.
func (c *windowsReadinessChannel) afterStart() {}

// wait accepts the daemon's connection with a bounded timeout and verifies
// that the client is the spawned child process and the same user. A fast
// daemon can connect, write its readiness line and exit before this function
// observes the accept; the exited case therefore drains accepted connections
// for readinessExitDrainGrace, mirroring the Unix pipe reader. Every error,
// timeout and cancellation path closes a connection that could not be
// delivered.
func (c *windowsReadinessChannel) wait(ctx context.Context, timeout time.Duration, childPID int, exited <-chan struct{}, proc *daemonProcessHandle) (io.ReadCloser, error) {
	if timeout <= 0 {
		return nil, errors.New("timed out waiting for daemon readiness")
	}
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	// The acceptance channel is unbuffered so a connection that arrives after
	// this call returns is never stranded in a buffer: the deferred close of
	// abort lets the accept goroutine close it instead.
	accepted := make(chan acceptResult)
	abort := make(chan struct{})
	defer close(abort)
	go func() {
		conn, err := c.listener.Accept()
		select {
		case accepted <- acceptResult{conn: conn, err: err}:
		case <-abort:
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	handleAccept := func(res acceptResult) (io.ReadCloser, error) {
		if res.err != nil {
			if res.conn != nil {
				_ = res.conn.Close()
			}
			return nil, fmt.Errorf("accept readiness pipe: %w", res.err)
		}
		if err := verifyReadinessClient(res.conn, childPID, proc); err != nil {
			_ = res.conn.Close()
			return nil, fmt.Errorf("verify readiness pipe client: %w", err)
		}
		return res.conn, nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-accepted:
		return handleAccept(res)
	case <-exited:
		// The daemon exited. Drain an in-flight connection for a short grace so
		// a fast daemon's readiness line (notably an owner_exists failure) is
		// not lost to the exit race.
		drain := time.NewTimer(readinessExitDrainGrace)
		defer drain.Stop()
		select {
		case res := <-accepted:
			return handleAccept(res)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("timed out after %s waiting for daemon readiness", timeout)
		case <-drain.C:
			return nil, errors.New("daemon exited before connecting to the readiness pipe")
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("timed out after %s waiting for daemon readiness", timeout)
	}
}

// close releases the listener; a pending Accept is unblocked.
func (c *windowsReadinessChannel) close() {
	c.once.Do(func() {
		if c.listener != nil {
			_ = c.listener.Close()
		}
	})
}
