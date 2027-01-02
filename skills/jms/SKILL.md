---
name: jms
description: >-
  Use the jms CLI (jms-cli) to access assets behind a JumpServer v4 bastion:
  server configuration, asset listing, remote commands (jms exec), interactive
  login, SFTP/rsync transfers, reusable tunnels, local TCP port forwarding
  (jms forward), audit snapshots (jms stat), and the auth cache. Trigger when
  the user mentions JumpServer, jms, jms-cli, or a bastion host, or asks in
  Chinese about 堡垒机/跳板机资产、jms 远程执行、文件传输、tunnel/forward/stat.
  Also use when diagnosing jms auth, config, tunnel, forward, or transfer
  failures.
license: LicenseRef-MITNC-1.0
compatibility: >-
  Requires the jms CLI on PATH and a user-configured JumpServer v4 account.
  Linux/macOS (amd64/arm64) and Windows amd64 client are released; Windows
  assets and Windows arm64 are unsupported. Interactive login and config/MFA
  prompts need a real TTY or Windows console. Tunnels need server-side VS Code
  tunnels and local port forwarding plus a matching asset helper; forward needs
  a tunnel owner.
---

# jms — JumpServer v4 CLI

`jms` is a client-side CLI for operating assets behind a JumpServer v4 bastion,
not a server, admin API, or management platform. The Go library API and the
archived Python implementation are outside this skill.

## Scope & Boundaries

- This skill covers `cache`, `config`, `ls`, `exec`, `login`, `sftp`,
  `ssh-pipe`, `tunnel`, `forward`, and `stat`, plus the internal `serve` helper
  (mentioned only so tunnel failures make sense; do not run it manually).
- Anything not mentioned here is not part of this skill; do not guess or
  extrapolate commands, flags, parameters, environment variables, endpoints,
  or paths. If a request is outside the skill or the skill seems wrong,
  contradictory, outdated, or errors unexpectedly, stop and ask; do not "fix"
  it, substitute commands, or retry with guessed parameters. Modifying the
  skill requires explicit user permission and goes through `skill-creator`.
- **Source of truth:** `jms <cmd> --help` and the repository docs
  (`docs/usage.md`, `docs/tunnel.md`, `README.md`) are authoritative for
  current commands, flags, defaults, and limitations. If this skill disagrees
  with the installed binary or docs, report the drift and ask; do not guess.
  Check `--help` before relying on a flag this skill does not list.

Version gates (current release v1.3.0): `forward` requires v1.2.0 or newer;
`tunnel`, `serve`, `--via tunnel`, and `stat` require v1.1.0 or newer;
`config update` requires v1.3.0 or newer. If
`jms --help` lacks the command, the installed binary predates it; say so and
use a newer build instead of inventing flags.

## Transport choice: tunnel first when supported

Hard prerequisites: both `ENABLE_VSCODE_SUPPORT` and `ENABLE_LOCAL_PORT_FORWARD`
must be enabled on the JumpServer/KoKo side, a matching helper must be available
on the asset, and local CLI, local owner, and helper must share the same build
Version and a verifiable Revision. If either server feature is disabled, there
is no client-side workaround.

Preference order for `exec`, `login`, `sftp`, and `ssh-pipe`:

1. When both features and a compatible helper are available, prefer
   `--via tunnel` (or `rsync -e 'jms ssh-pipe --via tunnel'`). Reusing one
   owner avoids repeated login/MFA and new asset sessions.
2. Unknown support: make one bounded tunnel-first attempt (`jms tunnel up ...`
   or one `--via tunnel` command); there is no offline capability query. Do
   not retry in a loop.
3. If setup fails because a required server feature is disabled, the helper is
   missing, or builds are incompatible, stop trying tunnel for that target and
   use direct mode for the four commands; known-disabled means go straight to
   direct.
4. Fall back to direct only when tunnel establishment failed before the remote
   operation started. Never replay a command, PTY session, transfer, or rsync
   stream whose outcome is unknown; report the failure and let the user decide.

`ls`, `config`, `cache`, and `stat` do not use tunnels. `login` requires a real
TTY. `ssh-pipe` never reads stdin for an MFA prompt, on either route or when
creating an owner. `--via` accepts only `tunnel` (else exit 2); `exec`/`login`
reject `--via tunnel` with explicit `-b/--backend`. See [tunnels and forwarding](references/tunnel.md).

## Operating rules

- Start with local metadata: `jms --version`, `jms config list`. Use
  `jms ls [server] [-q KEYWORD]` for asset names; it logs in to JumpServer and
  may prompt for MFA. Do not guess aliases or asset names.
- Never ask the user to paste passwords, OTP secrets, cookies, or tokens into
  chat, and never put secrets in argv, environment variables, logs, or
  repository files. `jms config add` and `jms config update <alias>` are
  interactive and validate credentials before saving; leave them and any MFA
  prompt to the user at a real TTY. `config update` edits an existing alias in
  place; do not run it for the user or without their explicit request.
- Do not modify configuration (`config add`, `config update`, `config remove`,
  `config set-default`, `config migrate`) unless the user asks. Confirm before
  destructive remote commands, overwriting remote files, or `--no-verify`
  transfers.
- Do not clear the auth cache unless the user asks or you are diagnosing stale
  authentication. `cache status`/`cache clear` take a server alias, not
  `@server` target syntax (e.g. `jms cache status prod`); omitting the alias
  covers all servers. An unfiltered clear affects every server and needs
  explicit confirmation; clearing may force later MFA prompts.
- MFA must be non-interactive for automation: use a configured OTP secret, a
  usable Web authentication cache, or (for `--via tunnel`) an existing
  compatible owner. Check `jms cache status`; never guess an interactive MFA
  code or feed stdin. Non-TTY `login` fails; use `exec` and tell the user that
  interactive sessions need a human terminal.
- Report the real exit status and stderr; do not hide remote non-zero exits,
  verification failures, or partial results. Do not retry an operation only
  because it timed out or disconnected. `--no-verify` skips MD5 verification
  and chunk retry; use it only when the user explicitly accepts that guarantee.
- Clean up only resources you created: exact remote temporary paths, and
  tunnels or forwarding mappings you started when the user asks.
  `tunnel down --all` and `forward down --all` are broad cleanups and are not
  safe defaults for an agent; stop only what you are responsible for, or ask
  before broad cleanup. Do not delete sockets, PID files, or runtime state
  manually.

## Quick command chooser

Use `<target>` = `<asset>[@<server>]`. Tunnel mode is listed first only when
the prerequisites above are satisfied; otherwise use direct mode.

| Task | Tunnel-first | Direct |
|---|---|---|
| Run one command | `jms exec --via tunnel <target> 'uname -a'` | `jms exec <target> 'uname -a'` |
| Interactive shell (TTY) | `jms login --via tunnel <target>` | `jms login <target>` |
| Upload/download/relay | `jms sftp --via tunnel <src> <dst>` | `jms sftp <src> <dst>` |
| rsync upload | `rsync -avz -e 'jms ssh-pipe --via tunnel' ./dir/ <target>:/data/` | `rsync -avz -e 'jms ssh-pipe' ./dir/ <target>:/data/` |
| Check/create/stop tunnel | `jms tunnel status <target> --json`, `jms tunnel up <target>`, `jms tunnel down <target>` | — |
| Forward a local port | `jms forward up -L 15432:127.0.0.1:5432 <target>` | — |
| Inspect/remove local forwardings | `jms forward status <target> --json`, `jms forward down --local 127.0.0.1:15432 <target>` | — |
| List assets | — | `jms ls @prod -q web` |
| Audit snapshot | — | `jms stat @prod --json` |
| Inspect auth cache | — | `jms cache status prod` |

`tunnel status --json` and `forward status --json` may include optional
`telemetry`: recent payload rates/totals, concurrency peaks, open latency and
an observational helper probe/round-trip sample. Missing telemetry means an
older owner, not zero latency or zero traffic; probe latency is not an
application's response time. Reading status is local and does not trigger a
probe.

Put jms options before the target: `exec` flags and all `ssh-pipe` options are
parsed only before the target. After the `exec` target, every token is the
remote command, joined with single spaces; quote it as one shell argument. Use
`--` before the target to end jms option parsing. In `ssh-pipe`, `-l <asset>`
is rsync's asset flag, not the global log-level shorthand: put `jms -l LEVEL`
before `ssh-pipe`, or `--log-level LEVEL` after `ssh-pipe` before the target.

## Task router

| Need | Reference |
|---|---|
| Config, credentials, MFA, auth cache, target syntax | [setup, credentials, and assets](references/setup.md) |
| `ls`, `exec`, `login`, `stat`, exit codes, flag placement | [commands and audit snapshots](references/commands.md) |
| SFTP, large files, relay, rsync / `ssh-pipe` | [transfers](references/transfers.md) |
| Tunnel prerequisites/lifecycle/status, forward up/status/down, cleanup | [tunnels and forwarding](references/tunnel.md) |
| Failure decisions, known limits, reporting | [troubleshooting and limits](references/troubleshooting.md) |

## Minimum agent workflow

1. Determine whether the user wants configuration, asset discovery, command
   execution, an interactive session, a transfer, tunnel management, local
   port forwarding, or audit data.
2. Inspect configuration metadata (`jms config list`) and asset names
   (`jms ls`) rather than inventing them. If configuration or interactive MFA
   is missing, give the user the exact human command to run.
3. Choose tunnel-first or direct mode using the transport policy above.
4. Open the matching reference, run the exact command form, and check
   `jms <cmd> --help` if a flag is not listed in the skill.
5. Verify the result (exit status, summary line, JSON state, expected remote
   output) and report failures accurately.
