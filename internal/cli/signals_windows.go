//go:build windows

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// terminationSignals are the external termination signals that cancel an
// interactive session on Windows so the console relay can restore local
// console state before exit. Ctrl+C typed into the session is a key event
// relayed as a byte by the console relay and is not in this list. Ctrl+Break
// is always a console control event on Windows rather than key input, so it
// cannot be forwarded to the remote shell; it arrives here as os.Interrupt and
// requests local cancellation, as does an external Control-C. os/signal reports
// Windows CTRL_CLOSE_EVENT,
// CTRL_LOGOFF_EVENT and CTRL_SHUTDOWN_EVENT as syscall.SIGTERM, which gives
// the session a chance to restore the console before Windows terminates the
// process. Windows has no SIGHUP.
func terminationSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

// redeliverTerminationSignal forces the process to exit when a second
// termination signal arrives while cleanup is still running. Windows has no
// Unix-style "reset and re-deliver" operation for console interrupts:
// os.Process.Signal(os.Interrupt) is not supported there. The first interrupt
// has already canceled the session context so the console relay can restore
// the input/output modes; the second instead restores the default handler and
// exits immediately with code 130 (the conventional 128+SIGINT). A forced exit
// skips deferred cleanup, so console state cannot be guaranteed to be restored
// on this path.
func redeliverTerminationSignal(_ os.Signal) {
	signal.Reset(terminationSignals()...)
	os.Exit(130)
}
