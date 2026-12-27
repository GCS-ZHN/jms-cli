//go:build linux || darwin

package cli

import (
	"os"
	"syscall"
)

// terminationSignals are the external termination signals that cancel an
// interactive session so the local terminal can be restored before exit.
// Ctrl+C typed in raw mode is relayed as a byte by the console relay and never
// reaches this list; os.Interrupt here covers a SIGINT sent from outside.
func terminationSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}
