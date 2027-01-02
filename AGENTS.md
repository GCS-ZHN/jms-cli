# AGENTS.md

Operating rules for coding agents working on this repository. Details are owned
by [CONTRIBUTING.md](CONTRIBUTING.md) (workflow, review, the mandatory benchmark
gate, release and security) and [DEVELOP.md](DEVELOP.md) (architecture,
implementation and the security model). If this file and an owning doc differ,
the owning doc wins.

## Project

- `jms` is a personal client-side JumpServer v4 CLI + Go library: remote
  commands, interactive terminals, SFTP transfers, rsync over `ssh-pipe`,
  reusable tunnels, local TCP forwarding and current-user audit snapshots.
- It is **client-side only**: not a JumpServer server, management platform or
  admin API. The per-target local tunnel owner and ephemeral asset `jms serve`
  helper are client-initiated components, not JumpServer services or general
  daemons. `jms` never uploads helpers or changes server configuration.
- Target syntax: `<asset>[@<server>]`; an omitted server uses the configured
  default. Released platforms: Linux/macOS (amd64/arm64) and the Windows amd64
  client. Windows assets, Windows arm64 and asset-side Windows helpers are
  unsupported.
- Go version: `go.mod`. Current release, platform details and verification
  status: [docs/releases.md](docs/releases.md). Python exists only in the
  historical `v0.1.0`/`v0.2.0` tags and must not be restored or relied on.

## Documentation map

| Document | Audience / responsibility | Chinese |
|---|---|---|
| [README.md](README.md) | Landing: overview, install, quick start, doc map, key limitations | `README_zh.md` |
| [docs/usage.md](docs/usage.md) | Configuration, credentials, all commands/flags/exit codes, status fields | `docs/usage_zh.md` |
| [docs/library.md](docs/library.md) | Public Go library guide | `docs/library_zh.md` |
| [docs/tunnel.md](docs/tunnel.md) | Tunnel/`serve`/`forward`/`stat` design, protocols, trust boundaries, acceptance scope | `docs/tunnel_zh.md` |
| [DEVELOP.md](DEVELOP.md) | Architecture, module responsibilities, security model, testing, release mechanics | `DEVELOP_zh.md` |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Workflow, quality gates, compatibility, review, **sole mandatory benchmark gate**, release, security | `CONTRIBUTING_zh.md` |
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
go vet ./...; gofmt -l .
JMS_E2E=1 go test ./e2e -run '^TestFake' -v   # local fake regression, NOT acceptance
# make build|fmt|fmt-check|vet|test|test-race|e2e-fake|windows-compile-check|snapshot|check
```

If the Go toolchain is non-standard, prepend it to `PATH` and set
`GOTOOLCHAIN=local`. `make windows-compile-check` only cross-compiles/vets/test-
compiles; CI `windows-latest` runs Windows tests. Real-server acceptance needs
`JMS_E2E=1` + `JMS_TEST_*` and is documented in `e2e/README.md`.

## Architecture (short map)

Module map and dependency rules are in DEVELOP §2-6. Key points: root `jms` is
the only public package; `internal/` never imports it except `internal/cli` for
`jms.Version`; `internal/jumpserver` owns JumpServer HTTP/auth/assets/tokens/
audit; `tunnel`/`forward`/`serve`/`stat`/`cache` are CLI-only.

## Hard contracts and red lines

- **CLI/public contract:** commands (`config`/`ls`/`exec`/`login`/`sftp`/`ssh-pipe`/`stat`/`tunnel`/`forward`/`serve`/`cache`/`update`), flags/defaults, exit codes (0/1/2; remote status propagated by `exec`/`ssh-pipe`), public root API, status JSON fields and protocol versions are compatibility-sensitive. Do not change them without compatibility review plus doc/test updates. Details: `docs/usage.md`, `docs/tunnel.md`.
- **Signed updates and installation:** release installers and `jms update` trust only ECDSA P-384 public keys pinned in the program; mirrors, manifests and `checksums.txt` never supply keys. A verified signed manifest gates archive/executable hashes. `JMS_RELEASE_BASE` replaces the official HTTPS origin; no insecure or HTTP fallback. Keep the Go trust store, POSIX installer key, Windows CNG key, manifest grammar and signature contract synchronized and covered by shared vectors. Release secrets belong only in the protected release environment. Self-update is limited to release-marked local executables, refuses active tunnel owners, and never updates asset helpers.
- **Tunnel data plane (v1.2.3+):** a healthy link is pure data plane: `--via tunnel` operations and new forward connections reuse it with zero asset revalidation, API calls or new tokens; validation/tokens happen only on establish/rebuild, and concurrent rebuilds share one attempt. Status exposes tunnel state only (no `auth` field) plus optional telemetry; local protocol 2, helper RPC 3; no mixed-version/Python interop. Details: `docs/tunnel.md`, DEVELOP §5-6.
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
- **Credentials/keyring:** config is only `config.yaml` under the platform config path; writes are atomic, Unix `0600`. Keyring service `jms-cli`, accounts `<id>:password`/`<id>:otp`; delete only exact current-record IDs (never `DeleteAll`, enumerate or batch-delete). **Never run real-keyring commands/tests with a temporary HOME**; keep real HOME, use a temp `--config` and unique test alias/service, and clean only exact entries you created. Tunnel credentials stay in memory and never appear in files/argv/env/status/logs; the owner never reads config/keyring/Web cache; local control is owner-only; helper is loopback-only. Details: DEVELOP §6.
- **Public-record redaction:** never commit real hostnames, IPs, account/asset/server names, usernames, key paths, secrets, tokens, real config fragments or identifying environment paths. Use `<asset>`/`<server>` placeholders; raw logs/`results/`/`.work/` stay local and gitignored. Audit diff and PR before submitting; a leaked real credential is a security incident—follow CONTRIBUTING §6/§8.
- **Evidence vs regression:** acceptance needs real authorized JumpServer/KoKo, real local PTY/rsync/files and the real OS keyring where relevant. Local fakes/in-memory mocks are regression only, never PASS. SKIP/BLOCKED/NOT RUN is not PASS; leave unexecuted rows NOT RUN and clean up only what you created. Record acceptance in the matching `testdata/acceptance/*CHECKLIST.md`.
- **Benchmark gate:** changes to tunnel/forward data paths, link reuse/rebuild, permission or auth-recovery placement, RPC framing/half-close/stdin credit, helper startup, `RenewSession` or forward mapping lifecycle must pass the mandatory gate in [CONTRIBUTING.md](CONTRIBUTING.md) §3, the **sole authority** for required formal phases, the 3-round minimum and the non-formal reference-only supplement. Commit report + reproducible script; keep raw artifacts local; never substitute old reports or fakes; if no real environment is available, stop and report—do not merge.
- **Windows:** cross-build/vet/test-compile and CI `windows-latest` are required; real console/Credential Manager/ACL/named-pipe/forward checks follow `WINDOWS_CHECKLIST.md` and `TRZSZ_CHECKLIST.md` (FORWARD's Windows rows are PASS with stated scope exclusions). Do not use Windows rsync (cwRsync/Cygwin) as `ssh-pipe -e`.
- **Code style:** `gofmt` clean, `go vet ./...`, race tests; English comments; exported symbols documented; wrap errors with `%w`; no secrets in errors/logs; do not edit `go.mod`/`go.sum` without a real need.

## Git and releases

- One logical change per commit; English commit messages with a module prefix; all PR titles/bodies/comments, release notes and tags are English.
- Do not tag, push or release without explicit authorization; procedure is CONTRIBUTING §7. Version is injected with `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<value>"`; tunnel requires a verifiable `Version` + `Revision`.
- Do not rewrite history or touch `.git` metadata, **except** removing leaked content from an unmerged branch under the security-incident procedure in CONTRIBUTING §8 (and §6): never force-push `main` or any published tag.

## Update docs with behavior/contract changes

Update the English main and its `_zh` translation in the same change:

- Install/quick start/landing/limitations → `README.md` + `README_zh.md`.
- User behavior/CLI → `docs/usage.md` + `docs/usage_zh.md`; Go library → `docs/library.md` + `docs/library_zh.md`; tunnel/forward/stat design → `docs/tunnel.md` + `docs/tunnel_zh.md`.
- Architecture/tests/engineering → `DEVELOP.md` + `DEVELOP_zh.md`; workflow/release → `CONTRIBUTING.md` + `CONTRIBUTING_zh.md`; release status → `docs/releases.md` + `docs/releases_zh.md`.
- Agent rules → `AGENTS.md`; harness commands/gates → `e2e/README.md`; acceptance evidence → the matching `testdata/acceptance/*CHECKLIST.md`; benchmark report/scripts → `benchmarks/tunnel-forward/`.

## When to stop and report

Stop and tell the maintainer instead of guessing or faking evidence when:

- a real JumpServer/KoKo, real keyring, real PTY/rsync/files or matching helper is required but unavailable;
- a mandatory benchmark or acceptance gate cannot be run;
- a release, tag or push needs authorization, or history would need rewriting;
- a public API/CLI/protocol/config compatibility decision is required;
- real credentials or identities may have leaked.

Do not silently skip, substitute old/fake results, or mark unexecuted items PASS.
