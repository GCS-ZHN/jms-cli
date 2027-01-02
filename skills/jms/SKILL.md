---
name: jms
description: >-
  Use the jms CLI (jms-cli) from Linux or macOS, or the Windows amd64 client
  build when available, to access assets behind a
  JumpServer v4 bastion: inspect existing server configuration, list or resolve
  authorized assets, run remote commands with jms exec, open interactive
  terminals with jms login, transfer files with jms sftp or rsync through jms
  ssh-pipe, manage reusable tunnels and local TCP port forwarding, and take
  audit snapshots. Use
  whenever the user mentions JumpServer, jms, jms-cli, a bastion host, internal
  assets, or asks to run commands, transfer files, or audit sessions through
  JumpServer. Also trigger for Chinese requests about 堡垒机/跳板机资产, jms
  远程执行、文件传输或 tunnel. Prefer --via tunnel for exec, login, sftp and
  ssh-pipe: try tunnel first when support is unknown, but tunnel works only
  when JumpServer allows SSH port forwarding and enables VS Code tunnels; if
  either is disabled, use direct mode instead of retrying. Covers diagnosing
  jms auth, config, tunnel, and transfer failures.
license: LicenseRef-MITNC-1.0
compatibility: >-
  Requires the jms CLI on PATH, an existing user-configured JumpServer v4
  account, and a real TTY or Windows console for interactive login. Linux and
  macOS (amd64/arm64) and the Windows amd64 client are released (client only;
  Windows assets, Windows arm64, and an asset-side Windows helper are not
  supported). Real Windows acceptance has open items in
  `testdata/acceptance/WINDOWS_CHECKLIST.md`. Tunnel features
  additionally require server-side VS Code tunnels and local port forwarding
  plus a matching jms helper on the asset (Linux/macOS asset helper; Windows
  assets are not supported).
---

# jms — JumpServer v4 CLI

`jms` is a client-side CLI for operating assets behind a JumpServer v4 bastion:
server configuration, asset discovery, remote commands, interactive terminals,
SFTP and rsync transfers, persistent SSH tunnels, local TCP port forwarding, and
audit snapshots. It is **not** a JumpServer server, admin API, or management
platform. Linux/macOS (amd64/arm64) and the Windows amd64 client are released
(client only; Windows assets, Windows arm64, and an asset-side Windows helper
are not supported). Real Windows acceptance still has open items tracked
separately.

## Scope & Boundaries

- Capabilities, commands, subcommands, flags, parameters, environment
  variables, endpoints, and file paths **not mentioned in this skill are not
  part of this skill**. Do not guess or extrapolate them from related tools,
  documentation memory, or pattern-matching across similar CLIs.
- If the user asks for functionality outside this skill, stop and ask — do
  not invent it.
- The consuming agent is not responsible for completing or improving the
  skill. Discovering missing functionality is a signal to **ask the user**,
  not to fill the gap silently.
- If the skill's instructions appear wrong, contradictory, outdated, or
  produce errors when executed, stop and consult the user before proceeding.
  Do not "fix" the skill on the fly, substitute an alternative command, or
  retry with guessed parameters.
- Modifying or extending the skill itself requires explicit user permission
  and should be routed back through `skill-creator`.

This skill covers the Go CLI commands `cache`, `config`, `ls`, `exec`, `login`,
`sftp`, `ssh-pipe`, `tunnel`, and `stat`, plus the internal `serve` helper that
tunnel owners start on the asset. `serve` is documented only so its role in
tunnel failures is clear; do not run it manually as a workaround. The Go
library API and the archived Python implementation are outside this skill.

## Transport choice: tunnel first when supported

**Hard prerequisites.** `jms tunnel` can be established only when the
JumpServer/KoKo side has **both** features enabled:

- `ENABLE_VSCODE_SUPPORT` — VS Code-style tunnel support;
- `ENABLE_LOCAL_PORT_FORWARD` — JumpServer allows SSH local port forwarding.

If either feature is disabled, the tunnel **cannot** be established; there is
no client-side workaround. Do not keep retrying tunnel mode in that case.

A tunnel also requires:

- a compatible helper on the asset: matching `jms` on the asset login `PATH`,
  or an owner pre-created with `jms tunnel up --serve-command PATH` (plus
  optional `--sftp-server ABS_PATH` and `--stdin-window SIZE`);
- local CLI, local owner and asset helper with the same build `Version` and
  source `Revision` (plus compatible protocols/capabilities);
- the target protocol resolving to `ssh`.

`--via tunnel` cannot be combined with an explicit `-b/--backend`.

**Preference order for `exec`, `login`, `sftp`, and `ssh-pipe`:**

1. When the server supports both features and a compatible helper is
   available, **prefer tunnel mode first** — use `--via tunnel` (or
   `rsync -e 'jms ssh-pipe --via tunnel'`). Reusing one owner avoids a fresh
   login/MFA and additional asset sessions.
2. When support is unknown, make **one bounded tunnel-first attempt**
   (`jms tunnel up ...` or a single `--via tunnel` command). There is no
   offline capability query. Do not repeatedly retry a failing tunnel.
3. If tunnel setup fails because VS Code support/port forwarding is disabled,
   the helper is missing, or the builds are incompatible, **stop trying
   tunnel for that target** and use direct mode for the four commands above.
   If you already know the server has either feature disabled, skip tunnel
   mode and go straight to direct mode.
4. Fall back from tunnel to direct **only when tunnel establishment failed
   before the remote operation started**. Never replay a command, PTY
   session, rsync stream, or transfer whose outcome is unknown; report the
   failure and let the user decide.

`ls`, `config`, and `stat` do not use tunnels. Interactive `login` still
requires a real TTY. `ssh-pipe` never reads stdin for an MFA prompt — including
when it creates a new owner — so configure an OTP secret, ensure a valid Web
authentication cache can satisfy login, or have a human pre-create the owner.
The same no-prompt rule applies to direct `ssh-pipe`.

## Operating rules

- Start with local metadata reads: `jms --version` and `jms config list`. Run
  `jms ls [server] [-q KEYWORD]` when you need asset names; it opens a
  JumpServer login and may prompt for MFA. Do not guess aliases or asset names.
- Never ask the user to paste passwords or OTP secrets into chat, and never
  put secrets in argv, environment variables, logs, or repository files.
  `jms config add` is interactive and validates credentials before saving;
  leave it (and any MFA prompt) to the user at a real TTY.
- Do not modify configuration (`config add`, `config remove`,
  `config set-default`, `config migrate`) unless the user asks. Confirm before
  destructive remote commands, `--no-verify` transfers, or overwriting
  remote files.
- Do not clear the authentication cache unless the user asks or you are
  troubleshooting stale authentication; `cache clear` may force later commands
  to prompt for MFA again.
- `login` needs a real terminal. Agents without a TTY should use `exec` and
  explain that interactive sessions need a human terminal or a TTY-capable
  environment.
- MFA must be non-interactive for agent automation: the jms config should have
  an OTP secret for that server, a valid Web authentication cache should
  satisfy login, or an existing compatible tunnel owner should serve that
  target when using `--via tunnel`. Check `jms cache status`; never guess an
  interactive MFA code or feed stdin.
- Do not assume a tunnel works just because `--via tunnel` is accepted. Check
  the server prerequisites and the error/result; fall back only under the
  rules above.
- Report the real exit status and stderr. Do not hide remote non-zero exits,
  transfer verification failures, or partial results, and do not retry an
  operation only because it timed out or disconnected.
- Clean up only resources you created: exact remote temporary paths, and
  tunnels you started if the user asks. `tunnel down --all` is not a safe
  default for an agent.

## Quick command chooser

Use `<target>` = `<asset>[@<server>]`. Tunnel mode is listed first **only for
environments that satisfy the prerequisites above**; otherwise use the direct
form.

| Task | Tunnel-first | Direct |
|---|---|---|
| Run one command | `jms exec --via tunnel <target> 'uname -a'` | `jms exec <target> 'uname -a'` |
| Interactive shell (TTY) | `jms login --via tunnel <target>` | `jms login <target>` |
| Upload/download/relay | `jms sftp --via tunnel <src> <dst>` | `jms sftp <src> <dst>` |
| rsync upload | `rsync -avz -e 'jms ssh-pipe --via tunnel' ./dir/ <target>:/data/` | `rsync -avz -e 'jms ssh-pipe' ./dir/ <target>:/data/` |
| Check existing tunnel | `jms tunnel status <target> --json` | — |
| Create or reuse a tunnel | `jms tunnel up <target>` | — |
| Stop a tunnel | `jms tunnel down <target>` | — |
| Forward a local port to an asset service | `jms forward up -L 15432:127.0.0.1:5432 <target>` | — |
| Inspect/remove local forwardings | `jms forward status <target> --json`, `jms forward down --local 127.0.0.1:15432 <target>` | — |
| List assets | — | `jms ls @prod -q web` |
| Audit snapshot | — | `jms stat @prod --json` |
| Inspect auth cache | — | `jms cache status @prod` |

`tunnel status --json` and `forward status --json` may include optional
`telemetry`: recent payload rates/totals, concurrency peaks, open latency and
an observational helper probe/round-trip sample. Missing telemetry means an
older owner, not zero latency or zero traffic; probe latency is not an
application's response time. Reading status is local and does not trigger a
probe.

Put jms options before the target; this is required for `exec` flags and for
all `ssh-pipe` jms options. After the `exec` target, every token is the remote
command (joined with single spaces). Quote the remote command as one shell
argument when invoking from a shell.

## Task router

Read only the reference needed for the current task.

| Need | Reference |
|---|---|
| Server setup, credentials, MFA, auth cache, target syntax | [setup, credentials, and assets](references/setup.md) |
| `ls`, `exec`, `login`, and `stat` details | [commands and audit snapshots](references/commands.md) |
| SFTP, large files, relay, rsync / `ssh-pipe` | [transfers](references/transfers.md) |
| Tunnel prerequisites, lifecycle, status, cleanup, tunnel errors | [tunnels](references/tunnel.md) |
| Exit codes, fallback decisions, known limitations | [troubleshooting and limits](references/troubleshooting.md) |

## Minimum agent workflow

1. Determine whether the user wants configuration, asset discovery, command
   execution, an interactive session, a transfer, or audit data.
2. Inspect configuration metadata (`jms config list`) and asset names
   (`jms ls`) rather than inventing them. If configuration or interactive MFA
   is missing, give the user the exact human command to run.
3. Choose tunnel-first or direct mode using the transport policy above.
4. Open the matching reference, run the exact command form, and respect flag
   placement and quoting.
5. Verify the result (exit status, summary line, JSON state, expected remote
   output) and report failures accurately.

## Key facts

- Target syntax: `<asset>@<server>` or `<asset>` (default server); the last
  `@` splits the target. `ls` and `stat` also accept `server` / `@server`.
- Exit codes: `0` success; `1` runtime/config/auth/connection failure; `2`
  invalid usage. `exec` and `ssh-pipe` propagate the remote exit status `N`.
- `exec` timeout defaults to 30 seconds; set `-t N` before the target.
- `auto` backend uses SSH first and falls back to WebSocket only during
  connection setup; once a command starts it is never retried or replayed.
  `ws` merges stdout and stderr.
- `login` exits with `Ctrl+]` (exit 0); `Ctrl+C` goes to the remote shell.
  SSH/tunnel logins enable native `trz`/`tsz` transfers by default when the
  remote shell has those commands installed; use `login --no-trzsz` to disable,
  or `--download-path DIR` to skip the local chooser for downloads. Transfers
  stay inside the existing session; `jms sftp` remains the bulk-transfer tool.
- `sftp` verifies MD5 and retries failed chunks by default. Do not pass
  `--no-verify` unless the user explicitly accepts skipping verification.
- `ssh-pipe` downloads larger than about 4 KB can hang because of a KoKo
  half-close issue; use `sftp` for downloads. Only rsync uploads are supported
  through `ssh-pipe`.
- **Do not use Windows rsync with `ssh-pipe`.** Windows rsync builds (including
  cwRsync/Cygwin) can pass invalid handles to the native `jms.exe`, and `jms`
  cannot recover those pipes. Use `jms sftp` or `--via tunnel` for file
  transfers on Windows instead.
- `jms forward` mappings are owned by the tunnel owner and survive CLI exit,
  but not owner restart/reboot. Interrupted forwarded connections are not
  automatically retried or resumed; the application must reconnect. A new
  local connection works if the owner and mapping are still alive. If the
  owner is gone, check status and re-run `forward up` (login/MFA may be
  required). Non-loopback listeners are unauthenticated; the helper target
  path has no per-target JumpServer ACL or payload audit.
- **rsync upload to slow destinations in tunnel mode:** tunnel RPC now uses
  byte-credit stdin backpressure, so slow NFS-like targets should slow the
  transfer instead of aborting with `stdin_overflow` (matching CLI/owner/helper
  builds required). If an existing owner was created with the old behavior or
  the default 1 MiB window is too small for a high-latency/slow target, stop
  it and re-create it with `jms tunnel up --stdin-window 4MiB <target>`
  (`32KiB`..`64MiB`; larger windows trade memory for burst tolerance). On
  older builds (v1.1.0 and earlier), `rsync --no-inc-recursive` is an interim
  workaround; it is not needed on fixed builds.
- `stat` reads only the current user's audit records; audit sessions are not
  counts of underlying SSH authentications.
- The current mainline `jms tunnel`, `jms serve`, `--via tunnel`, and
  `jms stat` are **not included in the v1.0.0 release artifact**. If the installed
  CLI does not list `tunnel` or `stat` in `jms --help`, that binary cannot use
  these features; do not invent flags or silently switch versions.
