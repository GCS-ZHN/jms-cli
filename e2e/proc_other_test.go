//go:build !linux && !darwin

package e2e

import "os/exec"

func detachProcess(cmd *exec.Cmd) {}
