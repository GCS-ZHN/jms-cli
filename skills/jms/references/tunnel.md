# Tunnels

Read this for tunnel prerequisites, the tunnel-first decision, owner
lifecycle, `--via tunnel`, status inspection, cleanup, and tunnel failures.
Tunnel support is CLI-only: `config`, `ls`, and `stat` do not use tunnels.

## Hard prerequisites

`jms tunnel` can be established **only when the JumpServer/KoKo deployment has
both of these enabled**:

- `ENABLE_VSCODE_SUPPORT` — VS Code-style tunnel support;
- `ENABLE_LOCAL_PORT_FORWARD` — JumpServer allows SSH local port forwarding.

**If either feature is disabled, tunnel setup cannot succeed.** There is no
client-side workaround, no alternative flag, and no automatic helper upload
that fixes it. Do not loop on tunnel attempts; use direct mode for `exec`,
`login`, `sftp`, and `ssh-pipe` (subject to TTY and MFA constraints).

Additional requirements:

- The target must resolve to protocol `ssh`; `--protocol` on `tunnel up` must
  resolve to `ssh`.
- The local CLI, the local tunnel owner, and the asset-side helper must share
  the same tool build identity: equal `Version` **and** verifiable source
  `Revision`, plus compatible protocols and capabilities. Mixed versions,
  revisions, or the archived Python implementation do not interoperate.
- A binary without a verifiable revision (for example a bare `dev` build with
  no VCS revision) cannot establish a tunnel. Build from a git checkout or use
  a release artifact that carries the identity.
- Asset-side helper: install the matching `jms` executable as `jms` in a common
  lookup directory (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`,
  `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`,
  `/sbin`) or on the asset login `PATH` for automatic start, **or** pre-create
  the owner with `jms tunnel up --serve-command PATH [--sftp-server ABS_PATH] [--stdin-window SIZE]`.
  Bare helper names use that common PATH prefix plus the inherited PATH; a
  path containing `/` runs as given (`~` is not expanded). Other `--via tunnel`
  commands have no `--serve-command` or `--sftp-server` flag. `jms` never
  uploads a helper or changes server configuration.

Release status: `jms tunnel`, `jms serve`, `--via tunnel`, and `jms stat` are
in the current mainline after v1.0.0 and are **not part of the v1.0.0 release
artifact**. If `jms --help` on the installed binary does not list `tunnel` (or
`stat`), that binary cannot use these features. Use a build that includes
them; do not invent flags.

## Preference: tunnel first when supported

For the four tunnel-capable operations, the recommended order is:

1. **Supported environment** (VS Code support + local port forwarding enabled,
   compatible helper available): use tunnel mode first:
   - `jms exec --via tunnel ...`
   - `jms login --via tunnel ...`
   - `jms sftp --via tunnel ...`
   - `rsync ... -e 'jms ssh-pipe --via tunnel' ...`

   Reusing one owner avoids repeated login/MFA and avoids new asset sessions
   for each operation.
2. **Unknown server support**: make one bounded tunnel-first attempt
   (`jms tunnel up ...` or a single `--via tunnel` command). There is no offline
   capability query.
3. **Tunnel setup failed** because a required server feature is disabled,
   the helper is missing, or builds are incompatible: stop trying tunnel for
   that target and use direct mode. Do not retry the same tunnel failure in a
   loop.
4. **Fallback boundary**: direct fallback is allowed only when tunnel
   establishment failed **before** the remote operation started. Never replay
   a command, PTY session, transfer, or rsync stream after it started; report
   the failure instead.

Direct fallback notes:

- `exec`/`sftp` may prompt for MFA on a TTY; non-interactive agents need a
  configured OTP secret or a usable Web authentication cache.
- `login` requires a real TTY even on the direct path.
- `ssh-pipe` never prompts for MFA on either route; direct fallback only works
  when login can complete non-interactively (OTP configured or usable cache).

## Commands

```bash
jms tunnel up [flags] <asset>[@<server>]
jms tunnel status [target] [--account ALIAS] [--protocol PROTO] [--json]
jms tunnel down [--all] [target] [--account ALIAS] [--protocol PROTO]
```

### `tunnel up`

Establishes a new owner or reuses an existing compatible owner for one SSH
asset. Creating an owner performs a normal foreground login/MFA flow (which
may reuse the Web authentication cache); it always establishes one asset shell
session and produces a platform login only when `Login` actually authenticates.
Reuse normally adds neither. If the owner's session is rejected and automatic
renewal fails, recovery has two paths. `exec`, `login`, `sftp` and `ssh-pipe`
via `--via tunnel` call `Open`: after a pre-start Open fails while rebuilding
the asset link needs authentication, the CLI runs a normal `Login` (interactive MFA allowed
for `exec`/`login`/`sftp`; `ssh-pipe` never reads stdin), hands the fresh
session and refresh credentials to the same owner through the owner-only
local control endpoint (`RenewSession`), and retries only the pre-start link
rebuild/Open attempt once. `forward up` and `tunnel up` do not call `Open`; when reusing an owner
they check its internal pending-refresh diagnostic, and if present run the
same normal `Login` (interactive MFA allowed) and session handoff before
adding mappings or returning status, with no Open retry (if absent they
continue without logging in). The CLI `tunnelRenewState` helper first verifies
the fresh login session with one lightweight authenticated GET
(`ListAssets(limit=1)`) so a warm-cache Bearer rejected by the server triggers
normal bounded recovery (including MFA for interactive commands) before the
`SessionState` is handed over. The owner and forward mappings are preserved
and started operations are not replayed; automatic renewal or re-login adds a
platform login to JumpServer audit records.

| Flag | Default | Meaning |
|---|---|---|
| `--account ALIAS` | — | Account alias for target lookup |
| `--protocol PROTO` | — | Protocol override; must resolve to `ssh` |
| `--serve-command PATH` | `jms` | Asset-side helper; bare names use common PATH prefix + inherited PATH, paths containing `/` run as given |
| `--sftp-server ABS_PATH` | — | Absolute asset `sftp-server` path; default probes trusted system paths |
| `--stdin-window SIZE` | `1MiB` | Helper RPC stdin byte-credit window (`32KiB`..`64MiB`; accepts `KiB`/`MiB` suffixes). Applies only when creating an owner; down/re-up an existing owner to change it |
| `--idle-timeout DURATION` | `30m` | Retire owner after this idle time; `0` means never |
| `--json` | off | Emit status as JSON |

```bash
jms tunnel up web-01@prod --json
jms tunnel up web-01@prod --serve-command /opt/jms/jms --sftp-server /usr/lib/openssh/sftp-server --stdin-window 4MiB
```

### `tunnel status`

Shows one live owner, or every live Go owner when no target is given. It is a
local-only query: it does **not** log in, create an asset session, or reset
the idle timer. Reported helper PID and port belong to the asset namespace /
asset loopback; the port is not a local listener. With no target, `--json`
returns an array; with a target, an object.

Use `--account` and `--protocol` to select one owner when multiple owners
match.

### `tunnel down`

Stops the selected Go owner. It does not log in to JumpServer. Active
operations are interrupted explicitly, not replayed. `--all` stops only Go
tunnel owners managed by this runtime; it never touches Python owners. It
accepts either a target or `--all`, not both. If several owners match a
target, specify `--account` (and/or `--protocol`) rather than guessing.
`tunnel down --all` is not a safe default for an agent; stop only the tunnel
you are responsible for, or ask before broad cleanup.

## Port forwarding (`forward`)

`jms forward` is the VS Code-style local-to-asset direction: a local TCP port
is owned by the tunnel and reaches a service reachable from the asset.
`127.0.0.1` in the target means the asset itself; it is resolved and connected
at the asset, not on the workstation.

```bash
jms forward up -L 15432:127.0.0.1:5432 web-01@prod
jms forward up --foreground -L 15432:127.0.0.1:5432 web-01@prod
jms forward status web-01@prod --json
jms forward down --local 127.0.0.1:15432 web-01@prod
jms forward down --all
```

- Default bind is `127.0.0.1`; `--local-port:target_host:target_port` may omit
  the bind. Local port `0` selects an ephemeral port reported by the owner.
  Multiple `-L` mappings are bound atomically. A non-loopback bind must be
  explicit and is reported as exposed; it is unauthenticated TCP access.
- A normal `up` mapping persists after the CLI exits; `--foreground` removes
  the mapping and closes its connections when the control session ends.
  Removing the last mapping does not stop the owner. `tunnel down` also closes
  all forwarding listeners. Mappings are in-memory only and do not survive an
  owner restart.
- Each accepted local connection on a healthy tunnel is pure forwarding: it
  opens a helper RPC `tcp` operation through the owner's existing KoKo SSH
  connection without rechecking JumpServer permissions. The bound asset is
  validated only when the tunnel link is established or rebuilt. The helper
  dials the target from the asset and carries
  half-close as explicit RPC frames because KoKo tears down a channel on EOF.
  A matching helper build is required. The helper path is not subject to
  JumpServer per-target port ACLs or payload audit; do not describe it as a
  server-enforced policy boundary.
- TCP half-close works in both directions. There is no per-connection idle
  timeout; use `forward down`/`--foreground` rather than expecting idle expiry.
  Reverse forwarding, SOCKS and Unix-socket forwarding are not implemented.
- `forward status` and `forward down` only query/update the local owner and do
  not log in. They do not manage incompatible wire-protocol owners; use a
  matching build or wait for idle. Check `forward status --json` for `exposed`
  before leaving a mapping running.
- **No automatic retry or reconnect**: an interrupted forwarded connection is
  closed, already-sent bytes are not replayed, and the client application must
  reconnect; there is no stream resume. If the owner and mapping are still
  alive, a new local connection starts a new helper TCP operation. If the
  asset link is down, the owner validates the bound asset and rebuilds the
  link before that operation starts. Existing interrupted connections are not
  restored.
- An authentication failure does not stop the owner or remove listeners and
  mappings while a listener exists: the owner stays alive under its normal
  idle policy (its pending-refresh state is internal, not a status field), and
  a later operation can renew automatically or hand over a fresh session.
  `forward status`/`down` never trigger renewal and never recreate the owner.
- If the owner exits, crashes, is stopped with `tunnel down`, or the machine
  restarts, all in-memory mappings/listeners disappear. Nothing auto-restarts
  the owner, auto-logs in, or restores mappings. Check `forward status` and
  `tunnel status`; if the owner is gone, re-run `forward up` (which may require
  login/MFA). `--foreground` exits on owner loss. Management requests are not
  blindly retried when their outcome is unknown, to avoid duplicate mappings.

## Owner lifecycle and security

- Authenticated API session state and the current server's in-memory refresh
  credentials (username, password, optional OTP secret) are handed from the
  creating CLI to the local tunnel owner over a private inherited stdin pipe.
  They stay in memory only: credentials are not persisted, placed in
  argv/environment/status, or logged. The owner may use those credentials for
  a bounded API login to refresh the Bearer token (automatic TOTP when
  configured; no form login/cookie), but never reads config/keyring or reads
  or writes the Web authentication cache.
- The owner checks its own compiled build identity before restoring the
  session, binding its socket, or starting the link. It refuses a mismatched
  owner/helper build or RPC protocol.
- When establishing or rebuilding the asset link, the owner revalidates that
  the bound account and protocol still appear in the asset's current
  permissions. A healthy link is reused for operations and forwarded TCP
  connections without another JumpServer API call or token creation. Revoked
  account/protocol permission is an **identity change**, not authentication
  expiry, and is observed on the next link rebuild. On a 401 or explicit
  authentication 403 from link-setup revalidation or
  connection-token creation, the owner uses its in-memory credentials for a
  bounded API login and retries the original REST request once. The SSH link
  is the one being rebuilt; the owner and forward mappings remain, and
  started operations are never replayed. If automatic renewal fails (for example interactive MFA is
  required without an OTP secret, the password changed, or no credentials
  were handed over), the owner records a recoverable pending-refresh
  diagnostic internally and returns an authentication error for that
  operation. This is not owner/tunnel expiry and does not remove listeners or
  mappings; the link remains degraded until a rebuild with a fresh session
  succeeds, and existing started streams are not torn down by renewal itself.
  The diagnostic is never exposed as a status field or `auth=...` output.
- After automatic renewal fails while rebuilding a link, Open-based commands
  (`exec`/`login`/`sftp`/`ssh-pipe --via tunnel`) see the authentication
  error before the operation starts, run a normal `Login` (`exec`/`login`/`sftp` may prompt for MFA on a
  TTY; `ssh-pipe` uses only non-interactive OTP/cache and never reads stdin),
  hand the new session to the same owner via `RenewSession`, and retry only
  the pre-start link rebuild/open attempt once. `forward up` and `tunnel up` do not
  call `Open`: they check the owner's internal pending-refresh diagnostic when
  reusing it and, if present, run normal `Login` (interactive MFA allowed) and
  `RenewSession` before continuing; no Open retry occurs. The CLI login is
  verified by `tunnelRenewState` with one lightweight authenticated
  `ListAssets(limit=1)` GET before handoff. The owner validates the same-build
  request and atomically replaces its in-memory session slot. The owner is not
  recreated, forward mappings are not lost, and started commands or transfers
  are never replayed. The local protocol stays `2` (`RenewSession` is a
  backwards-compatible request used only with a same-build owner), and helper
  RPC stays `3`.
- Local control uses only an owner-only local endpoint: a Unix domain socket on
  Linux/macOS or a current-user-only named pipe on Windows (with peer process
  SID checks). No local TCP listener is created. The Windows client still uses
  a Linux/macOS `jms serve` helper on the asset.
- Default idle timeout is 30 minutes with no active operations. Active
  operations keep the owner alive. `tunnel status`, `tunnel down`, read-only
  probes, and failed open attempts do not reset idle. An accepted operation in
  setup blocks idle shutdown until setup completes without counting as active;
  failed setup does not reset the idle timer. `--idle-timeout 0` disables
  expiry (`idle_disabled: true`, `idle_timeout: "never"`). An existing forward
  listener keeps the owner alive even while authentication is temporarily
  failed (the owner internally awaits CLI refresh), preserving its mappings
  for a later session handoff.
- A live owner with a mismatched build is reported as incompatible and is
  **never taken over**. Stop it explicitly with a build that speaks the same
  local wire protocol (for example the matching build) via `tunnel down`, or
  wait for its idle timeout. Do not delete sockets, PID files, or runtime state
  manually.
- `tunnel status` and `tunnel down` never require authentication to
  JumpServer; they read local owner state only.

`jms tunnel up` reuses an existing owner even when its session needs a CLI
refresh; it does not silently recreate it. Recovery is in place: `tunnel up`
and `forward up` check the owner's internal pending-refresh diagnostic when
reusing it and, if present, perform a normal login and hand the refreshed
session to the same owner before continuing (they do not call Open).
Open-based `exec`/`login`/`sftp` may prompt for MFA on a TTY before retrying
the link rebuild/open attempt once; `ssh-pipe` uses only non-interactive
OTP/cache. Do not stop and
recreate the owner just because an operation
reports an authentication error or the owner awaits a refresh; that also
drops forward mappings. `tunnel status`/`down` and `forward status`/`down` do
not trigger renewal, and tunnel status does not display an authentication
field.

## Using `--via tunnel`

`--via` accepts only `tunnel`; any other value is a usage error (exit 2).
`exec` and `login` reject combining `--via tunnel` with an explicit
`-b/--backend` because the tunnel owns the transport. `exec` flags and all jms
options to `ssh-pipe` must precede the target; `sftp` accepts its jms flags
before or after its two positional arguments (placing them first remains
clearest).

| Command | Tunnel operation | Required helper capability |
|---|---|---|
| `exec --via tunnel` | Exec channel, no login shell | `exec` |
| `login --via tunnel` | Real PTY channel | `pty` |
| `sftp --via tunnel` | Asset `sftp-server` bridge plus helper execs for MD5 verification | `sftp` |
| `ssh-pipe --via tunnel` | Full-duplex stdio channel | `stdio` |

`tunnel up` requires all helper capabilities. If no owner exists, the first
`--via tunnel` command creates one: `exec`, `login`, and `sftp` log in in the
foreground and may prompt for MFA; `ssh-pipe` never reads stdin for MFA and
requires a non-interactive login path (OTP configured or usable Web cache) to
create an owner, or a pre-created owner whose session is valid or can renew
automatically. If automatic renewal on an existing owner fails, the CLI
fallback Login is also non-interactive and may fail cleanly. A non-interactive
agent with no pre-existing owner and interactive MFA should ask the user to
run `jms tunnel up` in a TTY or to configure OTP first, not attempt to feed the
prompt.

### `exec --via tunnel`

Separate stdout/stderr and remote exit-code propagation match SSH exec.
Timeout (`-t`, default 30s) applies to that operation and never triggers a
replay. A failed/timed-out operation is not retried.

### `login --via tunnel`

Requires a real local TTY. Each login takes its terminal type, colors, and
size from the invocation; `TERM` falls back to `xterm-256color` if
absent/`dumb`/invalid. Only an allowlisted subset of terminal variables is
forwarded; `PATH`, `SSH_AUTH_SOCK`, locale, and arbitrary environment are not.
Raw bytes, resize, and `Ctrl+]` behavior match direct login.

### `sftp --via tunnel`

Each remote endpoint is routed through a tunnel. The helper starts the asset's
trusted system `sftp-server` (fixed absolute candidates) or the absolute
`--sftp-server` configured at owner creation; there is no `PATH` lookup.
Filesystem permissions and audit records can differ from native KoKo SFTP;
chroot rules (`./`, `/`, prefix) are unchanged. Same-asset relay reuses one
owner. Cross-server relay through tunnels is untested. Parallelism, chunking,
MD5 verification, and retry behavior stay the same as direct `sftp`.

### `ssh-pipe --via tunnel`

`--via tunnel` must appear before the target, e.g.
`rsync -avz -e 'jms ssh-pipe --via tunnel' ./dir/ asset@server:/data/`.
stdout is exclusively the rsync protocol stream. The bridge never prompts for
MFA, including when it would create a new owner or perform a fallback session
refresh on an existing owner. Direct fallback can succeed only with a
non-interactive login path (OTP configured or usable Web cache).
See [transfers](transfers.md) for the download limitation and argument forms.

### Tuning tunnel stdin backpressure

Tunnel `ssh-pipe` uses byte-credit stdin flow control between owner and helper.
A slow destination (for example NFS) now applies backpressure instead of
aborting with `stdin_overflow` when CLI, owner and helper are matching fixed
builds. `--stdin-window SIZE` on `tunnel up` (or the matching `jms serve` flag)
sets the helper RPC credit window:

| Value | Trade-off |
|---|---|
| default `1MiB` | Safe general default; matches the old helper queue budget |
| `512KiB` | Lower per-operation helper memory, less burst tolerance |
| `4MiB`..`16MiB` | More tolerance for slow/long-latency destinations; more helper memory per active stdin operation |
| max `64MiB` | Hard protocol bound; generally unnecessary unless measured |

The window is fixed at owner creation. Stop and re-create an owner
(`jms tunnel down <target>` then `jms tunnel up --stdin-window 4MiB <target>`)
to apply a new value. The local CLI↔owner hop keeps its separate 256KiB credit.
On older builds without this fix, use `rsync --no-inc-recursive` only as an
interim workaround; do not require it on fixed builds.

## Status JSON for agents

`tunnel up --json` and `tunnel status --json` share this object schema and
expose only tunnel-owned state. Check `compatible`, `state`, and `link`; there
is **no `auth` field** and no `auth=...` in human output. An incompatible
owner cannot be used. `state` is `ready`, `degraded`, or `shutting_down`. A
failed automatic renewal is an operation error and an internal owner
diagnostic, not tunnel expiry; it does not remove the owner or forward
listeners/mappings, and the link stays degraded until a later rebuild
succeeds. A later owner-reusing command can log in and hand over a fresh
session without recreating the owner. For compatibility, a legacy internal
`state=auth_expired` reported by an older protocol-2 owner is normalized to
`state=degraded` in the display projection; authentication state is never
displayed as tunnel state, and JSON still has no `auth` field. If `link` is
`down` (degraded state), a new operation may re-establish the link before
starting, but never replay an already-started operation. Validate programmatic
JSON with a parser such as `jq empty`; do not parse the human output.

| Field | Meaning |
|---|---|
| `asset`, `server`, `account`, `protocol` | Bound target and protocol (`ssh`) |
| `state` | `ready`, `degraded`, or `shutting_down` |
| `link` | Asset SSH/helper link: `up` or `down` |
| `daemon_version`, `daemon_revision` | Local owner build identity |
| `helper_version`, `helper_revision` | Verified helper build identity |
| `client_version`, `client_revision` | Querying CLI build identity |
| `protocol_version` | Local CLI/owner wire protocol (current `2`) |
| `helper_protocol_version` | Asset RPC protocol (current `3`) |
| `compatible` | Whether the querying client and owner builds/protocol are compatible |
| `pid` | Local owner PID |
| `uptime`, `uptime_seconds` | Monotonic owner uptime |
| `serve_pid`, `port` | Asset-side helper PID and asset loopback port (not local) |
| `active_operations` | Current in-flight operations |
| `pty_count`, `exec_count`, `sftp_count`, `stdio_count` | Cumulative CLI operations started on this owner since start (`login`, `exec`, `sftp`, `ssh-pipe`); not JumpServer audit data |
| `forward_listeners`, `forward_count` | Current owner-held local TCP mappings and cumulative successful `forward up` requests |
| `idle_timeout`, `idle_disabled`, `idle_for` | Idle policy and current idle time |
| `capabilities` | Helper-advertised operations: `exec`, `pty`, `stdio`, `sftp`, `tcp` |

Status never exposes tokens or cookies. The operation counters are local
diagnostics; internal SFTP verification execs do not increment `exec_count`,
and one SFTP transfer counts once. Counters reset when the owner restarts and
are not a substitute for `jms stat`. `protocol_version` remains `2` and
`helper_protocol_version` remains `3`; `RenewSession` is a backwards-compatible
request on local protocol `2` used only with a same-build owner.

## Tunnel failure handling

| Symptom | Meaning / action |
|---|---|
| Tunnel setup reports missing VS Code/port-forwarding support or fails to establish | A required server feature is likely disabled; tunnel cannot work here. Do not retry in a loop. Use direct mode where possible. |
| `tunnel`/`stat` missing from `jms --help` | Installed binary predates these features (for example the v1.0.0 artifact). Use a build that includes them. |
| Asset-side helper not found | Install matching `jms` as `jms` in a common lookup directory (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`, `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`, `/sbin`) or on the asset login `PATH`, or have the user pre-create an owner with `--serve-command /absolute/path`; otherwise use direct mode. `jms` never uploads helpers. |
| rsync upload fails with `stdin_overflow` (queue full) | Old/mismatched build or legacy peer: upgrade CLI, owner and helper to matching builds. On a fixed build, slow targets use backpressure; if needed stop and recreate the owner with a larger `--stdin-window` (e.g. `4MiB`). On an old build only, `rsync --no-inc-recursive` is an interim workaround. |
| Build/revision/protocol mismatch or `compatible: false` | Tunnel participants are incompatible. Tunnel mode is unavailable for that owner/helper; use direct mode or matching builds. Do not take over, kill, or delete an incompatible owner unless it is yours and you use a compatible build with `tunnel down`. |
| MFA prompt when creating an owner or refreshing an expired session, or authentication needs interactive input | Agents without a TTY cannot complete it. Ask the user to run `jms tunnel up` (or the interactive command) in a TTY or configure OTP first. `ssh-pipe --via tunnel` never prompts, so it needs a non-interactive login path (OTP or usable cache). |
| 401/auth error from a reused owner or failed automatic renewal | Healthy link reuse makes no JumpServer API call; this error only appears when a down link must be rebuilt and the owner's automatic renewal failed or was not possible (for example interactive MFA without an OTP secret, or a changed password). This is recoverable and not tunnel expiry. Open-based commands log in normally after the pre-start rebuild/Open failure and retry that attempt once; `forward up`/`tunnel up` proactively check the internal pending-refresh diagnostic, log in and hand over a fresh session via `RenewSession`, then continue without an Open retry. `ssh-pipe` stays non-interactive. Owner, listeners and forward mappings are preserved; the link remains degraded until a rebuild succeeds. Do not recreate the owner just for this authentication error; `status`/`down` do not trigger renewal. |
| Permission/identity changed error | Account or protocol permission was revoked or the asset identity changed, observed when a down link is rebuilt and the bound asset is validated. Do not loop or treat it as auth expiry; tell the user to review JumpServer permissions. A changed binding needs a new owner only after permissions are fixed; an authentication renewal failure alone does not require recreation. |
| Operation failed after starting / timed out / disconnected | Do not replay. Report captured output and exit status; the remote effect is unknown. Create a new operation only if the user asks. |
| `tunnel down` says the target matches multiple owners | Add `--account` and/or `--protocol`; do not use `--all` to guess. |

If a tunnel attempt fails before any operation starts and a direct fallback is
still viable, fall back once to direct mode for `exec`,
`login` (TTY only), `sftp`, or `ssh-pipe` (non-interactive auth only). Report
both the tunnel failure and the fallback rather than hiding either.
