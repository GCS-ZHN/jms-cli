//go:build !linux && !darwin && !windows

package ssh

import (
	"context"
	"errors"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// Interactive is unavailable on platforms without a console relay.
// The method still exists so the SSH terminal satisfies
// transport.InteractiveTerminal on every platform.
func (t *terminal) Interactive(context.Context) error {
	return errors.New("ssh: interactive mode is not supported on this platform")
}

// InteractiveWithOptions is unsupported on platforms without the POSIX
// interactive relay.
func (t *terminal) InteractiveWithOptions(ctx context.Context, _ transport.InteractiveOptions) error {
	return t.Interactive(ctx)
}
