//go:build !linux && !darwin && !windows

package console

import (
	"io"
	"os"
)

// checkInteractive reports that this build has no interactive console relay,
// matching the unsupported SSH interactive stub on other platforms.
func checkInteractive(*os.File, io.Writer) error {
	return ErrUnsupportedPlatform
}
