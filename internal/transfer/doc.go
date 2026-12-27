// Package transfer implements jms-cli's SFTP transfer engine: direct
// (local <-> one remote) transfers via Direct and remote-to-remote stream
// relays via Relay, built on shared machinery for transfer-spec parsing,
// cp-style destination resolution, recursive file listing, chunk planning,
// parallel workers over shared endpoint transports, inline spot checks,
// post-transfer MD5 verification with chunk-level retry, and SPLIT_FILES part
// merging.
//
// The package is a Go port of the Python reference modules
// src/jms/io/transfer/, src/jms/io/verify.py and the direct-transfer half of
// src/jms/io/service.py. The low-level pieces (PlanTransfer, Execute,
// VerifyFiles, MergeParts, RunTransfer, the opener factories and the hashers)
// are independent of the high-level Direct entry point so that remote-to-
// remote relay can reuse the same engine with two SFTP factories and two
// remote hashers.
//
// Design notes:
//
//   - One connector call (one KoKo connection token and one SSH connection) is
//     made per endpoint per direct transfer or relay (a relay always makes two
//     connections, one for each endpoint, even when both are the same
//     server/asset). Every worker attempt opens its own SFTP client/channel on
//     that shared SSH connection; remote commands (md5sum, dd, cat, stat, rm)
//     run as SSH exec channels on the same connection. Python instead opens a
//     separate web_cli connection per verification round. Go therefore
//     assumes KoKo permits exec channels on a connection opened with a
//     web_sftp token; that assumption needs live JumpServer validation (QA).
//     If KoKo rejects it, a follow-up should add an optional separate exec
//     connector. A tunnel adapter can also bypass the SSH path entirely through
//     Options.TransportConnector: RemoteTransport.NewSFTPClient creates each
//     SFTP client (for example with sftp.NewClientPipe over a tunnel stdio
//     stream) and RemoteTransport.CommandRunner runs remote commands through
//     the tunnel's exec RPC. The default SSH behavior is unchanged.
//   - File metadata (mode, owner, timestamps) is not copied, matching Python.
//   - The library never writes to stdout or stderr; progress and status are
//     delivered through callbacks (progress calls are serialized by Execute).
//   - Chunking thresholds and minimum chunk size default to Python's constants
//     (256 MiB / 16 MiB) and can be overridden in Options (tests inject small
//     values).
package transfer
