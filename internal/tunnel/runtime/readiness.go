package runtime

import (
	"context"
	"io"
	"time"
)

// readinessExitDrainGrace bounds how long the readiness reader waits for a
// connection or data after the daemon process has exited. A fast daemon can
// write a readiness line (for example an owner_exists failure) and exit before
// its parent observes it; both the Unix pipe reader and the Windows pipe
// channel give that line a short drain grace.
const readinessExitDrainGrace = 500 * time.Millisecond

// daemonReadinessChannel is the parent side of the daemon readiness handoff.
// Linux and macOS inherit a readiness descriptor (fd 3, ExtraFiles[0]); Windows
// has no extra descriptors, so the parent creates an owner-only named pipe and
// passes its non-secret name to the daemon through ReadinessPipeEnv.
type daemonReadinessChannel interface {
	// afterStart releases the parent's copies of any child-side handles once the
	// process has started.
	afterStart()
	// wait returns the stream on which the daemon writes its readiness line.
	// timeout bounds waiting for the channel to connect, exited closes when the
	// child exits, childPID identifies the spawned daemon for peer checks and
	// proc keeps the child's process identity available for verification even
	// after it exits (Windows). Unix implementations ignore proc.
	wait(ctx context.Context, timeout time.Duration, childPID int, exited <-chan struct{}, proc *daemonProcessHandle) (io.ReadCloser, error)
	// close releases the channel resources. It is safe to call more than once.
	close()
}
