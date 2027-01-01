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

> **Release status.** Go **v1.2.3** is the current release. It is a bugfix
> release for tunnel and forward connection setup: a healthy tunnel link is now
> a pure data plane, so every `--via tunnel` operation (`exec`, `login`, `sftp`,
> `ssh-pipe`) and every new `forward` TCP connection reuses the established
> link without per-operation or per-connection asset revalidation, JumpServer
> API calls, or connection-token creation. Revalidation and token creation
> happen only when the link is established or rebuilt, and concurrent rebuilds
> share one validation/rebuild attempt. This removes the 100–280 ms
> per-connection penalty measured on v1.2.2: new-connection first-byte p50 is
> about 12 ms sequential, 22 ms at 8-way concurrency and 27 ms at 16-way
> concurrency, versus 103/180/277 ms before, while steady-state 64 B echo RTT
> stays within about 1.3 ms of direct SSH at p50. See the
> [optimized benchmark report](benchmarks/tunnel-forward/REPORT-post-opt.md)
> and the [full retest report](benchmarks/tunnel-forward/REPORT-retest-20270101.md).
> Live performance benchmarking covers only the `forward` TCP data plane, was
> measured on clean `1.2.3-dev` builds (revisions `9d6bcf2` and `e2deedf`,
> whose production code is identical to the merged `2537f69` commit) rather
> than on the final release binaries, and includes a single-round 4-stream
> parallel reference; loaded upload probes still show occasional pre-existing
> stalls. The other `--via tunnel` commands share the same fast path and are
> covered by offline regression tests; raw benchmark results are local-only.
> Windows real-machine acceptance was not re-run for this optimization. The
> fix ships in the Linux/macOS archives and the Windows amd64 client zip
> (shared Go code; no Windows-specific product files changed).
> Go **v1.2.2** was the previous bugfix release for tunnel helper lookup: bare
> helper names (the default `jms`) are resolved with an explicit common PATH
> prefix (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`,
> `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`,
> `/sbin`) plus the inherited PATH, so `jms tunnel up` no longer depends on the
> asset shell profile adding `$HOME/.local/bin` for non-interactive shells. Go
> **v1.2.1** was an earlier bugfix release for tunnel Web-session expiry: the
> local tunnel owner now renews a
> rejected API session with the in-memory refresh credentials handed over at
> owner creation, and if automatic renewal is impossible the next
> `--via tunnel` command logs in, hot-swaps the fresh in-memory session
> through the owner-only `RenewSession` endpoint, and retries only the
> pre-start link rebuild/Open attempt without recreating the owner, dropping forward mappings
> or replaying started operations. `tunnel status` exposes only tunnel state
> (no `auth` field). The fix ships in the Linux/macOS archives and the Windows
> amd64 client zip (shared Go code; no Windows-specific files changed). Go
> **v1.2.0** was the previous feature release: owner-managed local TCP port
> forwarding (`jms forward up|status|down`), native interactive `trz`/`tsz`
> transfers in `jms login`, and Windows amd64 client support. Go **v1.1.1**
> was a bugfix release for tunnel-mode `ssh-pipe`/`rsync` uploads (byte-credit
> stdin backpressure and `--stdin-window SIZE`). Go **v1.1.0** added reusable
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

Reusing one tunnel owner normally avoids repeated login/MFA and extra asset
sessions; a later session-expiry recovery may require one re-login.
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

### GitHub Releases

Download the archive for your OS/architecture from
[GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases):
`jms-cli_<version>_<os>_<arch>.tar.gz` (e.g.
`jms-cli_1.2.3_darwin_arm64.tar.gz`) or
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
go install github.com/GCS-ZHN/jms-cli/cmd/jms@v1.2.3   # pin the current release
```

### Build from source

```bash
git clone https://github.com/GCS-ZHN/jms-cli.git
cd jms-cli
go build -o bin/jms ./cmd/jms
./bin/jms --version       # prints: jms version dev
```

Release builds inject the version at link time for `jms --version`. The release
workflow injects the tag without its leading `v` (tag `v1.2.3` -> `1.2.3`):

```bash
go build -ldflags "-X github.com/GCS-ZHN/jms-cli.Version=1.2.3" -o bin/jms ./cmd/jms
./bin/jms --version       # jms version 1.2.3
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

Once a tunnel owner exists, its operations normally reuse the owner's in-memory
API session; the disk authentication cache is not involved in owner reuse. If
JumpServer rejects that session (401 or an explicit authentication 403), the
owner first renews the Bearer token with the in-memory refresh credentials
handed over at owner creation (a bounded API login, using automatic TOTP when
an OTP secret is configured; it does not repeat the form login/cookie). If
automatic renewal fails, the CLI fallback runs a normal `Login`
(non-interactive for `ssh-pipe`): Open-based commands do this after the
pre-start authentication failure while rebuilding a down link and then retry
that rebuild/Open once, while `forward up`/`tunnel up`
check the owner's internal pending-refresh diagnostic and do it proactively
before continuing without an Open retry. The fresh session is verified with
one lightweight `ListAssets(limit=1)` GET and handed to the existing owner
over the owner-only local control endpoint; the owner and forward mappings
are preserved. Automatic
renewal or re-login adds a platform login to JumpServer audit records. A warm
Web cache can also prevent a new platform login when creating a tunnel owner.
Owner creation still establishes its asset shell session, and reused
operations without session expiry/recovery add no asset session or platform
login. Clear the Web cache first when measuring tunnel-only platform-login
behavior.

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
  a matching `jms serve` helper on the asset: either installed as `jms` in a
  common lookup directory (or on the asset login `PATH`), or pre-created with
  `jms tunnel up --serve-command PATH`.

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
interactive-MFA-only server fails cleanly. If an existing owner needs a
session refresh after automatic renewal fails, that fallback Login is also
non-interactive and never reads stdin.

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
and `ssh-pipe --via tunnel` normally borrow that connection instead of logging
in again. If JumpServer rejects the session, the owner first renews it with
in-memory credentials; if renewal fails, a later owner-reusing command logs in
once and hands the fresh session to the same owner in place (see below).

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
- Install the matching `jms` release as `jms` on the asset in a common lookup
  directory or on the login `PATH` for automatic helper start, **or** pre-create
  the owner with `jms tunnel up --serve-command PATH [--sftp-server ABS_PATH] [--stdin-window SIZE]`.
  Bare helper names are searched with this explicit PATH prefix: `$HOME/.local/bin`,
  `$HOME/bin`, `/usr/local/bin`, `/opt/homebrew/bin`, `/usr/bin`, `/bin`,
  `/usr/local/sbin`, `/usr/sbin`, `/sbin`, followed by the asset shell's existing
  `PATH`; this does not depend on the shell profile adding user directories.
  An explicit helper path containing `/` is executed as given (`~` is not
  expanded). The other `--via tunnel` commands have no `--serve-command` flag.
  `jms` does not upload a helper automatically or change server configuration.

**Flags for `tunnel up`**

| Flag | Default | Meaning |
|---|---|---|
| `--account ALIAS` | — | Account alias for target lookup |
| `--protocol PROTO` | — | Protocol override; must resolve to `ssh` |
| `--serve-command PATH` | `jms` | Asset-side helper executable; bare names use the common PATH prefix plus inherited PATH, paths containing `/` run as given |
| `--sftp-server ABS_PATH` | — | Absolute asset `sftp-server` path; default probes trusted system paths |
| `--stdin-window SIZE` | `1MiB` | Helper RPC stdin byte-credit window (`32KiB`..`64MiB`; accepts `KiB`/`MiB` suffixes) |
| `--idle-timeout DURATION` | `30m` | Retire the owner after this much idle time; `0` means never |
| `--json` | off | Emit status as JSON |

**Architecture, trust boundaries and auth recovery**

The SSH tunnel path and the JumpServer Web/API authentication path are
independent. `tunnel status` exposes only tunnel-owned state: `state` is
limited to `ready`, `degraded` and `shutting_down`, and status has no `auth`
field. A Web-session expiry is not tunnel expiry: a healthy link and its
existing streams, forward listeners and mappings keep working without calling
the API. Only when a link rebuild needs authentication and automatic renewal
fails does the owner record a recoverable pending-refresh diagnostic
internally and report the authentication failure as an operation error; the
owner, listeners and mappings remain, while the link stays degraded until a
later rebuild uses a fresh session. A later owner-reusing command can hand
over that session. The local CLI/owner `protocol_version` remains `2`
(the backwards-compatible `RenewSession` request is used only with a
same-build owner), and helper RPC stays `3`.

Credentials and refresh credentials reach the owner only over the inherited
stdin private pipe at owner creation (`stdin handoff`) and the owner-only
local control endpoint during `RenewSession`. The owner never reads config,
keyring or the Web authentication cache. Started operations are never
replayed. The Chinese implementation notes carry matching diagrams in
[docs/go-tunnel.md](docs/go-tunnel.md).

Component and trust-boundary view:

```mermaid
flowchart LR
  subgraph WS["Workstation (current OS user)"]
    subgraph CLI["CLI process"]
      CMD["CLI commands<br/>exec / login / sftp / ssh-pipe<br/>forward up / status / down<br/>tunnel up / status / down"]
      LOGIN["Foreground Login<br/>first owner creation or fallback refresh"]
      CFG[("config.yaml + keyring")]
      AC[("Web auth cache<br/>jms/auth (CLI login only)")]
      CMD --> LOGIN
      CFG --> LOGIN
      LOGIN <--> AC
    end
    subgraph CTRL["owner-only local control endpoint<br/>Unix socket / Windows named pipe"]
      REQ["open / status / down / forward / renew<br/>RenewSession session handoff"]
    end
    subgraph OWNER["Local tunnel owner daemon"]
      SLOT[("In-memory session slot<br/>Bearer / cookie / CSRF<br/>+ memory-only username / password / OTP secret")]
      ENTRY["Control entry<br/>same-build / target check"]
      CHECK["Link dispatcher<br/>healthy link: reuse, no API<br/>down: validate + rebuild"]
      REVAL["RevalidateAsset on link build/rebuild<br/>CreateConnectionToken on link build/rebuild"]
      RENEW["Bounded API login renewal<br/>retry original REST once"]
      IDLE["idle / pending open / down"]
      FWD["Forward manager"]
      LINK["One reused KoKo SSH transport<br/>port 2222, one one-time token"]
      ENTRY --> CHECK
      ENTRY --> IDLE
      ENTRY --> FWD
      FWD --> CHECK
      CHECK -->|"up (data path)"| LINK
      CHECK -->|"down (setup only)"| REVAL
      SLOT --> REVAL
      REVAL --> RENEW
      RENEW --> SLOT
      REVAL --> LINK
    end
    LISTEN["Explicit local TCP forward listeners<br/>created only by forward up, default loopback"]
    NOSRC["Owner never reads or writes<br/>config / keyring / Web auth cache"]
  end
  subgraph ASSET["Asset side"]
    HELPER["jms serve helper<br/>asset loopback + helper RPC 3<br/>exec / pty / stdio / sftp / tcp"]
    TARGET["Asset-side target service"]
  end
  API["JumpServer REST API<br/>auth / assets / connection-token"]
  CMD -->|"stdin handoff: inherited stdin private pipe only<br/>SessionState + memory-only refresh credentials"| SLOT
  CMD -->|"local control open / status / down / forward / renew"| REQ
  LOGIN -->|"owner-only local endpoint only<br/>new SessionState + memory-only refresh credentials"| REQ
  REQ --> ENTRY
  LOGIN -->|"HTTPS (CLI login)"| API
  REVAL -->|"HTTPS (in-memory credentials refresh bearer)"| API
  LINK -->|"SSH 2222 / direct-tcpip"| HELPER
  HELPER -->|"target connection / operation"| TARGET
  LISTEN -->|"accepted local TCP connections"| FWD
  FWD -->|"helper RPC tcp (no CLI present)"| HELPER
  ENTRY -.-> NOSRC
  LINK -.->|"started commands/transfers never replayed<br/>owner/listeners/mappings preserved by renewal"| NOREPLAY["Never replayed / owner preserved"]
```

Owner creation, automatic renewal, fallback session handoff and the forward
data path:

```mermaid
sequenceDiagram
    autonumber
    actor User as User
    participant CLI as CLI command
    participant Store as CLI-side credentials<br/>config / keyring / Web auth cache
    participant API as JumpServer REST API
    participant Owner as Local tunnel owner
    participant Ctrl as Owner-only local endpoint
    participant SSH as Reused KoKo SSH 2222
    participant Helper as Asset-side jms serve (RPC 3)
    participant App as Local application
    participant Target as Asset-side target service

    rect rgb(235, 245, 255)
    Note over CLI,Helper: A. Create owner: foreground login once + stdin handoff
    User->>CLI: tunnel up or first --via tunnel command
    CLI->>Store: read config/keyring and try Web auth cache (CLI only)
    CLI->>API: Login (MFA/TOTP as needed, warm cache may avoid it)
    API-->>CLI: Bearer + cookie / CSRF
    CLI->>Owner: start daemon and send SessionState over inherited stdin private pipe<br/>Bearer / cookie / CSRF + memory-only refresh credentials
    Owner->>Owner: verify own compiled build, store in-memory session slot, discard handoff copy
    Owner->>API: RevalidateAsset and CreateConnectionToken
    Owner->>SSH: open one reused SSH transport with one one-time token
    SSH->>Helper: start jms serve in a no-PTY login shell, verify announcement then send token
    Helper-->>Owner: ready (build, RPC 3, capabilities)
    end

    rect rgb(240, 255, 240)
    Note over CLI,Helper: B. Reuse exec --via tunnel on a healthy link: pure data path
    CLI->>Ctrl: open
    Ctrl->>Owner: verify same build and target, then dispatch
    Owner->>Owner: link is up; reuse the verified SSH/helper link<br/>no RevalidateAsset, no API call, no new connection token
    Owner->>SSH: reuse the existing SSH link
    SSH->>Helper: helper RPC for this operation
    Helper-->>Owner: result / data
    Owner-->>CLI: result / exit status
    Note over CLI,Helper: Started commands, PTYs, transfers and rsync streams are never replayed
    end

    rect rgb(255, 245, 235)
    Note over CLI,Owner: C1. Link rebuild needs authentication: Open fails before start, CLI refreshes session, rebuild/Open is retried once
    CLI->>Ctrl: open while the asset link is down
    Ctrl->>Owner: dispatch
    Owner->>API: RevalidateAsset and CreateConnectionToken (rebuild only)
    API-->>Owner: 401 or explicit auth 403
    Owner->>API: bounded renewal with memory-only credentials
    API-->>Owner: renewal fails (for example interactive MFA required without OTP, or password changed)
    Note over Owner: Owner records a pending-refresh diagnostic internally (not shown in tunnel status)<br/>Owner, listeners and forward mappings stay in place; the link is degraded until a fresh rebuild
    Owner-->>Ctrl: ErrAuthExpired (this Open started no operation)
    Ctrl-->>CLI: authentication failure
    alt Interactive command (exec / login / sftp)
        CLI->>User: normal Login, terminal MFA prompt allowed
        User-->>CLI: credentials / MFA input
    else ssh-pipe --via tunnel
        Note over CLI: Non-interactive Login only (OTP or cache), never reads stdin
    end
    CLI->>API: tunnelRenewState: lightweight authenticated GET ListAssets(limit=1) to verify the fresh session
    API-->>CLI: verification succeeds (stale warm-cache Bearer triggers normal bounded recovery here)
    CLI->>Ctrl: RenewSession with new SessionState + memory-only refresh credentials
    Ctrl->>Owner: verify same build, then dispatch
    Owner->>Owner: validate and atomically replace the in-memory session slot
    Owner-->>CLI: renewal accepted, internal pending-refresh diagnostic cleared
    Note over Owner,CLI: No owner recreation, no forward mapping loss, started operations are never replayed
    CLI->>Ctrl: retry the pre-start link rebuild/Open once
    Ctrl->>Owner: open
    Owner->>API: RevalidateAsset and create a connection token for the rebuild
    API-->>Owner: success
    Owner->>SSH: establish the rebuilt link
    Owner-->>CLI: Open accepted, start this new operation
    end

    rect rgb(255, 248, 235)
    Note over CLI,Owner: C2. forward up / tunnel up (no Open): proactively refresh a pending diagnostic, then continue
    CLI->>Ctrl: reuse owner and check internal pending-refresh diagnostic (not user-facing tunnel status)
    Ctrl-->>CLI: pending-refresh diagnostic state (present or absent)
    opt pending-refresh diagnostic present
        CLI->>User: normal Login, terminal MFA prompt allowed
        User-->>CLI: credentials / MFA input
        CLI->>API: tunnelRenewState: lightweight authenticated GET ListAssets(limit=1) to verify the fresh session
        API-->>CLI: verification succeeds (stale warm-cache Bearer triggers normal bounded recovery here)
        CLI->>Ctrl: RenewSession with new SessionState + memory-only refresh credentials
        Ctrl->>Owner: verify same build, then dispatch
        Owner->>Owner: validate and atomically replace the in-memory session slot
        Owner-->>CLI: renewal accepted, internal pending-refresh diagnostic cleared
    end
    Note over CLI: If no pending diagnostic, continue directly without Login
    Note over Owner,CLI: No owner recreation, no forward mapping loss, listeners/mappings preserved
    CLI->>Ctrl: continue forward up (add mappings) or tunnel up (read and return status)
    Ctrl-->>CLI: mapping added or status returned, no Open call and no Open retry
    end

    rect rgb(245, 245, 245)
    Note over App,Target: D. Forward data path (no CLI present)
    App->>Owner: TCP connection to explicit owner-held forward listener
    Owner->>Owner: healthy link? reuse it directly (no JumpServer API or token)<br/>if the link is down: RevalidateAsset + CreateConnectionToken, then rebuild
    Owner->>API: only on a down-link rebuild: RevalidateAsset/token, auto-renew and retry once on 401/403
    Note over Owner: On a healthy link this path makes zero JumpServer API calls<br/>If a rebuild fails, only this new connection closes; listener and mappings remain
    Owner->>SSH: reuse the existing SSH transport (or the rebuilt one)
    SSH->>Helper: helper RPC tcp over direct-tcpip
    Helper->>Target: real TCP connection with explicit EOF frames
    Helper-->>Owner: data stream
    Owner-->>App: data stream
    end
```

Forward data path with no CLI in the data plane:

```mermaid
flowchart LR
  APP["Local application"] -->|"TCP connect"| LISTEN["Explicit owner-held local TCP listener<br/>default 127.0.0.1; created only by forward up"]
  LISTEN --> FWD["Owner forward manager<br/>(no CLI in the data path)"]
  FWD --> CHECK{"Asset link up?"}
  CHECK -->|"yes: healthy data path<br/>no API, no new token"| RPC["helper RPC tcp over the reused KoKo SSH transport"]
  CHECK -->|"no: rebuild only<br/>RevalidateAsset + CreateConnectionToken"| REVAL["Auto-renew and retry once on 401 / auth 403"]
  REVAL -->|"validated and link rebuilt"| RPC
  RPC --> HELPER["Asset-side jms serve helper"]
  HELPER -->|"real TCP socket + explicit EOF frames"| TARGET["Asset-side target service"]
  REVAL -.->|"validation or rebuild fails"| FAIL["Only this new connection closes<br/>listener and forward mappings remain"]
  FWD -.->|"no CLI in the data path"| NOCTL["status / down never trigger refresh"]
```

**Lifecycle and security**

- **One foreground login; in-memory session renewal**: creating an owner
  performs the normal login/MFA flow once in the foreground. The owner
  receives the authenticated API session and the current server's in-memory
  refresh credentials (username, password and optional OTP secret) over a
  private inherited stdin pipe; credentials and tokens are never persisted or
  written to argv, environment variables, status or logs. The owner does not
  read config/keyring or read/write the Web authentication cache. Reused
  operations normally do not call the login API; see the next bullet for
  expiry recovery.
- **Automatic renewal and session handoff**: the owner validates the bound
  asset only when establishing or rebuilding the SSH/helper link, and creates a
  fresh connection token on that same link setup. A healthy link is reused
  without JumpServer API validation: operations and forwarded TCP connections
  are pure data-plane traffic. If either link-setup REST call gets a 401 or an
  explicit authentication 403, the owner uses its in-memory credentials for a
  bounded API login (automatic TOTP when configured; no form login/cookie) and
  retries that REST request once. The owner and its forward mappings are not
  discarded, and started commands are never replayed. If automatic renewal
  fails (for example interactive MFA is required without an OTP secret, the
  password changed, or no credentials were handed over), the owner records a
  recoverable pending-refresh diagnostic internally (not exposed by
  `tunnel status`) and returns an authentication error; this does not
  invalidate the owner, its forward listeners/mappings or already-started
  streams; the link remains degraded until a rebuild succeeds. Recovery has two
  paths:
  - Commands that call `Open` (`exec`, `login`, `sftp` and `ssh-pipe` via
    `--via tunnel`) see the authentication failure before the operation
  starts while a link rebuild is required, run a normal `Login` (interactive MFA is allowed for `exec`,
    `login` and `sftp`; `ssh-pipe` remains non-interactive and never reads
    stdin), hand the new session and refresh credentials to the same owner
    through the owner-only local control endpoint, and retry only the
    pre-start link rebuild/Open attempt once.
  - `forward up` and `tunnel up` do not call `Open`. When reusing an owner
    they check its internal pending-refresh diagnostic directly; if it is
    present they perform the same normal `Login` (interactive MFA is allowed)
    and session handoff before adding mappings or returning status, with no
    Open retry. If it is absent they continue without logging in.

  The CLI `tunnelRenewState` helper first makes one lightweight authenticated
  GET (`ListAssets` with `limit=1`) using the fresh login session. This
  ensures a warm-cache Bearer that is not locally expired but already
  rejected by JumpServer triggers the normal bounded recovery (including an
  interactive MFA prompt for interactive commands) before the `SessionState`
  is handed to the owner. The owner is not recreated, forward mappings are
  preserved, and started commands are not replayed. A successful renewal via
  `RenewSession` clears the internal pending-refresh diagnostic. The local
  CLI/owner protocol stays `2` (the `RenewSession` control request is a
  backwards-compatible addition, used only with a same-build owner), and
  helper RPC stays `3`. Reusing an owner that already carries the internal
  pending-refresh diagnostic may trigger this proactive check before any
  command proceeds (including Open-based commands); the Open-failure path
  above applies when the rejection surfaces during Open instead.
- The owner daemon verifies its **own compiled build identity**
  (`version` + `revision`, from the binary itself) before restoring the
  session or binding its socket, and requires both the requested owner build
  and the expected helper build to match it with RPC protocol `3`. A swapped
  daemon binary cannot impersonate the build requested by the parent.
- When establishing or rebuilding the link, the owner revalidates the bound
  asset with the restored session through GET-only asset detail and requires
  the bound account and protocol to still be listed in the asset's current
  `permed_accounts` / `permed_protocols`. Fresh authorization is not
  rechecked for every operation or accepted forward connection on a healthy
  link; this matches SSH/KoKo session-level authorization. Explicit
  `ResolveAsset` overrides are not treated as proof of permission. A removed
  account/protocol permission is an identity change (`ErrIdentityChanged`),
  not authentication expiry. Authentication rejections are handled by the
  automatic renewal / session handoff above; a renewal failure is reported as
  an operation error and kept as an internal owner diagnostic, not a status
  field.
- The owner's control plane uses only an owner-only local endpoint for the
  current OS user: a Unix domain socket on Linux/macOS, or a current-user-only
  named pipe on Windows with peer process SID verification. The control plane
  never listens on TCP; explicit `jms forward up` mappings create local TCP
  data listeners in the owner, as described under [`jms forward`](#jms-forward).
- Default idle timeout is **30 minutes** with no active operations. Active
  operations keep the owner alive; read-only status/list probes, failed open
  attempts and `tunnel status` do not reset the idle timer. `--idle-timeout 0`
  disables expiry (`idle_disabled: true`, `idle_timeout: "never"`). An accepted
  operation in setup (link reuse or rebuild/process start) also blocks idle
  shutdown until setup completes, without counting as an active operation;
  failed setup does not reset the idle timer. An existing forward listener
  keeps the owner alive even if the session temporarily awaits CLI refresh;
  a later session handoff preserves those mappings.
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
They expose only tunnel-owned fields; there is no `auth` field in JSON and no
`auth=...` in human output. An automatic-renewal failure is an internal owner
diagnostic and an operation error, not a status field. For compatibility with
older protocol-2 owners, the CLI normalizes a legacy internal
`state=auth_expired` value to `state=degraded` in its display projection;
authentication state is never displayed as tunnel state, and
`tunnel status --json` still has no `auth` field.

| Field | Meaning |
|---|---|
| `asset`, `server`, `account`, `protocol` | Bound target and protocol (`ssh`) |
| `state`, `link` | `ready`/`degraded`/`shutting_down`; link `up`/`down` |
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

Status never exposes tokens, cookies or credentials. Human output prints daemon
`protocol=2` and helper `protocol=3`; JSON exposes `protocol_version` and
`helper_protocol_version` separately. `tunnel status` (with or without a
target) and `tunnel down` do not log in, trigger session renewal, open an
asset session or reset idle. A renewal failure does not remove the owner or
its mappings; the next owner-reusing operation can hand over a refreshed
session in place.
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
via tunnel, on `818e1a6` (TUN-14). Session-expiry recovery (in-owner automatic
renewal and CLI session handoff) was validated live as TUN-16 PASS on
`1.2.0-dev-authfix` + revision
`242fef808ac412688911e56267226f91cccbab19` (`vcs.modified=true`, uncommitted
worktree): real 401 owner automatic renewal, CLI Login + `RenewSession`
hot-swap, unchanged owner/helper PIDs, preserved forward mapping, status
without `auth`, and legacy protocol-2 owner normalization. Natural 24-hour TTL
expiry, interactive MFA without an OTP secret, `ssh-pipe --via tunnel` real
401 fallback, `forward up`/`tunnel up` proactive refresh, forward data-plane
401 auto-renewal, and active streams surviving expiry remain NOT RUN. See the
checklist for evidence and scope.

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

Each accepted local TCP connection on a healthy link is pure forwarding: the
owner opens a separate helper RPC `tcp` operation on its existing authenticated
KoKo SSH connection without rechecking JumpServer permissions. Only
establishing or rebuilding a down asset link validates the bound asset. The
helper dials the target from the asset and carries EOF in each direction as
explicit RPC frames rather than relying on KoKo preserving SSH channel
half-close. TCP half-close is preserved in both directions; removing a mapping
or stopping the owner closes its listeners and active forwarded connections.
Mapping requests are never silently replayed after an unknown result.

`forward down --local` matches the **effective** `address:port` reported by
`forward status` after bind normalization; for example an IPv4 wildcard
request using port `0` can be reported as an IPv6 wildcard with an assigned
port. Use the reported effective value for removal, not the original `-L`
spelling.

There is **no automatic reconnection or resume for an interrupted forwarded
connection**: the existing stream closes, already-sent bytes are not replayed,
and the client must reconnect. While the owner and mapping remain alive, a new
local connection attempts a new helper TCP operation (and may re-establish a
down asset link before starting it). If the owner's API session is temporarily
rejected, the owner, its listeners and mappings remain alive; it records a
pending-refresh diagnostic internally and reports the failure on the operation
that needed authentication. The owner can renew automatically and the next
owner-reusing command can hand over a fresh session in place without losing
mappings. `forward up` proactively checks that internal pending-refresh
diagnostic when reusing the owner and, if present, runs normal `Login` +
`RenewSession` before adding mappings; it does not call Open.
`forward status` and `forward down` never trigger renewal. If the owner exits,
crashes or is stopped,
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
measuring tunnel-only behavior. When no session expiry/recovery occurs, reused
operations add neither asset sessions nor platform logins. Automatic renewal or
the CLI session handoff after an authentication rejection adds one platform
login to the audit window, but does not recreate the owner or add an asset
session. Use a fixed window around the operations you want to measure (see
[TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md)).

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
  rejected. The matching helper must be installed as `jms` in a common lookup
  directory (or on the asset login `PATH`) for auto-start, or the owner must be
  pre-created with `tunnel up --serve-command PATH`. Bare helper names use the
  explicit common PATH prefix (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`,
  `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`,
  `/sbin`) plus the inherited PATH; paths containing `/` run as given (`~` is
  not expanded). `jms` does not upload helpers or change the server. Auto-start
  was live-tested only with the helper named `jms`.
- **Tunnel acceptance scope**: initial runs (TUN-1..TUN-11) used `27f72d4`;
  TUN-12 re-ran the flow on `fb69299`, including the live per-operation
  permission-list revalidation that was current at that revision (v1.2.3 later
  restricted validation to link establish/rebuild); `93a46dc` adds only the
  helper ready-ordering fix, verified by stress/race tests. Later `1.1.0-dev` runs covered cumulative operation
  counters on `2f03fb3` (TUN-13) and host-only `ssh-pipe` default-alias
  handling on `818e1a6` (TUN-14). See
  [TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md) for the
  recorded evidence. TUN-15 verified the v1.1.1 stdin-backpressure fix and
  `--stdin-window` on a real KoKo tunnel with a throttled real rsync consumer;
  real NFS and the 68 GiB/152k-file full tree remain NOT RUN. Not live-tested:
  cross-server relay through tunnels,
  Linux **local** CLI/desktop terminal behavior, TUN-16's remaining
  session-expiry sub-items (natural 24-hour TTL expiry, interactive MFA
  without an OTP secret, `ssh-pipe --via tunnel` real 401 fallback,
  `forward up`/`tunnel up` proactive refresh, forward data-plane 401
  auto-renewal, active streams surviving expiry), **rejection after a live
  permission revocation**, natural 30-minute idle expiry, or `down --all`
  with live Python owners. Local tests cover those code paths but are
  regression only; see
  [TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md). v1.2.3
  healthy-link reuse is covered by offline regression and the real
  `forward`-only benchmark; no new live TUN functional row was recorded for
  v1.2.3, Windows real-machine acceptance was not re-run for this
  optimization, and live permission revocation/rebuild remains NOT RUN.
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
  (Homebrew, Scoop, WinGet, PyPI, npm). Releases are GitHub Releases only.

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
