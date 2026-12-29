//go:build linux || darwin

package rpc

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// pipeSet owns the parent and child ends of the three pipes of one piped
// process. Child ends are closed in the parent immediately after Start; parent
// ends are closed by runPipedCommand or runStream.
type pipeSet struct {
	stdinR, stdinW   *os.File
	stdoutR, stdoutW *os.File
	stderrR, stderrW *os.File
}

// newPipeSet creates stdin (when withStdin), stdout and stderr pipes. On
// failure every already-created descriptor is closed.
func newPipeSet(withStdin bool) (*pipeSet, error) {
	p := &pipeSet{}
	var err error
	if withStdin {
		if p.stdinR, p.stdinW, err = os.Pipe(); err != nil {
			return nil, err
		}
	}
	if p.stdoutR, p.stdoutW, err = os.Pipe(); err != nil {
		p.closeAll()
		return nil, err
	}
	if p.stderrR, p.stderrW, err = os.Pipe(); err != nil {
		p.closeAll()
		return nil, err
	}
	return p, nil
}

// closeAll closes every descriptor in the set, ignoring errors. It is only
// called on paths that have not handed the parent ends to runStream.
func (p *pipeSet) closeAll() {
	for _, f := range []*os.File{p.stdinR, p.stdinW, p.stdoutR, p.stdoutW, p.stderrR, p.stderrW} {
		if f != nil {
			_ = f.Close()
		}
	}
}

// newShellCommand builds the user-shell command for exec and stdio: shell -lc
// for a login shell, otherwise shell -c. Stdin is wired by runPipedCommand when
// the operation accepts it; exec leaves it nil (/dev/null).
func newShellCommand(h *Handler, command string, login bool) *exec.Cmd {
	flag := "-c"
	if login {
		flag = "-lc"
	}
	cmd := exec.Command(h.shellPath(), flag, command)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// runPipedCommand starts cmd with pipes, acknowledges the started operation and
// streams it until exit or cancellation. It is shared by exec (allowStdin
// false), stdio and sftp (allowStdin true, half-close supported).
func (h *Handler) runPipedCommand(
	ctx context.Context,
	reader *FrameReader,
	writer *FrameWriter,
	cmd *exec.Cmd,
	allowStdin bool,
	stdinWindow int,
	startErrCode, startErrPrefix string,
) error {
	pipes, err := newPipeSet(allowStdin)
	if err != nil {
		_ = writeErrorFrame(writer, startErrCode, "cannot create process pipes")
		return err
	}
	cmd.Stdin = nil
	if allowStdin {
		cmd.Stdin = pipes.stdinR
	}
	cmd.Stdout = pipes.stdoutW
	cmd.Stderr = pipes.stderrW

	proc, err := startProcess(cmd)
	// The child owns its ends now; close them in the parent either way.
	if pipes.stdinR != nil {
		_ = pipes.stdinR.Close()
	}
	_ = pipes.stdoutW.Close()
	_ = pipes.stderrW.Close()
	if err != nil {
		pipes.closeAll()
		_ = writeErrorFrame(writer, startErrCode, startErrPrefix+": "+err.Error())
		return err
	}

	o := newOpState(ctx, h, reader, writer, stdinWindow > 0)
	if err := o.h.sendAck(o.writer, stdinWindow); err != nil {
		proc.terminate(h.cfg.TerminateGrace)
		pipes.closeAll()
		return err
	}
	return o.runStream(
		proc,
		[]outputStream{
			{r: pipes.stdoutR, frame: FrameStdout},
			{r: pipes.stderrR, frame: FrameStderr},
		},
		pipes.stdinW,
		pipes.stdinW,
		controlOptions{allowStdin: allowStdin, allowEOF: allowStdin},
	)
}

// stdinFlowWindow returns the initial stdin byte credit advertised in ACK. It
// is nonzero only when the operation accepts stdin and the client opted into
// flow control; peers that did not opt in keep the legacy behavior.
func stdinFlowWindow(hello *helloMetadata, allowStdin bool, stdinWindow int) int {
	if allowStdin && hello != nil && hello.StdinFlowControl {
		return stdinWindow
	}
	return 0
}

// serveExec runs one v1-style command. When HELLO omits login_shell the
// historical default (login shell, -lc) applies.
func (h *Handler) serveExec(ctx context.Context, reader *FrameReader, writer *FrameWriter, hello *helloMetadata) error {
	login := true
	if hello.LoginShell != nil {
		login = *hello.LoginShell
	}
	if err := validateCommand(hello.Command); err != nil {
		_ = writeErrorFrame(writer, ErrorCodeBadRequest, err.Error())
		return err
	}
	return h.runPipedCommand(ctx, reader, writer, newShellCommand(h, hello.Command, login), false, 0, ErrorCodeExecFailed, "cannot start command")
}

// serveStdio runs one ssh-pipe command with shell -c semantics (the same way
// sshd runs an exec request). When HELLO omits login_shell the default is a
// non-login shell; stdin supports half-close via FrameStdioEOF.
func (h *Handler) serveStdio(ctx context.Context, reader *FrameReader, writer *FrameWriter, hello *helloMetadata) error {
	login := false
	if hello.LoginShell != nil {
		login = *hello.LoginShell
	}
	if err := validateCommand(hello.Command); err != nil {
		_ = writeErrorFrame(writer, ErrorCodeBadRequest, err.Error())
		return err
	}
	return h.runPipedCommand(ctx, reader, writer, newShellCommand(h, hello.Command, login), true, stdinFlowWindow(hello, true, h.cfg.StdinWindow), ErrorCodeExecFailed, "cannot start command")
}

// serveSFTP starts a trusted system sftp-server directly (no shell, no PATH
// lookup) with its stdin/stdout bridged to raw RPC frames and its stderr
// drained as STDERR frames. The client decides nothing about the path.
func (h *Handler) serveSFTP(ctx context.Context, reader *FrameReader, writer *FrameWriter, hello *helloMetadata) error {
	path, err := ResolveSFTPPath(h.cfg.SFTPPath)
	if err != nil {
		_ = writeErrorFrame(writer, ErrorCodeSFTPUnavailable, err.Error())
		return err
	}
	cmd := exec.Command(path)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return h.runPipedCommand(ctx, reader, writer, cmd, true, stdinFlowWindow(hello, true, h.cfg.StdinWindow), ErrorCodeSFTPUnavailable, "cannot start sftp-server")
}

// servePTY allocates a real pty, starts the user's login shell as a session
// leader with that pty as its controlling terminal, applies the requested
// TERM and allowlisted terminal environment, and streams merged output,
// stdin and window resizes.
func (h *Handler) servePTY(ctx context.Context, reader *FrameReader, writer *FrameWriter, hello *helloMetadata) error {
	req, err := normalizePTYRequest(PTYRequest{
		Term: hello.Term,
		Cols: hello.Width,
		Rows: hello.Height,
		Env:  hello.Env,
	})
	if err != nil {
		_ = writeErrorFrame(writer, ErrorCodeBadRequest, err.Error())
		return err
	}
	master, slave, err := openPTY()
	if err != nil {
		_ = writeErrorFrame(writer, ErrorCodePTYFailed, "cannot allocate a pseudo-terminal")
		return err
	}
	if err := setPTYSize(master, req.Cols, req.Rows); err != nil {
		_ = master.Close()
		_ = slave.Close()
		_ = writeErrorFrame(writer, ErrorCodePTYFailed, "cannot set terminal size")
		return err
	}
	cmd := exec.Command(h.shellPath(), "-l")
	cmd.Env = buildPTYEnv(os.Environ(), req.Term, req.Env)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	// Setsid creates a new session and process group; Setctty with Ctty 0
	// makes the pty slave (child descriptor 0) the controlling terminal, so
	// job control and Ctrl-C/SIGWINCH work like a real login.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	proc, err := startProcess(cmd)
	_ = slave.Close()
	if err != nil {
		_ = master.Close()
		_ = writeErrorFrame(writer, ErrorCodePTYFailed, "cannot start login shell: "+err.Error())
		return err
	}
	stdinWindow := stdinFlowWindow(hello, true, h.cfg.StdinWindow)
	o := newOpState(ctx, h, reader, writer, stdinWindow > 0)
	if err := o.h.sendAck(o.writer, stdinWindow); err != nil {
		proc.terminate(h.cfg.TerminateGrace)
		_ = master.Close()
		return err
	}
	return o.runStream(
		proc,
		[]outputStream{{r: master, frame: FrameStdout}},
		master,
		nil,
		controlOptions{
			allowStdin: true,
			allowEOF:   false,
			onResize: func(cols, rows int) {
				_ = setPTYSize(master, cols, rows)
			},
		},
	)
}
