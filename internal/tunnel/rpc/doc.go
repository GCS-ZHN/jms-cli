// Package rpc implements the asset-side tunnel RPC used by jms serve.
//
// One RPC connection runs over one already-established stream, normally an SSH
// direct-tcpip channel to the helper's loopback listener. A connection carries
// exactly one operation: the client sends one HELLO frame that authenticates
// the per-tunnel token and selects the operation, the helper starts the
// operation and answers with ACK or ERROR metadata, and then streams output
// until an EXIT frame or an error ends the connection.
//
// # Frame format
//
// Every frame is a 4-byte big-endian length, one type byte and a binary
// payload:
//
//	+--------------------+------+---------------------+
//	| length (4 bytes)   | type | payload (length-1)  |
//	+--------------------+------+---------------------+
//
// The length counts the type byte, so it is always between 1 and
// MaxFramePayload+1. Larger frames are rejected before any allocation of the
// declared size. Command input and command output travel unmodified in
// dedicated frame types; only control metadata (HELLO, ACK, EXIT, RESIZE,
// ERROR) is JSON. Metadata is always a JSON object and is bounded by the same
// frame limit.
//
// # Operations
//
//   - exec: run a command through the user's login shell, with separate stdout
//     and stderr streams and an exit status.
//   - pty: run a login shell on a real pseudo-terminal with a controlling
//     terminal and process group, relaying merged output, stdin and resizes.
//   - stdio: run a command for ssh-pipe (shell -c semantics), with full-duplex
//     stdin, half-close, separate stdout/stderr and an exit status.
//   - sftp: start a trusted absolute sftp-server path with stdio bridged and
//     raw SFTP bytes on stdout/stdin; stderr is drained separately.
//
// Every started process runs in its own session and process group. A client
// cancellation, a lost client stream, context cancellation or a helper
// shutdown terminates the whole process group (SIGTERM, then SIGKILL after a
// grace period). The package never logs request payloads, input, output or
// tokens.
//
// # Version handshake
//
// The RPC protocol version is carried in HELLO and ACK and checked by both
// sides. Before a token is ever sent, the helper process announces its tool
// build identity, RPC protocol and capabilities on stdout; the helper package
// owns that startup protocol and the client checks it before writing the
// token. See package github.com/GCS-ZHN/jms-cli/internal/tunnel/helper.
//
// # Stdin flow control
//
// Clients that open a pty, stdio or sftp operation set stdin_flow_control in
// HELLO. The helper acknowledges with an initial stdin_window (bytes) in ACK
// and sends STDIN_WINDOW frames after it successfully writes stdin bytes to
// the child, returning byte credit. A client must not exceed the window and
// blocks Write when credit is exhausted without holding the frame-writer lock,
// so the helper control loop stays free to process CANCEL, PING and RESIZE
// while a slow child applies backpressure. The helper buffers stdin in a
// byte-bounded queue (1 MiB) with a separate half-close marker, so many small
// frames cannot overflow before the byte window is used. If the child closes
// stdin, the helper sends STDIN_CLOSED; pending writes fail with
// ErrStdinClosed while output and the exit status still complete normally.
// Peers that do not negotiate keep the legacy no-credit behavior and the
// stdin_overflow guard; the extension is part of protocol version 2 and is
// only used after negotiation.
package rpc
