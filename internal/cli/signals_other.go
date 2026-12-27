//go:build !linux && !darwin

package cli

import "os"

// terminationSignals are the external termination signals that cancel an
// interactive session. Only os.Interrupt is portable outside Linux/macOS.
func terminationSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}
