// Package runtime owns the local, per-target tunnel daemon, its local
// client API, and the session handoff that lets several CLI invocations reuse
// one authenticated JumpServer session and one asset-side helper.
//
// # Overview
//
// A tunnel owner is one background process bound to one target: a server
// identity, an asset name and id, an account and an asset protocol. The
// process restores an authenticated [jumpserver.Session] in memory from a
// [jumpserver.SessionState] received over a private inherited pipe, opens one
// KoKo SSH transport with one-use connection tokens, starts the configured
// asset-side helper inside that transport's no-PTY shell, and serves local
// clients over an owner-only local control endpoint. On Linux and macOS the
// endpoint is an owner-only Unix domain socket; on Windows it is a named pipe
// with a protected DACL limited to the current user (SYSTEM and Administrators
// may also have access) whose random per-owner name is recorded in an
// owner-only descriptor file under %LocalAppData%\jms\tunnel. Both transports
// verify the peer's user identity (SO_PEERCRED/LOCAL_PEERCRED uid on Unix, the
// peer process token's user SID on Windows). No local TCP listener is created
// for the control plane on any platform; explicit port-forward mappings are
// the only local TCP data listeners and are owned by the daemon.
//
// Clients locate a live owner with [Manager.Find] (no JumpServer API call),
// or create one with [Manager.Start] after the CLI has logged in and resolved
// the asset in the foreground. The daemon revalidates the bound asset with
// its restored session before every operation and rejects changed asset
// identity, changed account/protocol or expired authentication. It never logs
// in again and never persists credentials.
//
// # Hidden daemon command contract
//
// The CLI re-executes the current executable with exactly one argument,
// [HiddenDaemonCommand] ("__tunnel-daemon"), and calls [RunDaemon]. The daemon
// receives no configuration through argv or the environment:
//
//   - stdin: one JSON-encoded [StartupConfig], bounded and read to EOF. It
//     contains the authenticated session state and is treated as secret; the
//     parent closes the pipe after writing.
//   - readiness: on Linux and macOS fd 3 (ExtraFiles[0]); on Windows a
//     parent-created owner-only named pipe whose non-secret random name is
//     passed to the daemon in [ReadinessPipeEnv]. The daemon writes exactly
//     one JSON-encoded readiness line ([Readiness]) and closes the channel.
//     The parent waits for that line and verifies the Windows peer's process
//     identity. On startup failure the line has OK=false plus a non-secret
//     code and message, and the daemon exits non-zero.
//   - stdout/stderr: non-secret diagnostics only. stdout is reserved for the
//     caller's protocol; the runtime writes no payload there.
//
// Startup order: read configuration, validate build identity and target,
// acquire the per-target lock, restore the session, revalidate the asset,
// establish the SSH/helper link, bind the owner-only local endpoint, then
// write readiness. A daemon that finds the target already owned exits with
// [ErrOwnerExists]; the parent then probes the winner.
//
// # Versions and compatibility
//
// Tool builds are compared with [buildinfo.Info] (version and revision,
// validated so a bare development build cannot establish identity).
// [ProtocolVersion] identifies the local client/daemon wire protocol. The
// daemon only serves operations to a client whose build identity equals its
// own and never takes over an existing owner. Read-only status and explicit
// down remain available across tool builds using the same wire protocol so
// an operator can inspect or stop an older owner. Helper build identity and
// the RPC protocol are verified against [HelperConfig] during startup through
// the helper announcement, before the RPC token is sent.
//
// # Asset link
//
// The default [Opener] uses transportssh.Dial for one KoKo SSH transport and
// one asset session. It opens the no-PTY shell on that transport, types a
// shell-quoted command line for the configured helper, reads line-delimited
// helper output while skipping shell banners and prompts, verifies the
// helper announcement, sends the generated RPC token, validates the ready
// line, and then opens one direct-tcpip channel per operation to the helper's
// loopback listener. The helper runs inside the shell channel; no separate
// exec channel or extra asset session is created. Operations are never
// retried after the RPC request starts. If the link is down when a new
// operation begins, the daemon may re-establish the link once (using fresh
// one-use tokens) before starting that operation.
//
// # Port forwarding
//
// A persistent mapping binds a local TCP listener held by the daemon and
// forwards each accepted connection through the helper's TCP RPC operation,
// which dials the target from the asset and carries directional half-close as
// explicit frames. A foreground
// mapping belongs to a live control connection and is removed when that
// connection ends. Mapping definitions are in memory only. While a usable
// mapping exists the owner is held out of idle expiry; explicit down still
// wins. TCP EOF is propagated independently in each direction.
//
// # Idle timeout and explicit stop
//
// An owner with no active operations exits after its idle timeout (default
// 30 minutes). A zero [StartRequest.IdleTimeout] selects that default; setting
// StartRequest.DisableIdle (with a zero timeout) disables expiry entirely.
// Active operations keep the owner alive. Read-only status/list/find probes
// and failed open attempts neither count as operations nor reset the idle
// clock. Down waits until the owner acknowledged shutdown and its endpoint is
// gone; a manager can also stop a same-protocol owner with a different build
// explicitly, but never takes one over automatically.
//
// # Cleanup
//
// Client cancellation or caller loss cancels the in-flight asset-side
// operation; the helper is responsible for terminating the spawned process
// group. Helper or transport death marks the link down and fails active
// operations. Explicit down, idle timeout and process termination close the
// listener, cancel active operations, close the SSH transport and helper
// (closing helper stdin first for graceful shutdown), remove only the endpoint
// this owner created, and release the per-target lock. On Windows the
// per-target lock is a LockFileEx byte-range lock in the same per-user runtime
// directory, and the daemon runs detached from the CLI console.
package runtime
