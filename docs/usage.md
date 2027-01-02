# Usage and CLI reference

**English** | [简体中文](usage_zh.md)

`jms` is the command-line client for JumpServer v4 assets. This page is the user guide and full CLI reference. For the
tunnel, `serve`, `forward` and `stat` design see [tunnel.md](tunnel.md); release history is in
[releases.md](releases.md); the Go library is in [library.md](library.md).

## Target syntax, global options and exit codes

### Target syntax

- A target is `<asset>[@<server>]`. The last `@` splits the asset from the server alias; an omitted server uses the
  configured default (the first server added, or `jms config set-default`). `jms ls` and `jms stat` accept an optional
  server argument with or without a leading `@`; `jms sftp` spells remote sides as `<asset>[@<server>]:<path>`.
- Put `jms` options before the target. `exec` and `ssh-pipe` stop parsing their own options at the target: everything
  after it is the remote command verbatim, including `-`/`--` tokens. Use `--` before the target to end option parsing.

### Global options

| Option | Default | Meaning |
|---|---|---|
| `-l, --log-level LEVEL` | `info` | Log level: `debug`, `info`, `warning`, or `error` (case-insensitive). Logs go to stderr. |
| `--config PATH` | platform config path | Hidden global option; selects another configuration file for commands that read configuration (`cache` and `serve` ignore it). |
| `-h, --help` | — | Print help for the command and exit. |
| `-v, --version` | — | Root flag only: print `jms version <value>` and exit. It is not accepted after a subcommand. |

For `ssh-pipe`, `-l` denotes the rsync asset flag and options are parsed only before the target; use `--log-level LEVEL`
after `ssh-pipe` or put `jms -l LEVEL` before it.

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Success (including help and version output). |
| `1` | Runtime, configuration, authentication, connection, transport or transfer failure; a remote login/session failure. |
| `2` | Invalid usage: unknown command/flag, bad flag value, missing or invalid arguments. Usage errors print `Error: ...` and `Run 'jms <command> --help' for usage.` on stderr. |
| `N` | `jms exec` and `jms ssh-pipe` propagate the remote command's exit status `N` (1–255) unchanged. |

- `jms exec` writes captured stdout (trimmed) and stderr (verbatim) to stderr and exits `N` on a non-zero remote
  status (stdout stays empty; no generic `Error:` line); transport/auth/timeout failures exit `1`.
- `jms login` exits `0` on normal end, remote shell close and `Ctrl+]`; a non-TTY stdin (or, on Windows, redirected
  stdin/stdout) fails cleanly with `1`.
- `jms sftp` uses `0`/`1`/`2` for success/runtime/invalid flags or specs (usage errors before any network access).
- `jms stat` returns `2` for invalid flags/values (`--page-size`, `--max-pages`, `--timezone`, unknown flags, too many
  arguments) before config/network access and `1` for an invalid timestamp, reversed/future window (also before
  config/network access) or authentication/API/incomplete-pagination errors.
- An invalid `--stdin-window` in `jms tunnel up`, an explicit `--max-connections` outside 1–4096 in `jms forward up`,
  and rejected selector/`--all` combinations (below) are usage errors (`2`).
- `jms cache`, `jms tunnel` and `jms forward` without a subcommand print help and exit `0`; an unknown subcommand is a
  usage error (`2`). `forward status`/`tunnel status` without a target and `tunnel down --all`/`forward down --all`
  reject `--account`/`--protocol`; `forward down --all` also rejects a target and `--local`.

## Configuration and credentials

### Config file path

`jms` reads one YAML file, `config.yaml`:

- `$XDG_CONFIG_HOME/jms/config.yaml` when `XDG_CONFIG_HOME` is set (on macOS too);
- otherwise `~/Library/Application Support/jms/config.yaml` on macOS, `~/.config/jms/config.yaml` on Linux, or
  `%APPDATA%\jms\config.yaml` on Windows (Windows ignores `XDG_CONFIG_HOME` and fails if `APPDATA` is unset).

There is no `./config.yaml` auto-discovery and no `.env` support. Commands that read configuration can point elsewhere
with the hidden `--config PATH`. The file is written atomically; Unix mode is `0600`, while Windows relies on the per-user profile and
ACL boundary instead of POSIX mode bits.

### Schema v2

```yaml
version: 2.0
default: prod
servers:
  prod:
    id: 0123456789abcdef0123456789abcdef   # random, persistent, opaque
    host: jump.example.com                 # hostname/IP or http(s):// URL
    username: alice
    credential_backend: keyring            # keyring | aes
    # keyring mode stores no password/otp_secret fields in YAML
  legacy:
    id: fedcba9876543210fedcba9876543210
    host: jump2.example.com
    username: bob
    credential_backend: aes
    password: enc:v1:...                   # AES-256-GCM ciphertext
    otp_secret: enc:v1:...                 # optional TOTP secret
```

Each server has a random, persistent, opaque `id`, `host`, `username`, and `credential_backend`. In keyring mode the
YAML holds metadata only; in AES mode the `password` and optional `otp_secret` are `enc:v1:` ciphertext. Legacy
`version: 1.0` files (plaintext or `enc:v1:` values, no ids) remain readable. `jms config migrate` upgrades them to v2;
`jms config add` and `jms config update` also upgrade the file once they write. A v2 keyring config **cannot be
read by the legacy Python v0.2.0 CLI**, so migration is not a freely reversible downgrade — keep a private backup if
you may need the old file.

### Credential backends

`jms config add`/`migrate` accept `--credential-backend auto|keyring|aes` (default `auto`):

- **`keyring` (preferred):** the password and optional OTP secret go to the OS keyring under service `jms-cli` as
  accounts `<id>:password` and `<id>:otp`. macOS uses Keychain; Linux uses Secret Service, which needs a desktop session
  with D-Bus and a provider. An explicit `keyring` request fails instead of falling back. Headless Linux and CI have no
  usable keyring: use `aes` or accept the `auto` fallback warning.
- **`aes`:** secrets are stored in YAML as `enc:v1:` ciphertext. The key is derived with PBKDF2-HMAC-SHA256 (200,000
  iterations) from the server's `host` and `username`, which are public metadata: this is casual-disclosure protection,
  **not** equivalent to the OS keyring.
- **`auto`:** a write-time preference only. It prefers the keyring and falls back to AES when the keyring is unavailable
  or denied, reporting the fallback as a non-secret warning. It is never persisted; reads always use the backend
  recorded for that server. A keyring-backed server whose entry cannot be read fails explicitly and never silently falls
  back to AES.

`jms config update` has no backend flag: it keeps the backend recorded for the alias (`keyring` stays keyring, `aes`
stays aes) and, for a legacy v1 entry, upgrades to v2 using AES. Use `jms config migrate` to change the backend.

### Safety properties

- `jms config list` and the library's `Load` read metadata only: they never resolve/decrypt secrets or trigger keyring
  prompts.
- `config add`, `config update` and `config migrate` stage new credentials under a fresh server id, atomically replace
  the YAML, and only then delete superseded entries. `config remove` deletes only that server's exact
  `<id>:password` and `<id>:otp` accounts; there is no `DeleteAll`, service-wide enumeration or batch-delete command.
- `config remove` takes one alias and asks for confirmation unless `-y/--yes` is given. Removing the default server
  promotes the alphabetically first remaining alias, or leaves no default when none remain.
- **Do not run real-keyring commands or tests with a temporary `HOME`** (it can trigger macOS keychain dialogs). Real
  keyring tests keep the real HOME, use a temporary `--config` and a unique test service or alias, and are gated;
  CI/headless environments skip them (a skip is not a pass). Never commit config files, passwords, OTP secrets or
  tokens, and never put credentials on command lines or in shell history.
- The Web authentication cache is separate from `config.yaml` and described under [`jms cache`](#jms-cache).

## Tunnel-first guidance

When JumpServer enables **both** VS Code tunnels (`ENABLE_VSCODE_SUPPORT`) and SSH local port forwarding
(`ENABLE_LOCAL_PORT_FORWARD`), and a matching `jms` helper is installed on the asset, prefer tunnel mode for `exec`,
`login`, `sftp` and `ssh-pipe`:

```bash
jms tunnel up web-01@prod
jms exec --via tunnel web-01@prod 'uname -a'
jms login --via tunnel web-01@prod
jms sftp --via tunnel ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
```

Otherwise use direct mode: `jms exec web-01@prod 'uname -a'`, `jms login web-01@prod`,
`jms sftp ./report.pdf web-01@prod:/tmp/report.pdf`, or rsync via `jms ssh-pipe`.

- The local CLI, local tunnel owner and asset helper must share the same tool `Version`, verifiable source `Revision`,
  RPC protocol and required capabilities. Mixed versions, Python implementations and binaries without a verifiable build
  identity (for example a bare `dev` build) are rejected.
- If either server feature is disabled, tunnel establishment cannot succeed: use direct mode and do not retry tunnel
  blindly. If server support is unknown, make one tunnel-first attempt and fall back only when setup fails before the
  remote operation starts. Never replay an already-started command, PTY session, transfer or rsync stream.
- For automatic helper start, install the matching `jms` release as `jms` in a common lookup directory or on the asset
  login `PATH`. Bare helper names are searched with this explicit PATH prefix: `$HOME/.local/bin`, `$HOME/bin`,
  `/usr/local/bin`, `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`, `/sbin`, followed by the
  asset shell's existing `PATH`. An explicit helper path containing `/` is executed as given (`~` is not expanded).
  Alternatively pre-create the owner with `jms tunnel up --serve-command PATH [--sftp-server ABS_PATH]
  [--stdin-window SIZE]`. The other `--via tunnel` commands have no `--serve-command` flag. `jms` does not upload a
  helper or change server configuration.

Design, protocol versions, trust boundaries and acceptance scope are in [tunnel.md](tunnel.md); evidence is under
[../testdata/acceptance/](../testdata/acceptance/).

## Commands

### `jms cache`

```bash
jms cache status [server]
jms cache clear [server]
```

No command-specific flags.

The optional argument is the server alias exactly as recorded in the configuration (for example `prod`), not a
`@server` target: a leading `@` is not stripped, so `@prod` does not select the `prod` alias.

- `Login` reuses the API Bearer token and Django session cookie across processes; the first entry is created after a
  normal login. Later commands (including `stat`, unattended `exec`, WebSocket terminals, SFTP, `ssh-pipe` and
  tunnel-owner creation) authenticate only when the cached part is missing, expired or explicitly rejected by
  JumpServer. Connection tokens and asset sessions are never cached.
- If a WebSocket handshake rejects the cached session cookie, the client renews once before sending any terminal
  command. Renewal is a full login (API and MFA first, then the form login), since a form-only refresh could yield an
  MFA-page cookie. Ordinary 403 permission errors, CSRF errors and connection-token errors do not trigger renewal.
- Default `INFO` logs distinguish paths: actual authentication logs `Authenticating to JumpServer` with
  `api_login`/`web_login` fields, later recovery logs `Reauthenticating JumpServer session` with its reason, and a pure
  cache hit emits no authentication `INFO` line.
- Cache state lives under `$XDG_CACHE_HOME/jms/auth` or the platform user cache directory followed by `jms/auth`
  (`%LOCALAPPDATA%\jms\auth` on Windows). It is encrypted with a random local key and accessible only to the current
  user: Unix uses owner-only mode bits; Windows uses a protected DACL limited to the current user, SYSTEM and
  Administrators, with `LockFileEx` as the cross-process lock. A caller-supplied cookie jar disables persistence. Cache
  unavailability never prevents login. It stores no passwords, OTP secrets or connection tokens, and a corrupt record is
  a miss. Tunnel-owner operations reuse the owner's in-memory API session, not this cache (see
  [`jms tunnel`](#jms-tunnel)).
- `cache status` lists aliases, URLs, usernames and existing states (`cookie`, `api` with expiry) and never reveals
  cookie/Bearer/CSRF/password values. `cache clear` deletes snapshots for all servers or one recorded alias and does not
  change configuration, keyring entries, running tunnels or open remote sessions. Use an unfiltered clear for a renamed
  alias or rotated credentials.

```bash
jms cache status
jms cache status prod
jms cache clear prod
jms cache clear
```

### `jms config`

```bash
jms config add <alias> [--set-default] [--credential-backend auto|keyring|aes]
jms config update <alias>
jms config list
jms config remove <alias> [-y|--yes]
jms config set-default <alias>
jms config migrate [alias] [--credential-backend auto|keyring|aes]
```

| Command | Flag | Default | Meaning |
|---|---|---|---|
| `add` | `--set-default` | off | Set the server being added as the default server |
| `add` | `--credential-backend auto\|keyring\|aes` | `auto` | Credential backend for the new or replaced entry |
| `update` | — | — | No command-specific flags |
| `list` | — | — | No command-specific flags |
| `remove` | `-y, --yes` | off | Do not ask for confirmation |
| `set-default` | — | — | No command-specific flags |
| `migrate` | `--credential-backend auto\|keyring\|aes` | `auto` | Target credential backend |

- `config` without a subcommand prints help. `add` creates or replaces one alias: it prompts for host, username, hidden
  password (twice) and an optional hidden OTP secret, then validates full dual authentication (including MFA) **before**
  saving; nothing is written on failure. The first server added becomes the default; `--set-default` overrides that.
  Re-adding an alias replaces its metadata and credentials; a legacy v1 file is upgraded to v2 when written. Use
  `config update` to change an existing alias in place.
- `update` changes an existing alias in place; it is interactive only and has no command-specific flags. It prompts on
  stderr, showing current metadata as defaults: host and username (empty keeps the current value), a hidden password
  (empty keeps the current value; a non-empty value asks for confirmation and a mismatch aborts without writing), and
  an optional hidden OTP secret (empty keeps the current value, `-` removes the stored secret so later logins use
  manual MFA codes unless a new secret is set). Before writing, the merged server is validated with full dual
  authentication including MFA; nothing is written on failure. If the configuration entry or a kept credential
  changes while validation is in progress, the update fails without writing; serialize concurrent mutations. The alias,
  default-server selection and recorded credential backend stay unchanged (`keyring` stays keyring, `aes` stays aes; a
  legacy v1 entry is upgraded to v2 using AES). Use `config migrate` to change the backend and `config set-default`
  to change the default. Only
  credentials being kept are resolved from the recorded backend, so password and OTP secret can both be replaced even
  when the old keyring entry is missing. New credentials are staged under a fresh server id and the file is atomically
  replaced; old keyring entries are deleted only after commit, with cleanup failures reported as warnings. An explicit
  keyring write failure leaves the old config and credentials untouched (never a silent downgrade to AES). On success
  it prints `[OK] Server '<alias>' updated (<path>)` plus `[OK] Credential backend: <backend>` when the backend is
  known, with warnings on stderr; secrets are never printed. A missing or malformed config, or an unknown alias, fails
  before prompting (exit 1); the unknown-alias error lists available aliases. A missing, empty or extra alias is a
  usage error (exit 2). Accepting every default (pressing Enter for all fields) is not a no-op: it still validates and
  rewrites the entry under a fresh server id (re-staging keyring entries when applicable).
- `list` shows `Alias / Host / Username / Default` (default marked `*`) from metadata only; it never resolves or
  decrypts secrets or touches the keyring, and never rewrites the file. `remove` removes one alias and its exact keyring
  accounts; `set-default` changes the default without resolving credentials.
- `migrate` upgrades v1 files to v2 and moves credentials for one alias (or all when omitted) to the requested backend;
  `auto` prefers keyring, then AES. Target credentials are staged under fresh ids before the file changes, so a failed
  migration leaves the old config and credentials untouched; keyring cleanup failures after a committed change are
  warnings.

```bash
jms config add prod
jms config add backup --set-default --credential-backend aes
jms config update prod
jms config migrate prod --credential-backend keyring
```

### `jms ls`

```bash
jms ls [server] [-q|--search KEYWORD] [-n|--limit N]
```

| Flag | Default | Meaning |
|---|---|---|
| `-q, --search KEYWORD` | — | Search keyword; a non-empty search searches all pages and ignores the limit |
| `-n, --limit N` | `50` | Maximum number of assets to list |

Lists authorized assets with `Name / Address / Platform / Type` and a total; the optional server argument may be written
as `prod` or `@prod`. Failures go to stderr and do not write to stdout. With no matches it prints `No assets found.`

```bash
jms ls @prod
jms ls prod -q mysql
jms ls -n 10
```

### `jms exec`

```bash
jms exec [flags] <target> [command...]
```

| Flag | Default | Meaning |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | Terminal backend (`websocket` is an alias for `ws`) |
| `-t, --timeout N` | `30` | Overall command timeout in seconds (must be positive) |
| `--account ALIAS` | — | Account alias override (for example `@USER`) |
| `--protocol PROTO` | — | Protocol override |
| `--via tunnel` | — | Reuse a persistent tunnel instead of opening a direct connection |

- `exec` parses its own flags only before the target. Everything after the target is the remote command, verbatim,
  including tokens starting with `-` or `--`; use `--` before the target to end `exec` flags explicitly. The tokens are
  joined with single spaces and sent once.
- **`ssh`:** KoKo SSH exec channel. stdout and stderr stay separate. On success the remote stdout is written trimmed
  with one trailing newline to stdout, and remote stderr is written verbatim to stderr. A non-zero remote exit writes
  captured stdout (trimmed) and stderr (verbatim) to stderr and exits with the remote status (no extra `Error:` line).
- **`ws`:** KoKo WebSocket terminal. It has one merged output stream (no separate stderr); output is ANSI/newline
  cleaned, returned as stdout, and written trimmed to stdout on success or to stderr on non-zero exit. The exit code is
  propagated. **`auto`:** tries SSH first; falls back to WebSocket only if SSH connection setup fails. Once a command
  has been sent, failures never trigger a retry or fallback, and a remote command is never re-executed after a timeout
  or disconnect.
- **`--via tunnel`:** preferred when server support and a compatible helper exist; routes the command through a
  persistent tunnel owner (creating it first if none exists). The tunnel owns the SSH transport, so `--via tunnel`
  cannot be combined with an explicit `-b/--backend`; any other `--via` value is a usage error (exit 2). Remote exit
  status, separate SSH stdout/stderr and the `-t` timeout behavior are the same as direct SSH; a timed-out or failed
  tunnel operation is never replayed.

```bash
jms exec web-01@prod 'uname -a'
jms exec -b ws web-01 whoami
jms exec --account root -- web-01@prod df -h
jms exec --via tunnel web-01@prod 'hostname'
```

### `jms login`

```bash
jms login [flags] <target>
```

| Flag | Default | Meaning |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | Terminal backend (`websocket` is an alias for `ws`) |
| `--account ALIAS` | — | Account alias override |
| `--protocol PROTO` | — | Protocol override |
| `--via tunnel` | — | Reuse a persistent tunnel and its real PTY |
| `--trzsz` | `true` | Enable local trzsz integration (`trz`/`tsz`) in interactive SSH and tunnel sessions |
| `--no-trzsz` | off | Disable local trzsz integration |
| `--download-path DIR` | — | Save trzsz downloads to this local directory instead of using the file chooser |

- `login` takes exactly one target and no remote command. It runs an interactive PTY shell until the remote shell closes
  or you press **`Ctrl+]`**; `Ctrl+C` is forwarded to the remote shell, resizes are propagated, and the local terminal
  is restored on exit, cancel or error. `SIGTERM`/`SIGHUP` (and an external `SIGINT`) cancel gracefully; a second
  interrupt forces exit. On Windows, `Ctrl+Break` cancels locally instead of being forwarded.
- A non-TTY stdin fails cleanly with exit code 1, and on Windows interactive login requires a real console on stdout
  as well; redirected interactive stdin/stdout is rejected. Normal end, remote shell close and `Ctrl+]` exit are all
  exit code 0.
- SSH and tunnel logins enable native [trzsz](https://github.com/trzsz/trzsz-go) support in the same PTY by default. If
  the remote shell has `trz` or `tsz`, the remote command opens a local chooser or save dialog with progress; no second
  JumpServer connection is created, and nested SSH, container and tmux shells work. During a transfer, `Ctrl+C` cancels
  it and `Ctrl+]` disconnects after it finishes. WebSocket logins continue without byte-transparent transfers, and
  ZMODEM (`rz`/`sz`) is not included. On Linux the chooser requires `zenity`; `--download-path` avoids it for downloads.
  The local directory is chosen on the `jms` machine, and there is no separate overwrite confirmation (for example
  `tsz -y`), so avoid `--download-path` for untrusted targets. Windows uses the native file dialog.
- **`--via tunnel`:** preferred when server support and a compatible helper exist; routes the session through a
  persistent tunnel's PTY operation and cannot be combined with `-b/--backend`. Terminal type, color capabilities and
  initial size come from this invocation, not the daemon. `TERM` is forwarded after validation, falling back to
  `xterm-256color` when absent, `dumb` or invalid; only the allowlisted variables (`COLORTERM`, `TERM_PROGRAM`,
  `TERM_PROGRAM_VERSION`, `COLORFGBG`, `NO_COLOR`, `FORCE_COLOR`, `CLICOLOR`, `CLICOLOR_FORCE`) are forwarded, and a
  `dumb` local `TERM` removes color advertisements. `PATH`, `SSH_AUTH_SOCK`, locale and arbitrary variables are not
  forwarded. Raw PTY output, resize propagation and `Ctrl+]` behave as for a direct login.

```bash
jms login web-01@prod
jms login -b ssh --account root my-host@prod
jms login --no-trzsz web-01@prod
jms login --via tunnel web-01@prod
```

### `jms sftp`

```bash
jms sftp [flags] <src> <dst>
```

Remote sides use `<asset>[@<server>]:<path>` (default server when omitted). Direction is detected automatically: local
-> remote is upload, remote -> local is download, and remote -> remote is a relay (streamed SFTP-to-SFTP, never written
to local disk). Destination paths follow `cp`-style semantics. On Windows, drive-qualified and UNC paths are local
sides, never remote specs (for example `C:\data\report.pdf` and `\\server\share\report.pdf`); a one-letter asset
name cannot be written as `C:/path` (use `C@server:/path`).

| Flag | Default | Meaning |
|---|---|---|
| `-j, --parallel N` | `4` | Number of parallel workers |
| `-p, --policy full\|files_only` | `full` | `full` allows large-file chunking; `files_only` transfers each file whole |
| `--split-policy seek\|split-files` | `seek` | How chunks are written to a remote destination; downloads always use `seek` |
| `--chroot PATH` | `./` | SFTP chroot in SSH-exec terms: `./` = HOME, `/` disables translation, other values prefix paths |
| `--no-verify` | off | Skip post-transfer MD5 verification and chunk-level retry |
| `-R, --recursive` | off | Recurse into directories |
| `--skip-hidden` | off | Skip hidden files and directories (names starting with `.`) |
| `--account ALIAS` | — | Account override, applied to both relay sides |
| `--via tunnel` | — | Reuse persistent tunnel(s) for the remote endpoint(s) |

- Multiple files run concurrently on `-j` workers; one SSH connection and token are shared per endpoint and each worker
  uses its own SFTP channel. A relay uses one connection/token per endpoint, even for the same asset or server; both
  sides are resolved and authenticated independently and nothing is transferred unless both succeed. `--account` applies
  to both relay sides and `-R`/`--skip-hidden` apply to the relayed tree.
- Files larger than **256 MiB** are chunked when `--policy full` is active and more than one worker is used (minimum chunk
  16 MiB). Remote destinations
  use seek-writes into a preallocated file (`seek`, default) or per-chunk part files merged with a remote `cat`
  (`split-files`). After transfer, MD5 is verified; failed chunks are re-transmitted for up to three rounds by default,
  then verified again. `--no-verify` disables this. Relay uses bounded buffers, not local disk.
- **`--via tunnel`** routes each remote endpoint through a persistent tunnel: SFTP data uses the asset's trusted system
  `sftp-server` (or the absolute `--sftp-server` configured at owner creation), and MD5/verification commands use tunnel
  exec channels. Same-asset relay reuses one owner; cross-server relay would use one owner per endpoint. Parallelism,
  chunking, MD5 verification/retry and `--chroot` rules are unchanged. Because the helper runs the asset's `sftp-server`
  directly, filesystem permissions and audit records can differ from native KoKo SFTP. Any `--via` value other than
  `tunnel` is a usage error (exit 2).
- Progress and status lines go to stderr. On success a one-line summary (`Transfer complete: ...`) goes to stdout with
  exit 0; runtime failures exit 1; invalid flags or specs are usage errors (exit 2) before any network access.

```bash
# Same-server upload/download (preferred when tunnel prerequisites are met):
jms sftp --via tunnel ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp --via tunnel web-01@prod:/tmp/data.tar.gz ./data.tar.gz

# Direct mode:
jms sftp ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp web-01@prod:/tmp/data.tar.gz ./data.tar.gz
jms sftp -R --skip-hidden ./project/ web-01@prod:/tmp/project/
jms sftp src@one:/data/out.bin dst@two:/backup/out.bin
```

### `jms ssh-pipe`

```bash
jms ssh-pipe [--via tunnel] [--config PATH] [-l <asset>] <args...>
```

Stdio bridge used as rsync's `-e` transport. rsync invokes it in one of two forms:

- classic rsync: `jms ssh-pipe -l <asset> <server> <remote command...>`
- openrsync: `jms ssh-pipe <asset>[@<server>] <remote command...>`

In the openrsync form, `<asset>` without `@<server>` uses the configured default JumpServer alias, like
`jms login <asset>`; add `@<server>` only for another configured server. An address accepted by JumpServer asset
resolution (for example `<asset-address>:/tmp/file`) also works as the host-only target under the default alias. The
classic `-l` form keeps its explicit `<server>` argument.

| Option (before the first positional) | Meaning |
|---|---|
| `--config PATH` | Select another configuration file (also `--config=PATH`) |
| `-l <asset>` | Classic rsync asset flag; the following positional is `<server>` |
| `--log-level LEVEL` | Log level after `ssh-pipe` (or put `jms -l LEVEL` before it) |
| `--via tunnel` | Run the remote command through a persistent tunnel (also `--via=tunnel`) |
| `--` | End jms option parsing; everything after it is the remote command |
| `-h`, `--help` | Print ssh-pipe help and exit |

- jms options are parsed only before the first positional token; everything from the target onward is passed to the
  remote command verbatim, with tokens joined by single spaces. `--` ends jms option parsing and `-h`/`--help` before
  the target prints help. An unknown jms option before the target is a usage error (exit 2). After `ssh-pipe`, `-l` is
  rsync's asset flag, not the global log-level shorthand.
- stdout carries only the remote command's stdout bytes (the rsync protocol); diagnostics and the remote command's
  stderr go to stderr. No prompt is ever shown: stdin is forwarded as protocol input. A configured OTP secret is used
  automatically; if the server demands interactive MFA, the command fails cleanly instead of consuming protocol bytes.
- The remote exit status is propagated unchanged. A bridge or setup failure prints one `jms ssh-pipe: fatal: ...` line
  to stderr and exits 1.
- **`--via tunnel`** reuses a persistent tunnel's full-duplex stdio channel and must appear before the target. The
  bridge creates a tunnel owner first if none exists, without an interactive MFA prompt, so a configured OTP secret is
  used automatically and an interactive-MFA-only server fails cleanly. If an existing owner needs a session refresh
  after automatic renewal fails, that fallback Login is also non-interactive and never reads stdin.
- **Known limitation:** rsync **downloads** over the bridge may hang for files larger than about 4 KB because of a KoKo
  half-close issue (stdin EOF tears down the channel). Use `jms sftp` for downloads; rsync uploads are the supported
  direction. On Windows, do not use Windows rsync (including cwRsync/Cygwin) as the local `-e` transport, even with
  `--via tunnel`; use `jms sftp` (direct or `sftp --via tunnel`) for file transfers.

```bash
# Preferred when tunnel prerequisites are met (default alias):
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01:/data/

# Preferred when tunnel prerequisites are met (explicit server alias):
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/

# Direct upload (verified direction):
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

### `jms tunnel`

```bash
jms tunnel up [flags] <asset>[@<server>]
jms tunnel status [target] [--account ALIAS] [--protocol PROTO] [--json]
jms tunnel down TARGET [--account ALIAS] [--protocol PROTO]
jms tunnel down --all
```

| Command | Flag | Default | Meaning |
|---|---|---|---|
| `up` | `--account ALIAS` | — | Account alias for target lookup |
| `up` | `--protocol PROTO` | — | Asset protocol override; must resolve to `ssh` |
| `up` | `--serve-command PATH` | `jms` | Asset-side helper executable; bare names use the common PATH prefix plus inherited PATH, paths containing `/` run as given |
| `up` | `--sftp-server ABS_PATH` | — | Absolute asset `sftp-server` path; default probes trusted system paths |
| `up` | `--stdin-window SIZE` | `1MiB` | Helper RPC stdin byte-credit window (`32KiB`..`64MiB`; accepts `KiB`/`MiB` and similar binary suffixes) |
| `up` | `--idle-timeout DURATION` | `30m` | Retire the owner after this much idle time; `0` means never; negative values are rejected |
| `up` | `--json` | off | Emit status as JSON |
| `status` | `--account ALIAS` | — | Account alias used to choose an ambiguous tunnel; requires a target |
| `status` | `--protocol PROTO` | — | Protocol used to choose an ambiguous tunnel; requires a target |
| `status` | `--json` | off | Emit status as JSON |
| `down` | `--all` | off | Stop every Go tunnel owned by this user |
| `down` | `--account ALIAS` | — | Account alias used to choose an ambiguous tunnel; requires a target |
| `down` | `--protocol PROTO` | — | Protocol used to choose an ambiguous tunnel; requires a target |

- `tunnel up` establishes or reuses a persistent tunnel for one SSH asset. The local owner holds one authenticated KoKo
  SSH connection and one JumpServer API session; `--via tunnel` commands normally borrow that connection. The owner and
  the asset-side `jms serve` helper are client-initiated components, not JumpServer services or general daemons. The
  target must resolve to protocol `ssh`. Prerequisites are in [Tunnel-first guidance](#tunnel-first-guidance).
- **One foreground login:** creating an owner performs the normal login/MFA flow once in the foreground. The owner
  receives the authenticated API session and the current server's in-memory refresh credentials (username, password and
  optional OTP secret) over a private inherited stdin pipe. Credentials and tokens are never persisted or written to
  argv, environment variables, status or logs. The owner does not read config/keyring or read/write the Web
  authentication cache.
- **Healthy links are a pure data plane (v1.2.3):** once the SSH/helper link is healthy, every `--via tunnel` operation
  and new forwarded TCP connection reuses it without revalidating the asset, calling the JumpServer API or creating a
  token. Bound account/protocol permissions are checked and a fresh token created only when the link is established or
  rebuilt, so a revoked permission or expired API session is observed at the next link rebuild, not on a healthy link.
  Resolution-time account/protocol overrides are not proof of permission.
- **Session expiry and recovery:** on a 401 or explicit authentication 403 during link establish/rebuild, the owner
  first performs a bounded API login with its in-memory credentials (automatic TOTP when configured; no form
  login/cookie) and retries that REST request once. If automatic renewal fails, it records a recoverable pending-refresh
  diagnostic internally and reports an operation error; the owner, forward listeners and mappings remain, started
  streams keep running, and the link stays degraded until a later rebuild uses a fresh session. Commands that call
  `Open` (`exec`, `login`, `sftp`, `ssh-pipe` via `--via tunnel`) then run a normal `Login` (`ssh-pipe` stays
  non-interactive and never reads stdin), verify the fresh session with one lightweight authenticated GET (`ListAssets`,
  limit 1), hand the session and its in-memory refresh credentials to the same owner over the owner-only local control
  endpoint, and retry only the pre-start link rebuild/Open once. `forward up` and `tunnel up` check the internal
  pending-refresh diagnostic and, if present, do the same `Login` + handoff before adding mappings or returning status.
  The owner is never recreated, forward mappings are preserved, and started commands are never replayed. `tunnel status`
  and `tunnel down` never log in, trigger renewal, open an asset session or reset idle. A failed renewal is not tunnel
  expiry and never appears as an `auth` field. If owner startup itself reports an auth-expired error, the CLI refreshes
  once and retries only the owner start request once.
- **Idle timeout:** default **30 minutes** with no active operations. Active operations keep the owner alive; read-only
  probes, failed open attempts and `tunnel status` do not reset the timer. `--idle-timeout 0` disables expiry
  (`idle_disabled: true`, `idle_timeout: "never"`). An accepted operation in setup (link reuse or rebuild/process start)
  blocks idle shutdown until setup completes without counting as active; failed setup does not reset the timer. An
  existing forward listener keeps the owner alive even while awaiting CLI refresh.
- **Status and down selection:** `tunnel status` without a target lists every live Go owner (`No active tunnels.` when
  none; a JSON array with `--json`). `tunnel down` requires a target or `--all` (not both) and interrupts the selected
  owner's active operations without replay. `tunnel down --all` stops only Go tunnel owners managed by this runtime;
  Python owners are never touched. Targetless `tunnel status` and `tunnel down --all` reject `--account`/`--protocol`;
  those selectors require a target and are used when it matches several owners (usage error 2 otherwise). A mismatched
  live owner is reported as incompatible and never taken over: stop it with a build speaking the same local wire
  protocol (for example the matching build) via `tunnel down`, or wait for idle expiry.

#### Status fields

`tunnel up --json` and `tunnel status [target] --json` use the same object; without a target, `tunnel status --json`
returns an array of all live Go owners. There is no `auth` field in JSON and no `auth=...` in human output; a renewal
failure is an owner diagnostic and operation error, not status. A legacy internal `state=auth_expired` from older
protocol-2 owners is displayed as `state=degraded`.

| Field | Meaning |
|---|---|
| `asset`, `server`, `account`, `protocol` | Bound target and protocol (`ssh`) |
| `state`, `link` | `ready`/`degraded`/`shutting_down`; link `up`/`down` |
| `daemon_version`, `daemon_revision` | Local owner build identity |
| `helper_version`, `helper_revision` | Verified helper build identity |
| `client_version`, `client_revision` | Querying CLI build identity |
| `protocol_version`, `helper_protocol_version` | Local CLI/owner protocol (`2`) and asset RPC protocol (`3`) |
| `compatible`, `capabilities` | Whether the client and owner builds/local protocol are compatible; advertised helper capabilities (`exec`, `pty`, `stdio`, `sftp`, `tcp`) |
| `pid`, `uptime`, `uptime_seconds` | Local owner PID and monotonic owner uptime |
| `serve_pid`, `port` | **Asset-side** helper PID and asset loopback port (not a local listener) |
| `active_operations`, `pty_count`, `exec_count`, `sftp_count`, `stdio_count` | Current business operations; cumulative user-visible operations started on this owner (`login`, `exec`, `sftp`, `ssh-pipe`) — one sftp transfer counts once even with several internal SFTP channels |
| `forward_listeners`, `forward_count` | Current owner-owned forwarding mappings and cumulative successful `forward up` requests since this owner started |
| `idle_timeout`, `idle_disabled`, `idle_for` | Idle policy and current idle time |
| `telemetry` (optional) | Recent in-memory load and latency: concurrency peaks, directional payload rates/totals, open/link-setup latency and helper-probe samples |

Status never exposes tokens, cookies or credentials. Human output prints daemon `protocol=2` and helper `protocol=3`, an
`operations: pty(logins)=N exec=N sftp=N stdio=N` line and a `forwarding: listeners=N total=N` line. Counters increase
when an operation starts; internal SFTP verification commands do not inflate `exec`; restarting the owner starts the
counts at zero.

When supported by the owner, `telemetry` adds a five-second rolling payload-rate window sampled every second,
lifecycle peak concurrency, recent setup latency (at most 60 seconds and 128 successful samples) and an observational
helper PING sample. `traffic.out` is local-to-asset and `traffic.in` is asset-to-local payload accepted by the next
side; framing, retransmissions and probe traffic are excluded. `open` includes link rebuild and remote setup but is
not application first-byte latency or RTT. The helper probe runs every ten seconds over the existing link and
includes fresh channel setup, so it is not a forwarded service's response time. Its helper slot is reserved outside
the data-connection limit; a failed probe does not change tunnel state, authentication, idle or reconnection.
Reading status does not trigger a probe. Missing telemetry means an older owner, not zero; stale windows are
reported as unavailable. See [tunnel.md](tunnel.md#81-live-telemetry) for exact windows and failure semantics.

```bash
jms tunnel up web-01@prod --serve-command /opt/jms/jms --sftp-server /usr/lib/openssh/sftp-server
jms tunnel status web-01@prod --json
jms tunnel down --all
jms exec --via tunnel web-01@prod 'uname -a'
```

### `jms forward`

```bash
jms forward up -L [bind:]local_port:target_host:target_port TARGET
jms forward up --foreground -L ... TARGET
jms forward status [TARGET] [--account ALIAS] [--protocol PROTO] [--json]
jms forward down --local ADDR:PORT TARGET
jms forward down TARGET
jms forward down --all
```

`forward up` adds one or more local TCP mappings to a persistent tunnel owner (starting the owner if none exists). Bind
omission selects `127.0.0.1`; local port `0` lets the owner choose an ephemeral port and report the effective endpoint.
`target_host` is resolved and connected from the asset; use `127.0.0.1` for an asset service on its own loopback. IPv6
literals use brackets. Multiple `-L` flags are bound atomically; the command returns after every listener is bound, and
listeners remain when the CLI exits.

| Command | Flag | Default | Meaning |
|---|---|---|---|
| `up` | `-L, --local SPEC` | — | Repeatable `[bind:]local_port:target_host:target_port` mapping; at least one required |
| `up` | `--foreground` | off | Remove these mappings and close their connections when this command exits |
| `up` | `--max-connections N` | `64` | Maximum concurrent connections accepted by each mapping (1–4096); `0` is rejected (exit 2) |
| `up` | `--account ALIAS` | — | Account alias for target lookup |
| `up` | `--protocol PROTO` | — | Asset protocol override; must resolve to `ssh` |
| `status` | `--account ALIAS` | — | Account alias used to choose an ambiguous tunnel; requires a target |
| `status` | `--protocol PROTO` | — | Protocol used to choose an ambiguous tunnel; requires a target |
| `status` | `--json` | off | Emit status as JSON |
| `down` | `--local ADDR:PORT` | — | Effective local `address:port` to remove; requires a target |
| `down` | `--all` | off | Remove every forwarding mapping on all compatible owners without stopping the owners; fails without removing anything if any incompatible owner exists |
| `down` | `--account ALIAS` | — | Account alias used to choose an ambiguous tunnel; requires a target and cannot be combined with `--all` |
| `down` | `--protocol PROTO` | — | Protocol used to choose an ambiguous tunnel; requires a target and cannot be combined with `--all` |

- **Ownership and lifecycle:** mappings live in owner memory and are not persisted. Removing a mapping closes its
  listener and active connections but not the owner; after its last mapping is removed the owner returns to its normal
  idle policy. `tunnel down` also stops every listener owned by that tunnel. If the owner exits, crashes or is stopped,
  mappings and listeners disappear; nothing restarts it, logs in again or restores them. Re-run `forward up` (which may
  require login/MFA) after checking status. Mappings are not restored across reboot or an owner restart.
- **`--foreground`:** creates temporary mappings owned by that control session. `Ctrl+C`, a killed CLI or a terminal
  disconnect removes them and closes their connections; the listener does not survive the foreground command. The
  command ends with an error if its tunnel owner is lost.
- **Data path and auth:** each accepted local TCP connection on a healthy link is pure forwarding. The owner opens a
  separate helper RPC `tcp` operation on its existing authenticated KoKo SSH connection without rechecking JumpServer
  permissions; only establishing or rebuilding a down link validates the bound asset. The helper dials the target from
  the asset and carries EOF in each direction as explicit RPC frames, because KoKo's SSH channel EOF cannot reliably
  express TCP half-close; half-close is preserved both ways and no CLI process is in the data plane. If the owner's API
  session is temporarily rejected, the owner, listeners and mappings remain and the owner renews automatically when
  possible. `forward up` proactively checks the internal pending-refresh diagnostic and, if present, performs a normal
  `Login` + session handoff before adding mappings; it does not call `Open` and does not retry mappings. Status and
  down commands never log in or renew.
- **No reconnect or replay:** an interrupted forwarded connection is not reconnected or resumed. The stream closes,
  already-sent bytes are not replayed, and the client must reconnect. A new local connection attempts a new helper TCP
  operation and may re-establish a down link before starting it. Mapping requests are never silently replayed after an
  unknown result.
- **Status and removal:** `forward status --json` outputs an array of owner objects (`asset`, `server`, `account`,
  `protocol`, `pid`, `mappings`); each mapping has `id`, `bind`, `local_port`, `target_host`, `target_port`,
  `max_connections`, `active` and optional `foreground`/`exposed`. A current owner may also include optional
  per-mapping `telemetry` (`peak_active`, `accepted_total`, recent `open` latency and directional `traffic`) from
  the same list snapshot. Without a target, `forward status` lists mappings for all compatible owners (owners with
  no mappings are omitted) and rejects `--account`/`--protocol`; with a target those selectors disambiguate matching
  owners. Human output marks non-loopback listeners with
  `EXPOSED-on-non-loopback`; with no mappings it prints `No active port forwards.`
  `forward down` has three modes: `--local ADDR:PORT TARGET` removes one mapping by its **effective** `address:port`
  reported by `forward status` after bind normalization (not the original `-L` spelling); `TARGET` removes every
  mapping on that target's owner; `--all` removes every mapping on all compatible owners without stopping the owners.
  `--all` cannot be combined with a target, `--local`, `--account` or `--protocol`; `--account`/`--protocol` are valid
  only with a target (to disambiguate). If any incompatible owner is present, `forward down --all` fails as a whole and
  removes no mappings; it does not skip incompatible owners. Rejected combinations are usage errors (exit 2). Status
  and removal use only the owner-only local control endpoint (Unix socket or Windows named pipe), never local TCP.
- **Security warnings:** a non-loopback bind must be explicit and is reported as exposed; it is reachable beyond this
  host. A listener is an unauthenticated TCP data endpoint, and other local users can connect to a loopback listener:
  loopback is not a user authentication boundary. Target reachability is limited by the asset network and the helper
  account's network permissions. The helper opens the target TCP connection directly, so there is no per-target
  JumpServer ACL, asset-sshd `PermitOpen` enforcement, or payload audit; KoKo sees the authenticated helper channel, not
  individual targets. Do not treat a mapping as a server-enforced policy boundary. Scope is local-to-asset forwarding
  only (`-L`); reverse forwarding, SOCKS and Unix sockets are not included.

```bash
jms forward up -L 8080:127.0.0.1:80 web-01@prod
jms forward up --foreground -L 8080:127.0.0.1:80 web-01@prod
jms forward status --json
jms forward down --local 127.0.0.1:8080 web-01@prod
jms forward down web-01@prod
jms forward down --all
```

### `jms serve`

```bash
jms serve [--listen 127.0.0.1:0] [--protocol 3] [--sftp-server ABS_PATH] [--stdin-window 1MiB] [--max-connections 16]
```

| Flag | Default | Meaning |
|---|---|---|
| `--listen HOST:PORT` | `127.0.0.1:0` | Loopback host:port to bind |
| `--protocol N` | `3` | Tunnel RPC protocol version |
| `--sftp-server ABS_PATH` | — | Absolute path to the asset `sftp-server` executable |
| `--stdin-window SIZE` | `1MiB` | Helper stdin byte-credit window (`32KiB`..`64MiB`; accepts `KiB`/`MiB` and similar binary suffixes) |
| `--max-connections N` | `16` | Maximum concurrent helper RPC connections |

`jms serve` is the asset-side helper used by `jms tunnel`. It is started automatically inside a tunnel's registered
shell; it is not a general network service and is not normally invoked manually. It binds only an explicit loopback
address, announces its build identity (`version` + `revision`), RPC protocol and capabilities on stdout **before**
accepting a private one-line token on stdin, then reports a ready line with its real PID and asset loopback port. Stdout
is reserved for this startup handshake; diagnostics go to stderr. It exits when its stdin (the tunnel shell) closes or
the context is cancelled, cancelling active sessions and process groups. Client, owner and helper must come from
compatible builds. The helper requires Linux or macOS (Windows asset-side helpers are unsupported). The tunnel owner
invokes it with `--listen 127.0.0.1:0 --protocol 3 --max-connections 64` (plus `--sftp-server` and `--stdin-window` when
configured).

```bash
# Normally launched by the owner; the equivalent helper invocation is:
jms serve --listen 127.0.0.1:0 --protocol 3 --max-connections 64 --stdin-window 1MiB
```

### `jms stat`

```bash
jms stat [server] [--since TIME] [--until TIME] [--timezone TZ] [--json]
```

Takes **one** snapshot of the current user's audit records in the half-open window `[since, until)`: asset sessions from
`/api/v1/terminal/my-sessions/` (`date_start`) and platform logins from `/api/v1/audits/my-login-logs/` (`datetime`);
both collections are ordered oldest-first by time and `id` within the window.
The optional `server` argument may be `prod` or `@prod`; omitting it uses the default server. Only the authenticated
user's records are read. No asset session is opened and no SSH connection is created; authentication is the same as for
other commands and may prompt for MFA.

| Flag | Default | Meaning |
|---|---|---|
| `--since TIME` | today at midnight in `--timezone` | Inclusive start (ISO date/datetime or JumpServer display timestamp) |
| `--until TIME` | current time | Exclusive end; must not be in the future |
| `--timezone TZ` | `Asia/Shanghai` | Zone for dates/datetimes without an explicit offset |
| `--json` | off | Emit the sanitized JSON snapshot |
| `--page-size N` | `1000` | Maximum records requested per page (1–1000) |
| `--max-pages N` | `20` | Per-endpoint page budget (1–10000); incomplete data is an error |

- The upper bound (`until` / snapshot time) is captured **before** authentication, so `stat`'s own login is outside the
  snapshot. Dates mean midnight in the selected timezone; ISO forms (including explicit offsets and fractional seconds)
  and JumpServer display timestamps such as `2026/12/27 10:00:00 +0800` are accepted. Offset-free values use the
  selected timezone. `since < until <= captured time` is enforced.
- Pagination reads newest-first pages completely, with overlap-based deduplication and drift/overlap/budget checks.
  Incomplete, drifting or contradictory audit data fails with an error instead of reporting zeroes; an empty result is
  only returned for a provably complete page chain.
- `--json` emits a fixed, sanitized schema: `schema_version: 1`, `scope: "current_user"`, `server` (`alias`, `host`,
  `username`), `snapshot_at`, `since`, `until`, `queries` (per-endpoint page/completion evidence), `sessions`, `logins`,
  and `summary` (per-collection counts). Fields outside a fixed whitelist are dropped; unknown record statuses are
  preserved rather than coerced to failed. The human summary warns that **audit sessions are not counts of underlying
  SSH authentications**; server-provided labels have control characters replaced before terminal output (JSON escapes
  them).
- Exit codes: `0` success; `2` invalid flags/values (`--page-size`, `--max-pages`, `--timezone`, unknown flags, too many
  arguments) before any config/network access; `1` invalid timestamp, reversed/future window (also before config/network
  access), or authentication/API/incomplete-pagination errors. Nothing is written to stdout unless a complete snapshot
  was collected.
- Audit-record semantics and measurement notes (asset sessions vs platform logins, warm Web cache, renewal/handoff)
  are in [tunnel design §9](tunnel.md#9-jms-stat-audit-snapshots).

```bash
jms stat @prod --since 2026-12-27 --until 2026-12-28 --json
jms stat --timezone Asia/Shanghai --since '2026-12-27 10:00:00'
```

### `jms update`

```bash
jms update
jms update --check
jms update --source https://mirror.example/github.com/GCS-ZHN/jms-cli --check
JMS_RELEASE_BASE=https://mirror.example/github.com/GCS-ZHN/jms-cli jms update
```

`jms update` checks the configured release source and, unless `--check` is set, installs the newest
stable release. `--check` verifies the metadata but downloads no archive and changes no file. `--source`
is repeatable and replaces the complete source order; `github` is shorthand for the official origin.
Without `--source`, `JMS_RELEASE_BASE` replaces the official origin, and an unset variable selects only
GitHub. Exit status follows the normal CLI contract: a successful check, including one that found an
update, is 0; network, integrity, ownership or replacement failures are 1; invalid flags are 2.

Only stable release builds produced by the signed release pipeline participate. `jms update` refuses
development and prerelease versions, binaries built by `go install`, and package-manager-owned
installations. It never downgrades, pins an arbitrary version, installs from an arbitrary URL, triggers
a check on normal command startup, or elevates privileges. Use `go install` or the original package
manager for those installations.

The release description is a versioned ASCII manifest authenticated by ECDSA P-384 with SHA-384.
Public keys are pinned in the program and installers; keys named by a manifest or mirror are never
trusted. At least one signature from a trusted key must verify before fields are parsed. The signed
description fixes the version, commit, platform archive, archive and executable SHA-256 values and
sizes. Download size and both hashes are checked, and extraction accepts only the named regular
executable. HTTP is rejected, including on redirects, and no option disables certificate verification.
The legacy `checksums.txt` is retained for old installers but is not a trust root.

A source must serve the GitHub release layout under an HTTPS origin, including
`/releases/latest/download/release.manifest`, one signature asset per trusted key, and
`/releases/download/<tag>/<archive>`. A URL-prefix proxy can be used by putting the full GitHub repository
URL in `JMS_RELEASE_BASE`. A static mirror must finish copying the manifest, signatures and archives
before switching its latest pointer. A valid but stale mirror can delay an update; it cannot force a
downgrade. Transport failures may advance to the next explicitly listed source. An unsupported key,
invalid signature, malformed manifest, or content hash mismatch stops the attempt without changing the
installation; files from different attempts are never combined. The request carries no JumpServer
credentials, cookies, user configuration or GitHub token, and needs no login. System proxy and custom
CA settings still apply. Mirrors can observe which versions were requested.

The official installer writes `jms-install.receipt` beside the executable. On Unix it records the
binary and relative `jumpserver` symlink; updates atomically replace the real executable and preserve
the symlink. On Windows it records the executable and copied alias; a verified temporary helper waits
for the updating process to exit, replaces every listed file, verifies the result and rolls back on
failure. The next `jms` invocation waits for an unfinished transaction and reports the outcome. Files
held by other processes or directories without permission can make replacement fail safely; `jms`
does not terminate other processes or elevate. Archive extraction without a receipt updates only the
current real executable.

Update is refused while a persistent local tunnel or forward owner is running, because owners and
clients require matching build identity. Stop them with the corresponding `jms tunnel down` or
`jms forward down` first. Updating never restarts a link, ends a session or uploads a new helper to an
asset. Existing processes and asset-side helpers remain on their old build; update helpers separately
using the asset-side procedure before establishing new tunnel links.

The installer scripts apply the same signed-manifest and mirror rules and record the receipt after a
successful install. Linux/macOS require OpenSSL in addition to curl, tar and a SHA-256 tool; Windows
PowerShell 5.1+ uses the built-in cryptography API. A missing verifier is a hard failure, never a
fallback to checksums. The installer script executes before it can verify anything, so obtain that
script itself from the official repository or an already trusted copy. A mirror controls availability,
not whether changed content is accepted.

## Known limitations

- **Platform scope:** Linux/macOS (amd64/arm64) and the Windows amd64 client are released; Windows assets, Windows arm64
  and an asset-side Windows helper are unsupported. Interactive login needs a real terminal. Real Windows acceptance
  still has open/partial items in [WINDOWS_CHECKLIST.md](../testdata/acceptance/WINDOWS_CHECKLIST.md).
- **KoKo output limits:** a remote command that exits immediately with a non-zero status may lose stdout/stderr (the
  exit code is reliable; delay or redirect output if it matters). On some KoKo deployments direct SSH exec may merge
  stdout/stderr, report status 0, or leave a command running after channel close; `jms exec --via tunnel` preserves
  streams/status and cleans up through a matching helper. WebSocket output is one merged, cleaned stream. ssh-pipe
  downloads larger than about 4 KB may hang; only uploads are supported.
- **Acceptance scope:** some tunnel/forward/stat scenarios remain NOT RUN or PARTIAL in the checklists; local fake tests
  are regression only, not evidence. Tunnel SFTP upload, download and same-asset relay passed live; relay between two
  real JumpServer-managed assets has not been live-tested (directly or via `--via tunnel`). See [tunnel.md](tunnel.md) and
  [../testdata/acceptance/](../testdata/acceptance/).
- **Authentication cache protection:** cached Bearer/cookie values use a random per-user local key, not the OS keyring.
  Permissions and encryption protect state at rest, not against same-user malicious processes; clearing the cache or
  revoking a server session does not close an open connection.
- **Keyring coverage:** Linux Secret Service and the CLI-level real AES→keyring `config migrate` have not been
  separately verified; macOS Keychain real-keyring `config update` and the config create/remove flows are covered by
  the package integration and gated CLI keychain tests. CI/headless runs skip keyring tests. A skip is not a pass.
- **Not implemented:** JumpServer management/admin APIs, a server-side service or management daemon, and package-manager
  distribution (Homebrew, Scoop, WinGet, PyPI, npm). Releases are GitHub Releases only.
- **Self-update scope:** `jms update` replaces only a release-marked local executable. It cannot update
  `go install` or package-manager installations, running tunnel/forward owners, or asset-side helpers.
  Windows replacement completes after the updating process exits; see [`jms update`](#jms-update).

Related: [README](../README.md), [tunnel design](tunnel.md), [Go library](library.md), [release history](releases.md),
[DEVELOP](../DEVELOP.md), [CONTRIBUTING](../CONTRIBUTING.md).
