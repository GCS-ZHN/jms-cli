//go:build linux || darwin

package rpc

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// exitStatusFromState converts a finished process state into the wire exit
// status. A process killed by signal N reports Code=128+N and Signal=N.
func exitStatusFromState(state *os.ProcessState) ExitStatus {
	if state == nil {
		return ExitStatus{Code: 1}
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			sig := int(ws.Signal())
			return ExitStatus{Code: 128 + sig, Signal: sig}
		}
		return ExitStatus{Code: ws.ExitStatus()}
	}
	if code := state.ExitCode(); code >= 0 && code <= 255 {
		return ExitStatus{Code: code}
	}
	return ExitStatus{Code: 1}
}

// process is a started child in its own session and process group. The child
// is reaped by a dedicated goroutine; done closes after cmd.Wait returns so
// reading ProcessState or waitErr after <-done is race-free.
type process struct {
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
}

// startProcess starts cmd and begins waiting for it. Callers set SysProcAttr
// so the child becomes a session and process-group leader (and, for a pty, the
// controlling-terminal session).
func startProcess(cmd *exec.Cmd) (*process, error) {
	if cmd == nil {
		return nil, errors.New("rpc: nil command")
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// pid returns the child's process (and process-group) ID.
func (p *process) pid() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// exited reports whether the child has already been reaped.
func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// status waits for the child to be reaped and returns its exit status.
func (p *process) status() ExitStatus {
	<-p.done
	return exitStatusFromState(p.cmd.ProcessState)
}

// signalGroup sends sig to the child's entire process group. ESRCH (already
// gone) is ignored; every signal here is best-effort.
func (p *process) signalGroup(sig syscall.Signal) {
	pid := p.pid()
	if pid <= 0 {
		return
	}
	if err := unix.Kill(-pid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
		return
	}
}

// terminate stops the child and its whole process group: SIGTERM first, then
// SIGKILL after grace. Once the leader has been reaped, a final SIGKILL cleans
// up any group members that outlived it (for example background children that
// still hold a pipe or the pty slave open). It always waits for the leader.
func (p *process) terminate(grace time.Duration) {
	if p == nil {
		return
	}
	if grace <= 0 {
		grace = time.Second
	}
	p.signalGroup(syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		p.signalGroup(syscall.SIGKILL)
	}
	// Clean up group members that survived the leader. The numeric group ID
	// stays reserved while any member exists, so this cannot hit an unrelated
	// process group.
	p.signalGroup(syscall.SIGKILL)
	<-p.done
}

// shellPath returns the user shell used for exec, pty and stdio operations:
// the helper's configured override, else $SHELL, else /bin/bash. It is never
// chosen by the RPC client.
func (h *Handler) shellPath() string {
	if h.cfg.Shell != "" {
		return h.cfg.Shell
	}
	if shell := os.Getenv("SHELL"); shell != "" {
		return shell
	}
	return "/bin/bash"
}
