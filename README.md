# jms-cli

[![CI](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml)
[![Release](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml)
[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)

`jms` is a personal command-line client, Go library, and local MCP server for
accessing assets behind a [JumpServer v4](https://docs.jumpserver.org/zh/v4/)
bastion host: remote command execution, interactive terminal sessions, parallel
SFTP transfers, and rsync uploads through an SSH stdio bridge.

It is a **client-side automation tool** — not a JumpServer server, not a
management platform or daemon, and it does not implement JumpServer admin APIs
(asset CRUD, user or permission management).

- Supported operating systems: **Linux and macOS** (amd64 and arm64 builds).
  Interactive login needs a real terminal. **Windows is not supported.**
- `jms-cli` is the project name; `jms` is the binary, config name, and Go
  package name. The curl installer exposes both `jumpserver` and `jms`, with
  `jumpserver` as a symlink to `jms`.

> **Release status.** Go **v1.0.0** is the first Go release and replaces the
> Python implementation, which is archived under the earlier `v0.1.0` and
> `v0.2.0` tags. Releases are built from `main` by the GoReleaser workflow and
> published on GitHub Releases. For unreleased changes, build from source.

## Features

- `jms exec` / `jms login` — remote commands and interactive PTYs over KoKo SSH
  or WebSocket (`auto` prefers SSH, falling back only during connection setup;
  `Ctrl+]` exits login).
- `jms sftp` — parallel upload/download, recursive trees, large-file chunking,
  MD5 verification with chunk retry, and remote-to-remote streaming relay.
- `jms ssh-pipe` — `-e` stdio bridge for rsync uploads.
- `jms config` — multi-server YAML config v2 with OS-keyring-first credentials,
  AES file fallback, and explicit `v1 -> v2` migration.
- `jms mcp` — local MCP stdio server exposing seven headless tools to AI
  assistants.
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

### GitHub Releases

Download the archive for your OS/architecture from
[GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases):
`jms-cli_<version>_<os>_<arch>.tar.gz` (e.g.
`jms-cli_1.0.0_darwin_arm64.tar.gz`). Each release also publishes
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
go install github.com/GCS-ZHN/jms-cli/cmd/jms@v1.0.0   # pin the first Go release
```

### Build from source

```bash
git clone https://github.com/GCS-ZHN/jms-cli.git
cd jms-cli
go build -o bin/jms ./cmd/jms
./bin/jms --version       # prints: jms version dev
```

Release builds inject the version at link time; the same variable is used by
both `jms --version` and the MCP server version. The release workflow injects
the tag without its leading `v` (tag `v1.0.0` -> `1.0.0`):

```bash
go build -ldflags "-X github.com/GCS-ZHN/jms-cli.Version=1.0.0" -o bin/jms ./cmd/jms
./bin/jms --version       # jms version 1.0.0
```

## Quick start

```bash
jms config add prod                        # interactive; verifies login before saving
jms ls                                     # assets on the default server
jms ls @prod -q mysql                      # keyword search on server 'prod'
jms exec web-01@prod 'uname -a'            # run a remote command
jms login web-01@prod                      # interactive terminal, Ctrl+] to exit
jms sftp ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
jms mcp                                    # local MCP stdio server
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
  `~/.config/jms/config.yaml` on Linux.

No `./config.yaml` auto-discovery and no `.env` support. The file is written
atomically with mode `0600`; each command can point elsewhere with the hidden
`--config PATH`.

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
  The first server becomes the default unless `--set-default` overrides.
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

```bash
jms exec web-01@prod 'uname -a'
jms exec -b ws web-01 whoami
jms exec -t 120 web-01@prod 'sleep 30 && echo done'
jms exec --account root -- web-01@prod df -h
```

### `jms login`

```bash
jms login [flags] <target>
```

Flags: `-b, --backend auto|ssh|ws` (default `auto`), `--account`, `--protocol`.
`login` takes exactly one target and no remote command. It runs an interactive
PTY shell until the remote shell closes or you press **`Ctrl+]`**; `Ctrl+C` is
forwarded to the remote shell, window resizes are propagated, and the local
terminal is restored on exit, cancel, or error. `SIGTERM`/`SIGHUP` (and an
external `SIGINT`) cancel the session gracefully.

A non-TTY stdin fails cleanly with exit code 1. Successful session end, remote
shell close, and `Ctrl+]` exit are all exit code 0. Interactive mode needs a
real terminal on Linux/macOS.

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
  retried (3 verification rounds by default). `--no-verify` disables this.
- Relay streams through bounded buffers between the two SFTP endpoints; local
  disk is not used. Both sides are resolved and authenticated independently,
  and `-R`/`--skip-hidden` apply to the relayed tree.
- Progress and status lines go to stderr. On success a one-line summary is
  written to stdout and the exit code is 0; runtime failures exit 1; invalid
  flags or transfer specs are usage errors (exit 2) before any network access.

```bash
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

### `jms ssh-pipe`

```bash
jms ssh-pipe [-l <asset>] [--config PATH] <args...>
```

Stdio bridge used as rsync's `-e` transport. rsync invokes it in one of two
forms (`target = <asset>@<server>`):

- classic rsync: `jms ssh-pipe -l <asset> <server> <remote command...>`
- openrsync: `jms ssh-pipe <asset>@<server> <remote command...>`

jms options (`--config PATH`, `-l <asset>`, `--log-level LEVEL`) are parsed only
before the first positional token; everything from the target onward is passed
to the remote command verbatim. After `ssh-pipe`, `-l` is the rsync-supplied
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

```bash
# Upload directory over rsync using the bridge (verified direction):
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

**Known limitation:** rsync **downloads** over the bridge may hang for files
larger than about 4 KB because of a KoKo half-close issue (stdin EOF tears down
the channel). Use `jms sftp` for downloads; rsync uploads are the supported
direction.

### `jms mcp`

```bash
jms mcp
```

Starts a local [Model Context Protocol](https://modelcontextprotocol.io/)
stdio server on stdin/stdout. stdout carries only MCP protocol messages;
diagnostics and SDK logs go to stderr. The server exits when the client
disconnects or the context is cancelled; `--help` prints usage without starting
it.

Configuration precedence for `mcp` only: explicit non-empty `--config PATH` >
non-empty `JMS_CONFIG` environment variable > platform default config path.
Other commands do not honor `JMS_CONFIG`. Each tool also accepts an optional
`config_path` argument that overrides the server default for that call.

Every tool is **stateless**: each call loads the config, authenticates a fresh
session, and resolves its target; no session, token, or config state is shared
between calls. Tools never prompt for MFA or other input and expose no
interactive PTY. MFA must therefore be non-interactive (configure an OTP
secret); a missing code fails with tool text beginning `ERROR: ...`. Tool
failures are returned as `ERROR: <message>` text, never as secrets or protocol
crashes.

MCP client configuration using the binary (not `uv`/Python):

```json
{
  "mcpServers": {
    "jumpserver": {
      "command": "/usr/local/bin/jms",
      "args": ["mcp"]
    }
  }
}
```

For opencode (for example in `opencode.jsonc`):

```json
{
  "mcp": {
    "jumpserver": {
      "type": "local",
      "command": ["jms", "mcp"]
    }
  }
}
```

If `jms` is not on the client's `PATH`, use an absolute path in `command`.
The `jms` server reports its implementation name as `jms` and its version from
the same build variable as `jms --version`.

Tools (exactly seven):

| Tool | Required arguments | Optional arguments | Behavior |
|---|---|---|---|
| `jms_config_list` | — | `config_path` | List configured servers (default marked `*`); metadata only, no keyring access |
| `jms_ls` | — | `server`, `keyword`, `config_path` | List authorized assets, or search all pages when `keyword` is non-empty |
| `jms_resolve_asset` | `asset` | `server`, `config_path` | Resolve an asset to `name`, `address`, `account`, `protocol` |
| `jms_exec` | `asset`, `command` | `server`, `timeout` (seconds, default `30`), `config_path` | Run a command using the `auto` backend; non-zero remote exit still returns captured output; output is trimmed |
| `jms_sftp_upload` | `src` (local), `asset`, `dst` (remote) | `server`, `config_path` | Upload one file over SFTP with default MD5 verification |
| `jms_sftp_download` | `asset`, `src` (remote), `dst` (local) | `server`, `config_path` | Download one file over SFTP with default MD5 verification |
| `jms_sftp_relay` | `src_spec`, `dst_spec` | `config_path` | Stream a remote-to-remote relay; both specs must be `<asset>[@server]:<path>` |

Successful upload/download/relay calls return `OK: uploaded ...`,
`OK: downloaded ...`, or `OK: relayed ...`. Transfer tools use the library
defaults: 4 workers, `full`/`seek`, MD5 verification on, no recursive flag, and
no CLI-style chroot translation (`chroot "/"`). Use `jms sftp` for recursive
trees and custom policies. Offline protocol/tool tests cover schemas,
statelessness, error text, and secret handling; a real stdio MCP run over the
authorized JumpServer passed all seven tools (including SFTP upload/download
and same-asset relay), recorded in `testdata/acceptance/P2_CHECKLIST.md`.

## Go library

The root module path is the public package: `github.com/GCS-ZHN/jms-cli`
(package `jms`). It is a self-contained facade over the internal
implementation; callers never import `internal/...`. Library calls never read
stdin, prompt, print results or progress, install signal handlers, or configure
logging — callbacks are injected for MFA and transfer progress/status. All
network and transfer calls are context-first.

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
or silence them. See the package documentation (`go doc
github.com/GCS-ZHN/jms-cli`) for full contracts.

## Known limitations

- **Platform scope**: Linux and macOS only; Windows is unsupported. Interactive
  login requires a real terminal. Real Linux terminal/PTY behavior and the
  Linux Secret Service keyring have not been live-tested (the real acceptance
  host was macOS); their code is compiled and unit-tested.
- **Fast-exit output loss (KoKo)**: for a remote command that exits
  immediately with a non-zero status, KoKo may drop stdout and stderr before
  forwarding them. The exit code is reliable, and output that does arrive is
  never mixed between streams on SSH. Add a short delay (~0.3 s) before exiting
  or redirect output (e.g. `2>&1`) if the output matters.
- **rsync download**: the `ssh-pipe` bridge can hang on downloads larger than
  about 4 KB due to KoKo's half-close behavior. Only the upload direction is
  verified; use `jms sftp` for downloads.
- **WS output**: the WebSocket terminal merges stdout and stderr into one
  cleaned text stream. It is not a byte-equivalent substitute for SSH's
  separate channels, and fast-exit output is subject to the same KoKo race.
- **Cross-server relay**: the relay engine is tested with two independent real
  SFTP servers, and same-asset remote-to-remote relay passed live; cross-server
  relay between two real JumpServer-managed assets has not been live-tested
  (only one authorized asset was available).
- **Keyring coverage**: macOS Keychain add/list/ls/exec/remove and Store-level
  migration in both directions passed real acceptance. Linux Secret Service,
  a CLI-level real AES-to-keyring `config migrate`, and a real `-l debug` rerun
  are not separately verified; CI/headless runs skip keyring tests. A skip is
  not a pass.
- **MCP**: real stdio MCP acceptance passed all seven tools, including SFTP
  upload/download and same-asset relay (`P2_CHECKLIST.md` P2-M1..P2-M9). MCP
  transfer tools use library defaults and do not expose
  recursive/chroot/parallel options; cross-server relay via MCP remains
  untested, as with the CLI path.
- **Legacy Python interop**: Python v0.2.0 can read v1 files but cannot read a
  v2 keyring config. AES fallback is not equivalent to OS-keyring protection.
- **Not implemented**: JumpServer management/admin APIs (asset/user/permission
  CRUD), a daemon/server mode, Windows support, and package-manager
  distribution (Homebrew, Scoop, WinGet, PyPI, npm). Releases are GitHub
  Releases only.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) (Chinese) for the contributor and
maintainer workflow, compatibility rules, CI/CD and release policy. See
[DEVELOP.md](DEVELOP.md) (Chinese) for the Go architecture, package boundaries,
credential model, testing rules, and release mechanics. Migration records:
[docs/go-p0.md](docs/go-p0.md), [docs/go-p1.md](docs/go-p1.md), and the
acceptance checklists under [testdata/acceptance/](testdata/acceptance/).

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
