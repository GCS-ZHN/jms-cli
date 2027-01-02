# Tunnels and port forwarding

Read this for tunnel prerequisites, `tunnel up/status/down`, `forward
up/status/down`, status JSON, cleanup, and idle/security facts. Transport
decision is in `SKILL.md`; failures and limits are in
[troubleshooting](troubleshooting.md).

## Hard prerequisites

- Both `ENABLE_VSCODE_SUPPORT` and `ENABLE_LOCAL_PORT_FORWARD` must be enabled
  on the JumpServer/KoKo side. If either is disabled, tunnel setup cannot
  succeed; there is no client-side workaround. Use direct mode.
- The asset needs a matching helper. Auto-start searches `jms` in
  `$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`, `/opt/homebrew/bin`,
  `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`, `/sbin`, then the inherited
  login `PATH`; paths containing `/` run as given (`~` is not expanded).
  Pre-create with `jms tunnel up --serve-command PATH` (optional
  `--sftp-server`, `--stdin-window`); those flags exist only on `tunnel up`, and
  other `--via tunnel` commands cannot pass them. `jms` never uploads a helper
  or changes server config.
- Local CLI, local owner, and asset helper must share the same build `Version`
  and a verifiable source `Revision`, plus compatible protocols/capabilities.
  Mixed versions, revisions, or archived Python implementations do not
  interoperate; a bare `dev` build without a verifiable revision cannot
  establish a tunnel.
- The target must resolve to protocol `ssh` (including `--protocol` on
  `tunnel up`/`forward up`). `--via` accepts only `tunnel` (else exit 2);
  `exec`/`login` reject combining `--via tunnel` with explicit `-b/--backend`.
- `tunnel up` requires all helper capabilities; `forward up` also requires all
  helper capabilities when it creates or attaches to an owner.
- Version gates: `tunnel`, `serve`, `--via tunnel`, and `stat` need v1.1.0+;
  `forward` needs v1.2.0+; current release v1.3.0. If `jms --help` lacks the
  command, upgrade instead of inventing flags.

## `tunnel` commands

```bash
jms tunnel up [flags] <asset>[@<server>]
jms tunnel status [target] [flags]
jms tunnel down [flags] [target]
```

**`tunnel up`.** Creates or reuses a compatible owner for one SSH asset.
Creating performs a foreground login/MFA flow and adds one asset shell session;
reuse normally adds neither. Flags (verify with `jms tunnel up --help`):
`--account`, `--protocol`,
`--serve-command PATH` (default `jms`), `--sftp-server ABS_PATH`,
`--stdin-window SIZE` (default `1MiB`, range `32KiB`..`64MiB`; creation only),
`--idle-timeout DURATION` (default `30m`; `0` means never), and `--json`.
Creation parameters are fixed at owner creation; stop and re-create to change
them. Incompatible owners are never taken over.

**`tunnel status`.** Shows one live owner, or every live Go owner when no
target is given (incompatible owners are included with `compatible: false`).
Local-only: it does **not** log in, create an asset session, or reset idle.

- No target → all live owners (`--json` array); target → one owner (`--json` object).
  **Without a target, no `--account`/`--protocol` is accepted**; with a target
  they select an ambiguous owner. Check `compatible`, `state` (`ready`,
  `degraded`, `shutting_down`), and `link` (`up`, `down`). There is **no `auth`
  field**; status reflects tunnel state only. Validate JSON with `jq empty`; do
  not parse human output.

**`tunnel down`.** Stops the selected Go owner (closing all its forwarding
listeners), or every Go owner of this runtime with `--all`. It does not log in;
active operations are interrupted, not replayed. If several owners match a
target, use `--account`/`--protocol`; do not guess.

- `--all` takes no target and accepts **no `--account`/`--protocol`**.
- `tunnel down --all` is broad cleanup, not a safe default for an agent; stop
  only the owner you are responsible for, or ask before broad cleanup.

## `jms forward`

`jms forward` is local-to-asset TCP forwarding: a local TCP port owned by the
tunnel reaches a service reachable from the asset. `127.0.0.1` in the target
means the asset itself. Reverse forwarding, SOCKS, and Unix-socket forwarding
are not implemented.

```bash
jms forward up -L [bind:]local_port:target_host:target_port [flags] <target>
jms forward status [target] [--json]
jms forward down --local ADDR:PORT <target>
jms forward down <target>
jms forward down --all
```

**`forward up`.** Requires at least one repeatable `-L/--local` mapping. Form:
`[bind:]local_port:target_host:target_port`; bind may be omitted and defaults to
`127.0.0.1`. **`--local-port` is not a flag; use `-L`.** Local port `0` selects
an ephemeral port reported by the owner; multiple `-L` mappings bind atomically.
Flags: `-L/--local`, `--account`, `--protocol`, `--foreground`,
`--max-connections N` (default 64; **range 1–4096; 0 is rejected**). Run
`jms forward up --help` for current flags.

- A non-loopback bind must be explicit and is reported as exposed; that listener
  is unauthenticated TCP access. Check `forward status --json` for `exposed`
  before leaving a mapping running.
- A normal `up` mapping persists after the CLI exits; `--foreground` removes the
  mapping and closes its connections when the control session ends. Removing
  the last mapping does not stop the owner; `tunnel down` closes all its
  listeners. Mappings are in-memory only and do not survive an owner restart or
  reboot.
- **`forward up` implicitly starts an owner when no compatible owner exists**
  (which may require foreground login/MFA) and requires all helper
  capabilities. Creation parameters (`--serve-command`, `--sftp-server`,
  `--stdin-window`, `--idle-timeout`) belong to `tunnel up` and apply only when
  creating a new owner; `forward up` cannot pass them. Pre-create the owner with
  `tunnel up` if you need custom creation settings; otherwise `forward up`
  auto-creates it with defaults.
- Each accepted local connection on a healthy tunnel is pure forwarding through
  the owner's existing connection: the bound asset is validated only when the
  link is established or rebuilt. The helper path is not subject to JumpServer
  per-target port ACLs or payload audit; do not describe it as a server-enforced
  policy boundary.
- Interrupted forwarded connections are not retried or resumed; already-sent
  bytes are not replayed, and the application must reconnect. There is no
  per-connection idle timeout; use `forward down`/`--foreground` rather than
  expecting idle expiry.
- An auth failure does not stop the owner or remove listeners/mappings; it stays
  alive and a later operation can authenticate again. `forward status`/`down`
  never trigger renewal or recreate the owner. If the owner exits, crashes, is
  stopped, or the machine restarts, all in-memory mappings/listeners disappear;
  nothing auto-restarts, auto-logs in, or restores mappings. Check `forward
  status`/`tunnel status`; if the owner is gone, re-run `forward up`.

**`forward status`.** Shows mappings for one tunnel or every compatible tunnel.
It is a local query: no login, no asset session, no listener change.
Non-loopback listeners are marked because they are reachable without the
owner-only local control endpoint. **Without a target,
`--account`/`--protocol` are not accepted**; with a target they select an
ambiguous owner. `--json` includes effective local addresses and exposed
markers; use the address reported by `forward status` for `--local`.

**`forward down`.** Selection modes:

- `--local ADDR:PORT TARGET`: remove one mapping. `ADDR:PORT` must be the
  effective local address reported by `forward status` (for example
  `127.0.0.1:15432`, using the address actually shown). `--local` requires a
  target and cannot combine with `--all`.
- Bare `TARGET` (without `--local`): remove every forwarding mapping on that
  target.
- `--all`: remove every forwarding mapping on all compatible owners; it **does
  not stop any owner**. `--all` **cannot be combined with a target, `--local`,
  `--account`, or `--protocol`**. If any live owner is incompatible, the
  whole operation fails and **no mappings are removed**.
- With a target, `--account`/`--protocol` select an ambiguous owner; without a
  target only `--all` is allowed.
- `forward down --all` is a broad cleanup and is not a safe default for an
  agent; remove only mappings you are responsible for, or ask before broad
  cleanup. `forward down` does not stop the owner; after its last mapping it
  returns to the normal idle timeout (`30m` by default).

## Owner lifecycle, idle, and security

- Authenticated session state and refresh credentials are handed to the owner
  in memory only; they are not persisted, placed in argv/environment/status, or
  logged. The owner never reads config, keyring, or the Web cache. Status never
  exposes tokens or cookies.
- Local control uses an owner-only endpoint: a Unix socket on Linux/macOS or a
  current-user-only named pipe on Windows; no local TCP listener is created.
  The Windows client still uses a Linux/macOS `jms serve` helper on the asset.
  Do not delete sockets, PID files, or runtime state manually.
- Idle timeout defaults to 30 minutes; active operations keep the owner alive.
  `tunnel status`, `tunnel down`, read-only probes, and failed opens do not
  reset idle. `--idle-timeout 0` disables expiry (`idle_disabled: true`,
  `idle_timeout: "never"`).

## `--via tunnel` capabilities

| Command | Tunnel operation | Required helper capability |
|---|---|---|
| `exec --via tunnel` | Exec channel, no login shell | `exec` |
| `login --via tunnel` | Real PTY channel | `pty` |
| `sftp --via tunnel` | Asset `sftp-server` bridge plus helper execs for MD5 | `sftp` |
| `ssh-pipe --via tunnel` | Full-duplex stdio channel | `stdio` |

If no owner exists, the first `--via tunnel` command creates one: `exec`,
`login`, and `sftp` log in in the foreground and may prompt for MFA; `ssh-pipe`
never reads stdin for MFA and needs OTP or a usable Web cache, or a pre-created
owner (its fallback login is also non-interactive). A non-interactive agent
with interactive MFA should ask the user to run `jms tunnel up` in a TTY or
configure OTP first; never feed the prompt.
