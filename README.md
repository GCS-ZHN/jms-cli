# jms-cli

[![CI](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml)
[![Release](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml)
[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)

`jms` is a personal command-line client and Go library for accessing assets
behind a [JumpServer v4](https://docs.jumpserver.org/zh/v4/) bastion host:
remote command execution, interactive terminal sessions, parallel SFTP
transfers, rsync uploads through an SSH stdio bridge, reusable SSH tunnels, and
current-user audit snapshots.

It is a **client-side automation tool** — not a JumpServer server or management
platform, and it does not implement JumpServer admin APIs (asset CRUD, user or
permission management). Tunnel support starts an on-demand, per-target owner
process on the local machine and an ephemeral helper on the asset; neither is a
JumpServer service or a general-purpose daemon.

- Released operating systems: **Linux and macOS** (amd64 and arm64 builds) and
  the **Windows amd64 client** (zip archive). Windows assets, Windows arm64,
  and an asset-side Windows helper are out of scope. Real-machine Windows
  acceptance results and remaining open items are tracked in
  [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md). Interactive
  login needs a real terminal (Unix TTY or Windows console).
- `jms-cli` is the project name; `jms` is the binary, config name, and Go
  package name. The curl installer exposes both `jumpserver` and `jms`, with
  `jumpserver` as a symlink to `jms`.

> **Release status.** Go **v1.2.0** is the current release. It adds
> owner-managed local TCP port forwarding (`jms forward up|status|down`),
> native interactive `trz`/`tsz` transfers in `jms login` (enabled by default;
> `--no-trzsz` disables it and `--download-path DIR` skips the download
> chooser), and Windows amd64 client support, shipped as a Windows amd64 zip
> archive alongside the four Linux/macOS amd64/arm64 tar.gz archives. Go
> **v1.1.1** was a bugfix release for tunnel-mode `ssh-pipe`/`rsync` uploads (byte-credit stdin
> backpressure and `--stdin-window SIZE`). Go **v1.1.0** added reusable
> tunnels, `jms serve`, `--via tunnel`, `jms stat`, the `jms` agent skill and
> cached Web-login reuse, and removed the local MCP server. Go **v1.0.0** was
> the first Go release and replaced the Python implementation, which is
> archived under the earlier `v0.1.0` and `v0.2.0` tags. Releases are built
> from `main` by the GoReleaser workflow and published on GitHub Releases. For
> unreleased changes, build from source.

## Start here

### For humans

1. [Install](#install) the binary on Linux or macOS.
2. [Configure a JumpServer](#configuration-and-credentials) and follow the
   [quick start](#quick-start).
3. Use the [command reference](#commands) for exact flags, and check
   [Known limitations](#known-limitations) before relying on rsync downloads
   or tunnel features.
4. If you drive `jms` from an AI coding assistant, install the
   [agent skill](#for-agents) below.

### For agents

Install the repository's `jms` skill with the
[`skills` CLI](https://github.com/vercel-labs/skills) (Node.js 22.20+):

```bash
npx skills add GCS-ZHN/jms-cli --list   # preview available skills
npx skills add GCS-ZHN/jms-cli          # install
```

The skill entry point is [skills/jms/SKILL.md](skills/jms/SKILL.md). It
routes to focused references for setup/auth, commands, transfers, tunnels,
and troubleshooting; load the skill and only the reference needed for the
task, not this entire README.

- **Tunnel-first rule:** for `exec`, `login`, `sftp`, and `ssh-pipe`, prefer
  `--via tunnel` when the JumpServer enables VS Code tunnels and SSH port
  forwarding and a compatible helper exists. If either server feature is
  disabled, tunnel establishment cannot succeed; use direct mode and do not
  retry blindly. See [Tunnel-first guidance](#tunnel-first-guidance) and the
  skill's [tunnel reference](skills/jms/references/tunnel.md).
- **Safety:** never ask for passwords or OTP secrets in chat or place them on
  command lines. `jms config add` and interactive MFA need a real TTY; leave
  them to the user. `jms` does not manage JumpServer users, assets, or
  permissions.
- **Legacy skills:** the Python-era `jms-assets`, `jms-auth`, `jms-config`,
  `jms-terminal`, and `jms-transfer` skills are not published by this Go
  repository. If they are installed, remove or disable them so an agent does
  not mix stale Python guidance with this skill.
- Contributors working on this repository must also follow
  [AGENTS.md](AGENTS.md).

### Tunnel-first guidance

> **Tunnel support is conditional.** `jms tunnel` works only when the
> JumpServer/KoKo side enables **both** `ENABLE_VSCODE_SUPPORT` (VS Code-style
> tunnels) and `ENABLE_LOCAL_PORT_FORWARD` (SSH local port forwarding). If
> either is disabled, tunnel establishment cannot succeed; no client flag or
> retry can work around it.

When both features are enabled and a compatible asset helper is available,
**prefer tunnel mode for `exec`, `login`, `sftp`, and `ssh-pipe`**:

```bash
jms exec --via tunnel web-01@prod 'uname -a'
jms login --via tunnel web-01@prod
jms sftp --via tunnel ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
```

Reusing one tunnel owner avoids repeated login/MFA and extra asset sessions.
Tunnel participants (local CLI, local owner, and asset helper) must share the
same `Version` + verifiable `Revision`; `jms` never uploads a helper or
changes server configuration. See [`jms tunnel`](#jms-tunnel) for setup and
status fields.

If server support is unknown, make one tunnel-first attempt. If setup fails
because VS Code support/port forwarding is disabled, the helper is missing, or
builds are incompatible, stop trying tunnel for that target and use direct
mode. Fall back only when tunnel establishment failed **before** the remote
operation started; never replay an already-started command, PTY session,
transfer, or rsync stream. When support is already known to be disabled, go
straight to direct mode. The same rules are encoded in the
[agent skill](skills/jms/SKILL.md).

## Features

- `jms exec` / `jms login` — remote commands and interactive PTYs over KoKo SSH
  or WebSocket (`auto` prefers SSH, falling back only during connection setup;
  `Ctrl+]` exits login).
- `jms sftp` — parallel upload/download, recursive trees, large-file chunking,
  MD5 verification with chunk retry, and remote-to-remote streaming relay.
- `jms ssh-pipe` — `-e` stdio bridge for rsync uploads.
- `jms tunnel` — persistent, reused SSH tunnels through KoKo's VS Code-style
  tunnel support and a matching asset-side `jms serve` helper (only where SSH
  port forwarding and VS Code tunnels are enabled); when available, prefer
  them for `exec`, `login`, `sftp` and `ssh-pipe` via `--via tunnel`.
- `jms forward` — persistent local TCP listeners owned by a tunnel owner,
  forwarding selected local ports to services reachable from the asset (the
  VS Code-style local-to-asset direction).
- `jms stat` — one-time, current-user audit snapshot of asset sessions and
  platform logins with a fixed window and sanitized JSON.
- `jms config` — multi-server YAML config v2 with OS-keyring-first credentials,
  AES file fallback, and explicit `v1 -> v2` migration.
- Automatic Web-login reuse — later CLI invocations reuse encrypted
  JumpServer session state instead of logging in and prompting for MFA again.
- Go library — import `github.com/GCS-ZHN/jms-cli` (package `jms`) for config,
  authentication, terminals, and transfers without CLI side effects.

## Install

Go **1.27.5 or newer** is required to build from source (see `go.mod`).

### curl installer

Install the latest GitHub Release for Linux or macOS (amd64/arm64). The script
downloads the matching archive, verifies it against the release's
`checksums.txt`, installs the binary as `jms`, and creates `jumpserver` as a
relative symlink to it.

```bash
curl -fsSL https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.sh | sh
```

When run as root, it installs both commands into `/usr/local/bin`:

```bash
curl -fsSL https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.sh | sudo sh
```

Otherwise it installs them into `~/.local/bin` without using `sudo`. The
installer never edits shell configuration: if the install directory is not in
your current `PATH`, it prints the line to add to your shell's startup file.

### Windows (amd64)

Download `jms-cli_<version>_windows_amd64.zip` from
[GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases), verify it
against the release's `checksums.txt`, extract `jms.exe`, and place it on your
`PATH`. The Windows build is a client only: a matching `jms serve` helper must
run on a Linux/macOS asset; `jms serve` itself is unsupported on Windows.

You can also build the client from source with Go 1.27.5 or newer:

```powershell
$env:CGO_ENABLED = "0"
go build -o bin\jms.exe .\cmd\jms
```

### WinGet (Windows)

The Windows amd64 client is available from the WinGet community repository
after the package manifest is accepted:

```powershell
winget install --id GCS-ZHN.jms-cli --exact
```

WinGet package availability may lag behind GitHub Releases; until the package
is available, use the zip archive above. The manifest submission is
[winget-pkgs PR #522730](https://github.com/microsoft/winget-pkgs/pull/522730).

### GitHub Releases

Download the archive for your OS/architecture from
[GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases):
`jms-cli_<version>_<os>_<arch>.tar.gz` (e.g.
`jms-cli_1.2.0_darwin_arm64.tar.gz`) or
`jms-cli_<version>_windows_amd64.zip` on Windows. Each release also publishes
`checksums.txt` with SHA256 sums. Verify the archive, extract `jms`, and place
the binary on your `PATH`.

```bash
shasum -a 256 -c checksums.txt --ignore-missing   # verify the downloaded archive
tar -xzf jms-cli_<version>_darwin_arm64.tar.gz
sudo install -m 0755 jms /usr/local/bin/jms
sudo ln -sfn jms /usr/local/bin/jumpserver
```

### Go install

```bash
go install github.com/GCS-ZHN/jms-cli/cmd/jms@latest
go install github.com/GCS-ZHN/jms-cli/cmd/jms@v1.2.0   # pin the current release
```

### Build from source

```bash
git clone https://github.com/GCS-ZHN/jms-cli.git
cd jms-cli
go build -o bin/jms ./cmd/jms
./bin/jms --version       # prints: jms version dev
```

Release builds inject the version at link time for `jms --version`. The release
workflow injects the tag without its leading `v` (tag `v1.2.0` -> `1.2.0`):

```bash
go build -ldflags "-X github.com/GCS-ZHN/jms-cli.Version=1.2.0" -o bin/jms ./cmd/jms
./bin/jms --version       # jms version 1.2.0
```

For `jms tunnel`, every participant must carry a verifiable version **and**
source revision; a binary without a verifiable build identity is rejected for
tunnel participation. `go build` from a git checkout records the VCS
revision automatically; if a binary lacks one, use an artifact that carries
the revision or build from the git checkout.

## Quick start

```bash
jms config add prod                        # interactive; verifies login before saving
jms ls                                     # assets on the default server
jms ls @prod -q mysql                      # keyword search on server 'prod'
```

If the JumpServer enables **both** VS Code tunnels and SSH local port forwarding
(see [Tunnel-first guidance](#tunnel-first-guidance)), prefer tunnel mode:

```bash
jms tunnel up web-01@prod                  # create/reuse; may prompt for MFA
jms exec --via tunnel web-01@prod 'uname -a'
jms login --via tunnel web-01@prod         # interactive terminal, Ctrl+] to exit
jms sftp --via tunnel ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
```

If either server feature is disabled, tunnel setup cannot succeed; use direct
mode instead:

```bash
jms exec web-01@prod 'uname -a'
jms login web-01@prod
jms sftp ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

Audit snapshots are read-only and CLI-side:

```bash
jms stat @prod --since 2026-01-01 --json   # sanitized current-user audit snapshot
```

Target syntax is SSH-style: `<asset>[@<server>]`. The last `@` splits the
asset from the server alias; an omitted server uses the configured default
(the first server added, or `config set-default`). `jms ls` also accepts the
server argument with or without a leading `@`.

Global options: `-l, --log-level debug|info|warning|error` (default `info`;
logs go to stderr), `-v, --version`, and the hidden `--config PATH` accepted by
every command to select a non-default config file.

Exit codes: `0` success, `1` runtime/config/auth/connection failure, `2` invalid
usage; `jms exec` and `jms ssh-pipe` propagate the remote exit status `N`
unchanged.

## Configuration and credentials

The config is a single YAML file. Its path is:

- `$XDG_CONFIG_HOME/jms/config.yaml` when `XDG_CONFIG_HOME` is set (on macOS
  too, matching the previous platformdirs behavior);
- otherwise `~/Library/Application Support/jms/config.yaml` on macOS, or
  `~/.config/jms/config.yaml` on Linux, or `%APPDATA%\jms\config.yaml` on
  Windows.

No `./config.yaml` auto-discovery and no `.env` support. The file is written
atomically; Unix mode is `0600`, while Windows uses the per-user profile/ACL
boundary instead of POSIX mode bits. Each command can point elsewhere with
the hidden `--config PATH`.

### Schema v2

```yaml
version: 2.0
default: prod
servers:
  prod:
    id: 0123456789abcdef0123456789abcdef   # random, persistent, opaque server id
    host: jump.example.com                 # hostname/IP or full http(s):// URL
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

Legacy `version: 1.0` files (plaintext or `enc:v1:` values, no ids) remain
readable. `jms config migrate` upgrades them to v2; `config add` upgrades the
file once it writes. A v2 keyring config **cannot be read by the legacy Python
v0.2.0 CLI**, so migration is not a freely reversible downgrade — keep a
private backup if you need the old file.

### Credential backends

`config add` and `config migrate` accept `--credential-backend auto|keyring|aes`
(default `auto`):

- **`keyring` (preferred)**: password and optional OTP secret go to the OS
  keyring under the fixed service `jms-cli`, as accounts `<id>:password` and
  `<id>:otp`. macOS uses Keychain; Linux uses Secret Service (which needs a
  desktop session with a D-Bus session bus and a Secret Service provider). The
  YAML holds metadata only. An explicit `keyring` request fails instead of
  falling back. Headless Linux and CI have no usable keyring: use `aes` there
  or accept the `auto` fallback with its warning.
- **`aes`**: secrets are stored in YAML as `enc:v1:` ciphertext. The key is
  derived with PBKDF2-HMAC-SHA256 (200,000 iterations) from the server's `host`
  and `username`, which are public metadata: this is casual-disclosure
  protection, **not** equivalent to the OS keyring.
- **`auto`**: a write-time preference only. Prefer the keyring and fall back to
  AES when the keyring is unavailable/denied, reporting the fallback as a
  non-secret warning. It is never persisted; reads always use the backend
  recorded for that server. A keyring-backed server whose entry cannot be read
  fails explicitly and never silently falls back to AES.

Safety properties:

- `jms config list` and the library's `Load` read metadata only: they never
  resolve or decrypt secrets or trigger keyring prompts.
- Mutations stage new credentials under a fresh server id, atomically replace
  the YAML, and only then delete superseded entries. `config remove` deletes
  only that server's exact `<id>:password` and `<id>:otp` accounts. There is no
  `DeleteAll`, no service-wide enumeration, and no batch-delete command.
- `config remove` takes one alias and asks for confirmation unless `-y/--yes`
  is given.
- **Do not run real-keyring commands or tests with a temporary `HOME`.**
  Replacing `HOME` while still addressing the real macOS Keychain can trigger
  keychain dialogs. Real keyring tests keep the real HOME, use a temp
  `--config` and a unique test service or alias, and are gated; CI/headless
  environments skip keyring tests. A skip is not a pass.
- Never commit config files, passwords, OTP secrets, or tokens. Credentials
  never belong on command lines or in shell history.

## Commands

Put `jms` options before the target. For the tunnel-capable commands (`exec`,
`login`, `sftp`, `ssh-pipe`), prefer `--via tunnel` when both server tunnel
features are enabled and a compatible helper exists; otherwise use direct mode.
See [Tunnel-first guidance](#tunnel-first-guidance).

### `jms cache`

```bash
jms cache status [server]
jms cache clear [server]
```

`Login` reuses the API Bearer token and Django session cookie across processes.
The first usable cache entry is created after a normal login. Later commands —
including `stat`, unattended `exec`, WebSocket terminals, SFTP, `ssh-pipe`, and
creation of a tunnel owner — authenticate only when the cached part is missing,
expired, or explicitly rejected by JumpServer. Connection tokens and asset
sessions are never cached.

If a WebSocket handshake rejects the cached session cookie, the client renews
the session once before sending any terminal command. Renewal is a full login
(API and MFA first, then the form login), because on JumpServer deployments
where the form itself requires MFA a form-only refresh would produce an
unauthenticated MFA-page cookie. Ordinary 403 permission errors, CSRF errors,
and connection-token errors do not trigger renewal.

Default `INFO` logs distinguish the paths: actual authentication logs
`Authenticating to JumpServer` with `api_login`/`web_login` fields, a later
recovery logs `Reauthenticating JumpServer session` with its reason, and a pure
cache hit emits no authentication `INFO` line.

Once a tunnel owner exists, its operations reuse the owner's in-memory API
session and do not call `Login`; the disk authentication cache is not involved.
A warm Web cache can therefore also prevent a new platform login when creating
a tunnel owner. Owner creation still establishes its asset shell session, and
later tunnel operations still add no asset session or platform login. Clear
the Web cache first when measuring tunnel-only platform-login behavior.

State is stored separately from `config.yaml` under `$XDG_CACHE_HOME/jms/auth`,
or the platform user cache directory followed by `jms/auth` when that variable
is unset (`%LOCALAPPDATA%\jms\auth` on Windows). It is encrypted with a random
local key and accessible only to the current user. On Unix, owner-only mode
bits protect the files; on Windows, the cache directory and files receive a
protected DACL limited to the current user, SYSTEM, and Administrators, and
LockFileEx provides the cross-process lock. A caller-supplied cookie jar
disables persistence. Cache unavailability never prevents a normal login.

`cache status` shows aliases, URLs, usernames and which authentication states
exist; it never shows cookie, Bearer, CSRF, or password values. `cache clear`
deletes authentication snapshots for all servers or one recorded alias. It does
not change configuration, keyring entries, running tunnels, or already open
remote sessions. Use an unfiltered clear for entries left behind by a renamed
alias or rotated credentials.

### `jms config`

```bash
jms config add <alias> [--set-default] [--credential-backend auto|keyring|aes]
jms config list
jms config remove <alias> [-y|--yes]
jms config set-default <alias>
jms config migrate [alias] [--credential-backend auto|keyring|aes]
```

- `add` prompts for host, username, hidden password (entered twice), and an
  optional hidden OTP secret. It validates full dual authentication (including
  MFA) against the server **before** saving; nothing is written on failure.
  The first server becomes the default; pass `--set-default` to make the
  server being added the default.
- `list` shows `Alias / Host / Username / Default` (default marked `*`) from
  metadata only.
- `remove` removes one alias; `set-default` changes the default.
- `migrate` upgrades v1 files to v2 and moves credentials for one alias (or all
  when omitted) to the requested backend; `auto` prefers keyring, then AES.

### `jms ls`

```bash
jms ls [server] [-q|--search KEYWORD] [-n|--limit N]
```

Lists authorized assets with `Name / Address / Platform / Type` and a total.
`-n/--limit` defaults to 50. A non-empty `-q/--search` searches all pages and
ignores the limit.

### `jms exec`

```bash
jms exec [flags] <target> [command...]
```

| Flag | Default | Meaning |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | Terminal backend (`websocket` is an alias for `ws`) |
| `-t, --timeout N` | `30` | Overall command timeout in seconds |
| `--account ALIAS` | — | Account alias override (e.g. `@USER`) |
| `--protocol PROTO` | — | Protocol override |
| `--via tunnel` | — | Reuse a persistent tunnel instead of opening a direct connection |

`exec` parses its own flags only before the target. Everything after the
target is the remote command, verbatim, including tokens starting with `-` or
`--`; use `--` before the target to end `exec` flags explicitly. The command
is joined with single spaces and sent once.

- **`ssh`**: KoKo SSH exec channel. stdout and stderr stay separate; on success
  the remote stdout is written trimmed with one trailing newline to stdout, and
  remote stderr is written verbatim to stderr. A non-zero remote exit writes
  captured stdout (trimmed) and stderr (verbatim) to stderr and exits with the
  remote status (no extra `Error:` line).
- **`ws`**: KoKo WebSocket terminal. The terminal has one merged output stream
  (no separate stderr); output is ANSI/newline cleaned, returned as stdout, and
  written trimmed to stdout on success or to stderr on non-zero exit. The exit
  code is propagated.
- **`auto`**: tries SSH first; falls back to WebSocket only if SSH connection
  setup fails. Once a command has been sent, failures never trigger a retry or
  fallback, and a remote command is never re-executed after a timeout or
  disconnect.
- **`--via tunnel`**: preferred when server support and a compatible helper
  exist; routes the command through a persistent tunnel owner (creating it
  first if none exists). The tunnel owns the SSH transport, so
  `--via tunnel` cannot be combined with an explicit `-b/--backend`; any other
  `--via` value is a usage error (exit 2). Remote exit status, separate SSH
  stdout/stderr and the `-t` timeout behavior are the same as direct SSH; a
  timed-out or failed tunnel operation is never replayed. `--via tunnel` needs
  a matching `jms serve` helper on the asset: either installed as `jms` on the
  asset login `PATH`, or pre-created with `jms tunnel up --serve-command PATH`.

```bash
jms exec web-01@prod 'uname -a'
jms exec -b ws web-01 whoami
jms exec -t 120 web-01@prod 'sleep 30 && echo done'
jms exec --account root -- web-01@prod df -h
jms exec --via tunnel web-01@prod 'hostname'
```

### `jms login`

```bash
jms login [flags] <target>
```

Flags: `-b, --backend auto|ssh|ws` (default `auto`), `--account`, `--protocol`,
`--via tunnel`, `--trzsz` (default `true`), `--no-trzsz`, `--download-path`.
`login` takes exactly one target and no remote command. It runs an interactive
PTY shell until the remote shell closes or you press **`Ctrl+]`**; `Ctrl+C` is
forwarded to the remote shell, window resizes are propagated, and the local
terminal is restored on exit, cancel, or error. `SIGTERM`/`SIGHUP` (and an
external `SIGINT`) cancel the session gracefully.

SSH and tunnel logins enable native [trzsz](https://github.com/trzsz/trzsz-go)
support in the same PTY by default. If the target shell has `trz` or `tsz`
installed, the remote command opens a local file chooser or save dialog for
the transfer, with local progress reporting. This also works in nested SSH,
container, and tmux shells that a separate `jms sftp` session cannot address.
No second JumpServer connection is created. Use `--no-trzsz` to disable the
integration, or `--download-path DIR` to save downloads directly without the
local chooser. While a transfer is active, `Ctrl+C` cancels the transfer;
`Ctrl+]` disconnects after it finishes. WebSocket logins remain usable without
this integration because their UTF-8 input path is not byte-transparent.
ZMODEM (`rz`/`sz`) is not included. On Linux the local chooser requires
`zenity`; `--download-path` avoids the chooser for downloads.
The local directory is chosen on the machine running `jms`. This first version
does not add a separate confirmation when the remote command requests an
overwrite (for example `tsz -y`); avoid `--download-path` for untrusted targets.
On Windows the same flags run through the console relay and use the native
Windows file dialog provided by trzsz-go; the Windows-specific real-machine
checks are tracked in [TRZSZ_CHECKLIST.md](testdata/acceptance/TRZSZ_CHECKLIST.md).

A non-TTY stdin fails cleanly with exit code 1. Successful session end, remote
shell close, and `Ctrl+]` exit are all exit code 0. Interactive mode needs a
real terminal on Linux/macOS.

`--via tunnel` is preferred when server support and a compatible helper exist;
it routes the session through a persistent tunnel's PTY operation and cannot
be combined with `-b/--backend`. Each login captures the real local
terminal: `TERM` is forwarded after validation, falling back to
`xterm-256color` when it is absent, `dumb` or invalid; only the allowlisted
terminal variables (`COLORTERM`, `TERM_PROGRAM`, `TERM_PROGRAM_VERSION`,
`COLORFGBG`, `NO_COLOR`, `FORCE_COLOR`, `CLICOLOR`, `CLICOLOR_FORCE`) are
forwarded, and a `dumb` local `TERM` removes color advertisements. `PATH`,
`SSH_AUTH_SOCK`, locale and other arbitrary variables are not forwarded. Raw
PTY output (including colors and control sequences), resize propagation and
`Ctrl+]` behave as for a direct login.

### `jms sftp`

```bash
jms sftp [flags] <src> <dst>
```

Remote sides use `<asset>[@<server>]:<path>`; the server alias defaults to the
configured default server. Direction is detected automatically:

- local -> remote: upload
- remote -> local: download
- remote -> remote: relay (streamed SFTP-to-SFTP, never written to local disk)

Destination paths follow `cp`-style semantics (an existing directory receives
the source; otherwise the destination is the target path).

When tunnel support is available, prefer `--via tunnel`; if it is not, use the
direct form. See [Tunnel-first guidance](#tunnel-first-guidance).

| Flag | Default | Meaning |
|---|---|---|
| `-j, --parallel N` | `4` | Number of parallel workers |
| `-p, --policy full\|files_only` | `full` | `full` allows large-file chunking; `files_only` transfers each file whole |
| `--split-policy seek\|split-files` | `seek` | How chunks are written to a remote destination; downloads always use `seek` |
| `--chroot PATH` | `./` | SFTP chroot in SSH-exec terms: `./` = HOME, `/` disables translation, other values prefix paths |
| `--no-verify` | off | Skip post-transfer MD5 verification and chunk-level retry |
| `-R, --recursive` | off | Recurse into directories |
| `--skip-hidden` | off | Skip names starting with `.` |
| `--account ALIAS` | — | Account override, applied to both relay sides |
| `--via tunnel` | — | Reuse persistent tunnel(s) for the remote endpoint(s) |

Transfer behavior:

- Multiple files run concurrently on `-j` workers. One SSH connection and one
  connection token are shared per endpoint; each worker uses its own SFTP
  channel. A remote-to-remote relay uses one connection/token per endpoint,
  even when both sides are the same asset or server.
- Files larger than **256 MiB** are chunked when `--policy full` is active
  (minimum chunk 16 MiB). Remote destinations can use seek-writes into a
  preallocated file (`seek`, default) or per-chunk part files merged with a
  remote `cat` (`split-files`).
- After transfer, MD5 is verified against the remote file; failed chunks are
  re-transmitted for up to three rounds by default, then verified again.
  `--no-verify` disables this.
- Relay streams through bounded buffers between the two SFTP endpoints; local
  disk is not used. Both sides are resolved and authenticated independently,
  and `-R`/`--skip-hidden` apply to the relayed tree.
- **`--via tunnel`** routes each remote endpoint through a persistent tunnel:
  SFTP data uses the asset's trusted system `sftp-server` (or the absolute
  `--sftp-server` configured at owner creation), and MD5/verification commands
  use tunnel exec channels. Same-asset relay reuses one owner; cross-server
  relay would use one owner per endpoint. Parallelism, chunking, MD5
  verification/retry and `--chroot` rules are unchanged. Because the helper
  runs the asset's `sftp-server` directly, filesystem permissions and audit
  records can differ from native KoKo SFTP. Any `--via` value other than
  `tunnel` is a usage error (exit 2).
- Progress and status lines go to stderr. On success a one-line summary is
  written to stdout and the exit code is 0; runtime failures exit 1; invalid
  flags or transfer specs are usage errors (exit 2) before any network access.

```bash
# Same-server upload/download (preferred when tunnel prerequisites are met):
jms sftp --via tunnel ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp --via tunnel web-01@prod:/tmp/data.tar.gz ./data.tar.gz

# Cross-server relay via tunnel is untested:
jms sftp --via tunnel src@one:/data/out.bin dst@two:/backup/out.bin

# Direct mode:
jms sftp ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp web-01@prod:/tmp/data.tar.gz ./data.tar.gz
jms sftp -R --skip-hidden ./project/ web-01@prod:/tmp/project/
jms sftp -R -j 8 ./big/ web-01@prod:/data/
jms sftp --no-verify web-01@prod:/tmp/f ./f
jms sftp src@one:/data/out.bin dst@two:/backup/out.bin
```

Limits: cross-server relay has not been live-tested against two real
JumpServers (only one authorized asset was available). The engine is covered by
two independent real-protocol test servers, and same-asset real relay passed.
Tunnel SFTP has been live-tested for upload, download and same-asset relay;
cross-server relay through tunnels is untested. See
[Known limitations](#known-limitations) and
[TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md).

### `jms ssh-pipe`

```bash
jms ssh-pipe [--via tunnel] [--config PATH] [-l <asset>] <args...>
```

Stdio bridge used as rsync's `-e` transport. rsync invokes it in one of two
forms:

- classic rsync: `jms ssh-pipe -l <asset> <server> <remote command...>`
- openrsync: `jms ssh-pipe <asset>[@<server>] <remote command...>`

In the openrsync form, `<asset>` without `@<server>` uses the configured
default JumpServer alias, exactly like `jms login <asset>`. Add
`@<server>` only when the asset belongs to another configured server:

```bash
rsync -avz -e 'jms ssh-pipe --via tunnel' ./file web-01:/tmp/file   # default alias
rsync -avz -e 'jms ssh-pipe --via tunnel' ./file web-01@prod:/tmp/file
```

An address accepted by JumpServer asset resolution (for example
`<asset-address>:/tmp/file`) also works as the host-only target under the
default alias. The classic `-l` form is generated differently by rsync and
keeps its explicit `<server>` argument.

jms options (`--config PATH`, `-l <asset>`, `--log-level LEVEL`, `--via tunnel`
or `--via=tunnel`) are parsed only before the first positional token;
everything from the target onward is passed to the remote command verbatim.
After `ssh-pipe`, `-l` is the rsync-supplied
asset flag (`-l <asset>`), not the global log-level shorthand: use
`--log-level LEVEL` there, or put `jms -l LEVEL` before `ssh-pipe`. `--` before
the target ends jms option parsing, and an unknown jms option before the target
is a usage error (exit 2).

stdout carries only the remote command's stdout bytes (the rsync protocol);
diagnostics and the remote command's stderr go to stderr. No prompt is ever
shown: stdin is forwarded as protocol input. A configured OTP secret is used
automatically; if the server demands interactive MFA, the command fails cleanly
instead of consuming protocol bytes. The remote exit status is propagated; a
bridge or setup failure prints one `jms ssh-pipe: fatal: ...` line to stderr and
exits 1.

`--via tunnel` reuses a persistent tunnel's full-duplex stdio channel; it must
appear before the target (rsync's remote command may contain its own flags).
The bridge creates a tunnel owner first if none exists, without an interactive
MFA prompt, so a configured OTP secret is used automatically and an
interactive-MFA-only server fails cleanly.

```bash
# Preferred when tunnel prerequisites are met (default alias):
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01:/data/

# Preferred when tunnel prerequisites are met (explicit server alias):
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/

# Direct upload (verified direction):
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

**Known limitation:** rsync **downloads** over the bridge may hang for files
larger than about 4 KB because of a KoKo half-close issue (stdin EOF tears down
the channel). Use `jms sftp` for downloads; rsync uploads are the supported
direction.

### `jms tunnel`

```bash
jms tunnel up [flags] <asset>[@<server>]
jms tunnel status [target] [--account ALIAS] [--protocol PROTO] [--json]
jms tunnel down [--all] [target] [--account ALIAS] [--protocol PROTO]
```

`tunnel up` establishes (or reuses) a persistent tunnel for one SSH asset.
The local owner holds one authenticated KoKo SSH connection and one JumpServer
API session; `exec --via tunnel`, `login --via tunnel`, `sftp --via tunnel`
and `ssh-pipe --via tunnel` borrow that connection instead of logging in
again.

**Prefer tunnel mode for `exec`, `login`, `sftp`, and `ssh-pipe` when the
server and build/helper prerequisites below are met.** If either server
feature is disabled, tunnel establishment cannot succeed — do not retry it;
use direct mode. If server support is unknown, make one tunnel-first attempt
and fall back only when setup fails before the remote operation starts. Never
replay an already-started command, PTY session, transfer, or rsync stream.

**Prerequisites**

- KoKo must support VS Code-style tunnels: `ENABLE_VSCODE_SUPPORT` and
  `ENABLE_LOCAL_PORT_FORWARD` must be enabled on the JumpServer/KoKo side.
- Every participant must be a compatible `jms` build: the local CLI, the
  local owner and the asset helper must share the same tool version,
  verifiable source revision, RPC protocol and required capabilities. A
  different version/revision or a Python implementation is rejected; there is
  no mixed-version or Python interop. A binary without a verifiable build
  identity (for example a bare `dev` build with no VCS revision) is rejected
  for tunnels; build from a git checkout or use an artifact that carries the
  version and revision.
- Install the matching `jms` release on the asset's login `PATH` as `jms` for
  automatic helper start, **or** pre-create the owner with
  `jms tunnel up --serve-command PATH [--sftp-server ABS_PATH] [--stdin-window SIZE]`. The other
  `--via tunnel` commands have no `--serve-command` flag. `jms` does not upload
  a helper automatically or change server configuration.

**Flags for `tunnel up`**

| Flag | Default | Meaning |
|---|---|---|
| `--account ALIAS` | — | Account alias for target lookup |
| `--protocol PROTO` | — | Protocol override; must resolve to `ssh` |
| `--serve-command PATH` | `jms` | Asset-side `jms` executable used as the helper |
| `--sftp-server ABS_PATH` | — | Absolute asset `sftp-server` path; default probes trusted system paths |
| `--stdin-window SIZE` | `1MiB` | Helper RPC stdin byte-credit window (`32KiB`..`64MiB`; accepts `KiB`/`MiB` suffixes) |
| `--idle-timeout DURATION` | `30m` | Retire the owner after this much idle time; `0` means never |
| `--json` | off | Emit status as JSON |

**Lifecycle and security**

- **One foreground login**: creating an owner performs the normal login/MFA
  flow once in the foreground. The owner receives the authenticated API
  session in memory over a private inherited stdin pipe; passwords and tokens
  are never written to disk, argv or environment variables. Reused operations
  never call the login API again.
- The owner daemon verifies its **own compiled build identity**
  (`version` + `revision`, from the binary itself) before restoring the
  session or binding its socket, and requires both the requested owner build
  and the expected helper build to match it with RPC protocol `3`. A swapped
  daemon binary cannot impersonate the build requested by the parent.
- Before every operation the owner revalidates the bound asset with the
  restored session through GET-only asset detail and requires the bound
  account and protocol to still be listed in the asset's current
  `permed_accounts` / `permed_protocols`. Explicit `ResolveAsset` overrides
  are not treated as proof of permission. A removed account/protocol
  permission is an identity change (`ErrIdentityChanged`) and does not mark
  the session expired. If the server rejects the session (401/expiry), the
  tunnel becomes `auth_expired`; it does not log in again, and you must
  recreate the owner.
- The owner's control plane uses only an owner-only local endpoint for the
  current OS user: a Unix domain socket on Linux/macOS, or a current-user-only
  named pipe on Windows with peer process SID verification. The control plane
  never listens on TCP; explicit `jms forward up` mappings create local TCP
  data listeners in the owner, as described under [`jms forward`](#jms-forward).
- Default idle timeout is **30 minutes** with no active operations. Active
  operations keep the owner alive; read-only status/list probes, failed open
  attempts and `tunnel status` do not reset the idle timer. `--idle-timeout 0`
  disables expiry (`idle_disabled: true`, `idle_timeout: "never"`). An accepted
  operation in setup (revalidation/link/process start) also blocks idle
  shutdown until setup completes, without counting as an active operation;
  failed setup does not reset the idle timer.
- `tunnel status` and `tunnel down` do not log in or create asset sessions.
  `tunnel down` interrupts the selected owner's active operations without
  replaying them. `tunnel down --all` stops only Go tunnel owners managed by
  this runtime; Python tunnel owners are never touched. If a target matches
  more than one owner, use `--account`/`--protocol` to select one.
- A mismatched live owner is reported as incompatible and is **never taken
  over**. Stop it explicitly with a build that speaks the same local wire
  protocol (for example the matching build) via `tunnel down`, or wait for its
  idle timeout.

**Status fields**

`tunnel up --json` and `tunnel status --json` use the same object;
`tunnel status --json` without a target returns an array of all live Go owners.

| Field | Meaning |
|---|---|
| `asset`, `server`, `account`, `protocol` | Bound target and protocol (`ssh`) |
| `state`, `link`, `auth` | `ready`/`degraded`/`auth_expired`/`shutting_down`; link `up`/`down`; auth `valid`/`expired` |
| `daemon_version`, `daemon_revision` | Local owner build identity |
| `helper_version`, `helper_revision` | Verified helper build identity |
| `client_version`, `client_revision` | Querying CLI build identity |
| `protocol_version`, `helper_protocol_version` | Local CLI/owner protocol (`2`) and asset RPC protocol (`3`) |
| `compatible` | Whether the client and owner builds/local protocol are compatible |
| `pid` | Local owner PID |
| `uptime`, `uptime_seconds` | Monotonic owner uptime |
| `serve_pid`, `port` | **Asset-side** helper PID and asset loopback port (not a local listener) |
| `active_operations` | Current business operations |
| `pty_count`, `exec_count`, `sftp_count`, `stdio_count` | Cumulative user-visible operations started on this owner (`login`, `exec`, `sftp`, `ssh-pipe`); one sftp transfer counts once even if it opens several internal SFTP channels |
| `forward_listeners`, `forward_count` | Current owner-owned forwarding mappings and cumulative successful `forward up` requests since this owner started |
| `idle_timeout`, `idle_disabled`, `idle_for` | Idle policy and current idle time |
| `capabilities` | Advertised helper capabilities (`exec`, `pty`, `stdio`, `sftp`, `tcp`) |

Status never exposes tokens or cookies. Human output prints daemon
`protocol=2` and helper `protocol=3`; JSON exposes `protocol_version` and
`helper_protocol_version` separately. `tunnel status` (with or without a
target) and `tunnel down` do not log in, open an asset session or reset idle.
Human output also has an `operations:`
line showing `pty(logins)`, `exec`, `sftp` and `stdio` cumulative counts
since the current owner started. Counters increase when an operation starts;
internal SFTP verification commands do not inflate `exec`, and restarting the
owner starts the counts at zero.

**Terminal and SFTP behavior**

- `login --via tunnel` runs a real PTY capture per login. `TERM` falls back to
  `xterm-256color`; only the terminal allowlist is forwarded (no `PATH` or
  arbitrary environment), colors/raw bytes are preserved, resize is propagated
  and `Ctrl+]` exits 0. See [`jms login`](#jms-login).
- `--via tunnel` SFTP uses the asset's trusted system `sftp-server` (fixed
  absolute candidates) or the `--sftp-server` absolute override configured at
  owner creation; raw SFTP bytes travel over the tunnel and stderr is drained
  separately. Filesystem permissions and audit behavior can differ from
  native KoKo SFTP; chroot rules (`./`, `/`, prefix) are unchanged. Same-asset
  relay reuses one owner. Cross-server relay through tunnels is untested.

```bash
jms tunnel up web-01@prod --json
jms tunnel up web-01@prod --serve-command /opt/jms/jms --sftp-server /usr/lib/openssh/sftp-server
jms tunnel status web-01@prod --json
jms tunnel down web-01@prod
jms tunnel down --all
jms exec --via tunnel web-01@prod 'uname -a'
```

Real acceptance spans several revisions, recorded in
[TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md): TUN-1..TUN-11
ran on `27f72d4` (pre-created/custom helper and auto-start, tunnel `exec`, raw
PTY login, rsync upload, SFTP upload/download/same-asset relay, mismatch
rejection, `--idle-timeout 0`, and clean `down`); TUN-12 re-ran the flow on
`fb69299`, including live permission-list revalidation; the helper
ready-ordering fix in `93a46dc` was verified by stress/race tests without a
live rerun. Later `1.1.0-dev` runs covered cumulative operation counters on
`2f03fb3` (TUN-13) and host-only `ssh-pipe` default-alias handling, direct and
via tunnel, on `818e1a6` (TUN-14). See the checklist for evidence and NOT RUN
items.

### `jms forward`

```bash
jms forward up -L [bind:]local_port:target_host:target_port TARGET
jms forward up --foreground -L ... TARGET
jms forward status [TARGET] [--account ALIAS] [--protocol PROTO] [--json]
jms forward down [--local local_address:port] TARGET
jms forward down --all [--account ALIAS] [--protocol PROTO]
```

`forward up` adds one or more mappings to a persistent tunnel owner. Bind
omission selects `127.0.0.1`; a numeric local port of `0` lets the owner choose
an ephemeral port and report the effective endpoint. `target_host` is resolved
and connected from the asset, not from the workstation; use `127.0.0.1` for an
asset service bound to its own loopback. Multiple `-L` flags in one invocation
are bound atomically. The command returns after the owner has bound every
listener; the listeners remain when the CLI exits.

Each accepted local TCP connection performs the normal asset/account/protocol
permission revalidation and opens a separate helper RPC `tcp` operation on the
owner's existing authenticated KoKo SSH connection. The helper dials the target
from the asset and carries EOF in each direction as explicit RPC frames rather
than relying on KoKo preserving SSH channel half-close. TCP half-close is
preserved in both directions; removing a mapping or stopping the owner closes
its listeners and active forwarded connections. Mapping requests are never
silently replayed after an unknown result.

`forward down --local` matches the **effective** `address:port` reported by
`forward status` after bind normalization; for example an IPv4 wildcard
request using port `0` can be reported as an IPv6 wildcard with an assigned
port. Use the reported effective value for removal, not the original `-L`
spelling.

There is **no automatic reconnection or resume for an interrupted forwarded
connection**: the existing stream closes, already-sent bytes are not replayed,
and the client must reconnect. While the owner and mapping remain alive, a new
local connection attempts a new helper TCP operation (and may re-establish a
down asset link before starting it). If the owner exits, crashes or is stopped,
its mappings and listeners disappear; nothing restarts it, logs in again or
restores mappings. Re-run `forward up` (which may require login/MFA) after
checking `forward status`/`tunnel status`. Mappings are also not persisted
across reboot or an owner restart, and `--foreground` exits when its owner is
lost.

`--foreground` creates temporary mappings owned by that control session.
Ctrl+C, a killed CLI or a terminal disconnect removes those mappings; the
listener does not survive the foreground command. `forward status` and
`forward down` do not log in. Removing the last mapping leaves the owner to its
normal idle policy; `tunnel down` also stops every listener owned by that
tunnel. Mappings exist only in owner memory and are not restored after an owner
restart. Forwarding uses local control protocol `2` and helper RPC protocol `3`;
a CLI and owner from different local wire protocols do not manage each other.

Non-loopback binds must be explicit and are reported as exposed. This is a
real unauthenticated TCP data endpoint: other local users can connect to a
loopback listener, and a non-loopback listener is reachable beyond this host.
Target reachability is limited by the asset network and the helper account's
network permissions. The helper opens the target TCP connection directly, so
there is no per-target JumpServer ACL, asset-sshd `PermitOpen` enforcement, or
payload audit on this path; KoKo sees the authenticated helper channel, not the
individual forwarding targets. Do not treat a mapping as a server-enforced
policy boundary. The initial scope is local-to-asset forwarding only (`-L`);
reverse forwarding, SOCKS and Unix socket forwarding are not included.

### `jms serve`

```bash
jms serve [--listen 127.0.0.1:0] [--protocol 3] [--sftp-server ABS_PATH] [--stdin-window 1MiB] [--max-connections 16]
```

Asset-side helper used by `jms tunnel`. It is started automatically inside a
tunnel's registered shell; it is not a general network service and does not
require manual invocation in normal use. It binds only an explicit loopback
address, announces its build identity (`version` + `revision`), RPC protocol
and capabilities on stdout **before** accepting a private one-line token on
stdin, and then reports a ready line with its real PID and asset loopback port.
Stdout is reserved for this startup handshake; diagnostics go to stderr. It
exits when its stdin (the tunnel shell) closes or the context is cancelled,
cancelling active sessions and process groups. The client, owner and helper
must come from compatible builds. The tunnel owner invokes it with
`--listen 127.0.0.1:0 --protocol 3 --max-connections 64` (plus
`--sftp-server ABS_PATH` and `--stdin-window` when configured).

### `jms stat`

```bash
jms stat [server] [--since TIME] [--until TIME] [--timezone TZ] [--json]
```

Takes **one** snapshot of the current user's audit records in the half-open
window `[since, until)`:

- asset sessions from `/api/v1/terminal/my-sessions/` (ordered by `date_start`);
- platform logins from `/api/v1/audits/my-login-logs/` (ordered by `datetime`).

The optional `server` argument may be written as `prod` or `@prod`; omitting it
uses the default server. Only the authenticated user's records are read. No
asset session is opened and no SSH connection is created. Authentication is
the same as for other commands and may prompt for MFA.

| Flag | Default | Meaning |
|---|---|---|
| `--since TIME` | today at midnight in `--timezone` | Inclusive start (ISO date/datetime or JumpServer display timestamp) |
| `--until TIME` | current time | Exclusive end; must not be in the future |
| `--timezone TZ` | `Asia/Shanghai` | Zone for dates/datetimes without an explicit offset |
| `--json` | off | Emit the sanitized JSON snapshot |
| `--page-size N` | `1000` | Maximum records requested per page (1–1000) |
| `--max-pages N` | `20` | Per-endpoint page budget (1–10000); incomplete data is an error |

The upper bound (`until` / snapshot time) is captured **before**
authentication, so `stat`'s own login is outside the snapshot. Dates mean
midnight in the selected timezone; ISO forms (including explicit offsets) and
JumpServer display timestamps such as `2026/12/27 10:00:00 +0800` are
accepted. `since < until <= captured time` is enforced.

Pagination reads newest-first pages completely, with overlap-based
deduplication and drift/overlap/budget checks. Incomplete, drifting or
contradictory audit data fails with an error instead of reporting zeroes; an
empty result is only returned for a provably complete page chain. `--json`
emits a fixed, sanitized schema (`schema_version: 1`, `scope: "current_user"`,
`server`, `snapshot_at`, `since`, `until`, `queries`, `sessions`, `logins`,
`summary`); fields outside a fixed whitelist are dropped, and unknown record
statuses are preserved rather than coerced to failed. The human summary ends
with the warning that **audit sessions are not counts of underlying SSH
authentications**. Server-provided account/host/asset labels in the human
summary have control characters replaced before terminal output (JSON escapes
them).

Exit codes: `0` success; `2` invalid flags/values (`--page-size`,
`--max-pages`, `--timezone`, unknown flags, too many arguments) before any
config/network access; `1` invalid timestamp, reversed/future window (also
before config/network access), or authentication/API/incomplete-pagination
errors.

```bash
jms stat @prod --since 2026-12-27 --until 2026-12-28 --json
jms stat --timezone Asia/Shanghai --since '2026-12-27 10:00:00'
```

`stat` is a measurement tool, not proof of general tunnel/session behavior:
tunnel creation always creates one asset shell session, while a platform login
is recorded only when `Login` actually authenticates. A warm Web cache can
therefore remove the owner-creation platform login; clear the cache before
measuring tunnel-only behavior. Reused operations should add neither asset
sessions nor platform logins. Use a fixed window around the operations you want
to measure (see [TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md)).

## Go library

The root module path is the public package: `github.com/GCS-ZHN/jms-cli`
(package `jms`). It is a self-contained facade over the internal
implementation; callers never import `internal/...`. Library calls never read
stdin, prompt, print results or progress, install signal handlers, or configure
logging — callbacks are injected for MFA and transfer progress/status. All
network and transfer calls are context-first.

Tunnel management, `--via tunnel` and `stat` are CLI-only in this change: no
public Go library API was added for them. The root package's exported surface
remains unchanged.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/GCS-ZHN/jms-cli"
)

func main() {
	ctx := context.Background()

	store, err := jms.OpenStore("") // "" selects the platform config path
	if err != nil {
		log.Fatal(err)
	}
	server, err := store.Resolve("prod") // Load() is metadata-only; Resolve reads credentials
	if err != nil {
		log.Fatal(err)
	}
	session, err := jms.Login(ctx, server, jms.LoginOptions{
		// Set MFA when the server demands MFA and no OTPSecret is configured:
		// MFA: func(ctx context.Context) (string, error) { return askUser(ctx) },
		// Set DisableAuthCache to skip persistent Web-authentication reuse, or
		// AuthCacheDir to use a specific cache directory.
	})
	if err != nil {
		log.Fatal(err)
	}
	asset, err := session.ResolveAsset(ctx, "web-01", "", "")
	if err != nil {
		log.Fatal(err)
	}
	term, err := jms.OpenTerminal(ctx, "auto", session, asset)
	if err != nil {
		log.Fatal(err)
	}
	defer term.Close()

	result, err := term.Execute(ctx, "uname -a", jms.ExecOptions{Timeout: 30 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(result.Stdout))
	if result.ExitCode != 0 {
		log.Fatalf("remote exit status %d: %s", result.ExitCode, result.Stderr)
	}
}
```

Transfers use the same parsed spec and options as the CLI:

```go
parsed, err := jms.ParseTransferSpec("./report.pdf", "web-01@prod:/tmp/report.pdf")
if err != nil {
	log.Fatal(err)
}
if parsed.Direct != nil {
	summary, err := jms.RunDirect(ctx, session, asset, *parsed.Direct, jms.TransferOptions{
		Workers: 4,
		Status:  func(line string) { log.Println(line) },
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d file(s), %d bytes\n", summary.Direction, summary.Files, summary.TotalBytes)
}
// Remote-to-remote: parsed.Relay + jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, *parsed.Relay, opts).
```

Main API surface:

- **Config/credentials**: `OpenStore`, `OpenStoreWithKeyring`, `LoadConfig`,
  `Store` (`Path`, `Load`, `Resolve`, `Add`, `Remove`, `SetDefault`, `Migrate`),
  `ServerConfig`, `AppConfig`, `SaveReport`, `CredentialBackend`
  (`BackendAuto`, `BackendKeyring`, `BackendAES`), `KeyringService`, and the
  injectable `Keyring` interface.
- **Auth/assets**: `Login`, `LoginOptions`, `MFAProvider`, `Session`
  (`BaseURL`, `SessionID`, `ListAssets`, `ResolveAsset`,
  `CreateConnectionToken`), `Asset`, `Token`.
- **Terminals**: `OpenTerminal` (`"auto"`, `"ssh"`, `"ws"`), `Terminal`
  (`Execute`, `Close`, `BackendName`), `InteractiveTerminal`, `ExecOptions`,
  `ExecResult`, `RegisterBackend`, `ListBackends`, `BackendCapabilities`.
- **Transfers**: `ParseTransferSpec`, `TransferSpec`, `RelaySpec`,
  `TransferOptions`, `TransferSummary`, `ParseChunkPolicy`, `ParseSplitPolicy`,
  `RunDirect`, `RunRelay`.
- **Errors/version**: sentinel errors matchable with `errors.Is`/`errors.As`
  (`ErrAuth`, `ErrMFARequired`, `ErrAPI`, `ErrAssetNotFound`, `ErrConfigNotFound`,
  `ErrServerNotFound`, `ErrSecretNotFound`, `ErrConnectionToken`,
  `ErrUnknownBackend`, `ErrInvalidSpec`, `ErrInvalidOption`, `ErrNotFound`,
  `ErrLocalIO`, `ErrSSH`, `ErrSFTP`, `ErrVerify`, `ErrRemoteCommand`, ...), and
  `Version`, injected with
  `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=..."`.

`OpenStoreWithKeyring` accepts a custom `Keyring` implementation for tests or
alternative secret stores; omitting it uses the OS keyring. `RegisterBackend`
adds application-specific terminal backends alongside the built-in `ssh` and
`ws` backends. Diagnostics from the shared engine go through the standard
`log/slog` default logger, never stdout; install an `slog` handler to capture
or silence them. See the package documentation
(`go doc github.com/GCS-ZHN/jms-cli`) for full contracts.

## Known limitations

- **Platform scope**: Linux and macOS (amd64/arm64) and the Windows amd64
  client are released. Windows assets, Windows arm64 clients, and an
  asset-side Windows helper are unsupported; real Windows acceptance still has
  open/partial items recorded in
  [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md). Interactive login requires a real
  terminal. Real local Linux terminal/PTY behavior and the Linux Secret
  Service keyring have not been live-tested (the existing terminal acceptance
  host was macOS; a Linux asset helper's PTY was exercised through the tunnel
  acceptance); their code is compiled and unit-tested. Windows requires
  Windows Terminal or a conhost console that supports virtual terminal output;
  redirected interactive stdin/stdout is rejected rather than degraded.
  On Windows Ctrl+C is forwarded to the remote shell and Ctrl+Break is a
  console control event that requests local cancellation.
- **Windows rsync `-e`**: **do not use Windows rsync** (including cwRsync/Cygwin
  builds) as `jms ssh-pipe`'s local `-e` transport. Such builds can launch the
  native `jms.exe` with invalid Win32 standard handles, which jms reports but
  cannot recover. Use `jms sftp` or `--via tunnel` for file transfers on
  Windows.
- **Fast-exit output loss (KoKo)**: for a remote command that exits
  immediately with a non-zero status, KoKo may drop stdout and stderr before
  forwarding them. The exit code is reliable, and output that does arrive is
  never mixed between streams on SSH. Add a short delay (~0.3 s) before exiting
  or redirect output (e.g. `2>&1`) if the output matters.
- **Direct SSH exec on some KoKo deployments**: the server may merge remote
  stdout/stderr, report status 0, and leave a remote command running when the
  SSH channel closes or the client cancels. Where a matching helper is
  available, `jms exec --via tunnel` preserves streams and exit status and
  cleans up the remote process through the helper; this is a shared
  transport/deployment behavior, not Windows-specific.
- **rsync download**: the `ssh-pipe` bridge can hang on downloads larger than
  about 4 KB due to KoKo's half-close behavior. Only the upload direction is
  verified; use `jms sftp` for downloads.
- **rsync upload to slow destinations (tunnel mode, fixed in v1.1.1)**: v1.1.0
  and earlier abort a large tunnel-mode upload with `stdin_overflow` when a
  slow destination (for example NFS) fills the helper's 1 MiB stdin queue.
  v1.1.1 negotiates byte-credit stdin backpressure between owner and helper,
  so a slow destination applies backpressure instead of aborting; owner
  creation also accepts `--stdin-window SIZE` for tuning. Upgrade the local
  CLI, owner and asset helper together; on older builds,
  `rsync --no-inc-recursive -e 'jms ssh-pipe --via tunnel'` is an interim
  workaround that still gives up default incremental recursion.
- **WS output**: the WebSocket terminal merges stdout and stderr into one
  cleaned text stream. It is not a byte-equivalent substitute for SSH's
  separate channels, and fast-exit output is subject to the same KoKo race.
- **Cross-server relay**: the relay engine is tested with two independent real
  SFTP servers, and same-asset remote-to-remote relay passed live; cross-server
  relay between two real JumpServer-managed assets has not been live-tested
  (only one authorized asset was available). This applies to both the direct
  path and `--via tunnel`.
- **Tunnel prerequisites and compatibility**: tunnels require KoKo
  `ENABLE_VSCODE_SUPPORT` and `ENABLE_LOCAL_PORT_FORWARD` and a compatible
  `jms` build (tool version + verifiable revision, RPC protocol and
  capabilities) for the local CLI, local owner and asset helper. If either
  server feature is disabled, tunnel establishment cannot succeed; use direct
  mode. Mixed versions and Python owners do not interoperate. The owner checks
  its own compiled build identity against the requested owner/helper build and
  RPC protocol before restoring the session, so a swapped daemon binary is
  rejected. The matching helper must be installed on the asset login `PATH`
  as `jms` for auto-start, or the owner must be pre-created with
  `tunnel up --serve-command PATH`. `jms` does not upload helpers or change
  the server. Auto-start was live-tested only with the helper named `jms` on
  the asset login `PATH`.
- **Tunnel acceptance scope**: initial runs (TUN-1..TUN-11) used `27f72d4`;
  TUN-12 re-ran the flow on `fb69299`, including live permission-list
  revalidation; `93a46dc` adds only the helper ready-ordering fix, verified by
  stress/race tests. Later `1.1.0-dev` runs covered cumulative operation
  counters on `2f03fb3` (TUN-13) and host-only `ssh-pipe` default-alias
  handling on `818e1a6` (TUN-14). See
  [TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md) for the
  recorded evidence. TUN-15 verified the v1.1.1 stdin-backpressure fix and
  `--stdin-window` on a real KoKo tunnel with a throttled real rsync consumer;
  real NFS and the 68 GiB/152k-file full tree remain NOT RUN. Not live-tested:
  cross-server relay through tunnels,
  Linux **local** CLI/desktop terminal behavior, real 401/session-expiry
  transitions, **rejection after a live permission revocation**, natural
  30-minute idle expiry, or `down --all` with live Python owners. Local tests
  cover those code paths but are regression only; see
  [TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md).
- **Tunnel SFTP**: the helper runs the asset's trusted system `sftp-server`
  (fixed absolute candidates) or the absolute `--sftp-server` override and
  bridges raw SFTP bytes; there is no `PATH` lookup. Filesystem permissions
  and audit records can differ from native KoKo SFTP; chroot rules are
  unchanged.
- **stat**: snapshots are limited to the current authenticated user's audit
  records and never count underlying SSH authentications. Real acceptance
  covered one fixed window around reused operations (complete page chain,
  zero sessions/logins inside the window) plus the command's login being
  excluded by the pre-authentication upper bound; multi-page real windows and
  live incomplete-pagination errors were not separately exercised (covered
  by local tests).
- **Keyring coverage**: macOS Keychain add/list/ls/exec/remove and Store-level
  migration in both directions passed real acceptance. Linux Secret Service,
  a CLI-level real AES-to-keyring `config migrate`, and a real `-l debug` rerun
  are not separately verified; CI/headless runs skip keyring tests. A skip is
  not a pass.
- **Legacy Python interop**: Python v0.2.0 can read v1 files but cannot read a
  v2 keyring config. AES fallback is not equivalent to OS-keyring protection.
- **Authentication cache**: cached Bearer and session-cookie values are
  encrypted with a random per-user local key, not stored in the OS keyring.
  File permissions and encryption protect state at rest, not against malicious
  processes running as the same user. Revoking a server session or clearing
  the local cache does not terminate a connection that is already open.
- **Not implemented**: JumpServer management/admin APIs (asset/user/permission
  CRUD), a JumpServer server-side service or management daemon (the CLI's
  on-demand local tunnel owner and ephemeral asset helper are client-side
  only), Windows assets or arm64 clients, and package-manager distribution
  other than WinGet (Homebrew, Scoop, PyPI, npm). Releases are GitHub Releases
  only; the Windows amd64 client also has a WinGet community manifest.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) (Chinese) for the contributor and
maintainer workflow, compatibility rules, CI/CD and release policy. See
[DEVELOP.md](DEVELOP.md) (Chinese) for the Go architecture, package boundaries,
credential model, testing rules, and release mechanics.
[docs/go-tunnel.md](docs/go-tunnel.md) documents the tunnel/`serve`/`stat`
protocols and internals. Migration records: [docs/go-p0.md](docs/go-p0.md),
[docs/go-p1.md](docs/go-p1.md); acceptance checklists:
[testdata/acceptance/](testdata/acceptance/), including
[TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md).

```bash
go build -o bin/jms ./cmd/jms
CI=1 go test ./...          # unit tests; skips the real OS-keyring test
CI=1 go test -race ./...
go vet ./...
```

On a desktop, plain `go test ./...` runs the real-keyring package integration
test on an isolated test service by default; `CI=1` skips it. Real-server tests
need `JMS_E2E=1` and `JMS_TEST_*` credentials and are documented in
[e2e/README.md](e2e/README.md). Never run real-keychain tests with a temporary
HOME.

## License

[MIT + NO CLAUDE License (MITNC-1.0)](LICENSE), SPDX identifier
`LicenseRef-MITNC-1.0`. See [LICENSE](LICENSE) for the full terms, including
the conditions for redistribution and excluded parties.
