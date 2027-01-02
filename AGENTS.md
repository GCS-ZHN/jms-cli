# AGENTS.md

Operating rules for coding agents working on this repository. They complement,
but do not replace, [CONTRIBUTING.md](CONTRIBUTING.md) and
[DEVELOP.md](DEVELOP.md).

## Project

- `jms` is a personal JumpServer v4 client CLI + Go library: remote commands,
  interactive terminals, SFTP transfers, rsync over `ssh-pipe`, reusable
  tunnels, local TCP forwarding and current-user audit snapshots.
- It is **client-side only**: not a JumpServer server, management platform or
  admin API. The per-target local tunnel owner and ephemeral asset `jms serve`
  helper are client-initiated components, not JumpServer services or general
  daemons. `jms` never uploads helpers or changes server configuration.
- Target syntax: `<asset>[@<server>]`; an omitted server uses the configured
  default. Released platforms: Linux/macOS (amd64/arm64) and the Windows amd64
  client. Windows assets, Windows arm64 and an asset-side Windows helper are
  unsupported. Real Windows acceptance has open/partial items in
  `testdata/acceptance/WINDOWS_CHECKLIST.md`.
- Current implementation is Go (`github.com/GCS-ZHN/jms-cli`, Go 1.27.5+ per
  `go.mod`), license MITNC-1.0. Current release is **v1.2.3**; Python is
  archived under `v0.1.0`/`v0.2.0` and must not be restored or relied on.
  Release history and verification status: [docs/releases.md](docs/releases.md).

## Documentation map

| Document | Audience / responsibility | Chinese |
|---|---|---|
| [README.md](README.md) | Landing: overview, install, quick start, doc map, key limitations | `README_zh.md` |
| [docs/usage.md](docs/usage.md) | Configuration, credentials, all commands/flags/exit codes, status fields | `docs/usage_zh.md` |
| [docs/library.md](docs/library.md) | Public Go library guide | `docs/library_zh.md` |
| [docs/tunnel.md](docs/tunnel.md) | Tunnel/`serve`/`forward`/`stat` design, protocols, trust boundaries, acceptance scope | `docs/tunnel_zh.md` |
| [DEVELOP.md](DEVELOP.md) | Architecture, module responsibilities, security model, testing, release mechanics | `DEVELOP_zh.md` |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Workflow, quality gates, compatibility, review, release, security | `CONTRIBUTING_zh.md` |
| [docs/releases.md](docs/releases.md) | Release history and verification status | `docs/releases_zh.md` |
| [docs/history.md](docs/history.md) | Condensed migration/history records | — |
| [e2e/README.md](e2e/README.md), [testdata/acceptance/](testdata/acceptance/), [benchmarks/tunnel-forward/](benchmarks/tunnel-forward/), [skills/jms/](skills/jms/) | Harness, evidence, benchmarks, agent skill | — |

**Language policy:** primary docs are English. Human-facing guides have a
Chinese translation named `*_zh.md`. `AGENTS.md`, `skills/`, `e2e/README.md`,
acceptance checklists, benchmark reports and `docs/history.md` are
English-only. Source comments/error text and all commits, PRs and release
communications are English.

## Commands

```bash
go build -o bin/jms ./cmd/jms
CI=1 go test ./...          # unit tests; real-keyring test skipped
CI=1 go test -race ./...
go vet ./...
gofmt -l .
JMS_E2E=1 go test ./e2e -run '^TestFake' -v   # local fake regression, NOT acceptance
# make build|fmt|fmt-check|vet|test|test-race|e2e-fake|windows-compile-check|snapshot|check
```

If the Go toolchain is in a non-standard location, prepend it to `PATH` and set
`GOTOOLCHAIN=local`. `make windows-compile-check` only cross-compiles/vets/test-
compiles; CI `windows-latest` runs Windows tests. Real-server acceptance needs
`JMS_E2E=1` + `JMS_TEST_*` and is documented in `e2e/README.md`.

## Architecture (short map)

- `cmd/jms/` — entry point only (`cli.Run` → `os.Exit`).
- root package `jms` — public library facade; no stdin, prompts, stdout/stderr
  output, signal handlers or slog configuration; no `internal` types in exported
  signatures.
- `internal/cli/` — Cobra commands, flags, prompts, output, exit codes; no
  protocol knowledge.
- `internal/config/`, `internal/authcache/` — config schema/keyring/AES/migration;
  encrypted Web auth cache with cross-process locks.
- `internal/jumpserver/` — dual login, MFA, assets, connection tokens, HTTP
  retries/redaction, memory session handoff, read-only audit endpoints.
- `internal/transport/{ssh,ws}`, `internal/console/` — terminal contracts,
  registered backends, shared raw-mode/resize/restore; `internal/terminaltransfer/`
  — interactive `trz`/`tsz`.
- `internal/transfer/`, `internal/bridge/` — SFTP engine/relay and `ssh-pipe`.
- `internal/buildinfo/`, `internal/tunnel/{rpc,helper,runtime}/`,
  `internal/stat/` — build identity, tunnel protocol/helper/owner, audit snapshot.
- `e2e/`, `testdata/acceptance/`, `benchmarks/tunnel-forward/` — harness,
  evidence, benchmark harness/reports.

Dependency rules: only the root package is public API; `internal/` must not
import it, except `internal/cli` importing the root solely for `jms.Version`;
adapters do not duplicate protocol logic; avoid global mutable state and
unnecessary dependencies; do not expose tunnel/forward/stat via the root
library (they are CLI-only).

## Hard contracts and red lines

- **CLI contract:** `config add|list|remove|set-default|migrate`, `ls`, `exec`,
  `login`, `sftp`, `ssh-pipe`, `stat`, `tunnel up|status|down`,
  `forward up|status|down`, `serve`, `cache status|clear`; exit codes 0/1/2,
  with `exec`/`ssh-pipe` propagating remote status. `exec`/`ssh-pipe` options are
  parsed only before the target; `--via` accepts only `tunnel` (else exit 2);
  `--via tunnel` conflicts with explicit `-b/--backend`; `auto` falls back
  SSH→WS only during connection setup, never after a command starts.
  Do not change public API, CLI flags/defaults, exit codes, status JSON fields
  or protocol versions without compatibility review and doc/test updates.
- **Tunnel/forward data plane (v1.2.3+):** a healthy link is pure data plane —
  every `--via tunnel` operation and every new forward TCP connection must reuse
  it with zero asset revalidation, zero JumpServer API calls and zero new
  tokens. Revalidation/token creation happen only on link establish/rebuild;
  concurrent rebuilds share one in-flight attempt (including failures). 401 or
  explicit auth 403 triggers bounded in-memory renewal and one REST retry; on
  renewal failure the owner keeps its listeners/mappings and records an internal
  pending-refresh diagnostic (never a status field). Recovery is a normal
  `Login` + `RenewSession` hot swap without recreating the owner, losing forward
  mappings or replaying started work; `ssh-pipe` never reads stdin; `status`/
  `down` never login or trigger renewal. Local protocol stays 2 (with
  `RenewSession`), helper RPC stays 3. Status exposes only tunnel state; no
  `auth` field and no `auth=...`; legacy `state=auth_expired` is projected as
  `degraded`. Build identity (`Version` + verifiable `Revision`), protocol and
  capabilities are strictly checked before tokens; mismatched owners are never
  taken over; no mixed-version/Python interop.
- **Live telemetry:** `tunnel status`/`forward status` may expose an optional
  `telemetry` object (absent for older owners, never interpreted as zero). It
  contains lifecycle concurrency peaks, per-owner/per-mapping directional
  payload rates and totals (about five seconds, sampled once per second),
  recent successful setup latency (60 seconds/128 samples), and helper-probe
  results. Traffic counts only bytes accepted by the next relay side; it
  excludes framing, retransmissions and probes. `open` includes link rebuild
  and remote setup, not application first-byte time. While the link is up the
  owner may PING every 10 seconds with a 3-second timeout and at most one in
  flight over the existing SSH/direct-tcpip path; the helper reserves one probe
  slot outside `--max-connections`. Probes must not create tokens or call
  JumpServer, log in, call `ensureLink`, or change state, authentication,
  idle, logs or reconnection; failed probes only update probe status. Status
  remains a local memory snapshot and never triggers a probe. Local protocol
  stays 2 and helper RPC stays 3. Any data-path/lock/probe cost requires the
  real benchmark regression below; do not claim "no impact" without it.
- **Credentials/security:** config is only `config.yaml` under the platform
  config path (no `./config.yaml`, no `.env`); writes are atomic, Unix `0600`.
  Keyring service `jms-cli`, accounts `<id>:password`/`<id>:otp`; delete only
  the exact IDs of the current record (never `DeleteAll`, enumerate or batch
  delete). Never run real-keyring commands/tests with a temporary `HOME`; keep
  real `HOME`, use temp `--config` and unique test service/alias, clean only the
  exact entries you created. AES is casual-disclosure protection, not keyring
  equivalence. Tunnel session/refresh credentials travel only through the
  inherited stdin pipe and owner-only local control endpoint, stay in memory,
  and never appear in files, argv, environment variables, status, logs or
  errors; the owner never reads config/keyring/Web auth cache. Local control is
  owner-only (Unix socket / Windows current-user named pipe with peer SID
  checks), never local TCP; helper binds loopback only, forwards no arbitrary
  env vars and resolves `sftp-server` only by absolute paths. `status`/errors/
  logs must not contain tokens, cookies or passwords.
- **Public-record redaction:** never commit real hostnames, IPs, account/asset
  names, SSH usernames, key paths, passwords, OTP secrets, cookies/tokens or
  real config fragments to the repo, PRs, commits, logs, benchmark reports or
  scripts. Use `<asset>`-style placeholders; benchmark scripts take inputs from
  CLI args/env/local config at runtime. Raw results/logs/`results/`/`.work/`
  stay local and gitignored; audit the diff, PR body and commit messages before
  submitting. A leaked real credential is a security incident: rotate it.
- **Evidence vs regression:** acceptance requires real authorized
  JumpServer/KoKo, real local PTY/rsync/files and (where relevant) the real OS
  keyring in isolation. Local fakes/in-memory mocks are protocol regression
  only and must never be recorded as PASS. SKIP/BLOCKED/NOT RUN is not PASS;
  record failures with redacted errors and leave unexecuted rows NOT RUN. Tests
  may touch only uniquely generated paths/entries and must clean them up; PTY
  tests need timeouts and terminal restoration.
- **Tunnel/forward data-path changes require a real benchmark regression:** any
  change affecting post-establishment tunnel/forward data paths, link
  reuse/rebuild, permission-check placement, auth recovery, `handleOpen`,
  `serveForwardConn`, `bridgeForward`, RPC framing/half-close/stdin credit,
  helper startup/data paths, `RenewSession`, or forward listener/mapping
  lifecycle must be measured against a real JumpServer/KoKo with a matching
  helper, on the same targets/time window, strictly serial with rotated path
  order and at least 3 rounds (raw/direct SSH/KoKo/jms paths). Report
  connection-to-first-byte latency (sequential, 8-way, 16-way; p50/p95/max/
  errors) and steady-state 64 B echo RTT; add iperf3/parallel/load-probe/sshping
  when throughput, backpressure, concurrency or large transfers are involved.
  jms must stay in the same latency class as direct SSH with no per-connection
  API/revalidation/token cost. Commit the Markdown report + reproducible scripts
  under `benchmarks/tunnel-forward/`; raw artifacts stay local; keep unmeasured
  items NOT RUN and never substitute old reports or fakes.
- **Windows:** cross-build/vet/test-compile and CI `windows-latest` are
  required, but real Windows console/Credential Manager/ACL/named-pipe/forward
  behavior needs real-machine checks per the checklists. Do not use Windows
  rsync (cwRsync/Cygwin) as `ssh-pipe -e`.
- **Code style:** `gofmt` clean, `go vet ./...`, race tests; English comments;
  exported symbols documented; wrap errors with `%w` and preserve sentinels;
  context-first APIs; no secrets in errors/logs; do not edit `go.mod`/`go.sum`
  without a real need.

## Git and releases

- One logical change per commit; English commit messages with a module prefix
  (`cli:`, `transfer:`, `docs:`, ...). Do not rewrite history or touch `.git`
  metadata. PR titles/bodies/comments, release notes and tags are English.
- Do not tag, push or release without explicit authorization. Releases use
  annotated `vX.Y.Z` tags on `main`; version is injected with
  `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<value>"`; tunnel requires a
  verifiable `Version` + `Revision`. Procedure: `CONTRIBUTING.md`.
- Update the relevant docs with behavior/contract changes: user-facing behavior
  → `docs/usage.md` + `usage_zh.md`; library → `docs/library.md` + `library_zh.md`;
  tunnel/forward/stat design → `docs/tunnel.md` + `tunnel_zh.md`; architecture/
  tests → `DEVELOP.md` + `DEVELOP_zh.md`; workflow/release → `CONTRIBUTING.md` +
  `CONTRIBUTING_zh.md`; release status → `docs/releases.md` (+ `_zh`); agent
  rules → this file. Record acceptance in the matching
  `testdata/acceptance/*CHECKLIST.md`.
