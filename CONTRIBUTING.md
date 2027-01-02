# CONTRIBUTING.md — Contribution and Maintainer Guide

> Primary language: English. Chinese translation: [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md).
> Architecture/implementation: [DEVELOP.md](DEVELOP.md); agent rules: [AGENTS.md](AGENTS.md). User docs:
> [README.md](README.md), [docs/usage.md](docs/usage.md); Go library: [docs/library.md](docs/library.md);
> tunnel/`serve`/`forward`/`stat` design and protocols: [docs/tunnel.md](docs/tunnel.md); release
> history/status: [docs/releases.md](docs/releases.md); acceptance: [e2e/README.md](e2e/README.md) and
> [testdata/acceptance/](testdata/acceptance/).

## 1. Principles and scope

- The main line is Go (since **v1.0.0**); current release is **v1.3.0**. Released platforms are
  **Linux/macOS** (amd64/arm64 tar.gz) and the **Windows amd64 client** (zip, since v1.2.0). Windows
  assets, Windows arm64 and an asset-side Windows helper are out of scope. Real Windows acceptance still
  has open/retest items in [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md) and
  [TRZSZ_CHECKLIST.md](testdata/acceptance/TRZSZ_CHECKLIST.md). [FORWARD_CHECKLIST.md](testdata/acceptance/FORWARD_CHECKLIST.md)
  records all nine WIN-FWD rows PASS (with stated scope exclusions); its remaining FWD-5/FWD-8
  PARTIAL and FWD-9 NOT RUN are non-Windows items. Released, compiling, CI unit tests or partial pass
  are not full acceptance. Interactive login requires a real terminal.
- `main` must always build, test and release cleanly; do not leave unfinished experiments on it. Python
  v0.2.0 is archived under the `v0.1.0`/`v0.2.0` tags and is never restored or published from the main
  line.
- Tunnel participants (local CLI, local owner, asset helper) must be matching builds with a verifiable
  `Version`+`Revision`; no mixed versions/revisions or Python interop. `jms` never uploads a helper or
  changes server configuration. Fix real problems with small, complete changes; do not abstract for its
  own sake or add dependencies without a clear purpose.
- **v1.2.3 data-plane rule:** a healthy tunnel link is a pure data plane. Every `--via tunnel` operation
  and every new forward TCP connection reuses it with zero asset revalidation, zero JumpServer API calls
  and zero new tokens. Validation/token creation happen only on link establish/rebuild; concurrent
  rebuilds share one in-flight attempt (including failure). Do not merge a change that reintroduces
  per-connection or per-operation validation.
- License: **MIT + NO CLAUDE License (MITNC-1.0)**; constraints are in section 9.

## 2. Branches, commits and pull requests

- Use short-lived branches for non-trivial work (e.g. `feat/forward-...`, `fix/tunnel-...`, `docs/...`)
  and merge via a pull request against `main`. Small docs/maintenance changes may be committed directly
  by a maintainer but must pass the same CI; external contributions require maintainer review. Changes
  touching public API, CLI contracts, credentials, config migration or the release process must describe
  compatibility and security impact.
- Never force-push `main` or rewrite shared branch history; never delete or move a published tag. Merge
  commits or squash are fine, but release tags must point to a commit on `main` history.
- One logical change per commit. Commit messages are English with a module prefix:

```text
cli: add tunnel status command
transfer: retry corrupted chunks after md5 mismatch
docs: document config migration limits
```

- **All external communication is English:** commit messages, PR titles/bodies/comments/reviews, GitHub
  Release notes, annotated tag messages, changelogs, announcements and issue replies. PR titles/bodies
  must not contain Chinese paragraphs. A PR describes what changed, why, user-visible behavior, tests and
  acceptance evidence, and known limitations. Real test output must be redacted; `SKIP`, `BLOCKED`, `NOT
  RUN` and fake results must never be presented as passed.
- Behavior, configuration, CLI contract, compatibility or process changes need synchronized docs:
  landing/install/limitations → [README.md](README.md) + `README_zh.md`; user
  behavior → [docs/usage.md](docs/usage.md) + `docs/usage_zh.md`; library →
  [docs/library.md](docs/library.md) + `docs/library_zh.md`; tunnel/forward/stat design →
  [docs/tunnel.md](docs/tunnel.md) + `docs/tunnel_zh.md`; architecture/tests/engineering →
  [DEVELOP.md](DEVELOP.md) + [DEVELOP_zh.md](DEVELOP_zh.md); workflow/release →
  [CONTRIBUTING.md](CONTRIBUTING.md) + [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md); release status →
  [docs/releases.md](docs/releases.md) + `docs/releases_zh.md`; agent rules → [AGENTS.md](AGENTS.md).
  Record acceptance in the matching `testdata/acceptance/*CHECKLIST.md`. Update each English main and its
  `_zh` translation in the same change.

## 3. Quality gates and acceptance rules

Run before submitting:

```bash
gofmt -l .
go vet ./...
CI=1 go test ./...
CI=1 go test -race ./...
go build -o bin/jms ./cmd/jms
```

`make check` bundles format, vet, race and build. `CI=1` makes real system-keyring tests skip before
touching the keyring; `e2e` is inert without `JMS_E2E=1`. Package tests must not depend on network, real
accounts, real keyring, user config or user auth cache; cache tests inject temp dirs.

- CI (`.github/workflows/ci.yml`) runs on `main` pushes, pull requests and `workflow_dispatch`. `test`
  matrix `ubuntu-latest` + `macos-15-intel` (Intel macOS avoids arm64 runner availability problems;
  releases build both): `gofmt`, `go mod tidy` + `go.mod`/`go.sum` diff, `go vet`, `CI=1 go test -race
  ./...`, build, `--version`/`--help` smoke. `windows-latest` (`CGO_ENABLED=0`, `CI=1`): vet, `go test
  ./...`, build, smoke. No JumpServer credentials, real config or keyring access. Windows cross-compile
  (`GOOS=windows GOARCH=amd64 CGO_ENABLED=0`) vet/build/test-package compile is a required local
  regression (`make windows-compile-check`).
- Tunnel/stat automated coverage is in `internal/tunnel/{rpc,helper,runtime}`, `internal/stat` and
  `internal/cli` (real local PTY/subprocess/Unix socket; fake KoKo binds loopback `:2222` and skips if
  busy). These are protocol/lifecycle regressions, **not acceptance evidence**; `e2e/` has no tunnel/stat
  live tests. Security regression includes `internal/jumpserver/revalidate_test.go` (permission-list
  pass/revoke/empty fallback; overrides are not proof), `internal/tunnel/runtime/daemon_identity_test.go`
  (self-build/protocol mismatch rejected before any API/socket), `internal/jumpserver/handoff_test.go`
  (memory-only refresh credentials, 401 bounded renewal, no Web cache), runtime/CLI renewal and
  `RenewSession` tests, healthy-link reuse (zero asset API/token for `exec`/`pty`/`sftp`/`stdio` and
  concurrent forward connections), changes observed only on rebuild, and single-flight rebuild failure
  sharing.
- Real evidence requires real authorized JumpServer/KoKo, real local PTY, real local files/rsync and,
  where relevant, the real OS keyring in isolation; tunnel/stat also needs KoKo with
  `ENABLE_VSCODE_SUPPORT` and `ENABLE_LOCAL_PORT_FORWARD`, a matching helper and authorized audit data.
  Local fake servers, in-memory transports and injected fakes are for protocol regression only and must
  never be recorded as PASS. `SKIP` is never `PASS`: missing credentials/keyring/desktop map to
  BLOCKED/NOT RUN; real failures are FAIL with redacted errors. Remote tests use random exact names (e.g.
  `jms-p1-xfer-*`) and clean only what they created; never scan, wildcard-delete or touch existing data,
  user production config/keyring or installed CLI config. Interactive tests need bounded timeouts, kill
  children on failure and restore the terminal on every exit. Fixed `stat` windows start after owner
  setup and need complete pagination proof. Temporary tunnel helper paths and asset PATH installs are
  test artifacts, verified absent before and cleaned after. Record runs in
  `testdata/acceptance/*CHECKLIST.md` and update [e2e/README.md](e2e/README.md) when commands/gates
  change. Real Windows console/Credential Manager/ACL/named-pipe/detach/forward/matrix checks need a real
  Windows host per the checklists; cross-compilation, CI tests or the old Python issue 1 are not
  acceptance. Never use Windows rsync (cwRsync/Cygwin) as `ssh-pipe -e`; use `jms sftp` or `--via
  tunnel`.
- **Tunnel/forward data-plane changes require a real benchmark regression (mandatory). This section is
  the sole authoritative definition of the gate; AGENTS.md and DEVELOP.md only summarize the gate.**
  Any change touching post-establishment tunnel/forward data paths, link reuse/rebuild, revalidation or
  auth-recovery placement, `handleOpen`, `serveForwardConn`, `bridgeForward`, `ssh_opener`/
  `direct-tcpip`, forward listener/mapping lifecycle, `RenewSession`, RPC
  framing/handshake/half-close/stdin credit/backpressure, helper startup or TCP/stdio data paths, CLI
  `--via tunnel`/`forward` transport/reuse/default windows, or other per-connection/per-operation
  refactors must be measured against a real JumpServer/KoKo with a real asset and matching helper: same
  targets/time window, strict serial, rotated path order, comparing jms forward, direct asset SSH
  forwarding, raw forwarding and official KoKo forwarding. **Every formal phase requires at least 3
  rounds:** the four-path comparison, new-connection first-byte latency (sequential, 8-way, 16-way;
  p50/p95/max/errors), steady-state 64 B echo RTT (p50/p95), and each add-on phase required by the
  change (iperf3, parallel streams, loaded probe latency or an equivalent strict metric, and sshping
  when throughput, backpressure, concurrency or large transfers are involved). A single-round
  measurement may be recorded only as an explicitly labelled **reference-only supplement**; it does not
  satisfy a required formal phase, cannot support a pass/no-regression claim, and leaves that item
  unresolved. The 4-stream parallel result in `REPORT-retest-20270101.md` is such a reference-only
  supplement (parallel throughput remains unresolved); all other formal phases there meet 3 rounds. jms
  must stay in direct SSH's latency class with no user-perceivable extra delay and no reintroduced
  per-connection/per-operation validation, API or token cost; explain residual milliseconds. Unmeasured
  items stay NOT RUN with redacted logs; never substitute old reports, fakes or guesses. Commit the
  Markdown report (Version+Revision, commands, environment, results, gaps, NOT RUN, cleanup) and a
  reproducible script (prefer `scripts/run_bench.py`) under `benchmarks/tunnel-forward/`; raw
  results/logs stay in local gitignored `results/`; reports/scripts contain no secrets or real identities
  and do not overwrite local `results/main/`.

## 4. Compatibility and change control

Public contracts (changes need motivation, compatibility review, tests and docs): root package
`github.com/GCS-ZHN/jms-cli` (`jms`) exported symbols/behavior; CLI commands, flags, defaults, exit
codes, stdout/stderr semantics and target syntax; `tunnel up|status|down`, `forward up|status|down`,
`serve`, `--via tunnel` (only `tunnel`) and `stat` arguments/windows/exit codes/output schemas; status
JSON fields, `protocol_version` (local 2, including the backwards-compatible `RenewSession` request used
only with a same-build owner) and `helper_protocol_version` (RPC 3), build-identity/capability checks,
no-takeover/no-replay semantics, `state` limited to `ready`/`degraded`/`shutting_down` (no `auth` field,
no `auth=...`; legacy `state=auth_expired` projects as `degraded`); config paths, v1/v2 YAML, backend
selection, migration and safe deletion; SFTP/ssh-pipe semantics and `auto` fallback/no-retry boundary.

- Semantic versioning: breaking changes need a new major version; Go v2+ modules need a `/v2` (or higher)
  module path; compatible features are minor, fixes patch. Deprecations are announced and kept for at
  least one minor release where feasible.
- v1 configs stay readable; v1 → v2 is explicit migration only. Keyring configs must not silently
  downgrade to AES. Do not change global `--config`, backend fallback, exit codes or CLI contracts
  without reason.
- Tunnel and `stat` are CLI-only; do not add them to the root package. Protocol versions, capability
  sets, status fields and helper startup are compatibility-sensitive: evaluate old/new build rejection
  and explicit-stop behavior; no silent mixed-version interop or automatic owner takeover. The v1.2.3
  pure-data-plane rule is a hard compatibility/performance contract.

## 5. Dependencies, toolchain and workflows

- Go version comes from `go.mod` (currently 1.27.5); CI uses `setup-go` with `go-version-file: go.mod`.
  Upgrade Go in a separate commit after full CI and a snapshot check.
- Add dependencies only when necessary: `go get module@version`, then `go mod tidy`; commit
  `go.mod`/`go.sum` together and explain purpose and license impact in the PR. Keep Windows-only
  dependencies (e.g. `go-winio`) behind Windows build constraints.
- Actions use explicit released major tags; GoReleaser is pinned to **v2.20.7** in the release workflow.
  Upgrade them as separate maintenance changes with CI and `goreleaser check`/snapshot evidence.
- No CI step may need real credentials, real keyring or personal config. New workflows use least
  privilege and explicit permissions, with no arbitrary scripts in tag releases. CI has `contents: read`;
  release has `contents: write` only for publishing.

## 6. Review checklist

- Behavior meets the goal and covers errors, cancellation, timeouts, concurrency and resource closing;
  public contracts, v1 config reading and security boundaries are preserved; no credentials, real
  hostnames/IPs/accounts, log leaks or unredacted output; tests are real, stable and reproducible, with
  skip/fake results not recorded as acceptance.
- **Tunnel/forward:** verify the hard contracts in [DEVELOP.md](DEVELOP.md) §5–6. Build identity
  (`Version`+`Revision`), RPC protocol 3 and required capabilities are checked before any token; helper
  announces before receiving the private token; session/refresh credentials travel only via the inherited
  stdin private pipe or owner-only local control endpoint, stay in memory and never appear in
  files/argv/environment/status/logs/errors; the owner never reads config/keyring/Web auth cache. Check
  401/explicit auth 403 bounded in-memory renewal and one REST retry; failure leaves only an internal
  pending-refresh diagnostic (not in status) and keeps owner/listeners/mappings. `RenewSession` hot-swaps
  a same-build owner over the owner-only endpoint without recreating the owner, losing mappings or
  replaying started work; Open-based commands retry the pre-start rebuild/Open once; `forward up`/`tunnel
  up` proactively handle a pending diagnostic; `ssh-pipe` never reads stdin; `status`/`down` never login
  or refresh. The daemon checks its own compiled build; `RevalidateAsset` runs only on link
  establish/rebuild (account in `permed_accounts`, protocol in `permed_protocols`; revocation →
  `ErrIdentityChanged`, not auth expiry); a healthy link serves every operation and new forward
  connection with zero asset API/token, including concurrency; concurrent rebuilds share one attempt
  including failure; no per-connection revalidation; no replay. Local control is owner-only (Unix socket;
  Windows current-user ACL named pipe + peer SID; no local TCP); helper binds loopback only, forwards
  only the fixed terminal env allowlist and never resolves `sftp-server` through `PATH`/shell; Windows
  readiness passes only a random non-secret pipe name via environment and validates parent/child PIDs;
  status contains no token/cookie and no `auth` field; `state` is `ready`/`degraded`/`shutting_down` with
  legacy `auth_expired` shown as `degraded`; pending opens block idle and failed setup does not reset it;
  pending refresh keeps forward listeners/mappings; process groups and endpoints are cleaned on
  cancel/down/helper death. Forward-specific: mapping bind/rollback, persistent vs foreground lifetime,
  independent TCP half-close via helper RPC `tcp` + explicit EOF frames (KoKo channel EOF cannot express
  it), helper protocol 3, mapping counts, explicit non-loopback warning.
- **`stat`:** window/exit codes, upper bound captured before login, incomplete pagination returned as
  error rather than 0, fixed window with complete query proof, whitelist redaction and unknown status
  retention, control-character replacement in human labels.
- **Data-plane benchmark:** for any change in the §3 mandatory trigger scope, verify the committed
  report and script satisfy §3: every required formal phase uses at least 3 rounds, any single-round
  measurement is explicitly labelled reference-only and is not counted as a completed formal phase, raw
  artifacts stay local and gitignored, NOT RUN items are honest, and no old report, unit test or fake
  data is cited as latency/throughput proof.
- **Redaction audit:** PR diff, body, code, scripts, reports, examples and commit messages contain no
  real test/asset accounts, passwords, OTP secrets, Bearer/cookie/token values, private keys, real
  hostnames/private IPs, SSH usernames, key paths or real config fragments. Benchmark scripts have no
  personal defaults (inputs come from CLI args/env/local config at runtime). `results/`, `.work/`, raw
  logs and similar artifacts are gitignored and absent from the PR. A mistaken commit is removed from the
  branch working tree and history before merge (force-push that unmerged branch if needed; never
  force-push `main` or a published tag); a real credential leak is a security incident requiring
  rotation and impact assessment.
- CI checks pass; new workflows have least privilege.

## 7. Version and release process

Versions are `vMAJOR.MINOR.PATCH`, optionally `vX.Y.Z-rc.N`. Formal releases use annotated tags on
commits reachable from `main`:

```bash
git tag -a v1.2.4 -m "v1.2.4"
git push origin main
git push origin v1.2.4
```

**Do not tag, push or release without explicit maintainer authorization.** The release workflow
([.github/workflows/release.yml](.github/workflows/release.yml)) validates tag format, annotated type and
`main` reachability, runs ordinary unit tests, then GoReleaser **v2.20.7** builds four Linux/macOS tar.gz
archives (`jms-cli_<version>_<os>_<arch>`), one Windows amd64 zip and `checksums.txt`, and creates a
**draft** GitHub Release. Windows arm64 is not in the matrix. Nothing is published to PyPI, npm, Homebrew, Scoop or
WinGet. Published tags are never moved or reused; defects get a new patch release with an explanation.
`v0.1.0`/`v0.2.0` are permanent Python-history tags. Release history and verification status live in
[docs/releases.md](docs/releases.md).

For a stable tag, the protected `release` environment must provide the
`JMS_RELEASE_SIGNING_KEY` secret: a PKCS#8 PEM ECDSA P-384 private key whose public key is already in
the trust store and the two installer scripts. A second, `JMS_RELEASE_SIGNING_KEY_PREVIOUS`, is used
only while rotating keys. Secrets are used in the release job, never written to the repository, logs,
release assets or build output. The signer reads the actual GoReleaser archives, records archive and
executable SHA-256 values in a versioned manifest, signs its exact bytes with SHA-384, verifies the
result against the pinned keys, uploads the signatures and manifest to the draft, and only then
publishes it. If signing is unavailable the release stays a draft and is not visible as latest.
Prereleases receive no update manifest and are never consumed by `jms update`. `checksums.txt` remains
for old installers but is not an update trust anchor.

Key rotation is a release, not an online operation. Add the new public key to the Go trust store and
both installers, configure it as the additional signing key, and publish a release signed by the old
and new keys. A client from that overlap release trusts both; a later release can drop the old signature.
Clients older than the overlap cannot be revoked online. If the only trusted private key is lost or
compromised, recovering old installations requires a trusted reinstall. Treat changing the pinned keys,
the manifest grammar, the URL/signature contract or installer verification as a security review, and
keep the Go, POSIX-shell and PowerShell trust copies synchronized.

Pre-release checklist: (1) `main` synced/clean, `gofmt`/vet/unit/race and CI green; (2) real-environment
changes recorded in checklists with unexecuted items still NOT RUN/BLOCKED; (3) `goreleaser check` and
`goreleaser release --snapshot --clean --skip=publish` validate archives and version injection locally
(never publishes); (4) update [README.md](README.md)/`README_zh.md`, the affected English + `_zh` docs,
`DEVELOP.md`/`DEVELOP_zh.md`, `AGENTS.md`, [docs/releases.md](docs/releases.md)/`docs/releases_zh.md`,
compatibility/limitations and acceptance records; for tunnel/forward/stat releases confirm artifacts
carry a verifiable `Version`+`Revision` and review
[TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md) live results and NOT RUN limits; (5) with
authorization create/push the annotated tag, monitor the Release workflow, verify all five archives,
`checksums.txt`, archive contents (`jms`/`jms.exe`, `LICENSE`, `README.md`), `jms --version` and build
identity.
For releases that include update metadata, also verify the manifest and every attached signature
against the public trust store, use the new installer on a real host, and exercise a signed N-1 to N
update on each platform; a local fixture is regression, not real-system acceptance.

## 8. Security and credentials

- Never write real passwords, OTP secrets, cookies, Bearer tokens, config files or private keys into the
  repository, issues, PRs, logs, CI variables or release artifacts. Tests receive authorized credentials
  only via environment variables or temp config; real output is redacted. If such content reaches a
  commit, follow §6: remove it from the unmerged branch history before merge (force-push that branch if
  needed; never force-push `main` or a published tag), rotate the exposed credential and assess impact.
- Real keyring operations happen only with real HOME, a unique test service/alias and exact recorded IDs.
  **Never access the real system keyring with a temporary HOME**; never batch-delete or enumerate keyring
  entries. CI/headless environments skip before touching the keyring; fake keyrings test error branches
  only.
- Report security problems privately via the repository's GitHub Security Advisories with minimal,
  redacted reproduction; do not open a public issue for a vulnerability.
- Least privilege for dependencies, workflows and release credentials. Do not commit `bin/`, `dist/`,
  `config.yaml`, `.env`, coverage output or any real credentials.
- Tunnel rules: the authenticated API session and in-memory refresh credentials (username/password/OTP
  secret) go only over the inherited stdin private pipe to the local owner (memory only; never
  disk/argv/env/status/logs). The owner may use them for bounded API bearer renewal but does not read
  config/keyring/Web cache or persist anything. After renewal failure a fresh CLI `Login` is handed over
  only via the owner-only local control endpoint's `RenewSession`, without recreating the owner, losing
  forward mappings or replaying started work. The helper's private token never appears in
  status/logs/errors; local control uses no TCP; the helper binds loopback only. The daemon checks its
  own compiled `Version`+`Revision` against the requested build/RPC protocol; live permission checks run
  only on link establish/rebuild, and revocation is `ErrIdentityChanged`, not auth expiry. Healthy-link
  reuse and forward data connections never call the API or create tokens; 401/explicit auth 403 use
  bounded renewal/CLI refresh; `status`/`down` never refresh.
- Real tunnel acceptance uses the authorized config without copying credentials or host identity into
  records. Temporary helper paths and asset PATH installs are test artifacts: confirm absence before
  running and clean up afterwards. Never upload helpers automatically or modify server config.

## 9. License and documentation maintenance

- Root [LICENSE](LICENSE) is MITNC-1.0 (SPDX: `LicenseRef-MITNC-1.0`). Source distributions and release
  archives must retain it; never delete, replace or weaken its terms. Unless explicitly stated otherwise,
  contributions are under the same MITNC-1.0 terms; the project uses no CLA. New third-party dependencies
  require license/redistribution review and accurate documentation.
- Maintainers keep `main` green, respond to security reports, update supported Go versions and
  toolchains, and after each release verify README/release status and acceptance records.
- **Documentation language policy:** primary documentation is English. Human-facing guides have Chinese
  translations suffixed `_zh`: `README.md`/`README_zh.md`, `docs/usage.md`/`docs/usage_zh.md`,
  `docs/library.md`/`docs/library_zh.md`, `docs/tunnel.md`/`docs/tunnel_zh.md`,
  `docs/releases.md`/`docs/releases_zh.md`, `DEVELOP.md`/`DEVELOP_zh.md`,
  `CONTRIBUTING.md`/`CONTRIBUTING_zh.md`. `AGENTS.md`, `skills/jms/*`, `e2e/README.md`,
  `testdata/acceptance/*` checklists, `benchmarks/tunnel-forward/*` reports/scripts and `docs/history.md`
  are English-only. Source comments and error text are English; all commits, PRs and release
  communications are English. When behavior changes, update the English main and its `_zh` translation
  together. The old `docs/go-tunnel.md`, `docs/go-p0.md`, `docs/go-p1.md` and
  `docs/issue-10-tunnel-rsync-backpressure.md` were removed; old history was condensed into
  [docs/history.md](docs/history.md), and tunnel/`serve`/`forward`/`stat` design now lives in
  [docs/tunnel.md](docs/tunnel.md). Do not link to removed paths; update stale references you touch.
- Document responsibilities: [README.md](README.md) is the concise landing page;
  [docs/usage.md](docs/usage.md) is the user guide and full CLI reference;
  [docs/library.md](docs/library.md) is the Go library guide; [docs/tunnel.md](docs/tunnel.md) owns
  tunnel/`serve`/`forward`/`stat` design; [DEVELOP.md](DEVELOP.md) owns architecture/implementation;
  [CONTRIBUTING.md](CONTRIBUTING.md) owns workflow/review/release; [docs/history.md](docs/history.md)
  holds condensed engineering history; [docs/releases.md](docs/releases.md) holds release history/status.
