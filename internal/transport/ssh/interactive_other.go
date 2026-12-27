//go:build !linux && !darwin

package ssh

import (
	"context"
	"errors"
)

// Interactive is unavailable on platforms without the POSIX console relay.
// The method still exists so the SSH terminal satisfies
// transport.InteractiveTerminal on every platform.
func (t *terminal) Interactive(context.Context) error {
	return errors.New("ssh: interactive mode is not supported on this platform")
}
