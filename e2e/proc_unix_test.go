//go:build linux || darwin

package e2e

import (
	"os/exec"
	"syscall"
)

// detachProcess puts non-interactive CLI runs in a new session so the child
// has no controlling terminal. Prompts that try to open /dev/tty (notably an
// unexpected MFA prompt in the "no secret" test) therefore fail fast instead
// of hanging; stdout/stderr/stdin remain the captured pipes / /dev/null.
func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
