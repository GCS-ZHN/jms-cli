//go:build linux || darwin

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// openDaemonReadiness returns the inherited descriptor used by the daemon to
// report startup readiness to its parent on Linux and macOS.
func openDaemonReadiness() (io.WriteCloser, error) {
	fd := os.NewFile(ReadinessFD, "readiness")
	if fd == nil {
		return nil, fmt.Errorf("%w: readiness descriptor %d is unavailable", ErrStartup, ReadinessFD)
	}
	return fd, nil
}

// daemonSignalContext registers the termination signals that trigger a
// graceful owner shutdown.
func daemonSignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

// daemonProcessHandle is unused on Unix: readiness verifies the inherited
// descriptor, not a Windows process token. The type and constructor keep the
// manager's spawn flow identical on every platform.
type daemonProcessHandle struct{}

// openDaemonProcessHandle is a no-op on Unix.
func openDaemonProcessHandle(int) (*daemonProcessHandle, error) {
	return &daemonProcessHandle{}, nil
}

// Close is a no-op on Unix.
func (h *daemonProcessHandle) Close() {}

// pipeReadinessChannel is the parent side of the inherited readiness pipe.
type pipeReadinessChannel struct {
	readyR *os.File
	readyW *os.File
	once   sync.Once
}

// newDaemonReadinessChannel creates the readiness pipe, passes the write end
// as ExtraFiles[0] (descriptor 3) and puts the daemon in a new session so it
// is detached from the CLI's controlling terminal and process group.
func newDaemonReadinessChannel(cmd *exec.Cmd) (daemonReadinessChannel, error) {
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{readyW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return &pipeReadinessChannel{readyR: readyR, readyW: readyW}, nil
}

// afterStart closes the parent's copy of the child's write end.
func (c *pipeReadinessChannel) afterStart() {
	if c.readyW != nil {
		_ = c.readyW.Close()
		c.readyW = nil
	}
}

// wait returns the read end of the inherited pipe. A daemon that exits before
// writing closes the pipe, which surfaces as EOF to the readiness reader.
func (c *pipeReadinessChannel) wait(_ context.Context, timeout time.Duration, _ int, _ <-chan struct{}, _ *daemonProcessHandle) (io.ReadCloser, error) {
	if c.readyR == nil {
		return nil, errors.New("readiness pipe is unavailable")
	}
	if timeout <= 0 {
		return nil, errors.New("timed out waiting for daemon readiness")
	}
	return c.readyR, nil
}

// close releases both pipe ends. It is safe to call more than once.
func (c *pipeReadinessChannel) close() {
	c.once.Do(func() {
		if c.readyR != nil {
			_ = c.readyR.Close()
		}
		if c.readyW != nil {
			_ = c.readyW.Close()
		}
	})
}
