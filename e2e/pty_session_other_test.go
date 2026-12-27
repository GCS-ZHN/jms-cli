//go:build !linux && !darwin

package e2e

import (
	"testing"
	"time"
)

type ptyStep struct {
	waitFor string
	waitAny []string
	send    string
}

type ptyResult struct {
	output   string
	exitCode int
}

func runInteractiveCLI(t *testing.T, dir string, env []string, bin string, args []string, steps []ptyStep, secrets []string, timeout time.Duration) ptyResult {
	t.Helper()
	t.Skip("interactive PTY tests are only implemented on linux and darwin")
	return ptyResult{}
}
