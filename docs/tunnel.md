# Tunnel, serve, forward and stat design

> Primary language: English. Chinese translation: [tunnel_zh.md](tunnel_zh.md).
> Design/protocol/acceptance reference for `jms tunnel`, asset-side `jms serve`, `jms forward` and `jms stat` as of the
> current tree (v1.3.0; tunnel/forward data plane unchanged since v1.2.3; maintainers/advanced users). Commands, flags, exit codes,
> the full status field table and user-facing limitations: [usage.md](usage.md). Architecture/credential model:
> [DEVELOP.md](../DEVELOP.md).
> Acceptance: [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md),
> [FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md). Benchmarks:
> [REPORT-post-opt.md](../benchmarks/tunnel-forward/REPORT-post-opt.md),
> [REPORT-retest-20270101.md](../benchmarks/tunnel-forward/REPORT-retest-20270101.md).

`tunnel`, `serve`, `forward` and `stat` are **CLI-only** and add no public Go library API; `tunnel`/`forward` live
under `internal/` and `stat` adds a CLI plus internal optional interfaces.

## 1. Scope and boundaries

Covers `jms tunnel up|status|down`, asset-side `jms serve`, `--via tunnel` for `exec`/`login`/`sftp`/`ssh-pipe`,
`jms forward up|status|down`, and `jms stat`. KoKo must enable `ENABLE_VSCODE_SUPPORT` and
`ENABLE_LOCAL_PORT_FORWARD`. The owner reuses one authenticated KoKo SSH connection (one one-time token), runs the
helper in a no-PTY login shell on it, and opens one `direct-tcpip` channel per operation to the helper's
asset-loopback listener. `jms` never changes server configuration, uploads a helper, creates server files or
implements a management API; the local owner and helper are client-initiated and short-lived, not JumpServer
services. `jms forward` is local-to-asset TCP only (`-L`). Not implemented: `-R`, SOCKS (`-D`), Unix-socket
forwarding, automatic port discovery, multiplexing, restart recovery or a helper-less owner.

## 2. Participants and build identity

| Participant | Role |
|---|---|
| Local CLI | Runs `tunnel`/`forward`/`stat` or a `--via tunnel` command; resolves the target and logs in in the foreground when creating an owner |
| Local owner (hidden daemon) | Re-execution of the CLI with hidden argument `__tunnel-daemon`; owns the SSH/helper link, session slot, idle timer, forward listeners and status |
| Asset helper | `jms serve` inside the asset login shell; loopback RPC endpoint for `exec`, `pty`, `stdio`, `sftp` and `tcp` |

Compatibility is **tool build identity**: `Version` and source `Revision` must both be equal and valid.
`internal/buildinfo.Validate` rejects an empty version and a `dev` build without a revision; `Equal` compares both
fields. Different versions/revisions, RPC protocols, missing required capabilities and old Python implementations do
not interoperate; same-commit builds for different OS/architectures match when `Version` + `Revision` are equal.

The hidden daemon verifies its **own compiled build** (`runtime.RunDaemon(buildVersion())`), not the parent-supplied
identity. After reading/validating startup config and before restoring the session, establishing the link or
binding its endpoint, it requires its own build to equal the requested owner and expected helper builds and the
requested helper RPC protocol to equal `rpc.ProtocolVersion` (3). A mismatch fails readiness as incompatible without
touching JumpServer API or the local socket, so a swapped daemon cannot impersonate the requested build.

## 3. Protocol versions

The protocol numbers are independent of each other and of the tool build identity.

| Layer | Current | Purpose |
|---|---|---|
| Local CLI ↔ owner, over the owner-only local endpoint | `protocol_version = 2` | `open`, `status`, `down`, forward management, one-shot foreground attachment, and additive `RenewSession` hot swap (same-build owner only). JSON `protocol_version`; human daemon line `protocol=2` |
| Helper startup, over helper stdout/stdin | `startup_protocol = 1` | Version-first announcement → token prompt → ready handshake |
| Asset RPC, over `direct-tcpip` to the helper | `helper_protocol_version = 3` | `HELLO`/`ACK` and per-operation frames; protocol 3 adds helper-side `tcp` and `FrameStdoutEOF`. JSON `helper_protocol_version`; human helper line `protocol=3` |

The helper advertises `exec`, `pty`, `stdio`, `sftp`, `tcp`. `tunnel up` and `forward up` require all;
`exec --via tunnel` requires `exec`, `login --via tunnel` `pty`, `sftp --via tunnel` `sftp`, `ssh-pipe --via
tunnel` `stdio`. RPC versions are checked in announcement and `HELLO`/`ACK`; a different RPC version is rejected. A
different local wire protocol cannot query an owner; a same-wire-protocol owner from another build is visible to
`status` and can be stopped with a matching build but is never used for operations or renewal.

## 4. Lifecycle and authentication

### 4.1 Owner creation and stdin handoff

`findOrStartTunnel` scans locally for a live compatible owner without API access. If none matches it performs the
normal foreground `Login` (MFA allowed; `ssh-pipe --via tunnel` is non-interactive), resolves the asset and starts
the owner. A warm Web cache may avoid a platform login, but owner creation always adds one asset shell session.
The owner reads one bounded JSON `StartupConfig` (max 1 MiB, to EOF) from a private inherited stdin pipe. Its
`SessionState` carries Bearer token, cookies, CSRF token and the current server's optional **in-memory refresh
credentials** (username, password, OTP secret). The owner restores the session and immediately discards the handoff
copy; handoff and its use stay in memory and never touch disk, argv, environment, status or logs. The owner never
reads config/keyring or reads/writes the Web auth cache; its only credential use is bounded API renewal (§4.4).
Readiness uses fd 3 on Linux/macOS; Windows uses a parent-created named pipe whose non-secret name travels in the
environment, with config/session on stdin and parent/peer PID checks.

### 4.2 Link build/rebuild, revalidation and healthy reuse

The owner validates the bound asset **only when establishing or rebuilding** the SSH/helper link, via the concrete
session's `RevalidateAsset` (authenticated GET only: asset search and details). The bound account must remain in
`permed_accounts` (alias or username) and the protocol in `permed_protocols` (case-insensitive); empty lists keep
the `@INPUT`/`ssh` fallback. `ResolveAsset` echoes non-empty overrides and is not proof of permission. Revoked
permission returns `ErrAssetPermission` and maps to `ErrIdentityChanged`, not auth expiry; changed server URL, asset
ID, account or protocol is also rejected as an identity change. A fresh one-time token is created on the same link
setup. On a healthy link, every `--via tunnel` Open (`exec`/`login`/`sftp`/`ssh-pipe`) and every accepted forward
TCP connection is **pure data plane**: no `RevalidateAsset`, no JumpServer API call and no new token. Permission
changes and session expiry are observed only on the next rebuild, matching SSH/KoKo session-level authorization; do
not re-add per-operation or per-connection checks.

### 4.3 Single-flight rebuild

While the link is down, concurrent operations and forward connections share one in-flight establish/rebuild attempt
(`ensureLink`) and its result, including failure. A waiter's own cancellation stops only that waiter; leader
cancellation cancels the shared attempt and waiters observe the failure. Failures never start an operation, and
setup is not retried beyond the transport's connect retry with a fresh one-time token; a later operation may try
again. A started operation is never retried.

### 4.4 Automatic renewal and the pending-refresh diagnostic

On a link build/rebuild, a 401 or explicit authentication 403 from `RevalidateAsset` or `CreateConnectionToken`
makes the owner use its in-memory refresh credentials for one bounded API login (automatic TOTP when an OTP secret
exists; no form login/cookie) and retry that REST request once. The owner and its forward mappings are never
discarded; only that rebuild fails. If renewal fails (interactive MFA without OTP, changed password, or no
credentials), the owner records an internal "pending CLI refresh" diagnostic and returns the auth error to the
operation. That diagnostic (`Status.Auth`) is **not** a tunnel state and is absent from `tunnel status`/JSON and
human output. It does not invalidate the owner, listeners/mappings or started streams; the link stays `degraded`
until a later rebuild with a fresh session succeeds. A successful renewal, revalidation, link setup or CLI
`RenewSession` clears it.

### 4.5 CLI refresh and `RenewSession` hot swap

Two recovery paths; neither recreates the owner, loses forward mappings or replays a started command.

- **Open-based commands** (`exec`/`login`/`sftp` and `ssh-pipe` via `--via tunnel`): when a link rebuild is needed,
  `Open` can return the auth error before acknowledging any operation. The CLI runs a normal `Login`
  (`exec`/`login`/`sftp` may prompt MFA; `ssh-pipe` uses only non-interactive OTP/cache and never reads stdin),
  sends the new state via `RenewSession`, and retries only the pre-start rebuild/Open once. Concurrent `Open` calls
  serialize renewal; a caller that waited for another's completed renewal retries its pre-start Open first.
- **`forward up`/`tunnel up`** do not call `Open`. They check the owner's internal pending-refresh diagnostic; if
  present they run normal `Login` → `RenewSession` before adding mappings or returning status, otherwise they
  continue without login (no Open retry). The same proactive check runs in `findOrStartTunnel` for all
  owner-reusing commands, so an Open-based command may refresh before Open; a rejection first exposed during Open
  uses the path above.

`tunnelRenewState` performs `Login` then one lightweight authenticated GET (`ListAssets`, `limit=1`), so a
warm-cache Bearer already rejected by the server triggers normal bounded recovery (with MFA prompt when
interactive) before handoff. `RenewSession` is additive within local protocol 2 and served only to a same-build
owner. The owner checks the replacement server URL against the bound target, restores it **without logging in**,
performs one live asset revalidation with the replacement session (identity, account/protocol permissions), then
atomically swaps the session slot; failure leaves the current session and diagnostic unchanged. This recovery
validation is not a per-operation check; helper RPC stays 3. `tunnel status`/`down`, `forward status`/`down` and
owner discovery never log in, renew, open an asset session or reset idle.

If owner startup itself returns `ErrAuthExpired`, `findOrStartTunnel` performs the same `tunnelRenewState` refresh
once and retries only the owner start request once; an operation is never retried.

### 4.6 Local control, idle, stopping and helper launch

The control plane never listens on TCP. Linux/macOS use a current-user Unix socket under
`$XDG_RUNTIME_DIR/jms-tunnel` (fallback `<temp>/jms-tunnel-<uid>`) with owner-only permissions, peer-uid
verification and per-target lock/endpoint names; stale sockets are removed only on owner/inode match. Windows uses
`\\.\pipe\jms-tunnel-*` pipes and owner-only descriptors under `%LOCALAPPDATA%\jms\tunnel` with protected DACLs,
reparse-point refusal, peer SID verification and `LockFileEx` locks.

- **Idle:** default 30 minutes without a business operation. Active operations keep the owner alive; status/list
  probes, failed opens and `tunnel status` do not count or reset idle. An accepted operation still in setup is held
  as a pending open (blocks idle shutdown, not counted in `active_operations`); failed setup does not reset idle.
  Any forward listener keeps the owner alive even while auth awaits CLI refresh; `--idle-timeout 0` disables expiry.
- **Stop/mismatch:** `tunnel down` interrupts active operations without replay; `--all` stops only Go owners managed
  by this runtime (never Python owners); ambiguous targets require `--account`/`--protocol`. A mismatched owner is
  reported incompatible and never taken over; stop it with a same-wire-protocol build or wait for idle.
- **Helper launch:** default `--serve-command` is `jms`. Bare names use the explicit common PATH prefix documented
  in [usage.md](usage.md) plus the asset shell's existing `PATH`; a path containing `/` runs as given (`~` not
  expanded). The owner passes `--listen 127.0.0.1:0 --protocol 3 --max-connections 64 --stdin-window <bytes>` plus
  `--sftp-server` when set; these take effect only at owner creation. `--via tunnel` commands have no `--serve-command`: automatic start needs
  a matching helper installed as `jms` in one of those locations, otherwise pre-create the owner with `tunnel up
  --serve-command PATH`. Helper arguments come from the owner.

### 4.7 No replay

Transport connection setup may retry once with a fresh one-time token. Once an operation starts, cancellation,
timeout, helper death or explicit `down` terminates/closes the relevant process groups and channels and returns an
error; it never retries or replays the command, PTY, transfer or rsync stream. A new operation after a link failure
may establish the link once before starting, but already-started work is never restored.

## 5. `jms serve` startup handshake

`jms serve` is the asset-side helper in the `jms` binary, started by an owner inside a registered shell; it is not
a general network service. Its flags are `--listen` (loopback only; default `127.0.0.1:0`), `--protocol` 3,
`--max-connections` 16 (owner passes 64), optional absolute `--sftp-server`, and `--stdin-window` (default `1MiB`,
32 KiB–64 MiB). It supports Linux and macOS only.

1. The helper writes a JSON **announcement** line to stdout: build (version + revision), `startup_protocol`,
   `rpc_protocol`, `capabilities`, PID. No token has been read.
2. It writes the `JMS_SERVE_TOKEN` prompt.
3. The owner verifies build, RPC protocol and required capabilities, then writes a random 256-bit token to helper
   stdin.
4. The helper validates the token, binds an explicit loopback listener (`127/8`, `::1` or `localhost`;
   non-loopback rejected before binding) and writes a JSON **ready** line with real serve PID, host/port and the
   same identity/capabilities. The owner verifies ready before accepting.

Stdout is reserved for this handshake; diagnostics go to stderr. Shell banners/prompts may be interleaved; the owner
skips non-protocol lines and never sends the token before the announcement validates. The helper also validates
build, protocol and token in `HELLO`, and publishes in-process ready state **before** the ready line, rolling back if
that write fails (avoiding a launcher race with `Server.Ready()`). After the token, stdin EOF (for example the tunnel
shell closing) triggers graceful shutdown, cancelling sessions, cleaning process groups and closing the listener; the
owner closes helper stdin first, then force-closes the SSH channel. The token travels only over helper shell stdin
and RPC `HELLO`, never argv/environment/files/logs/status/errors.

## 6. Operations and `--via tunnel`

`--via` accepts only `tunnel` (else exit 2); `exec`/`login` disallow `--via tunnel` with an explicit `-b/--backend`
(the tunnel owns the transport). `ssh-pipe` parses `--via` only before the first positional argument; openrsync
targets follow login (`<asset>` = default server alias, `<asset>@<server>` explicit). Each helper RPC connection
carries exactly one operation over one `direct-tcpip` channel (no multiplexing). Cancellation, client loss or helper
shutdown terminates the whole process group (`SIGTERM`, then `SIGKILL`).

| Operation | Caller | Semantics |
|---|---|---|
| `exec` | `exec --via tunnel`, SFTP verification commands | `shell -c` (non-login), stdin `/dev/null`, separate stdout/stderr/exit status. Default 30 s timeout; trimmed stdout on success, remote stderr to stderr; non-zero remote exit writes captured streams to stderr and propagates the code. Timeout/cancel ends only this operation. |
| `pty` | `login --via tunnel` | Login shell on a real PTY (own process group/controlling terminal), merged output, stdin, resize. CLI preflights a real terminal. `TERM` falls back to `xterm-256color`; only `COLORTERM`, `TERM_PROGRAM`, `TERM_PROGRAM_VERSION`, `COLORFGBG`, `NO_COLOR`, `FORCE_COLOR`, `CLICOLOR`, `CLICOLOR_FORCE` are forwarded (a `dumb` terminal drops color advertising), never `PATH`, `SSH_AUTH_SOCK` or locale. Raw output bytes, resize propagation, `Ctrl+]` exits 0. |
| `stdio` | `ssh-pipe --via tunnel` | Full-duplex `shell -c` with stdin half-close, separate stderr/exit status; stdout carries only rsync bytes. No MFA stdin prompt (configured OTP still used); creating a new owner against an interactive-MFA server fails cleanly instead of consuming protocol input. |
| `sftp` | `sftp --via tunnel` | Trusted asset `sftp-server` with raw SFTP bytes; parallel/chunk/MD5/retry/chroot rules unchanged. Same-asset relay uses one owner, cross-server relay one owner per endpoint; verification commands (`md5sum`, `dd`, `cat`, `stat`, `rm`) use `exec`. `sftp-server` comes only from absolute `--sftp-server` or fixed candidates (`/usr/libexec/sftp-server`, `/usr/libexec/openssh/sftp-server`, `/usr/lib/openssh/sftp-server`, `/usr/lib/ssh/sftp-server`, `/usr/libexec/ssh/sftp-server`); no `PATH`, no shell. Direct filesystem access means permissions/audit may differ from native KoKo SFTP. |
| `tcp` | `forward` only | Helper dials an asset-side target TCP address; no shell (§7). |

The helper's PTY environment starts from its process environment minus `TERM` and the allowlist, then applies the
explicit `TERM` and allowed values.

### 6.1 stdin credit and end-to-end backpressure

`exec` has no stdin. For `stdio`/`pty`/`sftp`/`tcp` the client sets `stdin_flow_control: true` in `HELLO`; `ACK`
returns an initial `stdin_window` and the helper sends `FrameStdinWindow` (type 14, `{"bytes": N}`) after bytes are
written to the child's stdin, returning credit. The client sends `FrameStdin` chunks ≤ 32 KiB and blocks `Write`
when credit is exhausted **without** holding the frame-writer lock, so the helper `controlLoop` still processes
`CANCEL`/`PING`/`RESIZE`. The helper stdin queue is byte-bounded at the
configured window (default 1 MiB, 32 KiB–64 MiB), not frame-slot bounded, so a slow target applies end-to-end
backpressure and a compliant client avoids `stdin_overflow`; legacy/non-compliant peers are still aborted with
`stdin_overflow`.

If the child closes stdin while running or outputting, the helper sends `FrameStdinClosed` (type 15) to a
flow-controlled client; blocked `Write` returns `ErrStdinClosed` while stdout and `EXIT` finish normally. A write
lock serializes `Write`/`CloseWrite`; `CloseWrite` waits for an in-flight `Write` before EOF, `Write` after
`CloseWrite` returns `ErrSessionClosed`, and cancel wakes writers waiting for credit. The runtime's CLI↔owner stdin
relay is byte-bounded at 256 KiB, so many small frames cannot block local control-frame reads.

Flow control was introduced as optional negotiation in RPC protocol 2 and retained by protocol 3 (`tcp`,
`FrameStdoutEOF`). Current builds reject different RPC versions strictly and require the same `Version` + `Revision`
for all three participants; builds before v1.1.1 can still abort a slow tunnel-mode rsync upload with `stdin_overflow`,
so upgrade all three together.

## 7. Port forwarding design

`jms forward` gives a tunnel owner local TCP listeners connecting to services reachable **from the asset** (the
VS Code Remote direction). The usual target is the asset's loopback; it is not reverse forwarding or SOCKS.

### 7.1 Ownership, mapping lifecycle

`forward up` reuses the per-target owner or creates one via the ordinary foreground login (possibly after proactive
refresh). Mappings live only in owner memory; the CLI sends management requests over the owner-only endpoint and
never carries forwarded bytes. Listeners survive CLI exit but not owner restart, crash, `tunnel down` or machine
reboot; nothing restores them and a re-run may require login/MFA.

- Multiple mappings bind atomically or roll back; omitted bind is `127.0.0.1`, non-loopback is explicit and exposed,
  local port `0` returns the effective port, and an exact duplicate explicit mapping is idempotent. `--foreground`
  mappings belong to the control attachment and are removed when it ends (CLI exit, kill or terminal disconnect).
- Removal closes the listener and that mapping's accepted connections immediately without stopping the owner;
  `tunnel down` stops the owner and all mappings. `forward status`/`down` never log in, renew or open an asset
  session; incompatible owners are never taken over. `forward down` has three modes: `--local ADDR:PORT TARGET`
  removes one mapping by its effective endpoint, a bare `TARGET` removes every mapping for that target, and `--all`
  removes mappings on all compatible owners without stopping them. `--account`/`--protocol` are valid only with a
  target; targetless `forward status`/`tunnel status` and the `--all` forms reject them, and `forward down --all`
  also rejects a target and `--local`. If any incompatible owner exists, `forward down --all` fails as a whole and
  removes nothing; it does not skip incompatible owners. Selector syntax and effective endpoints: usage.md.
- A mapping holds the owner out of idle expiry even while its session awaits CLI refresh. Mappings are not
  business operations; accepted forwarded connections are active kind `forward`; `forward_count` counts successful
  `forward up` requests, not TCP connections. Each mapping enforces `--max-connections` (default 64, range
  1–4096) and pauses accepting beyond it; the server can impose lower limits. An explicit `--max-connections 0`
  is rejected as a usage error rather than treated as the default.

### 7.2 Data path and half-close

On each accepted local TCP connection the owner checks the asset link: a healthy link is reused with no API call,
permission recheck or new token; only an absent/broken link is revalidated and rebuilt with a fresh token. It then
opens a `direct-tcpip` channel on the reused (or rebuilt) KoKo SSH connection and asks the helper RPC `tcp` operation
to dial the target from the asset: local application → owner-held listener → reused KoKo SSH → `direct-tcpip` →
helper RPC `tcp` → target TCP service. An initial direct-to-target `direct-tcpip` design failed real acceptance:
KoKo tears down the whole channel on SSH channel EOF, losing target responses after a client write-half-close and
client data after a target-first half-close. The final path uses a real TCP socket inside the helper with explicit
RPC EOF frames; SSH channel EOF cannot represent TCP half-close.

The helper sends `ACK` only after the target TCP connection is established. Client-to-target half-close uses
`FrameStdioEOF` (helper `CloseWrite()`); target output EOF uses `FrameStdoutEOF` (owner closes only its local write
direction and may still send). Both sides close only when both directions end, on reset/cancel/mapping removal/owner
shutdown. Client data uses `FrameStdin` with byte credit, helper output `FrameStdout`; queues are bounded and
propagate backpressure. There is no default connection idle timeout. Each accepted local connection gets its own
helper RPC connection (one operation), subject to helper `--max-connections` (64 from the tunnel, shared with other
operations); mapping requests are not replayed after an unknown result.

There is **no automatic reconnection, resume or data replay at an established connection level**: an interrupted
stream closes, already-sent bytes with an unknown result are not resent, and the application reconnects. While owner
and mapping remain alive, a new local connection starts a new helper `tcp` operation (and may rebuild a down link
first); an interrupted operation is not resumed. Temporary auth failure is not owner exit: mappings/listeners remain,
new connections trigger rebuild validation and automatic renewal, and if that fails only the new connection closes.

### 7.3 Local protocol and security boundary

Local protocol 2 carries forward `add`/`list`/`remove`, the one-shot foreground attachment and backward-compatible
`RenewSession` (same-build only); write requests verify exact build and target key, closing an attachment releases
its mappings, and plain status is read-only. Helper RPC 3 carries `tcp`, `HELLO` target host/port and
`FrameStdoutEOF`, reusing stdin credit and half-close frames.

The helper resolves and connects the target under the asset login account, so reachability is limited by the asset
network and that account's network permissions. KoKo sees only the authenticated helper channel, not per-target
forwarding; asset-sshd `AllowTcpForwarding`/`PermitOpen` do not apply to the helper TCP connection, and JumpServer
provides no per-target port authorization or payload audit on this path. Forwarding is not a server-enforced target
policy boundary. A healthy-link connection does no per-connection asset/account/protocol recheck; only link
build/rebuild validates the bound asset.

The control plane remains only the owner-only local endpoint; local TCP exists only for listeners created by
`forward up`. Loopback TCP has no application-level authentication (other local users can connect); an explicit
non-loopback bind is a network-reachable unauthenticated endpoint and `status` must keep showing exposure. Logs and
status never record payloads, tokens or cookies. `forward` is CLI-only; the public root API is unchanged.

## 8. Status projection and auth-expiry normalization

`tunnel up --json` and `tunnel status [target] --json` share one object; without a target, `tunnel status --json`
returns an array of live Go owners. `tunnelStatusView` exposes **only tunnel-owned state**; the full field table is
in [usage.md](usage.md). Invariants:

- `state` is only `ready`/`degraded`/`shutting_down`; `link` is `up`/`down`. No `auth` field in JSON, no `auth=...`
  in human output; renewal failure is an internal diagnostic and operation error, not a tunnel state. Legacy
  protocol-2 owners reporting internal `state=auth_expired` are projected as `state=degraded` (live TUN-16).
- `protocol_version` stays 2 (daemon line `protocol=2`), `helper_protocol_version` stays 3 (helper line
  `protocol=3`); `serve_pid`/`port` are asset-side. `uptime`/`uptime_seconds` are monotonic; `idle_*` and
  `capabilities` describe idle policy and helper capabilities.
- `pty_count`/`exec_count`/`sftp_count`/`stdio_count` count started high-level operations (`login`, `exec`, `sftp`,
  `ssh-pipe`); one `sftp` transfer counts once, internal verification `exec`s do not count, counters are not rolled
  back on failure/cancel and reset on owner restart. `forward_count` counts successful `forward up` requests.
- Status never exposes tokens, cookies, passwords or refresh credentials. `tunnel status`/`down` and
  `forward status`/`down` never log in, renew, open an asset session or reset idle. A same-wire-protocol owner from
  another build is visible (`compatible: false`) for stop; a different local wire protocol cannot be queried.

### 8.1 Live telemetry

`telemetry` is an optional in-memory owner snapshot; local protocol 2 and helper RPC 3 are unchanged. Older owners
omit it, and the CLI reports it as unavailable rather than as zero latency or zero traffic. `status` only reads
memory: it does not log in, renew, send a probe, reset idle or change peaks or cumulative counters.

- `load.active_by_kind`/`peak_by_kind` and `peak_active` show current and lifetime peaks. Owner `forward` operations
  enter the active count when the remote stream is ready; a mapping's own `active`/`peak_active` counts locally
  accepted TCP connections, including ones still being established or that eventually fail.
- `traffic.out` is local-to-asset and `traffic.in` is asset-to-local payload accepted by the next side. It excludes
  RPC/SSH/TCP framing, retransmissions, control messages and helper probes. The owner's single sampler reads
  per-connection atomic byte counters once per second and retains at most six samples (about five seconds).
  `rate_window_seconds` is the actual covered interval and `sample_age_seconds` is the snapshot age; the window is
  shorter just after startup. Cumulative bytes survive queries and quiet periods and reset when the owner restarts.
- `latency.open` covers successful tunnel-operation and forward-connection setup, from owner admission to remote
  readiness. It includes waiting for a link rebuild, permission validation, helper/remote startup and target TCP
  connection, but excludes CLI-local negotiation, application setup and first-byte time. `link_setup` records only
  attempts that actually establish or rebuild a link, not every caller waiting on the shared attempt. Both retain at
  most 60 seconds and 128 successful samples; failures and cancellations contribute no latency sample. Percentiles
  use nearest rank and include the sample count; an empty window is absent.
- `probe` runs at most one in-flight PING every ten seconds while the link is already up, with a three-second
  timeout. It reuses the existing RPC `ping` over the established SSH/direct-tcpip path but opens a short helper
  connection, so the value includes channel setup and is neither pure network RTT nor a forwarded service's
  application response time. Probing creates no token, logs in nowhere, calls no JumpServer API or `ensureLink`, and
  changes no state, authentication, idle, logging or reconnection behavior. A failure updates only its own failure
  status, consecutive count and last-success age. The field is absent for older owners and before the first probe.
- After authenticating HELLO, the helper admits `ping` separately with one reserved slot outside its
  `--max-connections` data-operation limit and allows at most one concurrent probe. A full data workload therefore
  does not consume the probe slot, and probe queueing or failure never rewrites tunnel state.

`forward status` attaches optional `telemetry` to each mapping in the same list snapshot: `peak_active`,
`accepted_total`, recent `open` latency and that mapping's `traffic`. `forward up` output and mapping identity or
configuration fields are unchanged. A `rate_window_seconds` below five means the owner or mapping started recently
and the window is still filling; the rate is a recent average, not an instantaneous value.

## 9. `jms stat` audit snapshots

`jms stat [server]` reads only the authenticated user's records: asset sessions from
`/api/v1/terminal/my-sessions/` (`date_start`) and platform logins from `/api/v1/audits/my-login-logs/`
(`datetime`); it never resolves assets, creates tokens, opens an asset session or establishes SSH. Authentication
matches other commands (MFA possible); the upper bound is captured before it, so `stat`'s own login is outside the
window. The window is half-open `[since, until)` with `since < until <= captured time`; formats, defaults and exit
codes are in [usage.md](usage.md), and validation runs before config/network access.

Pagination is **complete by construction or an error**: newest-first pages with overlap `min(50, pageSize/2)`,
deduplicated by `id`, filtered to the window, ordered oldest-first by time and `id`. Per page: structure, `id`,
timestamp and order; historical `count` drift may not exceed the overlap; adjacent pages must keep overlap; `next`
must be usable; `--max-pages` is a budget. Any unprovable chain errors and **never reports zero**; an empty window
is valid only with a complete chain (`queries[].boundary_complete`, completion `crossed_since`/`exhausted`).

Sanitization keeps only a fixed 23-field record whitelist (`id`, user/username, asset/asset_id, account, protocol,
type, login_from, remote_addr, duration, is_success, is_finished, date_start/date_end, ip, backend, status,
datetime, user_agent, reason/reason_display, terminal), scalars and display-enum `value`/`label` only; unknown fields
drop and passwords/tokens/cookies never enter results or errors. `--json` emits the `schema_version: 1` snapshot
(`server`, `snapshot_at`, `since`, `until`, `scope: "current_user"`, `queries`, `sessions`, `logins`, `summary`);
unknown statuses are preserved, not coerced to failed. The human summary replaces control characters in
server-provided labels with `U+FFFD` and ends with **"Audit sessions are not counts of underlying SSH
authentications."**

Audit semantics: owner creation always adds an asset shell session; a platform login appears only when `Login`
authenticates (a warm Web cache can make even owner creation add zero), so zero platform logins alone does not prove
SSH reuse. Without expiry/recovery, reused operations add neither; auto-renewal or re-login plus `RenewSession` adds
a platform login but never recreates the owner or adds an asset session. Clear the Web cache, place the fixed window
after owner setup around reused operations, and check `queries`; TUN-16 observed seven login records without precise
attribution and one result proves only its window.

## 10. Implementation, tests, acceptance and architecture pointers

Module responsibilities and package/test rules are in [DEVELOP.md](../DEVELOP.md); the offline harness is in
[e2e/README.md](../e2e/README.md). Package tests are protocol/lifecycle regression only, never acceptance evidence,
and never touch a real JumpServer, keyring or network.

Real acceptance requires an authorised JumpServer/KoKo with the tunnel prerequisites enabled, a real local
terminal/PTY, rsync/files and a matching asset helper; fake/in-memory tests are regression only, and SKIP is NOT RUN.
Dated row-level evidence is in [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md) and
[FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md); release-level verification is in
[releases.md](releases.md), and benchmark reports are under [benchmarks/tunnel-forward/](../benchmarks/tunnel-forward/).

Current acceptance status (dated details in those checklists): live tunnel evidence covers TUN-1..TUN-17; TUN-12's
per-operation revalidation is historical because v1.2.3 validates only on rebuild. Forward acceptance is
**PARTIAL — 7 PASS, 2 PARTIAL, 1 NOT RUN**: FWD-5 (foreground; SIGTERM only) and FWD-8 (exposure; cross-host/LAN
reachability) are PARTIAL, and FWD-9 (authorization changes; forward data-plane 401 auto-renewal) is NOT RUN. Still
NOT RUN or not live-verified (among other items): live revoked-permission rebuild, natural 24 h/30 min expiry, interactive MFA without
OTP, `ssh-pipe --via tunnel` real 401, proactive refresh for `forward up`/`tunnel up`, forward data-plane 401 and
streams across expiry, cross-server `sftp --via tunnel` relay, custom helper-path auto-start, Linux local
desktop/keyring, `stat` multi-page/incomplete-pagination/unknown-status cases, and Windows v1.2.3 real-machine
acceptance. Windows assets/arm64/helper remain unsupported.

The SSH tunnel path and the Web/API authentication path are independent; Web-session expiry is not tunnel expiry.
`state` is only `ready`/`degraded`/`shutting_down`, status has no `auth` field, local protocol stays 2 and helper RPC
stays 3; credentials travel only through the owner-creation stdin handoff and the owner-only endpoint's
`RenewSession`, and the owner never reads config/keyring/Web cache, never recreates itself or drops mappings, and
never replays started work. The architecture and trust-boundary overview is in [DEVELOP.md](../DEVELOP.md); the
operational invariants are stated in §4, §7.3 and §8 above.
