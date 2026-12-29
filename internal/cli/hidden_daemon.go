package cli

import (
	"fmt"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

// runHiddenDaemon handles the local tunnel owner's internal re-exec entry
// point on every supported platform. It reads secret startup state only from
// inherited stdin, reports readiness through the platform startup protocol
// (inherited descriptor on Linux/macOS, parent-created named pipe on Windows)
// and never writes to stdout.
func runHiddenDaemon(args []string, deps Deps) (handled bool, code int) {
	if len(args) != 1 || args[0] != runtime.HiddenDaemonCommand {
		return false, ExitOK
	}
	if err := runtime.RunDaemon(buildVersion()); err != nil {
		fmt.Fprintf(deps.Stderr, "Error: tunnel daemon: %v\n", err)
		return true, ExitRuntime
	}
	return true, ExitOK
}
