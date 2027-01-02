# jms-cli

[![CI](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml)
[![Release](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml)
[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](LICENSE)

**English** | [简体中文](README_zh.md)

`jms` is a personal command-line client and Go library for access to assets
behind a [JumpServer v4](https://docs.jumpserver.org/zh/v4/) bastion host:
remote command execution, interactive terminals, parallel SFTP transfers,
rsync over an SSH stdio bridge, reusable SSH tunnels, local TCP port forwarding,
and current-user audit snapshots.

It is a **client-side automation tool**, not a JumpServer server, management
platform or admin API. Tunnel support starts an on-demand, per-target owner
process on the workstation and runs an ephemeral `jms serve` helper on the
asset; neither is a JumpServer service or a general-purpose daemon.

- **Released platforms:** Linux and macOS (amd64/arm64) and the Windows amd64
  client (zip). Windows assets, Windows arm64 and an asset-side Windows helper
  are unsupported. Interactive login requires a real terminal (Unix TTY or a
  VT-capable Windows console).
- `jms-cli` is the project name; `jms` is the binary, config name and Go
  package name. The installers also expose `jumpserver` (`jumpserver.exe` on
  Windows) as an alias for `jms`.
- **Current release: Go v1.3.0** — a feature release adding signed P-384
  self-update and verified Linux/macOS/Windows installers, in-place
  `jms config update` (with library `Store.Update`), and deferred `Ctrl+]`
  exit during active `trz`/`tsz` transfers. Release installers and
  `jms update` verify a release manifest signed by the ECDSA P-384 key pinned
  in the program; the v1.2.3 pure-data-plane tunnel behavior is unchanged.
  See [release history](docs/releases.md) and
  [GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases).

## Features

- **Remote commands** — `jms exec` over KoKo SSH or WebSocket (`auto` prefers
  SSH and falls back only during connection setup).
- **Interactive terminal** — `jms login` with raw PTY, resize propagation,
  `Ctrl+]` exit (deferred until an active `trz`/`tsz` transfer completes) and
  native local `trz`/`tsz` transfers on SSH/tunnel.
- **File transfer** — `jms sftp` (parallel workers, recursive trees, chunking,
  MD5 verification/retry, same-asset relay) and `jms ssh-pipe` for rsync `-e`.
- **Tunnels** — `jms tunnel up|status|down` reuses one authenticated KoKo SSH
  connection across `exec`/`login`/`sftp`/`ssh-pipe` via `--via tunnel`.
- **Port forwarding** — `jms forward up|status|down` keeps local TCP listeners
  alive in the tunnel owner and reaches services from the asset.
- **Audit snapshot** — `jms stat` reads only the current user's asset sessions
  and platform logins for a fixed half-open window, with sanitized JSON.
- **Configuration** — multi-server YAML v2, OS-keyring-first credentials, AES
  file fallback, in-place `jms config update`, explicit v1→v2 migration, and
  encrypted Web-login reuse.
- **Self-update** — `jms update` verifies a signed ECDSA P-384 release
  manifest, supports HTTPS mirrors through `JMS_RELEASE_BASE`, atomically
  replaces release-marked local executables, and never updates asset-side
  helpers.
- **Go library** — import `github.com/GCS-ZHN/jms-cli` (package `jms`) for
  config, authentication, terminals and transfers without CLI side effects.

## Install

Go **1.27.5 or newer** is required to build from source (see `go.mod`).

### curl installer

Install the latest signed GitHub Release on Linux or macOS (amd64/arm64). The
script requires OpenSSL, verifies the release manifest with a pinned ECDSA
P-384 key, checks the archive and executable hashes, installs `jms`, and
creates `jumpserver` as a relative symlink to it.

```bash
curl -fsSL https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.sh | sh
# root installs into /usr/local/bin:
curl -fsSL https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.sh | sudo sh
```

A non-root install goes to `~/.local/bin` without `sudo`. The installer never
edits shell configuration; it prints the `PATH` line to add if needed.

Both installers and `jms update` accept an HTTPS mirror through
`JMS_RELEASE_BASE`. The mirror must serve the same release paths and stable
"latest" pointer as GitHub; an absolute GitHub URL can also be used as the
base for a URL-prefix proxy. The mirror speeds up the manifest, signatures and
archive only. Fetch the installer itself from the official source or a copy
you already trust: a mirror that replaces both the script and its embedded key
can authorize anything. See [updates and mirrors](docs/usage.md#jms-update).

### PowerShell installer (Windows)

Install the latest signed GitHub Release on Windows amd64. The script verifies
the release manifest with the pinned ECDSA P-384 key using Windows
cryptography, checks the archive and executable hashes, installs `jms.exe`,
and creates `jumpserver.exe` as a copy of it. It requires no OpenSSL install.
Run it in Windows PowerShell 5.1+ or PowerShell 7+:

```powershell
irm https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.ps1 | iex
```

An elevated PowerShell installs into `%ProgramFiles%\jms`; otherwise the
installer uses `%LOCALAPPDATA%\Programs\jms` without elevation. The installer
never edits `PATH`: if the install directory is missing from it, the script
prints the command to add it. The Windows build is a client only: a matching
`jms serve` helper must run on a Linux or macOS asset.

### GitHub Releases

Download `jms-cli_<version>_<os>_<arch>.tar.gz` and `checksums.txt` from
[GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases):

```bash
shasum -a 256 -c checksums.txt --ignore-missing
tar -xzf jms-cli_<version>_<os>_<arch>.tar.gz
sudo install -m 0755 jms /usr/local/bin/jms
sudo ln -sfn jms /usr/local/bin/jumpserver
```

### Go install

```bash
go install github.com/GCS-ZHN/jms-cli/cmd/jms@latest
go install github.com/GCS-ZHN/jms-cli/cmd/jms@v1.3.0   # pin a release
```

`go install` binaries are not release-marked and refuse `jms update`; update
them with `go install`. The official installers and archive installations
carry the marker. Self-update replaces only the local `jms` executable and
does not update asset-side helpers; see [`jms update`](docs/usage.md#jms-update).

### Build from source

```bash
git clone https://github.com/GCS-ZHN/jms-cli.git
cd jms-cli
go build -o bin/jms ./cmd/jms
```

Release builds inject the version at link time; see
[DEVELOP.md](DEVELOP.md) for the `-ldflags` form and build-identity rules for
tunnel participants.

## Quick start

```bash
jms config add prod                 # interactive; verifies login before saving
jms ls                              # assets on the default server
jms ls @prod -q mysql               # keyword search on server 'prod'
jms stat @prod --json               # current-user audit snapshot
```

When the JumpServer enables **both** VS Code tunnels and SSH local port
forwarding, and a matching `jms` helper is installed on the asset, prefer
tunnel mode for `exec`, `login`, `sftp` and `ssh-pipe`:

```bash
jms tunnel up web-01@prod
jms exec --via tunnel web-01@prod 'uname -a'
jms login --via tunnel web-01@prod
jms sftp --via tunnel ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
```

Otherwise use direct mode:

```bash
jms exec web-01@prod 'uname -a'
jms login web-01@prod
jms sftp ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

> **Tunnel prerequisites.** KoKo must enable `ENABLE_VSCODE_SUPPORT` and
> `ENABLE_LOCAL_PORT_FORWARD`, and the local CLI, local owner and asset helper
> must share the same `Version` + verifiable `Revision`. If either server
> feature is disabled, tunnel setup cannot succeed: use direct mode and do not
> retry tunnel blindly. Never replay an operation that already started. See
> [Tunnel-first guidance](docs/usage.md#tunnel-first-guidance) and
> [tunnel design](docs/tunnel.md).

Target syntax is SSH-style `<asset>[@<server>]`; an omitted server uses the
configured default. Put `jms` options before the target. Exit codes: `0`
success, `1` runtime/config/auth/connection failure, `2` invalid usage;
`exec` and `ssh-pipe` propagate the remote exit status. Full flags, defaults
and behavior are in [docs/usage.md](docs/usage.md).

## Documentation

| Document | Contents | Chinese |
|---|---|---|
| [docs/usage.md](docs/usage.md) | Configuration, credentials, every command, flags, status fields, exit codes, user-facing limitations | [中文](docs/usage_zh.md) |
| [docs/library.md](docs/library.md) | Public Go library: examples, API surface, errors, extension points | [中文](docs/library_zh.md) |
| [docs/tunnel.md](docs/tunnel.md) | Tunnel, `serve`, `forward` and `stat` design, protocols, trust boundaries, acceptance scope | [中文](docs/tunnel_zh.md) |
| [DEVELOP.md](DEVELOP.md) | Architecture, module responsibilities, security model, testing and release mechanics | [中文](DEVELOP_zh.md) |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Branch/PR workflow, quality gates, compatibility, review, releases, security | [中文](CONTRIBUTING_zh.md) |
| [docs/releases.md](docs/releases.md) | Release history and verification status | [中文](docs/releases_zh.md) |
| [docs/history.md](docs/history.md) | Condensed migration and historical design records (P0/P1, issue #10) | — |
| [AGENTS.md](AGENTS.md) | Operating rules for coding agents working on this repository | — |
| [e2e/README.md](e2e/README.md) | Black-box harness usage, gates and pass/fail criteria | — |
| [testdata/acceptance/](testdata/acceptance/) | Real-environment acceptance checklists and evidence | — |
| [benchmarks/tunnel-forward/](benchmarks/tunnel-forward/) | Reproducible tunnel/forward benchmark harness and reports | — |
| [skills/jms/SKILL.md](skills/jms/SKILL.md) | Agent skill for driving the CLI | — |

**Language policy.** English is the primary language for all documentation.
Human-facing guides have a Chinese translation named `*_zh.md`. Agent-facing
and internal engineering records — `AGENTS.md`, `skills/`, `e2e/README.md`,
acceptance checklists, benchmark reports and `docs/history.md` — are
English-only. Source comments, error messages, commits, PRs and release notes
are English.

## Limitations

- **Windows:** the amd64 client is released; Windows assets, Windows arm64 and
  a Windows asset-side helper are unsupported. Real Windows acceptance still
  has open/partial items in
  [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md). Do not use
  Windows rsync (including cwRsync/Cygwin) as `ssh-pipe -e`, even with
  `--via tunnel`; use `jms sftp` (direct or `sftp --via tunnel`). Redirected
  interactive stdin/stdout is rejected.
- **rsync downloads:** `jms ssh-pipe` downloads may hang for files larger than
  about 4 KB because of KoKo channel half-close behavior. Only uploads are
  supported; use `jms sftp` for downloads.
- **Fast-exit output (KoKo):** a command that exits immediately with a non-zero
  status may lose stdout/stderr; the exit code is reliable. Add a short delay
  or redirect output if it matters.
- **Direct SSH exec on some KoKo deployments:** remote stdout/stderr may be
  merged, status may be reported as 0, or the remote command may survive
  channel close. `jms exec --via tunnel` preserves streams/status and cleans up
  through the helper where available.
- **WebSocket output:** merged stdout/stderr only, with ANSI/newline cleanup.
- **Tunnel prerequisites:** require the two KoKo features above and compatible
  `Version` + `Revision` across CLI, owner and helper. Tunnel lifecycle is
  rejected for mixed builds or legacy Python owners; no helper auto-upload and
  no server configuration changes.
- **Forwarding:** local-to-asset `-L` only; no reverse forwarding, SOCKS or Unix
  sockets. Local listeners are unauthenticated TCP endpoints; non-loopback
  binds must be explicit. No per-target JumpServer ACL, `PermitOpen` or payload
  audit on the forwarded path, and interrupted connections are not reconnected
  or replayed.
- **Acceptance scope:** some tunnel/stat, Windows, Linux desktop/keyring and
  cross-server relay scenarios remain NOT RUN or PARTIAL in the acceptance
  checklists. Local fake tests are regression only, not acceptance evidence.
- **Cross-server relay:** the engine is tested with independent SFTP servers
  and same-asset live relay; relay between two real JumpServer assets (direct
  or `--via tunnel`) has not been live-tested.
- **Credentials:** keyring mode is preferred; AES file encryption is casual
  disclosure protection, not equivalent to the OS keyring. The Web auth cache
  is encrypted with a per-user local key, not the OS keyring.
- **Not implemented:** JumpServer admin APIs, a server-side service or daemon,
  package-manager distribution (Homebrew, Scoop, WinGet, PyPI, npm).

Details and evidence: [docs/usage.md](docs/usage.md),
[docs/tunnel.md](docs/tunnel.md), [docs/releases.md](docs/releases.md).

## Development

```bash
go build -o bin/jms ./cmd/jms
CI=1 go test ./...          # unit tests; skips real OS-keyring tests
CI=1 go test -race ./...
go vet ./...
```

Contributor workflow, review and release policy: [CONTRIBUTING.md](CONTRIBUTING.md).
Architecture, module boundaries, security model and release mechanics:
[DEVELOP.md](DEVELOP.md). Real-server harness:
[e2e/README.md](e2e/README.md). Never run real-keyring tests with a temporary
`HOME`. Coding agents must also follow [AGENTS.md](AGENTS.md).

## License

[MIT + NO CLAUDE License (MITNC-1.0)](LICENSE), SPDX identifier
`LicenseRef-MITNC-1.0`. See [LICENSE](LICENSE) for the full terms, including
the conditions for redistribution and excluded parties.
