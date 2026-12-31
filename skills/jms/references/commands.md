# Commands: exec, login, and audit snapshots

Read this for command execution, interactive sessions, and `jms stat`.
Asset discovery (`jms ls`) and target syntax are covered in
[setup, credentials, and assets](setup.md); file transfer commands are in
[transfers](transfers.md); tunnel lifecycle and preconditions are in
[tunnels](tunnel.md).

## Global options and exit codes

- `-l, --log-level debug|info|warning|error` (default `info`) writes logs to
  stderr.
- `-v, --version` prints the CLI version.
- Hidden `--config PATH` selects a non-default config file. Put global options
  before the command, or before the target for commands with strict argument
  parsing (`exec`, `ssh-pipe`).
- Exit codes: `0` success; `1` runtime/config/auth/connection failure; `2`
  invalid usage. `exec` and `ssh-pipe` propagate a remote exit status `N`
  unchanged. `login` exits `1` on non-TTY stdin. `stat` treats an invalid
  timestamp, reversed window, or future `until` as exit `1`, while bad flags
  or values are exit `2`.

## `jms ls`

```bash
jms ls [server] [-q|--search KEYWORD] [-n|--limit N]
```

Lists authorized assets. `-n` defaults to 50; `-q` searches all pages and
ignores `-n`. Server may be `alias` or `@alias`. See
[setup](setup.md#assets-and-targets) for discovery rules.

## `jms exec`

```bash
jms exec [flags] <target> [command...]
```

Runs one command on an asset.

| Flag | Default | Meaning |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | Direct terminal backend; `websocket` aliases `ws` |
| `-t, --timeout N` | `30` | Overall command timeout in seconds; must be positive |
| `--account ALIAS` | — | Account alias override |
| `--protocol PROTO` | — | Protocol override |
| `--via tunnel` | — | Reuse/create a persistent tunnel instead of a direct connection |

**Flag and argument parsing**

- `exec` flags are parsed only **before** the target. Every token after the
  target is the remote command, verbatim — including tokens starting with
  `-` or `--`.
- Use `--` before the target to end `exec` flags explicitly.
- The command tokens are joined with single spaces and sent as one command
  string. From a shell, quote the whole remote command as one argument so the
  local shell does not expand or split it:

```bash
jms exec web-01@prod 'uname -a && df -h /'
jms exec -t 120 --account root -- web-01@prod 'systemctl is-active nginx'
```

**Direct backends**

- `ssh`: KoKo SSH exec channel. stdout and stderr remain separate. On success,
  trimmed stdout plus a newline goes to stdout; stderr goes verbatim to
  stderr. On a non-zero remote exit, both captured stdout and stderr are
  written to stderr and the command exits with the remote status (no extra
  `Error:` line).
- `ws`: WebSocket terminal with a merged, ANSI/newline-cleaned output stream.
  It is not byte-equivalent to SSH and cannot separate stderr.
- `auto`: tries SSH first and falls back to WebSocket only if SSH connection
  setup fails. After a command is sent, there is no retry or fallback.

**Tunnel route**

- `--via tunnel` uses a persistent owner's SSH transport. It cannot be
  combined with an explicit `-b/--backend`; any `--via` value other than
  `tunnel` is a usage error (exit 2).
- If no compatible owner exists, `--via tunnel` logs in and creates one, which
  may require a foreground MFA prompt. The helper must provide the `exec`
  capability. See [tunnels](tunnel.md).
- If an existing owner's automatic session renewal fails, Open-based commands
  (`exec`/`login`/`sftp`/`ssh-pipe --via tunnel`) run a normal Login after the
  pre-start Open fails (interactive commands may prompt MFA on a TTY;
  `ssh-pipe` never reads stdin), verify it with one lightweight authenticated
  `ListAssets(limit=1)` GET, hand it to the same owner via `RenewSession`, and
  retry Open once. `forward up`/`tunnel up` do not call Open; they check the
  owner's internal pending-refresh diagnostic on reuse and refresh in place
  before continuing. The owner is not recreated and forward mappings are
  preserved. Tunnel status remains tunnel-only and has no `auth` field.
- Timeout/cancellation applies to that operation only; the operation is never
  replayed.
- Output and remote exit semantics match SSH: separate streams and remote
  status propagation. A timed-out or failed tunnel operation is not retried.

Examples:

```bash
# Prefer this when tunnel prerequisites are satisfied
jms exec --via tunnel web-01@prod 'hostname && uptime'

# Direct mode
jms exec -b ssh web-01@prod 'uname -a'
jms exec -b ws web-01 whoami
jms exec -t 120 web-01@prod 'sleep 30 && echo done'
```

Do not retry a timed-out, disconnected, or partially observed command
automatically. The remote operation may have taken effect.

**Known output caveat:** for very fast non-zero exits, KoKo may drop
stdout/stderr even though the exit code is reliable. If output matters, a
short delay before exit or redirecting with `2>&1` can help; report the
caveat rather than claiming the output was empty by definition.

## `jms login`

```bash
jms login [flags] <target>
```

Opens an interactive PTY shell on exactly one target; it accepts no remote
command.

| Flag | Default | Meaning |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | Direct terminal backend |
| `--account ALIAS` | — | Account alias override |
| `--protocol PROTO` | — | Protocol override |
| `--via tunnel` | — | Use the tunnel's PTY operation |
| `--trzsz` / `--no-trzsz` | enabled | Native `trz`/`tsz` integration in SSH/tunnel sessions |
| `--download-path DIR` | — | Save trzsz downloads directly here instead of using the local chooser |

- On Linux/macOS and the Windows amd64 client, SSH/tunnel `login` enables this
  by default. On Windows it uses the console relay and native Windows file
  dialog; `--no-trzsz` disables it and `--download-path DIR` skips the folder
  chooser. WebSocket login does not support trzsz.
- **Real TTY required**: non-TTY stdin fails cleanly with exit code 1. Agents
  in headless environments must not invoke `login`; give the user the command
  to run in a terminal.
- The session ends at `Ctrl+]` or when the remote shell closes, with exit
  code 0. `Ctrl+C` is forwarded to the remote shell, not used to exit the
  client. Window resizes are propagated and the local terminal is restored on
  exit, cancel, or error.
- SSH/tunnel sessions enable native `trz`/`tsz` transfers by default. Remote
  `trz` opens a local file picker and `tsz` a local save chooser; bytes use the
  same PTY, not a new SFTP or SSH connection. During a transfer `Ctrl+C`
  cancels it and `Ctrl+]` disconnects after it finishes. WebSocket sessions do
  not support this integration; ZMODEM is not included.
- `--via tunnel` uses the tunnel's real PTY, cannot be combined with
  `-b/--backend`, and captures terminal type/color/size from this invocation.
  `TERM` falls back to `xterm-256color` if absent, `dumb`, or invalid. Only an
  allowlisted set of terminal variables crosses the tunnel; `PATH`,
  `SSH_AUTH_SOCK`, locale, and arbitrary environment variables do not.
- Creating a tunnel from `login --via tunnel` happens before the interactive
  terminal starts and may prompt for login/MFA on the TTY.

Examples:

```bash
jms login --via tunnel web-01@prod    # tunnel-first when supported
jms login -b ws my-host
jms login --account root my-host@prod
```

## `jms stat`

```bash
jms stat [server] [--since TIME] [--until TIME] [--timezone TZ] [--json] \
  [--page-size N] [--max-pages N]
```

Takes a one-time, read-only audit snapshot for the **current authenticated
user** over the half-open window `[since, until)`. It reads asset sessions and
platform login records only; it does not open an asset session, create an SSH
connection, or use a tunnel. Authentication can prompt for MFA.

| Flag | Default | Meaning |
|---|---|---|
| `--since TIME` | today's midnight in `--timezone` | Inclusive start (ISO date/time or JumpServer display timestamp) |
| `--until TIME` | captured current time | Exclusive end; must not be in the future |
| `--timezone TZ` | `Asia/Shanghai` | Zone for date/times without an explicit offset |
| `--json` | off | Emit sanitized JSON snapshot |
| `--page-size N` | `1000` | Max records per page, 1–1000 |
| `--max-pages N` | `20` | Per-endpoint page budget, 1–10000 |

- The optional server argument may be `prod` or `@prod`; omitted uses the
  default.
- The upper bound and snapshot time are captured **before** authentication, so
  `stat`'s own login is outside the window.
- Dates mean midnight in the chosen timezone. ISO forms (including explicit
  offsets) and JumpServer display timestamps are accepted. The window must
  satisfy `since < until <= captured time`.
- Pagination is read newest-first with overlap/drift/budget checks. Incomplete
  or inconsistent audit data returns an error, not zeroes. An empty result is
  only returned after a provably complete page chain.
- JSON uses a fixed, sanitized schema (`schema_version: 1`,
  `scope: "current_user"`, `server`, `snapshot_at`, `since`, `until`, `queries`,
  `sessions`, `logins`, `summary`). Fields outside a whitelist are dropped.
- The human summary warns that **audit sessions are not counts of underlying
  SSH authentications**. It also replaces control characters in
  server-provided labels before terminal output.

For programmatic use, prefer `--json` and inspect the result; do not parse the
human summary. Validate JSON with `jq` or a JSON parser before consuming it,
for example:

```bash
jms stat @prod --json | jq -e 'type == "object"' >/dev/null
```

`jq` validates the piped JSON; also verify that `jms` itself exited 0 (for
example with `set -o pipefail` or by capturing its exit status separately).

```bash
jms stat @prod --since 2026-12-27 --until 2026-12-28 --json
jms stat --timezone Asia/Shanghai --since '2026-12-27 10:00:00'
```

`stat` is a measurement tool, not proof of general tunnel behavior. Creating a
tunnel owner always adds one asset shell session; it adds a platform login
only when authentication is actually required (a warm Web cache may avoid it).
When no session expiry/recovery occurs, reused operations add neither asset
sessions nor platform logins; automatic renewal or the CLI session handoff
adds one platform login but does not recreate the owner or add an asset
session. To measure reuse, create the owner first, then run `stat` over a fixed
window around later operations.
