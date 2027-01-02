# Commands: ls, exec, login, and audit snapshots

Read this for `ls`, `exec`, `login`, `stat`, global options, exit codes, and flag placement. Related: [setup](setup.md), [transfers](transfers.md), [tunnels](tunnel.md), [troubleshooting](troubleshooting.md).

## Global options and exit codes

- `-l, --log-level debug|info|warning|error` (default `info`) logs to stderr;
  `-v, --version`. Hidden `--config PATH` selects the config. Put global
  options before the command, or before the target for `exec`/`ssh-pipe`
  (options parse only before the target).
- Exit codes: `0` success; `1` runtime/config/auth/connection/transfer/
  verification failure (`login` non-TTY, `stat` invalid timestamp/window); `2`
  invalid usage (unknown command/flag, bad argument, invalid backend,
  unsupported `--via`); `exec`/`ssh-pipe` propagate remote status `N`.
- A bare `jms` with no arguments prints help and exits `0`; unknown subcommands
  exit `2`. If `jms --help` lacks a command, the binary predates it (see
  version gates in `SKILL.md`).
- For `stat`: invalid flags, `--page-size`/`--max-pages` values, timezone, or
  argument count are exit `2` before config/network; invalid timestamps,
  reversed windows, and future `until` are exit `1` before config/network.

## `jms ls`

`jms ls [server] [-q|--search KEYWORD] [-n|--limit N]` lists authorized assets;
`-n` defaults to 50, `-q` searches all pages and ignores `-n`, server may be
`alias` or `@alias`, and omitted uses the default.

## `jms exec`

`jms exec [flags] <target> [command...]` runs one command on an asset. Run
`jms exec --help`; common flags are
`-b/--backend auto|ssh|ws` (default `auto`), `-t/--timeout N` seconds (default
30, positive), `--account`, `--protocol`, and `--via tunnel`.

- Flags parse only **before** the target. Every token after the target is the
  remote command, verbatim, including `-`/`--`; `--` before the target ends
  flags. Command tokens join with single spaces and are sent as one command
  string; quote the remote command as one shell argument.
- Backends: `ssh` keeps stdout and stderr separate; `ws` merges and
  ANSI/newline-cleans them (cannot separate); `auto` tries SSH first and falls
  back to WebSocket only if SSH connection setup fails. After a command is sent
  there is no retry or fallback. On success, trimmed stdout plus a newline goes
  to stdout and stderr goes verbatim to stderr; on a non-zero remote exit,
  captured stdout/stderr go to stderr and the command exits with the remote
  status (no extra `Error:` line). Timeout/cancellation applies to that
  operation only and never replays it; do not auto-retry a timed-out, disconnected, or
  partially observed command.
## `jms login`

`jms login [flags] <target>` opens an interactive PTY shell on exactly one
target; it accepts no remote
command. Flags: `-b/--backend auto|ssh|ws` (default `auto`), `--account`,
`--protocol`, `--via tunnel`, `--trzsz`/`--no-trzsz` (native trz/tsz, default
on for SSH/tunnel), and `--download-path DIR`.

- **A real TTY is required**: non-TTY stdin exits `1`. Headless agents must not
  invoke `login`; give the user the command to run in a terminal.
- The session ends at `Ctrl+]` or when the remote shell closes (exit `0`);
  `Ctrl+C` goes to the remote shell; resize propagates and the terminal is
  restored on exit, cancel, or error.
- SSH/tunnel login enables native `trz`/`tsz` by default when the remote shell
  has those commands; `--no-trzsz` disables it and `--download-path` skips the
  chooser. Bytes use the same PTY, not a new SFTP/SSH connection; WebSocket
  login does not support it.
- `--via tunnel` uses the tunnel PTY, cannot combine with `-b/--backend`, and
  takes terminal type/colors/size from this invocation. `TERM` falls back to
  `xterm-256color` if absent, `dumb`, or invalid; only an allowlisted subset of
  terminal variables crosses the tunnel (`PATH`, `SSH_AUTH_SOCK`, locale, and
  arbitrary env do not). Creating an owner from `login --via tunnel` may prompt
  MFA on the TTY before the terminal starts.

## `jms stat`

```bash
jms stat [server] [--since TIME] [--until TIME] [--timezone TZ] [--json] \
  [--page-size N] [--max-pages N]
```

Takes a one-time, read-only snapshot for the **current authenticated user**
over `[since, until)`: asset sessions and platform logins only. It opens no
asset session, SSH connection, or tunnel. Authentication may prompt for MFA.

- Server may be `prod` or `@prod`; omitted uses the default. Defaults:
  `--since` today's midnight in `--timezone`; `--until` captured current time;
  `--timezone` `Asia/Shanghai`; `--page-size` 1000 (1–1000); `--max-pages` 20
  (1–10000). Upper bound and snapshot time are captured **before**
  authentication, so `stat`'s own login is outside the window. Window:
  `since < until <= captured time`; `--until` must not be in the future. Dates
  mean midnight in the timezone; ISO forms (including offsets) and JumpServer
  display timestamps are accepted.
- Pagination reads newest-first with completeness/overlap/drift/budget checks;
  incomplete or inconsistent audit data errors, not zeroes.
- `--json` uses a fixed sanitized schema: `schema_version: 1`,
  `scope: "current_user"`, `server`, `snapshot_at`, `since`, `until`,
  `queries`, `sessions`, `logins`, and `summary`; fields outside a whitelist
  are dropped. Prefer `--json`; validate it with `jq -e 'type == "object"'` and
  check `jms`'s own exit status separately (for example with `set -o pipefail`).

- The human summary warns that **audit sessions are not counts of underlying
  SSH authentications**. `stat` measures audit records, not general tunnel
  behavior; see [troubleshooting](troubleshooting.md) for owner-login effects.
