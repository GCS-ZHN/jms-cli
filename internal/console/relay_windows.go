//go:build windows

package console

import (
	"context"
	"fmt"
	"os"
)

// Relay is not implemented on Windows yet. It closes the remote so callers do
// not leak an SSH or WebSocket session when interactive mode is attempted.
func Relay(_ context.Context, remote Remote, _ Options) error {
	if remote != nil {
		_ = remote.Close()
	}
	return fmt.Errorf("%w: interactive terminal relay for Windows has not been implemented", ErrUnsupportedPlatform)
}

// LocalSize returns the standard 80x24 fallback on Windows until the console
// relay reports the real window dimensions.
func LocalSize(file *os.File) (cols, rows int) {
	return 80, 24
}
