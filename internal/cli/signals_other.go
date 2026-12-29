//go:build !linux && !darwin && !windows

package cli

import (
	"os"
	"os/signal"
)

// terminationSignals are the external termination signals that cancel an
// interactive session. Only os.Interrupt is portable outside Linux/macOS.
func terminationSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

// redeliverTerminationSignal keeps the generic behavior for platforms other
// than Linux, macOS and Windows: restore the default disposition and re-deliver
// the signal to this process.
func redeliverTerminationSignal(sig os.Signal) {
	signal.Reset(terminationSignals()...)
	if proc, err := os.FindProcess(os.Getpid()); err == nil {
		_ = proc.Signal(sig)
	}
}
