//go:build linux || darwin

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// terminationSignals are the external termination signals that cancel an
// interactive session so the local terminal can be restored before exit.
// Ctrl+C typed in raw mode is relayed as a byte by the console relay and never
// reaches this list; os.Interrupt here covers a SIGINT sent from outside.
func terminationSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// redeliverTerminationSignal restores the default disposition for the
// termination signals and re-delivers sig to this process. It is called for a
// second termination signal, so a slow cleanup cannot keep the process alive
// indefinitely.
func redeliverTerminationSignal(sig os.Signal) {
	// Undo signal.Notify for these signals (Reset restores the default
	// disposition) and re-send.
	signal.Reset(terminationSignals()...)
	if proc, err := os.FindProcess(os.Getpid()); err == nil {
		_ = proc.Signal(sig)
	}
}
