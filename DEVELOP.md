# DEVELOP.md — jms-cli Developer Guide

> Primary language: English. Chinese translation: [DEVELOP_zh.md](DEVELOP_zh.md). Audience: maintainers
> and coding agents. Workflow/release: [CONTRIBUTING.md](CONTRIBUTING.md); agent rules:
> [AGENTS.md](AGENTS.md). This guide owns architecture, implementation and engineering constraints. User
> guide/CLI: [README.md](README.md), [docs/usage.md](docs/usage.md); Go library:
> [docs/library.md](docs/library.md); tunnel/`serve`/`forward`/`stat` design and protocols:
> [docs/tunnel.md](docs/tunnel.md); history: [docs/history.md](docs/history.md); releases:
> [docs/releases.md](docs/releases.md); acceptance: [testdata/acceptance/](testdata/acceptance/),
> [e2e/README.md](e2e/README.md).

## 1. Positioning and scope

- `jms` is a personal **client-side** CLI + Go library for accessing [JumpServer
  v4](https://docs.jumpserver.org/zh/v4/) assets: remote commands, interactive terminals, parallel SFTP,
  rsync over `ssh-pipe`, reusable SSH tunnels, tunnel-based local TCP forwarding and current-user audit
  snapshots. It is **not** a JumpServer server, management platform or admin API.
- `jms tunnel` starts a per-target local owner and an ephemeral asset `jms serve` helper; both are
  client-initiated, exit when done, and are not JumpServer services or general-purpose daemons. Target
  syntax: `<asset>[@<server>]`; the last `@` separates asset and server alias, and an omitted server uses
  the configured default.
- Current release: Go **v1.3.0** (previous v1.2.3; v1.2.0 added `forward`, interactive-login trzsz and
  the Windows amd64 client). Go **1.27.5+** per `go.mod`; module `github.com/GCS-ZHN/jms-cli`; license
  MITNC-1.0. Python v0.2.0 exists only in the historical `v0.1.0`/`v0.2.0` tags.
- **v1.3.0 behavior:** `jms update` and the installers trust only a versioned release manifest signed by
  the ECDSA P-384 keys pinned in the program and scripts; `jms config update`/`Store.Update` modify an
  existing alias in place while preserving its backend and default-server selection; `Ctrl+]` pressed
  during an active `trz`/`tsz` transfer is recorded and exits after the transfer completes.
- **v1.2.3 behavior:** a healthy tunnel link is a pure data plane. Every `--via tunnel` Open
  (`exec`/`login`/`sftp`/`ssh-pipe`) and every new `forward` TCP connection reuses the established
  SSH/helper link with zero `RevalidateAsset`, JumpServer API calls or token creation. Validation/tokens
  happen only on link build/rebuild; concurrent operations while down share one in-flight attempt,
  including its failure result. Renewal and `RenewSession` hot-swap semantics are unchanged.
- Released platforms: **Linux/macOS** (amd64/arm64 tar.gz) and the **Windows amd64 client** (zip, since
  v1.2.0). Windows assets, Windows arm64 and asset-side Windows helpers are unsupported; real Windows
  acceptance still has open/retest items in
  [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md) and
  [TRZSZ_CHECKLIST.md](testdata/acceptance/TRZSZ_CHECKLIST.md).
  [FORWARD_CHECKLIST.md](testdata/acceptance/FORWARD_CHECKLIST.md) records all nine WIN-FWD rows PASS
  (scope exclusions), and its remaining FWD-5/FWD-8 PARTIAL and FWD-9 NOT RUN are non-Windows.
  Released/compiling/partial pass is not full acceptance. Interactive login needs a real terminal.
  `tunnel`/`forward`/`serve`/`stat` and the
  Web auth cache are CLI-only with no public library API.

## 2. Layered architecture and dependency rules

```mermaid
flowchart TD
    CMD["cmd/jms/"] --> CLI["internal/cli/"]
    CLI --> ROOT["root package jms"] & CFG["internal/config/"] & JS["internal/jumpserver/"] & TR["internal/transport/"] & XFER["internal/transfer/"]
    CLI --> BR["internal/bridge/"] & SSH["transport/ssh"] & TUN["tunnel/{rpc,helper,runtime} + buildinfo"] & STAT["internal/stat/"]
    ROOT --> CFG & JS & TR & XFER
    SSH & WS["transport/ws"] --> TR & JS & CON["internal/console/"]
    XFER --> SSH & JS
    TUN --> JS & SSH
    STAT --> JS
    JS --> CFG
```

`CLI --> SSH` is `ssh-pipe` calling `ssh.Dial`; `TUN --> JS & SSH` means the tunnel runtime reuses
`jumpserver` sessions and asset resolution and dials through `transportssh`, importing
helper/rpc/buildinfo. Both backends are also blank-imported by the CLI and root package to trigger
registration (edges omitted).

1. **Only root package `jms` is public API.** Callers import only `github.com/GCS-ZHN/jms-cli`;
   `internal/...` is not a contract. The root package is a facade and does not duplicate protocol
   logic. `internal/` must not import the root package, with one narrow exception: `internal/cli`
   imports it solely for the exported `jms.Version` value.
2. **Adapters carry no protocol knowledge.** `internal/cli` handles flags, prompts, output and exit
   codes, not JumpServer HTTP. Protocol logic belongs to `internal/jumpserver`, transport logic to
   `internal/transport` and `internal/tunnel/rpc`, and `stat` pagination/redaction to `internal/stat`.
3. **Library zero CLI side effects.** No stdin, prompts, stdout/stderr output, signal handlers or `slog`
   configuration. Interaction is injected via callbacks (`LoginOptions.MFA`,
   `TransferOptions.Progress/Status`); diagnostics use the standard `log/slog` default logger.
4. **`os.Exit` only in `cmd/jms/main.go`**; `cli.Run` returns an exit code; the library never calls
   `log.Fatal`.
5. **Minimal dependencies.** Standard library first; new third-party dependencies need a stated reason
   and controlled `go.mod`/`go.sum` changes.
6. **Tunnel/forward/stat stay CLI-only.** Session handoff, audit reads, `internal/tunnel/...` and
   `internal/stat` add no root exports or flags.
7. **One owner per concern.** `internal/console` owns local terminal state, `internal/tunnel/runtime`
   owns the owner/link/forward mappings, and `internal/jumpserver` owns all JumpServer HTTP semantics.

## 3. Module responsibilities

| Path | Responsibility |
|---|---|
| `cmd/jms/`, root `*.go` | Entry point (`cli.Run` → `os.Exit`); public facade: config `Store`, `Login`/`Session`, `OpenTerminal`, `RunDirect`/`RunRelay`, error sentinels/types, registry, `Version` |
| `internal/cli/` | Cobra tree, flags, hidden `--config`, prompts, output, exit codes; `Deps` injection for offline tests |
| `internal/config/`, `internal/authcache/` | Platform paths, YAML v1/v2, `0600` atomic writes, AES-256-GCM, OS keyring, v1→v2 and credential migration; Web-login cache with random local key, cross-process locks and clear generations |
| `internal/jumpserver/` | REST retry, dual login, MFA/TOTP, assets, account/protocol selection, tokens, redaction; `handoff.go` (memory session + refresh credentials), `audit.go` (read-only pagination), `assets.go` (`RevalidateAsset`) |
| `internal/transport/`, `internal/transport/{ssh,ws}/` | Terminal contracts, registry, `auto`; KoKo SSH exec/PTY/keepalive/`Dial`; WebSocket handshake, markers, merged output, PING |
| `internal/console/`, `internal/terminaltransfer/` | Shared raw mode, deferred `Ctrl+]` while a trzsz transfer is active, resize, relay, restore on every exit; Unix poll/SIGWINCH and Windows console handles/VT flags/DECCKM; trzsz-go filter in the existing PTY |
| `internal/transfer/`, `internal/bridge/` | SFTP direct/relay engine (workers, chunking, MD5 verify/retry, split-files, chroot, cancellation) and ssh-pipe byte-transparent stdio bridge; process/SFTP seams for tunnel reuse |
| `internal/buildinfo/`, `internal/stat/` | Build identity `Version`+`Revision` with strict comparison; `stat` window validation, complete-pagination proof, whitelist redaction, summary/JSON |
| `internal/release/`, `internal/update/` | Pinned ECDSA P-384 trust store and strict signed-manifest grammar; release artifact hashing; HTTPS release sources, mirror fallback and integrity checks; ownership receipts, Unix atomic replacement and Windows deferred transaction/rollback; normal command startup only performs the Windows pending-update check |
| `internal/tunnel/rpc/` | Bounded versioned frame RPC (`exec`/`pty`/`stdio`/`sftp`/`tcp`), process-group cleanup, PTY env allowlist, stdin credit backpressure |
| `internal/tunnel/helper/` | Asset-side `jms serve`: announce→token→ready startup, loopback listener, limits, shutdown; ready state published in memory before the ready line |
| `internal/tunnel/runtime/` | Local owner: target locks, owner-only control endpoint (Unix socket / Windows named pipe + peer SID), idle/pending-open, own-build check (`RunDaemon(version)`), build/rebuild-only revalidation, healthy-link reuse, in-memory renewal + `RenewSession`, forward listeners and helper TCP RPC |
| `e2e/`, `testdata/acceptance/`, `benchmarks/tunnel-forward/`, `skills/jms/` | Black-box CLI harness (`JMS_E2E=1`, no tunnel/stat live tests); acceptance fixtures/checklists (no real credentials); data-plane benchmark harness and committed reports (raw `results/` local); English agent skill |

## 4. Backends, registry and shared console

- `transport/ssh` and `transport/ws` self-register via `RegisterBackend` in `init`;
  `internal/cli/backends.go` and root `terminal.go` blank-import both. A new backend needs only its
  package, self-registration and blank imports; `auto` is unchanged.
- `auto` falls back SSH→WS **only during connection setup**; once a command is sent,
  timeout/cancel/desync/failure never retries or switches. Unknown explicit backends return
  `ErrUnknownBackend`; failed `auto` aggregates backend errors. Capability flags are metadata; the
  contract is the `Terminal`/`InteractiveTerminal` interfaces.
- `internal/console` owns raw mode, `Ctrl+]`, resize, output relay and restore. `login` exits 0 on
  success/shell close/`Ctrl+]`, 1 on runtime errors, 2 on usage errors. Interactive SSH/tunnel login
  enables trzsz by default; while a transfer is active, `ExitByteGuard` consumes `Ctrl+]`, records the
  exit request and disconnects after the transfer finishes. `Ctrl+C` remains available to cancel the
  transfer. `--no-trzsz` disables it, `--download-path` skips the chooser; WS and ZMODEM are unsupported;
  Linux needs `zenity`.
- Windows interactive login needs a real console for stdin/stdout and rejects redirected I/O; `Ctrl+C` is
  a remote byte and `Ctrl+Break` only cancels locally.

## 5. Protocol pitfalls

1. **Dual authentication.** `POST /api/v1/authentication/auth/` yields the Bearer token; `GET`+`POST
   /core/auth/login/` (CSRF) yields `jms_sessionid`; a missing cookie fails even after API success. Reuse
   the encrypted cache and run only missing/expired steps. API 401 or explicit authentication 403
   triggers at most one bounded recovery; transport failure, timeout, ordinary 403 and post-start
   failures are not retried.
2. **MFA** checks both `code` and `error` for `mfa_required`. A configured OTP secret uses RFC 6238 TOTP,
   else the injected `MFAProvider`; challenge at `/api/v1/authentication/mfa/challenge/`, then one login
   retry. With neither, return `ErrMFARequired`; the library never reads stdin.
3. **Connection tokens** use SSH port **2222**, username `JMS-{token.ID}`, password `token.Value`;
   terminal/SFTP use `protocol="ssh"` + `connect_method="web_cli"`, SFTP uses `web_sftp`. Tokens are
   one-time. Healthy tunnel links create tokens only on build/rebuild, never per operation/connection;
   setup may retry a handshake, but started operations are never retried or replayed.
4. **WebSocket terminal** uses `/koko/ws/terminal/` (not `/koko/ws/token/`) with the cookie; binary
   output frames, text input frames, a completion marker for output/exit code, and one merged stream (no
   separate stderr; ANSI/newline cleanup). Desync/timeout/cancel closes the terminal. Only an explicit
   cookie rejection renews via full API/MFA plus form login (the form itself may need MFA); ordinary
   403/CSRF/token errors never renew.
5. **Keepalive and HTTP retry.** SSH keepalive 30s; WS uses application JSON PING/PONG text frames, never
   opcode `0x9`. HTTP retry covers connection failure/timeout and 502/503/504 (total=3, backoff 0.5s).
   With auth cache, 401 or explicit auth 403 refreshes the Bearer and retries the original request once;
   other non-2xx become `*APIError`. Never replay a timed-out or ambiguous request.
6. **Fast-exit race.** A command that exits non-zero immediately may lose stdout/stderr because KoKo
   forwarding is best-effort; the exit code is reliable. Do not call this an implementation bug or claim
   it fixed from fake results.
7. **Audit endpoints and evidence.** `stat` reads only the current user's `/api/v1/terminal/my-sessions/`
   (`date_start`) and `/api/v1/audits/my-login-logs/` (`datetime`), newest first, with
   complete-pagination proof (overlap, `count` drift, `next`, budget); incomplete chains error, never
   zero. Audit sessions are not SSH auth counts: owner creation adds one asset shell session, real
   `Login` adds a platform login (a warm Web cache may skip it), so zero platform logins alone does not
   prove reuse; renewal/refresh adds a platform login without rebuilding the owner or adding an asset
   session. A fixed `stat` window starts after owner setup.
8. **Tunnel prerequisites and handshake.** KoKo must enable `ENABLE_VSCODE_SUPPORT` and
   `ENABLE_LOCAL_PORT_FORWARD`. The owner reuses one KoKo SSH connection (one one-time token), runs `jms
   serve` in a no-PTY login shell, and opens one `direct-tcpip` channel per operation to the loopback
   helper. The helper announces build/startup protocol/RPC protocol/capabilities; after validation the
   owner sends a private 256-bit token; the helper binds loopback and reports ready (real serve
   PID/port). Participants must match `Version`+`Revision`, RPC protocol 3 and capabilities; local
   CLI/owner protocol is 2. Mixed versions, Python implementations and mismatched owners are
   rejected/never taken over (a matching build may explicitly `down` or wait for idle). The hidden daemon
   checks its own compiled build before restoring a session, establishing a link or binding a socket. No
   automatic helper upload or server-side change.
9. **Link-build-only revalidation and single-flight rebuild.** The owner calls `RevalidateAsset` only on
   link establish/rebuild. The bound account must remain in `permed_accounts` (alias or username) and the
   protocol in `permed_protocols` (case-insensitive); empty lists keep the `@INPUT`/`ssh` fallback.
   `ResolveAsset` overrides are not permission proof. Revocation returns `ErrAssetPermission`, mapped to
   `ErrIdentityChanged`, not auth expiry. A healthy link serves all `--via tunnel` operations and new
   forward connections purely on the data path, with no `RevalidateAsset`, API call or token. While down,
   concurrent operations share one in-flight validation/rebuild attempt and its result; never re-add
   per-connection validation.
10. **Session recovery.** On link build/rebuild, 401 or explicit auth 403 from
    `RevalidateAsset`/`CreateConnectionToken` triggers one bounded in-memory API renewal (automatic TOTP;
    no form login/cookie) and one REST retry. On failure the owner records only an internal
    pending-refresh diagnostic, returns the auth error, keeps the owner/listeners/mappings, and leaves
    the link degraded until a fresh rebuild. Open-based commands (`exec`/`login`/`sftp`/`ssh-pipe`) run
    `Login` only after a pre-start failure, then `RenewSession` and retry the pre-start rebuild/Open
    once; `ssh-pipe` never reads stdin. `forward up`/`tunnel up` proactively refresh a pending
    diagnostic. No path recreates the owner, loses mappings or replays started work; `tunnel
    status`/`down` and `forward status`/`down` never login or refresh. Status exposes tunnel state only
    (`state`: `ready`/`degraded`/`shutting_down`, no `auth` field; legacy `state=auth_expired` shows as
    `degraded`). Details: [docs/tunnel.md](docs/tunnel.md).

## 6. Credentials, configuration and security model

- **Single config file.** `config.yaml` at `$XDG_CONFIG_HOME/jms/config.yaml` when set (macOS too), else
  macOS `~/Library/Application Support/jms/config.yaml`, Linux `~/.config/jms/config.yaml`, or Windows
  `%APPDATA%\jms\config.yaml` (XDG ignored; missing APPDATA fails). No `./config.yaml`/`.env`
  auto-discovery; hidden `--config PATH` selects another file. Atomic writes; Unix `0600`; Windows uses
  its per-user profile/ACL boundary, not POSIX mode.
- **Schema v2.** `version: 2.0` plus random persistent `id`, `host`, `username`, `credential_backend:
  keyring|aes`. Keyring mode writes no secrets; AES writes `enc:v1:` ciphertext. v1 stays readable;
  `config add`/`config update` upgrade the file on write and `config migrate` is explicit. **Python
  v0.2.0 cannot read v2 keyring config**; migration is not reversible.
- **Backends.** `auto` is a write-time preference: keyring first, AES fallback with a non-secret warning;
  `keyring` fails instead of falling back; `aes` forces file encryption. Reads follow the recorded
  backend with no automatic downgrade. `Load`/`config list` read metadata only and never touch the
  keyring.
- **Keyring red lines.** Service `jms-cli`; accounts `<id>:password`/`<id>:otp` with random id unrelated
  to alias/host. Stage new-id entries, atomically commit YAML, then delete the old id; cleanup failure
  only warns. Delete **only exact current-id accounts**; never `DeleteAll`, enumerate, match alias/host
  or batch-delete. `config remove` takes one alias with confirmation (`-y/--yes` skips).
- **Update path.** `config update` keeps alias, default and recorded backend (keyring stays keyring, aes
  stays aes; a legacy v1 entry upgrades to v2 using AES); use `config migrate`/`config set-default` to
  change the backend/default. It applies any subset of host/username/password/OTP (empty keeps, `-` for
  OTP removes), resolves only kept credentials, re-encrypts kept AES secrets under a changed
  `host`/`username`, stages a fresh id, and deletes superseded keyring entries only after commit
  (cleanup warnings). Validation before write is CLI-level: the CLI merges via the internal read-only
  `ResolveUpdate` (which returns an opaque state snapshot), authenticates with full dual auth incl. MFA,
  then calls internal `UpdateIfUnchanged`, which refuses to commit if the target entry or a kept
  credential changed during validation; library `Store.Update` does not contact JumpServer, but it still
  enforces the alias, required-field, OTP set/clear and backend constraints. An explicit keyring write
  failure never downgrades to AES.
- **Real-keyring red lines.** Never call a real system keyring with a temporary `HOME` (macOS keychain
  dialogs). Real tests keep the real HOME, use temp `--config` and unique service/alias, and delete only
  exact recorded accounts; they skip before touching the keyring under CI/CD, headless Linux, unsupported
  OS or failed precheck. `TestLiveConfigAddInteractiveKeyring` is maintainer-only; fake keyrings test
  error branches only, never acceptance.
- **AES scope.** PBKDF2-HMAC-SHA256 (200,000 iterations from public `host|username`) + AES-256-GCM with
  `enc:v1:` protects against casual disclosure only, not keyring equivalence.
- **Web auth cache.** Separate `jms/auth` under the user cache directory: random local key + AES-256-GCM,
  `0600` files/`0700` dir on Unix; Windows `%LOCALAPPDATA%\jms\auth` with protected DACL (current user,
  SYSTEM, Administrators) and reparse points rejected; flock/LockFileEx locks. Never stores
  passwords/OTP/connection tokens; corrupt records are misses; clear generations block pre-clear logins
  from writing back. `cache clear` removes only this cache, not config, keyring or open sessions.
- **Tunnel credential/session rules.** Owner creation runs foreground `Login` (may authenticate/MFA via
  the separate Web cache). The API session and in-memory refresh credentials (username/password/OTP
  secret) travel only over the inherited stdin private pipe, stay in memory, and never enter
  disk/argv/env/status/logs. The owner uses them for bounded API bearer renewal (automatic TOTP; no form
  login/cookie) but persists nothing and never reads config/keyring/Web cache. After renewal fails, a
  fresh CLI `Login` reaches a same-build owner only via the owner-only control endpoint's `RenewSession`
  (local protocol 2; helper RPC 3). The helper's 256-bit RPC token passes only via helper shell stdin and
  RPC `HELLO`. Local control is owner-only (Unix socket; Windows current-user ACL named pipe + peer SID;
  no local TCP); only explicit `forward up` mappings bind local TCP listeners (default loopback;
  non-loopback explicit/warned); the helper binds loopback only. Windows readiness passes only a random
  non-secret pipe name via env, sends config/session over stdin and validates parent/child PIDs. Only the
  fixed terminal env allowlist is forwarded; `sftp-server` never uses `PATH`/shell. Status/errors/logs
  carry no token/cookie/password/refresh credential.
- **Test credentials and redaction.** Credentials enter tests only via `JMS_TEST_*` env or temp config;
  never write them to the repo, commits, argv, logs, output or shell history, and redact errors/tool
  results. Public records (commits, PR texts/comments, logs, benchmark reports, scripts, examples) must
  not contain real accounts, passwords, OTP secrets, tokens/cookies, private keys, real hostnames,
  private IPs, SSH usernames, key paths, real config fragments or identifying environment paths. Use
  `<asset>`, `<asset-host>`, `<ssh-user>`, `<asset-account>`, `<identity-file>`, `<asset-home>`;
  benchmark scripts read environment details at runtime from CLI args/env/local config. `results/`,
  `.work/`, raw logs, captures and temp keys are gitignored; never `git add -f`. Audit the diff, staged
  files and PR text before commit; a mistaken commit must be removed from the working tree **and
  history** (force-push if needed) before merge. Exposed real credentials are a security incident
  requiring immediate rotation and impact assessment, not a formatting fix. Real tunnel acceptance uses
  the authorized config without copying credentials; temp helper paths/asset PATH installs are test
  artifacts, verified absent before and cleaned after.

## 7. SFTP and ssh-pipe engine

- **Direct (`transfer.Direct`).** Local↔remote single file/recursive: one shared SSH connection and token
  per endpoint, one SFTP channel per worker, default 4 workers. Files **>256 MiB** are chunked (minimum
  16 MiB) under `--policy full`; `files_only` sends whole files. Remote writes use `seek` (default) or
  `split-files` (`<dst>.partNNNN` merged by remote `cat`); downloads always seek. Post-transfer
  whole-file MD5 verification retries bad chunks up to 3 rounds; `--no-verify` skips. Chroot: `./` =
  HOME, `/` disables translation, others prefix; `cp`-style destinations; hidden files skip only with
  `--skip-hidden`.
- **Relay (`transfer.Relay`).** Two endpoints get independent sessions, tokens and SSH connections even
  on the same asset/server; SFTP-to-SFTP uses bounded buffers, never local disk, with the same
  worker/chunk/verify/retry/merge rules.
- **Bounds and cancellation.** Memory is bounded; ctx cancel/timeout closes connections and waits for
  workers. Errors are typed/sentinel-based (`ErrInvalidSpec`, `ErrInvalidOption`, `ErrNotFound`,
  `ErrLocalIO`, `ErrSSH`, `ErrSFTP`, `ErrVerify`, `ErrRemoteCommand`, ...) for `errors.Is/As`.
- **ssh-pipe (`internal/bridge.Relay`).** One SSH exec channel copies stdin/stdout/stderr
  byte-transparently, preserving the remote exit code. Stdin EOF sends only channel EOF; no command
  rewriting or PTY; stdout carries only rsync bytes, diagnostics/remote stderr go to stderr; no MFA stdin
  prompt (configured OTP still auto-computed). jms options parse only before the first positional token;
  the rest passes verbatim.
- **Tunnel reuse.** Transfer/bridge keep process/SFTP connection seams so tunnel mode reuses the same
  rules; direct semantics are unchanged. `sftp --via tunnel` drives the asset's trusted system
  `sftp-server` (or absolute `--sftp-server` set at owner creation), so permissions/audit may differ from
  native KoKo SFTP; same-asset relay reuses one owner, cross-server relay one owner per endpoint.
- **Known defect.** rsync **downloads** over `ssh-pipe` larger than about 4 KB can hang from a KoKo
  half-close issue (stdin EOF tears down the channel). Acceptance covers uploads only; fixing needs
  dedicated research and real validation. Use `jms sftp` for downloads; on Windows never use Windows
  rsync (including cwRsync/Cygwin) as `-e`.

## 8. Public Go library contract

- Facade files `jms.go` (package docs, `Version`), `config.go`, `auth.go`, `terminal.go`, `transfer.go`,
  `errors.go`. Exported symbols need doc comments; signatures expose no `internal/` types; error
  sentinels/types work with `errors.Is/As`.
- **Configuration:** `OpenStore`, `OpenStoreWithKeyring`, `LoadConfig`, `Store` methods
  `Path`/`Load`/`Resolve`/`Add`/`Update`/`Remove`/`SetDefault`/`Migrate`, types
  `AppConfig`/`ServerConfig`/`ServerUpdate`/`SaveReport`/`CredentialBackend`/`Keyring`, constant
  `KeyringService`. Store methods are synchronous and context-less. `Load` never touches the keyring;
  only `Resolve` and kept-credential resolution during `Update` retrieve secrets, strictly from the
  recorded backend. `Update` keeps alias/default/recorded backend, stages a fresh id and validates only
  the non-empty required fields (full login validation is CLI-level). Custom `Keyring` returns
  `ErrSecretNotFound` for missing accounts.
- **Auth/assets:** `Login`, `Session`, `LoginOptions`, `MFAProvider`, `Asset`, `Token`. `Login` is
  context-first (nil ctx = background), never reads stdin or prints, and supports `DisableAuthCache`,
  `AuthCacheDir`, `HTTPClient`, `RequestTimeout`. `Session` is concurrency-safe: `BaseURL`, `SessionID`,
  `ListAssets`, `ResolveAsset`, `CreateConnectionToken`. Errors are secret-free.
- **Terminals:** `OpenTerminal`, `Terminal`, `InteractiveTerminal`, `ExecOptions`/`ExecResult`,
  `Capability`, `OpenFunc`, `RegisterBackend`, `ListBackends`, `BackendCapabilities`. Importing the
  package registers `ssh` and `ws`; `auto` tries only those built-ins, so custom backends are requested
  by name.
- **Transfers:** `ParseTransferSpec`, `TransferSpec`, `RelaySpec`, `ParsedSpec`, `RunDirect`, `RunRelay`,
  `TransferOptions`, `TransferSummary`, `ProgressFunc`/`StatusFunc`, `ChunkPolicy`/`ChunkSplitPolicy`,
  `FileTask`. Progress/status callbacks are serialized. Defaults: 4 workers, 256 MiB chunk threshold, 16
  MiB minimum chunk, 3 retry rounds.
- **Bounds and change control:** no stdin/prompts/print/signal handlers/`slog` config; diagnostics use
  the standard `log/slog` default logger. Callers must not print or persist credential-bearing structs
  (`ServerConfig`, `Token`); `Login` may persist Bearer/cookie state in the owner-only encrypted cache
  unless disabled. Tunnel/forward/serve/stat/cache have no library API; public API changes require
  synchronized updates to package docs, [docs/library.md](docs/library.md), [README.md](README.md),
  [README_zh.md](README_zh.md) and tests.

## 9. Development and test rules

- `gofmt` clean, `go vet ./...` and `go test -race ./...` must pass. Code, comments and error text are
  English; wrap errors with `%w` preserving sentinels; never leak credentials. No global mutable state,
  speculative abstraction or unused dependencies; do not edit `go.mod`/`go.sum` without need or change
  public API, CLI contracts and exit codes without reason. There are no Python-era pre-commit hooks; Go
  gates live in CI and `.goreleaser.yaml`.

```bash
make build                 # go build -o bin/jms ./cmd/jms
make fmt-check             # gofmt check (make fmt rewrites)
make vet
make test                  # CI=1 go test ./... (real keyring skipped; e2e inert)
make test-race             # CI=1 go test -race ./...
make e2e-fake              # JMS_E2E=1 go test ./e2e -run '^TestFake' (regression only)
make windows-compile-check # GOOS=windows GOARCH=amd64 CGO_ENABLED=0 vet/build/test compile
make snapshot              # goreleaser release --snapshot --clean --skip=publish
make check                 # fmt-check vet test-race build
```

`Makefile` is convenience, not release logic. Package tests stay offline: no network, real accounts, real
keyring, user config or user auth cache; cache tests inject temp dirs. Non-standard Go toolchains:
prepend to `PATH` and set `GOTOOLCHAIN=local`.

| Test / suite | Gate | CI behavior |
|---|---|---|
| Ordinary unit tests (config, auth, SSH/WS test servers, CLI fakes) | none | run with `CI=1` |
| `internal/config` `TestSystemKeyringIntegration` | desktop by default; CI/CD, headless Linux, unsupported OS or failed precheck → skip | **skipped before touching the keyring** |
| `e2e` package | `JMS_E2E=1` (`TestMain`) | inert without it (compile check only) |
| `TestFake*` fake servers | `JMS_E2E=1` | not run; protocol regression only, **not acceptance** |
| Live tests (`TestLive*`, `TestLiveConfigAddInteractiveKeyring`) | `JMS_E2E=1` + `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET`; interactive keyring additionally needs non-CI + OTP + unique-service precheck | not run (no credentials); interactive keyring is maintainer-only |
| `internal/tunnel/{rpc,helper,runtime}`, `internal/stat`, CLI tunnel/forward/stat tests | none on Linux/macOS; real local PTY/subprocess/Unix socket; fake KoKo binds loopback `:2222` and skips if busy | run with `CI=1`; offline regression, not acceptance |
| `internal/jumpserver` revalidate/handoff tests | none (httptest/fake HTTP) | run with `CI=1`; regression only |
| Windows client | `GOOS=windows GOARCH=amd64 CGO_ENABLED=0` vet/build/test compile is required regression; CI `windows-latest` runs vet/test/build/smoke | real console, Credential Manager, ACL/named pipe, detach, forward and full matrix per `WINDOWS_CHECKLIST.md` and `TRZSZ_CHECKLIST.md` (`FORWARD_CHECKLIST.md`'s Windows rows are PASS) |

SKIP is never PASS: missing credentials, no keyring or no desktop session map to BLOCKED/NOT RUN; a real
failure is FAIL with a redacted error. `e2e/` has no tunnel/stat live tests; never invent them or cite
fake runs as acceptance.

- **Real evidence vs local regression.** Acceptance requires real authorized JumpServer/KoKo, real local
  PTY, real local files/rsync and the real OS keyring with isolation; tunnel/stat also needs KoKo with
  both required features enabled, a matching helper build and authorized audit data. Local fake servers,
  in-memory transports and injected fakes are for protocol details, fault injection and fast regression
  only; never record them as PASS. Remote tests use random exact names (e.g. `jms-p1-xfer-*`) and clean
  only paths they created; never scan, wildcard-delete or touch existing data, user production
  config/keyring or installed CLI config. Interactive tests need bounded timeouts, kill children on
  failure and restore the terminal on every exit. Temp tunnel helper paths and temporary asset PATH
  installs are test artifacts, not product paths. Record results in the matching
  `testdata/acceptance/*CHECKLIST.md` and update [e2e/README.md](e2e/README.md) when commands/gates
  change. Historical Python acceptance is not Go evidence.
- **Tunnel/forward data-plane changes require a real benchmark regression.** Any change touching the
  established data path or its latency/throughput triggers the mandatory gate defined solely in
  [CONTRIBUTING.md](CONTRIBUTING.md) §3. Follow that section for required formal phases, the 3-round
  minimum and the non-formal reference-only supplement, report contents, the reproducible script and raw-artifact
  rules. Unit/race tests and old reports cannot substitute; if no real environment is available, stop
  and report rather than merging.
- **Windows.** Cross-compile/vet/test-compile is required regression; CI `windows-latest` runs tests.
  Real console/Credential Manager/ACL/named pipe/detach/forward/full matrix needs a real Windows host per
  `WINDOWS_CHECKLIST.md` and `TRZSZ_CHECKLIST.md` (`FORWARD_CHECKLIST.md`'s Windows rows are PASS);
  cross-compilation, CI unit tests or old Python issue 1 are not acceptance.

## 10. Release, versioning, CI and GoReleaser

- **Version.** `jms.Version` defaults to `"dev"`; release builds inject `-ldflags "-X
  github.com/GCS-ZHN/jms-cli.Version=<v>"`; `jms --version` prints `jms version <value>` (exit 0).
  `version_test.go` uses `JMS_EXPECT_VERSION`. The release workflow strips the tag's `v` (`v1.2.3` →
  `1.2.3`).
- **Tunnel build identity.** `internal/buildinfo` reads `vcs.revision` from Go build metadata plus
  `jms.Version`; a bare `dev` without revision cannot tunnel. CLI, owner and helper must match
  `Version`+`Revision` exactly; different OS/arch builds from one commit may pair. Verify identities in
  release artifacts; per-release status is in [docs/releases.md](docs/releases.md), not duplicated here.
- **Release mechanics.** Annotated `vMAJOR.MINOR.PATCH` tags on `main` only.
  `.github/workflows/release.yml` triggers on `v*`, validates legal semver, annotated type and
  reachability from `origin/main`, checks out full history, sets up Go from `go.mod`, runs ordinary unit
  tests with `CI=1`, then GoReleaser **v2.20.7** `release --clean` with `GITHUB_TOKEN`/`contents: write`.
  It creates a draft GitHub Release containing four Linux/macOS tar.gz archives
  (`jms-cli_<version>_<os>_<arch>`), one Windows amd64 zip and `checksums.txt`; no
  PyPI/Homebrew/Scoop/WinGet/npm distribution exists. For stable tags, the release job runs in the
  protected `release` environment, reads `JMS_RELEASE_SIGNING_KEY` (and the optional previous key
  during rotation), builds and verifies a P-384-signed `release.manifest` against the checked-in
  trust store, uploads it and publishes the draft. Unsigned or malformed metadata never becomes
  latest. Prereleases are published without update metadata. Published tags are never moved/reused;
  fixes get a new patch release. **Never tag, push or publish without explicit maintainer
  authorization.** Python `v0.1.0`/`v0.2.0` are historical.
- **Installers.** `scripts/install.sh` (Linux/macOS) and `scripts/install.ps1` (Windows amd64,
  PowerShell 5.1+) install the latest GitHub Release after verifying its signed manifest and hashes.
  `JMS_RELEASE_BASE` replaces the official HTTPS release origin in both installers and `jms update`;
  the value may include a path for a static mirror or URL-prefix proxy. The Unix installer requires
  OpenSSL and uses its own PEM trust copy; Windows uses the CNG equivalent of the same P-384 key.
  Tests compare both copies with the Go trust store. The installer scripts themselves are not signed
  by this mechanism and must be obtained from a trusted channel.
  Neither edits `PATH` or shell configuration; both print what to add when the install directory is
  missing from `PATH`. The Unix script creates a `jumpserver` symlink, while the Windows script
  installs `jms.exe` and a `jumpserver.exe` copy into `%ProgramFiles%\jms` when elevated or
  `%LOCALAPPDATA%\Programs\jms` otherwise. CI runs `install.sh` for real on Ubuntu and macOS both as
  a non-root user (`~/.local/bin`) and via `sudo` (`/usr/local/bin`), and runs `install.ps1` on
  Windows under Windows PowerShell 5.1 and PowerShell 7 against the latest published Release; each
  test executes the installed `jms`/`jumpserver` (`--version`/`--help`) and checks the alias. After
  a stable tag is published, `release.yml` repeats both installer tests (`install.sh` on
  `ubuntu-latest`/`macos-15-intel` as non-root and root, `install.ps1` on `windows-latest`) and
  requires the installed version to match the tag; prerelease tags skip those jobs because
  `/releases/latest` only serves stable releases. Keep installer behavior and README install
  instructions in sync.
- **CI.** `.github/workflows/ci.yml` runs on `main` pushes, pull requests and `workflow_dispatch`
  (`contents: read`, per-ref cancel-in-progress). `test` matrix: `ubuntu-latest` + `macos-15-intel`
  (Intel avoids arm64 runner shortages; releases still build both), 20-minute timeout: `gofmt`, `go mod
  tidy` + `git diff --exit-code -- go.mod go.sum`, `go vet`, `CI=1 go test -race ./...`, build,
  `--version`/`--help` smoke, and the real `install.sh` tests (non-root and root) described above.
  `windows-latest` (20 min, `CGO_ENABLED=0`, `CI=1`): vet, `go test ./...`, build `bin/jms.exe`,
  smoke, and the real PowerShell installer test described above. No server credentials, real config
  or keyring access; keyring tests skip first and `e2e` is inert. Real
  JumpServer/PTY/rsync/tunnel/forward/Windows-device acceptance stays manual.
- **GoReleaser.** `.goreleaser.yaml` v2: `CGO_ENABLED=0`, `-trimpath`, main `./cmd/jms`, binary `jms`;
  linux/darwin/windows × amd64/arm64 ignoring `windows/arm64`; ldflags `-s -w -X
  github.com/GCS-ZHN/jms-cli.Version={{ .Version }} -X
  github.com/GCS-ZHN/jms-cli/internal/update.BuildChannel=release`; archives `tar.gz` (zip override for Windows), name
  `jms-cli_<version>_<os>_<arch>`, containing `LICENSE` and `README.md`; `checksums.txt` SHA256; `draft:
  true`, `prerelease: auto`; changelog excludes Merge/docs/test/ci/chore. Validate with `goreleaser
  check` and `goreleaser release --snapshot --clean --skip=publish` (never publishes); inspect archive
  contents, `jms --version` and build identity. Do not commit `bin/`, `dist/`, coverage, `config.yaml`,
  `.env` or credentials.

## 11. Documentation and language policy

- **Primary documentation is English.** Human-facing guides have Chinese translations suffixed `_zh`:
  [README.md](README.md), [docs/usage.md](docs/usage.md), [docs/library.md](docs/library.md),
  [docs/tunnel.md](docs/tunnel.md), [docs/releases.md](docs/releases.md), [DEVELOP.md](DEVELOP.md) and
  [CONTRIBUTING.md](CONTRIBUTING.md) each have a sibling `*_zh.md` (examples:
  [README_zh.md](README_zh.md), [DEVELOP_zh.md](DEVELOP_zh.md),
  [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md)).
- **English-only internal records:** [AGENTS.md](AGENTS.md), `skills/jms/*`,
  [e2e/README.md](e2e/README.md), acceptance checklists under `testdata/acceptance/`, benchmark
  reports/scripts under `benchmarks/tunnel-forward/`, and [docs/history.md](docs/history.md). Source
  comments and error text are English. All commit messages, PR titles/bodies/comments/reviews, GitHub
  Release notes, annotated tag messages, changelogs and public announcements are English.
- **Keep translations in sync.** When behavior, configuration, CLI contracts or policy change, update the
  English main and its `_zh` translation together in the same change; Chinese files are translations, not
  forks.
- **Responsibilities:** [README.md](README.md) is the concise landing page;
  [docs/usage.md](docs/usage.md) is the user guide and full CLI reference;
  [docs/library.md](docs/library.md) is the Go library guide; [docs/tunnel.md](docs/tunnel.md) owns
  tunnel/`serve`/`forward`/`stat` design and protocols; this file owns architecture, implementation and
  engineering rules; [CONTRIBUTING.md](CONTRIBUTING.md) owns contribution, review and release process;
  [docs/history.md](docs/history.md) holds condensed engineering history;
  [docs/releases.md](docs/releases.md) holds release history and status.
- **Removed documents:** the former `docs/go-tunnel.md`, `docs/go-p0.md`, `docs/go-p1.md` and
  `docs/issue-10-tunnel-rsync-backpressure.md` were replaced by [docs/tunnel.md](docs/tunnel.md) and
  [docs/history.md](docs/history.md). Do not link to them; update stale references you touch.

## 12. History pointer

Python v0.2.0 was removed from the main line and retained only in the `v0.1.0`/`v0.2.0` tags; Go
**v1.0.0** was the first Go release. **v1.1.0** added `tunnel`/`serve`/`--via tunnel`/`stat`, Web-login
caching and `skills/jms`, and removed the local MCP server; **v1.1.1** added stdin byte-credit
backpressure and `--stdin-window`; **v1.2.0** added `forward`, native interactive-login trzsz and the
Windows amd64 client; **v1.2.1** fixed tunnel session renewal/hot-swap; **v1.2.2** fixed helper lookup
through common PATH directories; **v1.2.3** made the healthy tunnel/forward link a pure data plane.
**v1.3.0** added signed P-384 self-update and verified installers, in-place config update and deferred
`Ctrl+]` exit during terminal transfers.
Per-release verification, tag commits, asset checks and open items are in
[docs/releases.md](docs/releases.md); condensed P0/P1/issue-10 records are in
[docs/history.md](docs/history.md); real acceptance and NOT RUN items remain in
`testdata/acceptance/*CHECKLIST.md`; performance reports are in
[benchmarks/tunnel-forward/](benchmarks/tunnel-forward/).
