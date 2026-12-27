# P2 MCP acceptance checklist

Independent acceptance for the Go rewrite P2 MCP surface: the real CLI process
`jms mcp --config <temp v1 config from env>` speaking MCP over stdio, driven
by the official MCP Go SDK client, with all seven tools executed against the
authorized real JumpServer.

Related records: `e2e/README.md` (harness commands/gates), `CHECKLIST.md` (P0),
`P1_CHECKLIST.md` (P1 terminal/backend + transfer). This file is the P2 record
for real stdio MCP acceptance and a placeholder section for release/version
checks.

## Purpose and evidence rules

- **Acceptance must use REAL resources**: the real `jms mcp` CLI child process
  over stdio (official MCP Go SDK client) and the real authorized JumpServer
  via `JMS_TEST_*`. No fake MCP server, in-memory transport, or fake tool
  result is acceptance evidence.
- In-memory/fake protocol tests in `internal/mcp` (and local e2e fake tests)
  are **regression only**. They are never copied into the P2 results table.
- A **SKIP** is BLOCKED, never PASS. A clean failure from the real process is
  recorded (redacted) as FAIL/BLOCKED; it is never converted into a fake pass.
- The verifier did **not** run live MCP or keychain tests for this task. The
  lead/owner runs the command below with transient `JMS_TEST_*` and updates the
  results table; no live pass is claimed in this preparation record.

## Environment and gates

| Variable | Required for P2 live MCP | Meaning |
| --- | --- | --- |
| `JMS_E2E` | yes (`1`) | Enables the e2e package (`TestMain` gate). Without it `CI=1 go test ./e2e` is inert. |
| `JMS_TEST_HOST` | yes | Real JumpServer URL/hostname. |
| `JMS_TEST_USERNAME` | yes | Real login username. |
| `JMS_TEST_PASSWORD` | yes | Real login password (never printed/forwarded to child env). |
| `JMS_TEST_OTP` | yes | Base32 TOTP secret for the temp config; MCP tools authenticate with configured OTP automatically (no stdin prompts). |
| `JMS_TEST_ASSET` | yes | Existing POSIX asset (`home_server`) that supports SSH exec and SFTP (protocol `ssh` / connect_method `web_sftp`). |

`TestLiveMCP` uses the shared P1 live gate (`requireLiveP1`): it skips with
variable **names only** before starting the MCP child or touching the network
when any of the above is missing. No keyring is used; no new env var is needed.

## Isolation, cleanup and safety

- The MCP child is started as `jms mcp --config <temp v1 config>` with a temp
  `HOME`/`XDG_*` environment (`newTestEnv`); it never reads the installed CLI
  config or the user's real config/keychain. `JMS_TEST_*` is never forwarded to
  the child; credentials come only from the temp config file (0600).
- The child's stdout is consumed exclusively as MCP protocol by the official
  SDK `CommandTransport`; any stdout pollution causes client/protocol errors
  and the test fails. The child's stderr is captured and scanned for secrets
  and credential-like patterns (`Bearer `, `jms_sessionid=`, `enc:v1:`).
- Every tool result text is scanned for the configured password, OTP secret,
  TOTP codes and credential patterns; failure output is redacted.
- Remote artifacts use the same unique generated top-level names as P1 transfer
  tests: `jms-p1-xfer-mcp-<kind>-<randomhex>` / `jms-p1-xfer-mcp-relay-*` in
  the asset HOME (relative, no leading slash). Names are strictly validated
  (`jms-p1-xfer-` prefix, `[a-z0-9-]` only, no slash/`..`). `t.Cleanup` removes
  ONLY those exact generated paths via the real CLI SSH exec channel
  (`rm -f -- '<file>'`), with no wildcards, scans or pre-existing targets.
  Cleanup runs even after failures and reports failures; if the network dies
  before cleanup only those exact generated names can remain (manual removal
  uses that exact name only).
- The MCP child is closed through the SDK transport (`TerminateDuration` 5s;
  bounded close wait 15s) and killed if it does not exit, so the test cannot
  hang. `t.Cleanup` remains a fallback for early failures.
- The temp config bytes and 0600 mode are checked unchanged after all tool
  calls (MCP tools are read-only for config).

## Commands

```bash
export PATH=/tmp/jms-go-toolchain/go/bin:$PATH GOTOOLCHAIN=local

# 0. Offline harness checks (no live, no keyring, no network):
go vet ./e2e
CI=1 go test ./e2e

# 0b. Optional local-only checks (regression, NOT acceptance evidence):
go test ./internal/mcp
go build -o /tmp/jms-p2 ./cmd/jms && /tmp/jms-p2 mcp --help
/tmp/jms-p2 --version          # current: "jms version dev"

# 1. P2 live stdio MCP acceptance (REAL process + REAL JumpServer; lead only):
JMS_E2E=1 \
JMS_TEST_HOST='https://jump.example.com' \
JMS_TEST_USERNAME='alice' \
JMS_TEST_PASSWORD='...' \
JMS_TEST_OTP='...' \
JMS_TEST_ASSET='home_server' \
go test ./e2e -run '^TestLiveMCP$' -v -count=1
```

Running with only some `JMS_TEST_*` variables (e.g. dummy host/user/password/
asset but no OTP) must skip at the missing-`OTP` gate before the MCP child is
started; verified offline with a dummy env.

## What TestLiveMCP does and expected evidence

`TestLiveMCP` starts one real `jms mcp --config <temp>` child, connects with
`mcp.NewClient` + `mcp.CommandTransport`, and runs these subtests:

| ID | Subtest / operation | Expected pass evidence | Skip / blocked conditions |
| --- | --- | --- | --- |
| P2-M1 | `initialize_and_tools`: initialize + `tools/list` | Server info name `jms`, non-empty version; exactly the 7 tools `jms_config_list`, `jms_ls`, `jms_resolve_asset`, `jms_exec`, `jms_sftp_upload`, `jms_sftp_download`, `jms_sftp_relay`; required args exactly `{asset}`, `{asset,command}`, `{src,asset,dst}`, `{asset,src,dst}`, `{src_spec,dst_spec}` (none for config_list/ls); optional args present (`config_path`; `server`/`keyword`/`timeout` where applicable); no resources/prompts exposed. | Missing `JMS_E2E`/`JMS_TEST_*` (incl. OTP/asset) → SKIP before child start. `jms mcp` missing → clean FAIL/blocker with redacted help (not skip). |
| P2-M2 | `jms_config_list` (no args; server `--config` default) | Text is not `ERROR:`; contains the temp alias `live`, host, username; default `*` on the alias line; metadata only (temp config plaintext, no keyring). | same |
| P2-M3 | `jms_ls` (no keyword; and optional keyword=`JMS_TEST_ASSET`) | No-keyword output non-empty and not `ERROR:`; keyword output contains the configured asset name; no secret patterns. | same |
| P2-M4 | `jms_resolve_asset` (`asset=JMS_TEST_ASSET`) | Text contains `name:`, `address:`, `account:`, `protocol:` with non-empty values; `name` equals the configured asset; not `ERROR:`. | same |
| P2-M5 | `jms_exec` (harmless split `printf` marker + `sleep 0.3`, timeout 25s) | Not `ERROR:`; result text contains the unique marker; no secret patterns. Uses AUTO backend (SSH preferred, WS fallback). | same |
| P2-M6 | `jms_exec` with `timeout: 0` (clean error path) | Result text starts with `ERROR:` (invalid timeout) without protocol/process crash; a subsequent `jms_config_list` still succeeds (server stays healthy). This error path is validated before login/network. | same |
| P2-M7 | `jms_sftp_upload` + `jms_sftp_download` roundtrip | Random 8 KiB local file uploaded to unique `jms-p1-xfer-mcp-file-*` remote path; upload text exactly `OK: uploaded <src> -> <asset>:<dst>`; download text exactly `OK: downloaded <asset>:<src> -> <dst>`; downloaded bytes equal uploaded; default md5 verification (MCP transfer defaults); exact remote file cleaned. | same; a real SFTP/verification failure is a clean FAIL (no fake). |
| P2-M8 | `jms_sftp_relay` same-asset | Upload via MCP to `jms-p1-xfer-mcp-relay-src-*`; relay `home_server@live:<src>` → `home_server@live:<dst>` via MCP (result exactly `OK: relayed <src_spec> -> <dst_spec>`); download destination via MCP; bytes equal original; both exact generated remote files cleaned. | same; cross-server relay is out of scope (one authorized server/asset). |
| P2-M9 | Cross-cutting secret/config/cleanup checks | No configured password/OTP/TOTP code/Bearer/cookie/`enc:v1:` in any tool result or captured child stderr; temp config byte-identical and 0600; MCP session closes cleanly within bounds; remote cleanup of all generated exact paths succeeds. | Asserted within `TestLiveMCP` and cleanup; cleanup failures reported. |

### Notes / assumptions to confirm live

- **MCP transfer chroot:** MCP `jms_sftp_upload`/`download`/`relay` call
  `transfer.Options{}` (engine default chroot `/`, no path translation), unlike
  the CLI `jms sftp` default `--chroot ./`. Tests use relative remote paths in
  the asset HOME; the real run must confirm SFTP and md5/verify path behavior
  matches (lead's earlier probe confirmed relative HOME SFTP with CLI `./`).
  If md5 verification or transfer fails due to chroot path translation, record
  the exact redacted error as a P2 blocker/mismatch — do not fake or silently
  disable verification.
- **MCP relay vs CLI relay:** MCP `jms_sftp_relay` calls `transfer.Relay`
  directly with two freshly resolved/authenticated endpoints. CLI `jms sftp`
  relay wiring is now complete and the lead's real same-asset CLI relay run
  passed (see `P1_CHECKLIST.md`); MCP relay is expected to work on the same
  asset. If MCP relay returns `ERROR:`, record it exactly; do not substitute a
  local two-step copy as relay evidence.
- **MCP exec backend:** `jms_exec` uses the AUTO registry backend (SSH first,
  WS fallback); the marker command includes a 0.3s sleep because KoKo fast-exit
  output is best-effort (P0-L1). The marker is split with `printf %s` so shell
  echo cannot match it.
- **Stateless tools:** each tool call opens a fresh config/login/session; the
  test reuses one MCP process across calls, which also proves a tool-level
  `ERROR:` (timeout 0) does not kill the server.
- **No interactive prompts:** MCP tools pass no MFA provider; the configured
  OTP secret is required (`JMS_TEST_OTP`). Without it, login would report MFA
  required as `ERROR:` text; the live gate skips before that.

## P2 results table (lead updates after real run)

Status values: **PASS** (real run, criteria met), **FAIL** (real run, criteria
not met; include exact redacted error), **BLOCKED** (prereq/CLI/mismatch
blocked; record exact redacted output), **NOT RUN** (pending). Never copy
in-memory/fake test results here.

| ID | Item | Status | Redacted evidence / notes |
| --- | --- | --- | --- |
| P2-0 | Offline checks (`go vet ./e2e`, `CI=1 go test ./e2e`, no-credential e2e, dummy-OTP skip gate) | **PASS (verifier, offline only)** | `go vet ./e2e` clean; `CI=1 go test ./e2e` inert `ok` 0.377s; full no-credential `JMS_E2E=1 go test ./e2e -v -count=1` → 54 PASS, 13 SKIP, 0 FAIL, 3.729s; dummy env without OTP: `TestLiveMCP` SKIP `missing JMS_TEST_OTP` before child start. `go build ./cmd/jms` ok; `jms mcp --help` ok; `go test ./internal/mcp` ok; `jms --version` → `jms version dev`. |
| P2-M1 | Initialize + exactly 7 tools/schemas/no resources/prompts | **PASS (lead real run, 2026-12-27)** | Real stdio child initialized; serverInfo name `jms` with non-empty version; exactly the 7 tools with expected required/optional args; no resources/prompts; protocol consumed cleanly over stdout. |
| P2-M2 | `jms_config_list` metadata/default star | **PASS** | Temp alias/host/username returned with default marker; no ERROR/secret patterns. |
| P2-M3 | `jms_ls` list + keyword | **PASS** | No-keyword and asset keyword listing both succeeded (subtest ~1.20s); configured asset present. |
| P2-M4 | `jms_resolve_asset` fields | **PASS** | Returned name/address/account/protocol; name equals configured asset (~0.59s). |
| P2-M5 | `jms_exec` marker | **PASS** | Real auto-backend exec returned the unique marker with no ERROR (~1.24s). |
| P2-M6 | `jms_exec` timeout=0 ERROR text + server healthy | **PASS** | Clean `ERROR:` text without process/protocol failure; following `jms_config_list` succeeded. |
| P2-M7 | MCP SFTP upload/download roundtrip | **PASS** | Real MCP upload then download of 8 KiB random bytes matched; exact `OK:` texts; default md5 verification; exact remote cleanup (~4.82s). Relative-HOME paths work with MCP default chroot. |
| P2-M8 | MCP same-asset SFTP relay | **PASS** | Upload via MCP, relay via MCP same asset (src→dst), download via MCP; bytes matched; exact `OK: relayed ...`; both remote files cleaned (~8.81s). Cross-server relay still untested (one authorized asset). |
| P2-M9 | Secrets/config/cleanup cross-cutting | **PASS (asserted in run)** | Harness scanned all tool outputs and captured child stderr; temp config unchanged/0600; remote cleanup succeeded; no failures reported. `TestLiveMCP` total ~16.85s. |
| P2-R | Release/version checks | **PASS (Go v1.0.0 released, 2026-12-27)** | Offline release validation plus the published v1.0.0 GitHub Release; see evidence below and the final release record. |

### Release/version evidence (offline; not part of live MCP acceptance)

| ID | Check | Expected | Status |
| --- | --- | --- | --- |
| P2-R1 | `jms --version` output format | Prints `jms version <value>` (source default `dev`), exit 0, no server/keyring | **PASS** — source build prints `jms version dev`; the published `v1.0.0` darwin_arm64 binary prints `jms version 1.0.0`; no config/keyring access. |
| P2-R2 | Version injection | `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=x.y.z"` reflected in `jms --version` and MCP serverInfo version | **PASS for CLI injection** — GoReleaser snapshot and manual `Version=v9.9.9` both reflected by `--version`; the published v1.0.0 archives embed module version `v1.0.0` and VCS revision `0f098d1`, and the native binary prints `jms version 1.0.0`. MCP uses the same `buildVersion()` path; its version was asserted non-empty in live MCP tests, but the published binary's MCP serverInfo was not separately live-captured. |
| P2-R3 | `jms --help` / `jms mcp --help` | Help lists `mcp`, `--version`, MCP stdin/stdout + `JMS_CONFIG`; `--help` does not start the server | **PASS** — offline CLI smoke and cmd tests; snapshot and published v1.0.0 binary help exits 0. |
| P2-R4 | `jms mcp` only honors `JMS_CONFIG` | Other commands ignore `JMS_CONFIG`; mcp precedence `--config` > `JMS_CONFIG` > default | **PASS** — covered by internal/cli tests and offline binary smoke (temp env/config); not required for live MCP acceptance. |

## Implementation inspection / mismatch log

- **2026-12-27 (P2 MCP harness prep):**
  - `internal/mcp` committed with `NewServer`/`Serve`/`Run`/`ServeIO`; seven
    tools registered with explicit JSON schemas; results are text content;
    tool failures are `ERROR: ...` text (not protocol errors); `jms_sftp_relay`
    calls `transfer.Relay` directly; transfer tools pass `transfer.Options{}`
    (engine default chroot `/`).
  - `internal/cli/mcp.go` committed: `jms mcp`, no positional args, hidden
    `--config`; mcp-only precedence explicit `--config` > `JMS_CONFIG` >
    platform default; `--help` does not start the server; `--version` prints
    `jms version dev`; `mcp --help` matches the expected contract. `go build
    ./cmd/jms` succeeds and `go test ./internal/mcp` passes.
  - No live MCP protocol run by verifier; `TestLiveMCP` skips missing
    `JMS_TEST_*`/OTP before starting the child. Offline evidence recorded in
    P2-0.
  - **Known caveat to confirm live:** MCP transfer default chroot `/` vs CLI
    sftp `./` for relative HOME paths (see notes above). CLI `jms sftp` relay
    wiring is complete (lead's real same-asset relay passed in P1), and MCP
    relay uses `transfer.Relay` directly; record the actual MCP relay result.
- Re-inspect this section if CLI/MCP changes before the live run. The verifier
  does not edit production code.

## Results / blockers record

Append one dated block per real P2 MCP run. Never paste credentials or full
unredacted output. Include command with env values elided, tool names/count,
exit codes, and any `ERROR:` texts (redacted).

- **2026-12-27 — P2 MCP harness prepared (verifier, offline only):**
  `e2e/live_mcp_test.go` (`TestLiveMCP` + subtests) and this checklist added.
  `go vet ./e2e` clean; `CI=1 go test ./e2e` inert; full no-credential e2e
  54 PASS, 13 SKIP, 0 FAIL; dummy-env MCP test skipped at `missing
  JMS_TEST_OTP` before MCP child start. No live/keyring tests run; all MCP
  live items **NOT RUN**. No live pass is claimed.
- **2026-12-27 — lead real MCP acceptance run:** built `bin/jms` and ran
  `JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... JMS_TEST_OTP=... JMS_TEST_ASSET=home_server go test ./e2e -run '^TestLiveMCP$' -v -count=1`
  — **PASS** in ~17.5s (test 16.85s): initialize/tools, config list, ls,
  resolve, exec, invalid timeout handling, MCP SFTP upload/download and MCP
  same-asset relay all passed; no secret or protocol failures; no keyring
  touched. Subtest durations: ls 1.20s, resolve 0.59s, exec 1.24s, SFTP
  roundtrip 4.82s, relay 8.81s. This confirms MCP's default-chroot transfer
  behavior for relative HOME paths. Release/version checks remain under
  P2-R.
- **2026-12-27 — release/version validation (release owner, offline; no
  tag/push/publish):** GoReleaser v2.20.7 `check` passed; snapshot
  `release --snapshot --clean --skip=publish` built four
  linux/darwin × amd64/arm64 tar.gz archives plus `checksums.txt` (all four
  SHA256 checks OK) containing `jms`, `LICENSE`, `README.md`. Snapshot binary
  reports `jms version 0.2.1-next`; manual ldflags injection reports
  `v9.9.9`. `CI=1 go test ./...` and `CI=1 go test -race ./...` pass, `go vet`
  and gofmt checks clean; README library examples compile against the root
  module. No Go tag has been created and nothing was published to GitHub
  Releases/PyPI. Final cutover cleanup/documentation is recorded in the lead's
  finalization step.
- **2026-12-27 — post-cutover final validation (lead, macOS; no Docker):**
  installed Go 1.27.5 with Homebrew (`/opt/homebrew/bin/go`) and re-ran the
  authorized real-server suite from the macOS client against the JumpServer
  deployed on `home_server`:
  `CI=1 JMS_E2E=1 go test ./e2e -run '^TestLive(LS|MFAWithOTP|ConfigAddInteractiveAES|ExecSSH|ExecWS|LoginSSH|LoginWS|SFTPDirectRoundTrip|SFTPRecursiveSkipHidden|SFTPRelay|SSHPipeRsyncUpload|MCP)$' -v -count=1`.
  **12 tests PASS, 0 FAIL, 0 SKIP** in 61.125s: asset list/search, MFA/TOTP,
  AES interactive config add, SSH exec (stdout/stderr/exit code/timeout/unknown
  asset), SSH and WS interactive PTY (clean exit and Ctrl+]), WS exec,
  direct/recursive/relay SFTP, rsync upload, and real stdio MCP. Remote names
  were unique `jms-p1-xfer-*` paths cleaned by the harness. The real keyring
  test `TestLiveConfigAddInteractiveKeyring` was deliberately excluded; no
  real keyring was touched. With the installed Go, `gofmt` and `go vet` are
  clean, and `CI=1 go test ./...` and `CI=1 go test -race ./...` both pass.
  On the SSH host `home_server` (the Linux machine hosting JumpServer), Go
  1.27.5 amd64 was installed from the official tarball after SHA256
  verification at `/usr/local/go` with `/usr/local/bin/go` and `gofmt`
  symlinks; `ssh home_server 'go version'` reports `go1.27.5 linux/amd64`.
  Only the Go toolchain was installed there; no CLI source was deployed and no
  JumpServer service was modified.
- **2026-12-27 — first Go release completed (lead, user-authorized v1.0.0):**
  created annotated tag `v1.0.0` on `main` commit `0f098d1`, pushed `main`
  and the tag to `origin`, and verified GitHub Release
  [v1.0.0](https://github.com/GCS-ZHN/jms-cli/releases/tag/v1.0.0). The Release
  workflow run `52110298331` completed successfully. Downloaded all four
  archives and `checksums.txt` from the published release: all SHA256 checks
  passed and every GitHub asset digest matched the local download. Each archive
  contains `jms`, `LICENSE`, and `README.md`. The archive `LICENSE` matches the
  repository's MITNC-1.0 file (SHA256 `4361adea…b45e66`). The published
  darwin_arm64 binary prints `jms version 1.0.0`, and `--help`/`mcp --help`
  exit 0; all binaries embed Go 1.27.5, module version `v1.0.0`, and VCS
  revision `0f098d1`. Linux binaries were inspected but not executed on this
  macOS host. The original CI run's Ubuntu job passed; its `macos-latest`
  job was cancelled by GitHub's hosted-runner infrastructure after repeated
  arm64 runner acquisition errors ("not acquired by Runner ... capacity
  constraints"), not by a code/test failure. The follow-up CI commit switches
  the macOS job to `macos-15-intel`. No real keyring was touched during this
  release verification.
