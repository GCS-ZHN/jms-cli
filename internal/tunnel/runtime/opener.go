package runtime

import (
	"context"
	"io"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// LinkInfo describes the asset-side SSH/helper link. LinkInfo never contains
// tokens, cookies or helper output.
type LinkInfo struct {
	// Up reports whether the helper shell and loopback listener are usable.
	Up bool
	// Helper is the helper build identity verified during startup.
	Helper buildinfo.Info
	// Protocol is the verified helper RPC protocol version.
	Protocol int
	// Capabilities are the verified helper capabilities.
	Capabilities []string
	// ServePID and ServePort identify the helper's asset-side loopback
	// listener. They are zero while the link is down.
	ServePID  int
	ServePort int
}

// Opener owns the asset-side link for one daemon: the single KoKo SSH
// transport, the helper running in its no-PTY shell, and the direct-tcpip
// channels used by operations. Implementations must be safe for concurrent
// use. The default implementation is wired to internal/tunnel/helper and
// internal/tunnel/rpc.
type Opener interface {
	// Ensure establishes the SSH/helper link for asset when it is not up, or
	// verifies the existing link. It is only called before an operation starts
	// (never after), so a failed setup may be retried by the caller with a
	// fresh one-use connection token. It returns the verified link metadata.
	Ensure(ctx context.Context, asset jumpserver.Asset) (LinkInfo, error)
	// Open starts one operation on the established link. Once the request has
	// been sent to the helper it must never be retried. It returns an error
	// classified with ErrHelper/ErrUnsupported/ErrIncompatible where possible.
	Open(ctx context.Context, spec OperationSpec) (AssetOperation, error)
	// LinkInfo returns the current link state without I/O. It must not
	// create tokens, open channels or contact JumpServer.
	LinkInfo() LinkInfo
	// Close closes the SSH transport and the helper. It first closes helper
	// stdin so the helper can shut down gracefully, then forces the transport
	// closed after a bounded grace period. It is safe to call more than once.
	Close() error
}

// OpenerFactory constructs an Opener for one daemon. session is the restored
// session; target and helper are the bound identity and helper configuration;
// buildInfo is the daemon build identity.
type OpenerFactory func(session jumpserver.Session, target Target, helper HelperConfig, buildInfo buildinfo.Info) (Opener, error)

// AssetOperation is one running asset-side operation as seen by the daemon.
// Streams are bounded by the underlying RPC implementation: blocking reads
// and writes propagate backpressure to the helper and to the local client.
//
// Stdin is nil for OpExec (an exec channel has no remote stdin). For OpPTY,
// closing Stdin does not terminate the shell; callers end a PTY session with
// Cancel or Close. For OpStdio and OpSFTP, closing Stdin half-closes the
// remote stdin (EOF) while stdout remains readable.
//
// Callers must drain both Stdout and Stderr; a full stream blocks the helper
// and eventually the operation. For OpPTY only Stdout carries merged output
// and Stderr immediately returns EOF. For OpSFTP Stdout carries raw SFTP
// bytes and Stderr yields the bounded drained sftp-server stderr when the
// session ends.
type AssetOperation interface {
	// Stdin returns the remote stdin writer, or nil when the operation has no
	// stdin.
	Stdin() io.WriteCloser
	// Stdout returns the remote stdout reader.
	Stdout() io.Reader
	// Stderr returns the remote stderr reader.
	Stderr() io.Reader
	// Resize changes the PTY size. It returns ErrUnsupported for other kinds.
	Resize(cols, rows int) error
	// Cancel asks the helper to cancel the operation. It does not block waiting
	// for the remote process to exit; Wait observes the outcome.
	Cancel()
	// Wait blocks until the operation exits or fails. A non-zero remote exit
	// status is a normal ExitStatus with a nil error. On cancellation Wait
	// returns an error matching context.Canceled or ErrCancelled. Wait may be
	// called again and returns the same result; if ctx ends first, Wait
	// returns ctx.Err() without cancelling the operation.
	Wait(ctx context.Context) (ExitStatus, error)
	// Close releases local resources and asks the helper to stop the remote
	// process if it is still running. It is safe to call more than once.
	Close() error
}

// ForwardStream is one raw TCP stream opened by the asset helper toward a
// target. CloseWrite sends EOF in only the local-to-target direction; Close
// ends both directions. The helper carries half-close as RPC frames rather
// than relying on KoKo preserving SSH channel EOF.
type ForwardStream interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	CloseWrite() error
	Close() error
}

// ForwardOpener is implemented by an asset link that can open a helper TCP
// operation through the authenticated transport. It is separate from Opener so
// test openers that only emulate helper operations remain valid.
type ForwardOpener interface {
	// OpenForward opens target:port from the asset-side SSH server. The
	// returned stream is ready for arbitrary TCP bytes.
	OpenForward(ctx context.Context, host string, port int) (ForwardStream, error)
}

// LinkProber is implemented by an established asset link that can perform a
// short, observational helper round trip without establishing or rebuilding
// the link. A failed probe must not alter authentication, tunnel state or idle
// accounting. It is separate from Opener so test openers need not implement
// probing.
type LinkProber interface {
	Probe(ctx context.Context) error
}
