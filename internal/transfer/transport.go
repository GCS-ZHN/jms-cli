package transfer

import (
	"context"

	"github.com/pkg/sftp"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// RemoteTransport is one connected remote endpoint used by Direct and Relay.
//
// It is the seam that separates transfer orchestration from the concrete
// *x/crypto/ssh connection. The built-in SSH path (Connector/SSHConnector)
// adapts a Connection to a RemoteTransport that opens each SFTP client with
// sftp.NewClient(conn.Client()) and runs remote commands as SSH exec channels.
// A tunnel adapter implements RemoteTransport instead: NewSFTPClient creates
// each SFTP client with sftp.NewClientPipe over a tunnel stdio stream, and
// CommandRunner runs md5sum/dd/cat/stat/rm commands through the tunnel's exec
// RPC.
//
// Every SFTP client returned by NewSFTPClient is independent: one is used for
// initial Stat/ReadDir listing and destination resolution, and one is opened
// per worker attempt (plus out-of-band spot checks) through the SFTPFactory
// built from NewSFTPClient. Transfer closes each returned client with
// (*sftp.Client).Close and calls Close on the transport when the endpoint is
// cleaned up. Open errors are classified by Direct/Relay with wrapSFTPError
// ("open subsystem", "open source subsystem" or "open destination subsystem");
// return the raw open error, or an error already classified with wrapping err.
// A tunnel adapter should arrange for closing a client's stream to end the
// remote SFTP session/process and for Close to abort sessions still open; the
// transfer never sees the underlying stream.
//
// CommandRunner returns the runner used for remote verification and merge
// commands (md5sum, dd, cat, stat, rm). It must honor Execute's context and
// timeout and unblock in-flight commands when they end, mirroring
// SSHCommandRunner. NewSFTPClient and CommandRunner may be called
// concurrently by parallel workers, so implementations must be safe for
// concurrent use.
//
// Close closes the endpoint's underlying connection/streams, unblocking
// in-flight SFTP and command I/O. It must be safe to call more than once and
// from multiple goroutines: Direct/Relay call it on completion, failure and
// context cancellation, and the SFTPFactory Abort path calls it when workers
// are canceled or fail.
type RemoteTransport interface {
	// NewSFTPClient opens one independent SFTP session for the endpoint.
	NewSFTPClient(ctx context.Context) (*sftp.Client, error)
	// CommandRunner returns the runner for remote commands on this endpoint.
	CommandRunner() CommandRunner
	// Close closes the endpoint and unblocks in-flight I/O. It is idempotent
	// and safe for concurrent use.
	Close() error
}

// TransportConnector opens the RemoteTransport for one endpoint of a direct
// transfer or relay. It is the tunnel-ready seam alongside Connector.
//
// Direct and Relay use Options.TransportConnector when it is non-nil and fall
// back to Options.Connector (default SSHConnector) otherwise. A
// TransportConnector receives the resolved session and asset once per
// endpoint: Direct calls it once, Relay once for the source and once for the
// destination (even when both endpoints are the same server/asset). Dial
// failures are classified as ErrSSH, like Connector failures.
type TransportConnector interface {
	// DialTransport opens one endpoint transport. The caller owns the returned
	// transport and closes it through its Close method.
	DialTransport(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error)
}

// TransportConnectorFunc adapts a function to TransportConnector.
type TransportConnectorFunc func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error)

// DialTransport implements TransportConnector.
func (f TransportConnectorFunc) DialTransport(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
	return f(ctx, session, asset)
}

// sshTransport adapts the existing SSH Connection/SSHConnector path to
// RemoteTransport. SFTP clients are opened with sftp.NewClient on the shared
// SSH client (one subsystem channel each) and commands run as SSH exec
// channels on the same connection, exactly as before the seam existed.
type sshTransport struct {
	conn Connection
}

// NewSFTPClient opens a new SFTP subsystem channel on the shared SSH connection.
func (t *sshTransport) NewSFTPClient(ctx context.Context) (*sftp.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sftp.NewClient(t.conn.Client())
}

// CommandRunner returns an SSH exec command runner on the shared connection.
func (t *sshTransport) CommandRunner() CommandRunner {
	return NewSSHCommandRunner(t.conn.Client())
}

// Close closes the underlying connection.
func (t *sshTransport) Close() error {
	return t.conn.Close()
}

var _ RemoteTransport = (*sshTransport)(nil)
