# P0/P1/P2 black-box acceptance harness (`e2e/`)

Independent verification for the Go rewrite CLI (P0 commands, P1 terminal/
backend + transfer: `exec -b ws`, `login -b ssh|ws`, `sftp`, `ssh-pipe`, and
P2 stdio MCP: `jms mcp`). The harness builds and
invokes the **real CLI binary** as an external process; it never imports
production packages and never reads the user's installed `jumpserver` CLI
config, secret files, or production keychain entries.

Acceptance evidence must come from **real resources with isolation** (a real
JumpServer and, when available, the real OS keyring). The local fake backends
are regression/protocol checks, **not acceptance evidence**. Environment-
dependent tests skip cleanly when their prerequisites are absent (missing
credentials, CI/CD without a keyring, no desktop session) — a skip is a
blocked item, never a pass.

| Kind | Tests | What it proves | What it does NOT prove |
| --- | --- | --- | --- |
| **Local fake (regression/protocol only, NOT acceptance evidence)** | `TestFake*` | The CLI binary implements the documented P0 contract against a local fake JumpServer + fake KoKo SSH server: commands/flags, dual auth, MFA/TOTP, asset selection, token request, SSH exec channel, stdout/stderr, exit codes, config v1 read/v2 write, AES round-trip, 0600, secret hygiene, safe failures. | Real JumpServer/KoKo behavior, network paths, real OS keyring, real server latency/timeouts. |
| **Live server (real acceptance, conditional)** | `TestLive*` | P0 works against the real JumpServer named by `JMS_TEST_*` when those env vars are supplied. | Anything if `JMS_TEST_*` is absent: those tests **SKIP**; a skip is a blocked item, not a pass. |
| **P1 terminal/backend live (real acceptance, conditional)** | `TestLiveExecWS`, `TestLiveLoginSSH`, `TestLiveLoginWS` | Real `exec -b ws` against the real JumpServer/KoKo WS terminal, and real interactive `login -b ssh`/`-b ws` under a real local PTY (shell marker, clean exit, Ctrl+] exit, bounded timeouts). | Anything when `JMS_E2E=1` + `JMS_TEST_*` (including OTP and asset) are absent: these **SKIP**. No fake WS backend exists; local fake tests are regression only. |
| **P1 transfer live (real acceptance, conditional)** | `TestLiveSFTPDirectRoundTrip`, `TestLiveSFTPRecursiveSkipHidden`, `TestLiveSFTPRelay`, `TestLiveSSHPipeRsyncUpload` | Real SFTP upload/download with md5, recursive `--skip-hidden`, same-asset relay (when CLI supports it), and real local rsync upload via `jms ssh-pipe`. Remote cleanup only exact generated `jms-p1-xfer-*` paths. | Anything when `JMS_E2E=1` + `JMS_TEST_*` (including OTP and asset) are absent, or when local rsync/`ssh-pipe`/CLI relay is unavailable (clean skip = BLOCKED). Cross-server relay and rsync download are out of scope. |
| **P2 MCP live (real acceptance, conditional)** | `TestLiveMCP` | Real `jms mcp --config <temp>` child over stdio driven by the official MCP Go SDK client: initialize, exactly 7 tools/schemas, no resources/prompts, and real calls to config list, ls, resolve asset, exec, SFTP upload/download and same-asset relay. | Anything when `JMS_E2E=1` + `JMS_TEST_*` (including OTP and asset) are absent: skips before starting the child/network. In-memory MCP tests are regression only. |
| **Real OS keyring (real integration, conditional)** | `internal/config TestSystemKeyringIntegration`; `TestLiveConfigAddInteractiveKeyring` | Real OS keyring Store workflow (unique test service) and real CLI keychain flow (real HOME, temp config, unique alias). | Anything when running under CI/CD or without a usable desktop keyring: these **SKIP** before touching the keychain. |

The fake accepts only the documented protocol and records protocol deviations
as failures. It is deliberately strict, so a fake-test failure is either a CLI
regression or a contract/implementation mismatch to resolve with the lead.

## Tunnel, `serve` and `stat` (not covered by this harness)

The harness above covers P0/P1/P2 only. It contains **no** `TestLiveTunnel*`
or `TestLiveStat*` tests and no fake tunnel/stat scenarios. Do not add fake
results to acceptance records.

Real tunnel/`serve`/`stat` acceptance is recorded separately in
[`testdata/acceptance/TUNNEL_CHECKLIST.md`](../testdata/acceptance/TUNNEL_CHECKLIST.md);
implementation details and the limits of the local tests are in
[`docs/go-tunnel.md`](../docs/go-tunnel.md). Those real runs used the user's
authorized installed configuration and a matching Linux helper on the asset
(macOS arm64 local CLI), plus a real local PTY and rsync; they were run by the
lead, not by this harness and not by the docs author. Earlier runs were on
`27f72d4`; the final real reverification was on clean commit `fb69299`
(TUN-12, including live permission-list revalidation for a reused `exec`).
The final reviewed tree is `93a46dc`, which adds only the helper ready-ordering
fix (stress/race tested; no live rerun needed). Cross-server tunnel relay,
Linux local CLI, live auth-expiry
transitions, live revoked-permission rejection, natural 30-minute idle
expiry, and `down --all` with live Python owners remain NOT RUN (see the
checklist).

Package-level tunnel/stat tests are offline regression only (not acceptance
evidence):

```bash
CI=1 go test ./internal/stat ./internal/cli
CI=1 go test ./internal/tunnel/...
```

`internal/tunnel/runtime`'s `ssh_e2e_test.go` binds loopback
`127.0.0.1:2222` for a local fake KoKo and skips if that port is unavailable;
`internal/tunnel/rpc` PTY tests use a real local PTY on Linux/macOS. No new
environment variable is needed or honored by these package tests, and no
`JMS_TEST_*` credential is used. Tunnel security regression also includes
`internal/jumpserver/revalidate_test.go` (live permission-list checks) and
`internal/tunnel/runtime/daemon_identity_test.go` (daemon self-build check).

## Prerequisites

Go is not on PATH in this environment; use the provided toolchain (no
`go.mod`/`go.sum` changes are needed; all imports already exist in the module
graph):

```bash
export PATH=/tmp/jms-go-toolchain/go/bin:$PATH GOTOOLCHAIN=local
```

`node` is only needed to regenerate `testdata/acceptance/*.yaml` fixtures
(`node e2e/make-fixtures.mjs`); the tests read the checked-in fixtures and do
not run Node.

The live `exec` tests require a POSIX/Linux-like asset because they run
`printf`, `exit`, and `sleep` through the remote shell (`sh -c`).

## Running

### 0. Ordinary unit CI is unaffected

```bash
go test ./...
```

`e2e` is gated by `JMS_E2E=1` in `TestMain`: without it, the package's tests
compile (catching harness syntax/type errors) and exit immediately without
building the CLI, touching the network, or reading any config. It prints one
line to stderr:

```
e2e: skipped (set JMS_E2E=1 to run the P0/P1 black-box harness; see e2e/README.md)
```

### 1. Local fake protocol/regression checks (NOT acceptance evidence; no credentials, no network)

```bash
export PATH=/tmp/jms-go-toolchain/go/bin:$PATH GOTOOLCHAIN=local
JMS_E2E=1 go test ./e2e -v
```

`TestMain` builds `./cmd/jms` into a temp dir (override with
`JMS_E2E_BIN=/abs/path/to/jms` to test a prebuilt binary). Every test gets a
fresh temp `HOME`, `XDG_*`, and `--config` path; the user's default config is
never touched. Fake exec tests bind `127.0.0.1:2222` because the P0 SSH backend
hard-codes KoKo port 2222; if that port is busy the exec tests skip with a
clear message instead of giving a false result.

Run only fake tests:

```bash
JMS_E2E=1 go test ./e2e -run '^TestFake' -v
```

### 2. Live-server suite (credentials supplied transiently)

Live tests are strictly driven by these variables — **never** by the installed
CLI's config, secret files, or keychain:

| Variable | Required | Meaning |
| --- | --- | --- |
| `JMS_TEST_HOST` | yes | JumpServer base URL or hostname (e.g. `https://jump.example.com`). Passed to the temp config as `host`. |
| `JMS_TEST_USERNAME` | yes | JumpServer login username. |
| `JMS_TEST_PASSWORD` | yes | JumpServer login password. Only written to the temp config / PTY input; never to CLI argv or child env. |
| `JMS_TEST_OTP` | optional for P0 tests; **required for P1 terminal/backend live tests** | Base32 TOTP **secret** (not a 6-digit code). Required for the live `config add` tests and to exercise MFA; P1 `TestLiveExecWS` / `TestLiveLoginSSH` / `TestLiveLoginWS` skip without it. |
| `JMS_TEST_ASSET` | required for `TestLiveExecSSH`, all P1 live tests, and the live search subtest; optional for plain `TestLiveLS` | Name of an existing, safe POSIX asset that permits an interactive shell for login tests. |

```bash
export PATH=/tmp/jms-go-toolchain/go/bin:$PATH GOTOOLCHAIN=local
# Supply the variables transiently in your shell or a private env file;
# never commit them and avoid `set -x` / shell history.
JMS_E2E=1 \
JMS_TEST_HOST="https://jump.example.com" \
JMS_TEST_USERNAME="alice" \
JMS_TEST_PASSWORD="..." \
JMS_TEST_ASSET="home_server" \
JMS_TEST_OTP="..." \
go test ./e2e -run '^TestLive(LS|MFAWithOTP|ConfigAddInteractiveAES|ExecSSH)$' -v -count=1
```

P1 terminal/backend live acceptance (real server and real local PTY; requires
`JMS_TEST_OTP` and `JMS_TEST_ASSET`; not run by the verifier):

```bash
JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... \
JMS_TEST_OTP=... JMS_TEST_ASSET=home_server \
go test ./e2e -run '^TestLive(ExecWS|LoginSSH|LoginWS)$' -v -count=1
```

There is no fake WebSocket server or fake login terminal in this harness:
`TestLiveExecWS` / `TestLiveLogin*` always exercise the real service and skip
cleanly when P1 prerequisites are missing. See `testdata/acceptance/P1_CHECKLIST.md`.

P1 transfer live acceptance (real SFTP + real local rsync via ssh-pipe;
requires `JMS_TEST_OTP` and `JMS_TEST_ASSET`; the verifier did not run it —
the lead ran it with real credentials and recorded PASS in P1_CHECKLIST):

```bash
JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... \
JMS_TEST_OTP=... JMS_TEST_ASSET=home_server \
go test ./e2e -run '^TestLive(SFTPDirectRoundTrip|SFTPRecursiveSkipHidden|SFTPRelay|SSHPipeRsyncUpload)$' -v -count=1
```

Transfer tests generate unique top-level remote names
`jms-p1-xfer-<kind>-<randomhex>` in the asset HOME and remove only those exact
paths via the CLI SSH exec channel in `t.Cleanup` (`rm -f -- '<file>'` /
`rm -rf -- '<dir>'`). Cross-server relay is blocked (one authorized asset);
rsync download (>4KB half-close limitation) is excluded. Relay CLI wiring is
complete; the lead's real same-asset relay test passed. See P1_CHECKLIST.

P2 live stdio MCP acceptance (real `jms mcp` process + official MCP Go SDK
client; requires `JMS_TEST_OTP` and `JMS_TEST_ASSET`; the verifier did not run
it — the lead ran it with real credentials and recorded PASS in P2_CHECKLIST):

```bash
JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... \
JMS_TEST_OTP=... JMS_TEST_ASSET=home_server \
go test ./e2e -run '^TestLiveMCP$' -v -count=1
```

`TestLiveMCP` asserts exactly the seven MCP tools, their required/optional
schemas and absence of resources/prompts, then calls all seven tools against
the real JumpServer: config list, ls (list + keyword), resolve asset, exec
marker, timeout-0 ERROR text + server-health, SFTP upload/download roundtrip,
and same-asset SFTP relay. Remote files use unique `jms-p1-xfer-mcp-*` names
and exact CLI-exec cleanup. MCP transfer tools use the engine default chroot
`/` (relative HOME paths are used); the lead's real run confirmed the path and
md5 behavior, with all seven tools passing. See `testdata/acceptance/P2_CHECKLIST.md`.

The command above runs the main live suite only. `TestLiveConfigAddInteractiveKeyring`
(real OS keychain, §3b) is deliberately separate and gated — it skips cleanly
when `JMS_TEST_OTP` is missing, under CI/CD, or when the unique-service keyring
preflight fails; on a desktop with real credentials it runs once and cleans up
via `config remove -y`. Run it explicitly when intended (do not run it
routinely):

```bash
JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... \
JMS_TEST_OTP=... JMS_TEST_ASSET=... \
go test ./e2e -run '^TestLiveConfigAddInteractiveKeyring$' -v -count=1
```

Notes:

- `go test` may print package output paths; the harness never prints any
  `JMS_TEST_*` value. Failure messages show only redacted CLI output. The child
  CLI never receives `JMS_TEST_*`: normal live tests use a rebuilt environment
  with a temp HOME; the CLI keychain test deliberately preserves the real HOME
  (temp config + unique alias; see §3b). Neither forwards `JMS_*` variables.
- Missing required variables produce `SKIP` with the missing **names**, not
  values; treat that as blocked, not passed.
- If credentials are present but the server is unreachable/TLS fails, the tests
  **fail** and print the clean CLI error. Record the exact command and error in
  `testdata/acceptance/CHECKLIST.md`; do not claim the live path passed.
- Live tests write only a temp v1 config under `t.TempDir()` (0600) and remove
  it automatically. They never mutate the user's real config.

### 3. Real OS keyring — real conditional tests + manual acceptance

The previous incident (temp HOME + real system keyring -> macOS "A keychain
cannot be found to store '<id>:password'" dialog) is the reason for the strict
isolation rules below. **Never run the CLI against the real system keyring
with a temp HOME**, and never automate real-keychain access without the gates
below. Environment-dependent keyring tests **skip** under CI/CD or when no
usable desktop keyring is available; a skip is a blocked item, not a pass.

#### 3a. Package real integration test (runs by default on a desktop; skips CI/unavailable)

`internal/config/keyring_system_test.go`: `TestSystemKeyringIntegration`.
It is a **real** keyring test (not a fake) and runs by default on macOS/Linux
desktops — no opt-in env var is needed (`JMS_TEST_KEYRING` is obsolete).

Gates, in order, **before any keychain access**:

1. Skip if any CI/CD marker is set: `CI`, `GITHUB_ACTIONS`, `GITLAB_CI`,
   `JENKINS_URL`, `CIRCLECI`, `BUILDKITE`, `TF_BUILD`, `CODEBUILD_BUILD_ID`,
   `TRAVIS`, `DRONE`, `TEAMCITY_VERSION`, `AZURE_PIPELINES`.
2. Skip on unsupported OS; on Linux require `DBUS_SESSION_BUS_ADDRESS` (session
   bus).
3. Isolated preflight using a **unique throwaway service**
   `jms-cli-test-<pid>-<nanos>` (never the production `jms-cli` service) with
   the real HOME: Set/Get/Delete one exact probe account. Any failure skips.

Workflow exercised against the real keyring (temp config, dummy non-real
credentials, unique test service):

- `Add(BackendKeyring)` -> YAML has `credential_backend: keyring`, opaque
  `id`, `default`, **no** password/otp fields, mode `0600`.
- `Resolve` returns the dummy credentials from the real keyring.
- `Migrate(BackendAES)` -> fresh opaque ID, `enc:v1:` ciphertext, `0600`,
  **old keyring accounts removed** (asserted via exact owned accounts).
- `Migrate(BackendKeyring)` (AES -> keyring, Task-7) -> fresh opaque ID,
  YAML is metadata-only again (no password/otp fields, no `enc:v1:`), `0600`;
  `Resolve` **from the real test keyring** returns the original dummy
  password/OTP; the new generated ID's exact `<id>:password`/`<id>:otp`
  accounts are tracked and confirmed readable on the unique test service.
- `Remove` (now keyring-backed) -> metadata removed and the new generated
  exact keyring accounts are gone (asserted via exact owned accounts); plus a
  separate second `Add(BackendKeyring)` + `Remove` to exercise direct keyring
  deletion.

Cleanup: `t.Cleanup` deletes only the exact accounts this test created
(best-effort); no `DeleteAll`, no service-wide enumeration, no alias/host
selectors. The user's real config is never touched (temp `--config` only).

```bash
# Runs by default on a desktop; skips cleanly under CI or without a keyring:
go test ./internal/config -run '^TestSystemKeyringIntegration$' -v -count=1
# Demonstrate the CI gate (no keychain access):
CI=1 go test ./internal/config -run '^TestSystemKeyringIntegration$' -v -count=1
```

Result on 2026-12-27 (macOS desktop, extended Task-7 run): **PASS** in 0.73s;
7 exact test accounts tracked (preflight + original keyring server's
`password`/`otp` + AES->keyring new ID's `password`/`otp` + second server's
`password`/`otp`), no cleanup errors; `CI=1` run skipped before touching the
keychain. Both real Store migration directions (keyring->AES and
AES->keyring) now pass against the real OS keyring.

#### 3b. CLI-level real keychain live test (conditional live; real HOME; temp config; unique alias)

`e2e/cli_live_keyring_test.go`: `TestLiveConfigAddInteractiveKeyring`.
It runs only when **all** of these hold; otherwise it skips before any keychain
access:

1. No CI/CD marker is set (same list as 3a; checked first).
2. `JMS_E2E=1` and live credentials `JMS_TEST_HOST`, `JMS_TEST_USERNAME`,
   `JMS_TEST_PASSWORD`, `JMS_TEST_OTP` are present (`JMS_TEST_ASSET` enables
   the extra SSH-exec sub-check; without it the test still verifies
   `config list` + `ls`).
3. Supported OS; on Linux a D-Bus session bus is required.
4. A unique-test-service preflight (`jms-cli-e2e-test-<pid>-<nanos>`)
   Set/Get/Delete succeeds.

Isolation and cleanup:

- **Real HOME is preserved** for the CLI child (never the harness temp HOME);
  only `--config` and XDG dirs are temp. No `JMS_*` env is forwarded to the
  child; credentials enter only via PTY prompts.
- Unique random alias `e2e-kr-<hex>`; the Store generates a random 32-hex
  opaque server ID. Only that generated ID's exact `<id>:password` and
  `<id>:otp` accounts are created/deleted.
- Verification uses **CLI calls only** (`config list`, `ls`, optional
  `exec`, `config remove`, `config list` after removal). The test never calls
  the `security` CLI (no `-w`), never enumerates the keychain, and never uses
  `DeleteAll`.
- Cleanup always runs in `t.Cleanup` via `config remove -y` on this alias and
  temp config. If that CLI cleanup fails or emits a keyring-cleanup warning,
  the fallback deletes **only** the two exact accounts for the generated
  32-hex ID (validated shape, read from this test's temp config) on service
  `jms-cli`. The test also fails if `config remove` reports a cleanup warning.

```bash
# Opt-in real keychain CLI test (run on a desktop with real HOME). Do NOT run
# routinely; the lead/owner runs it once with transient credentials:
JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... \
JMS_TEST_OTP=... JMS_TEST_ASSET=... \
go test ./e2e -run '^TestLiveConfigAddInteractiveKeyring$' -v -count=1
```

The verifier did not have live credentials; the lead ran this test once with
transient credentials on 2026-12-27 and it **PASSED** (5.28s, unique alias and
generated ID, cleanup via `config remove -y`, no warning). With credentials
absent it skips at the missing-variable gate before any keychain preflight;
under `CI=1` it skips at the CI gate (verified, no keychain access). CI/CD
without a keyring therefore skips; real integration runs on a desktop. The
lead's earlier **manual normal-HOME** CLI acceptance is also recorded evidence:
keyring-backed `config add` (backend=keyring, opaque id, no secrets in YAML,
0600), `password`+`otp` entries present, `config list`/`ls`/SSH exec via
keyring passed, and `config remove -y` removed both entries.

For Linux Secret Service, a logged-in session with a D-Bus session bus and a
running secret-service provider (e.g. `gnome-keyring-daemon` or
`keepassxc --secret-service`) is required. Bare CI/headless containers skip
(no session bus / preflight failure); Linux keyring acceptance is **NOT RUN /
blocked** in this environment.

Keyring naming (from `internal/config`): service `jms-cli`; account is the
opaque per-server `id` plus field, i.e. `<id>:password` and, when configured,
`<id>:otp`. The alias and host are not part of the keyring account. To check
entry existence without revealing a value (manual/human runs only):

- macOS: `security find-generic-password -s jms-cli -a '<id>:password' >/dev/null 2>&1; echo $?`
  (exit 0 = present, non-zero = absent). **Never** pass `-w`, which prints the
  secret.
- Linux: `secret-tool search service jms-cli >/dev/null 2>&1; echo $?`
  (items are stored with attributes `service=jms-cli`, `username=<account>`;
  output is discarded because it can include the secret).

- If the keyring is usable (manual/owner run): the YAML must contain no
  password/OTP fields,
  `credential_backend: keyring`, a persistent opaque `id`; `config list` and
  `ls` must work; on macOS the `security` lookups (no `-w`) must show the
  password/`otp` entries present; `config remove -y` must remove the entry
  (lookups absent; real `ls` after removal would fail for a missing server).
- If the keyring is unavailable/denied: an **explicit** `--credential-backend
  keyring` request must fail cleanly (exit 1, keyring/backend explanation, no
  keyring-backed config saved). Record this only as environment evidence
  (e.g. headless Linux without Secret Service), not as keyring success.
- Automated real-keyring coverage is conditional and gated: the package
  integration test (3a) runs by default on desktop and skips under CI/CD or
  without a usable keyring; the CLI keychain test (3b) additionally requires
  live credentials and is skipped cleanly otherwise. Unit failure-injection
  tests still use injectable fakes and never call the real keyring.

#### Keyring deletion safety (confirmed by inspection of `internal/config`)

- No `DeleteAll`/batch delete: `grep -rn 'DeleteAll' internal/ cmd/` and the
  e2e tree return no matches; the `config.Keyring` interface exposes only
  `Set(account)`, `Get(account)`, `Delete(account)`.
- Every delete uses an exact account from the **current temp config**'s
  opaque `<server-id>`: `<id>:password` and `<id>:otp` only. `Remove` deletes
  the removed server's ID; `Add`/`Migrate` delete only superseded IDs from the
  existing config after the new config commits. No alias, host, or user-chosen
  name is used as a keyring selector, and no other service/account is touched.
- Package integration test (3a): unique throwaway service
  `jms-cli-test-<pid>-<nanos>`; never the production service. Every account
  it creates is tracked and deleted exactly in `t.Cleanup` (preflight probe +
  per-server `<id>:password`/`<id>:otp`); no other accounts/services.
- CLI live keychain test (3b): uses temp `--config` + unique alias and only
  the generated 32-hex ID's `<id>:password`/`<id>:otp` accounts; `t.Cleanup`
  runs `config remove -y` on that alias/temp config, with an exact-account
  fallback for the generated ID only if CLI cleanup fails/warns. It never
  calls the `security` executable or enumerates the keychain.
- The only direct go-keyring use in e2e is the unique-service preflight
  (`jms-cli-e2e-test-<pid>-<nanos>`, exact probe account) and the
  failure-only exact-account fallback for the validated generated ID.

#### Manual/repro procedure (real keyring, normal HOME, temp config only)

Run this only interactively in a normal login session with the **real HOME**
(never under an isolated/temp HOME). Use only a unique generated test alias and
a temp `--config` path; never point mutating commands at the real config.
Never use `set -x`; never pass `-w` to `security`; do not paste secrets. Cleanup
is only `config remove -y` for the unique alias (deletes only that config's
`<id>:password`/`<id>:otp` accounts) — never use batch/DeleteAll cleanup.
Complete the prompts interactively (hidden input):

```bash
umask 077
tmp=$(mktemp -d)                      # private temp dir; remove when done
cfg="$tmp/config.yaml"
alias="e2e-kr-$(date +%s)-$$"

jms config add "$alias" --config "$cfg" --credential-backend keyring --set-default
# prompts: Host / Username / Password / Confirm password / OTP secret (hidden)
#   -> validates login first; writes backend=keyring, opaque id, no secrets, 0600

id=$(awk '/^[[:space:]]+id:/{print $2; exit}' "$cfg")   # from the TEMP config
security find-generic-password -s jms-cli -a "$id:password" >/dev/null 2>&1; echo $?  # expect 0
security find-generic-password -s jms-cli -a "$id:otp"      >/dev/null 2>&1; echo $?  # expect 0 if OTP set

jms config list --config "$cfg"
jms ls --config "$cfg"
jms exec --config "$cfg" -b ssh <asset>@"$alias" 'printf keyring-ok\n'

jms config remove "$alias" -y --config "$cfg"
security find-generic-password -s jms-cli -a "$id:password" >/dev/null 2>&1; echo $?  # expect non-zero
security find-generic-password -s jms-cli -a "$id:otp"      >/dev/null 2>&1; echo $?  # expect non-zero if OTP set
rm -rf "$tmp"
```

The lead ran this full keychain path on 2026-12-27 (normal HOME, temp config,
unique alias, transient env creds) and it passed, including both keychain
entries being present and then removed. Do not run this on production aliases.
This manual procedure remains an independent human check; the automated
real-keyring checks are the gated package/CLI tests in 3a and 3b.

## Environment variable summary

| Variable | Default | Effect |
| --- | --- | --- |
| `JMS_E2E` | unset | Must be `1` to run any e2e test. Otherwise `TestMain` exits 0 without building the CLI. |
| `JMS_E2E_BIN` | unset | Path to a prebuilt `jms` binary. When unset, `TestMain` runs `go build -o <tmp>/jms ./cmd/jms` from the repo root. |
| `JMS_TEST_*` | unset | Live-server inputs; see table above. Never forwarded to the CLI child. |

No e2e env var exists for tunnel/`serve`/`stat`; there are no e2e tests for
them. The real tunnel/stat acceptance runs recorded in `TUNNEL_CHECKLIST.md`
used the user's installed config, not `JMS_TEST_*`.

Real-keychain tests are conditional, with **no** dedicated opt-in env variable:
the package integration test (3a) runs by default on a desktop and skips under
CI/CD or without a usable keyring; the CLI keychain live test (3b) requires
`JMS_E2E=1` + `JMS_TEST_*` (including `JMS_TEST_OTP`), is not CI, and passes a
unique-service preflight — otherwise it skips. CI/CD without a keyring skips;
real integration runs on a desktop.

## What the tests assert (pass/fail criteria)

A test **passes** only when all of its assertions hold. Overall `go test`
exit code 0 with `ok` means every non-skipped test passed; skipped live tests
are not passes. Failure output is redacted by the harness and names the
offending stream; a "secret leaked" failure means a known credential appeared
verbatim in CLI stdout/stderr.

### CLI contract exercised

- **Commands/flags:** `config add <alias> [--set-default]
  [--credential-backend auto|keyring|aes]`, `config list`,
  `config remove <alias> [-y]`, `config set-default <alias>`, `config migrate
  [alias] [--credential-backend ...]`, `ls [server] [-q keyword] [-n N]`,
  `exec [-b ssh|auto|ws] [-t seconds] [--account ...] <target> <cmd...>`,
  `login [-b ssh|auto|ws] [--account ...] [--protocol ...] <target>`;
  hidden `--config PATH` on every command; root `-l|--log-level`. Flags for
  `exec`/`login` appear before `<target>`; every token after an `exec` target
  is remote command text (including leading `-`). Target syntax is `<asset>[@server]`,
  last `@` splits, `@server`/`server` for `ls`, leading/trailing `@` treated as
  asset text.
- **Exit codes:** success `0`; runtime/auth/config/connection errors `1`;
  usage/unknown flag/subcommand `2`; remote non-zero exit `N` propagated as
  `N` (tested with 42, 7 and shell-missing 127). Timeout → `1` and prompt
  return. `login` returns `0` after a clean remote-shell exit or a Ctrl+]
  disconnect; a non-TTY stdin is a clean exit-1 error. `-b ws` is a real
  backend in P1 (no longer "not implemented"); unknown backend names are a
  usage error (exit 2). `auto` tries SSH then WS only during connection setup.
- **stdout/stderr:** successful remote stdout goes to stdout (trimmed with one
  trailing newline); remote stderr to stderr; never mixed. On non-zero remote
  exit, captured remote stdout **and** captured stderr are printed to stderr,
  stdout is empty, and no extra generic `Error:` line is added. Logs go to
  stderr only. Usage errors write only stderr. Failed commands never write
  stdout. **Live limitation P0-L1:** KoKo's SSH exec channel delivers remote
  stderr (extended data) only best-effort — it intermittently drops it, even
  though stdout and the exit status always arrive. The deterministic fake
  guarantees delivery and tests strict separation; live tests require the
  stdout marker and exit code on non-zero exit but do **not** require the
  remote stderr marker to arrive (if it does arrive it must be on stderr only).
  See "Known P0 live limitation (P0-L1)" below.
- **P1 WebSocket output:** WS terminal output is **merged** (KoKo WS has no
  separate remote stderr channel); the marker protocol may add shell echo.
  Real WS exec success requires exit 0 and a unique marker in stdout; stdout/
  stderr separation is asserted only for SSH and for the WS protocol test
  server, never for real WS exec. Real WS immediate non-zero exit requires the
  exit code and no generic `Error:` line, but not captured output (P0-L1).
- **P1 login (real PTY):** real local PTY drives `login -b ssh|ws`; a split
  `printf` probe must yield a unique remote-shell marker, then both `exit`
  (clean remote close) and Ctrl+] (0x1d) must make the CLI exit 0 within
  bounded timeouts. Marker timeout 45s, exit timeout 15s; on failure the child
  is killed and the redacted output recorded (never faked, never hung).
- **P1 SFTP direct transfer:** `jms sftp [flags] <src> <dst>` with hidden
  `--config`, `--account`, `-j/--parallel` (default 4), `-p/--policy`,
  `--split-policy` (default seek), `--chroot` (default `./`), `--no-verify`,
  `-R/--recursive`, `--skip-hidden`; remote spec `<asset>[@server]:<path>`,
  relative paths in HOME. Live acceptance covers a random-binary direct
  upload/download roundtrip with default md5 verification and a recursive
  `-R --skip-hidden` upload verified by downloading the remote tree back
  **without** `--skip-hidden` (hidden paths must be absent). Both CLI exits
  must be 0, bytes must match, no secret/credential patterns, temp config
  unchanged/0600.
- **P1 same-asset relay:** `jms sftp home_server@live:<src>
  home_server@live:<dst>` (both remote specs) must copy the file; bytes are
  compared after download and both exact generated remote paths are cleaned.
  The relay CLI is wired; the lead's real same-asset run passed (~8.80s).
  Cross-server relay is still blocked (only one authorized asset).
- **P1 ssh-pipe rsync upload:** local classic rsync (`/opt/homebrew/bin/rsync`
  3.4.4) is invoked with `-e "<jms> ssh-pipe --config <temp>"` targeting
  `<asset>@live:<unique-remote-dir>/`; rsync invokes the bridge in the classic
  `-l <asset> <server> <remote cmd...>` form. The test requires rsync exit 0,
  checks its stdout for CLI log pollution (`level=INFO`/`msg=`), checks stderr
  for a CLI `Error:` line, verifies uploaded files by `jms sftp` downloads, and
  removes only the exact generated remote directory. Skips cleanly as BLOCKED
  if local rsync or the `ssh-pipe` command is unavailable/unsupported. rsync
  download is **not** tested (known upstream half-close limitation).
- **P1 remote-path cleanup:** transfer tests generate top-level relative names
  `jms-p1-xfer-<kind>-<randomhex>` in the asset HOME and validate them
  (`jms-p1-xfer-` prefix, `[a-z0-9-]` only, no slash/`..`) before cleanup via
  the real CLI exec channel (`rm -f -- '<file>'`, `rm -rf -- '<dir>'`). No
  wildcards, no scanning, no pre-existing files. Cleanup is registered with
  `t.Cleanup`; failures are reported, never silently swallowed.
- **P2 MCP stdio:** `TestLiveMCP` starts the real `jms mcp --config <temp>`
  child with the official MCP Go SDK client (`CommandTransport` over stdio)
  and asserts: serverInfo name `jms`; exactly the 7 tools (`jms_config_list`,
  `jms_ls`, `jms_resolve_asset`, `jms_exec`, `jms_sftp_upload`,
  `jms_sftp_download`, `jms_sftp_relay`) with exact required arguments and the
  expected optional arguments (`config_path`, `server`, `keyword`, `timeout`),
  and no resources/prompts. It then calls all seven tools against the real
  JumpServer. Tool failures are `ERROR: ...` text, not protocol errors; a
  timeout-0 `jms_exec` verifies clean error text and that the server stays
  healthy. Child stdout is MCP-only; stderr is captured/scanned for secrets.
  Remote files are unique `jms-p1-xfer-mcp-*` names cleaned up exactly.
- **Secrets:** configured password, OTP secret, TOTP codes, Bearer token,
  session cookie, CSRF cookie, connection-token IDs/values, and `enc:v1:`
  ciphertext must never appear in stdout or stderr, including at `-l debug`.
  The harness collects all of these from the fake server (and the live
  password/OTP secret) and scans every stream; it also rejects `enc:v1:`,
  `Bearer ` and `jms_sessionid=` patterns. Failure output is redacted.
- **Config storage:** new/updated config is v2 schema with `version: 2.x`,
  `default`, `servers.<alias>` carrying persistent opaque `id`, `host`,
  `username`, `credential_backend`, and (AES only) `enc:v1:` password/optional
  OTP. Explicit `--credential-backend aes` stores no plaintext secret, writes
  mode `0600`, and output never prints ciphertext. v1 plaintext and
  Python-compatible `enc:v1:` configs load and work (round-trip verified with an
  independent AES-256-GCM/PBKDF2 implementation in `e2e/crypto_config_test.go`).
  `config list` is metadata-only: it must not rewrite the file, change its
  mode, print ciphertext, or require resolving keyring secrets (verified with a
  synthetic keyring-backed fixture that has no keyring entry). Reads never
  mutate config. Malformed config is a clean exit 1 error and is not
  overwritten.
- **Migration:** `config migrate --credential-backend aes` on v1 fixtures
  produces v2, preserves default and credentials (independent decryption
  matches), encrypts plaintext, keeps 0600, and prints no secrets.
- **Asset handling:** `ls` lists name/address; `-n` honors a limit and sends
  `limit`; `-q` sends `search` and filters; unknown server is exit 1 without a
  login attempt. `exec` resolves exact name over first search hit, selects
  `@USER`/named alias correctly, prefers `ssh` over other protocols, sends
  `protocol=ssh`/`connect_method=web_cli`/selected account to the token API,
  uses `JMS-{token.ID}`/token value for a one-use KoKo token, and runs the
  command over an SSH **exec** channel (fake rejects PTY requests).
- **MFA:** both `code == "mfa_required"` and `error == "mfa_required"`
  discriminators are accepted; TOTP from the configured secret is submitted to
  `/api/v1/authentication/mfa/challenge/` with `{"type":"otp","code":...}` and
  accepted; MFA without a secret exits 1 cleanly with no challenge request and
  no hang. Form-login session cookie is required; missing cookie fails cleanly.
  API 401 fails cleanly.
- **PTY `config add`:** validated against the fake server: login before save,
  saved v2 AES config, 0600, independent decryption, default marker, list
  output, no secret/ciphertext in terminal output.

### Live-specific additions

- Real dual login (REST Bearer + form `jms_sessionid`), real asset listing via
  `ls`, and real login→resolve→token→KoKo SSH exec with remote stdout/stderr
  (output best-effort on fast non-zero exit, P0-L1), remote exit 42
  (immediate exit: exit code + empty stdout + no generic `Error:`, captured
  output optional; delayed exit with `sleep 0.3`: captured stdout required on
  stderr exactly once, remote stderr optional but stderr-only if delivered),
  timeout cleanup, unknown asset. Real
  `config add --credential-backend aes` (PTY) persists and is usable.
- P1 terminal/backend live: `TestLiveExecWS` (`exec -b ws` success marker in
  stdout; immediate exit 42 with no generic `Error:` but output optional),
  `TestLiveLoginSSH` and `TestLiveLoginWS` (real PTY: shell marker, clean
  `exit` → CLI exit 0, Ctrl+] → CLI exit 0, bounded timeouts). These require
  `JMS_E2E=1` + `JMS_TEST_*` including OTP and asset; **not run by the
  verifier** — commands and pending results are in `testdata/acceptance/P1_CHECKLIST.md`.
- P1 transfer live: `TestLiveSFTPDirectRoundTrip` (random-binary upload/download
  with default md5), `TestLiveSFTPRecursiveSkipHidden` (`-R --skip-hidden`,
  verified by downloading without `--skip-hidden`), `TestLiveSFTPRelay`
  (same-asset), and `TestLiveSSHPipeRsyncUpload`
  (local rsync 3.4.4 via `jms ssh-pipe --config <temp>`, verified by SFTP
  download, exact remote dir cleanup). Requires OTP+asset and local rsync.
  The verifier did not run these; the **lead ran all four and recorded PASS**
  in P1_CHECKLIST (direct ~4.52s, recursive ~4.50s, relay ~8.80s, rsync upload
  ~5.63s, plus a full integrated P0+P1 rerun). Cross-server relay is blocked
  and rsync download is out of scope.
- Real keychain: the gated CLI live test `TestLiveConfigAddInteractiveKeyring`
  (real HOME, temp config, unique alias, cleanup via `config remove -y`; see
  §3b) and the default-on package integration test
  `TestSystemKeyringIntegration` (unique test service; see §3a).
- Live timeout/network behavior depends on the server; the harness bounds the
  CLI invocation at 90s and gives failure diagnostics with redacted output.

## File map

- `harness_test.go` — `TestMain` gating/build, isolated child env, CLI runner,
  secret redaction/scanning, config fixture helpers.
- `pty_*_test.go`, `pty_session_test.go` — PTY allocation and scripted
  interactive CLI driver (Linux/macOS; other platforms skip interactive tests).
- `fake_jumpserver_test.go` — local fake JumpServer REST/form/MFA/token server
  and fake KoKo SSH exec server.
- `fake_helpers_test.go` — shared fake setup / secret tracking.
- `cli_fake_config_test.go` — config fixture read/list, set-default/remove,
  migrate AES, permissions, no-mutation, malformed/missing handling.
- `cli_fake_runtime_test.go` — `ls`, auth/MFA/error paths, debug secret leak.
- `cli_fake_exec_test.go` — full fake SSH exec contract, exit codes, timeout,
  usage errors.
- `cli_live_test.go` — env-gated live acceptance (`ls`, MFA, interactive AES
  config add, SSH exec including fast-exit and delayed-exit nonzero cases).
- `cli_live_keyring_test.go` — carefully gated CLI real-keychain live test
  (real HOME, temp config, unique alias, exact cleanup) plus unique-service
  preflight and exact-account cleanup fallback.
- `live_p1_test.go` — P1 live `exec -b ws` success/non-zero acceptance and
  the shared P1 live prerequisite gate (`requireLiveP1`).
- `live_login_test.go` — P1 live `login -b ssh|ws` real-PTY driver (shell
  marker, clean exit and Ctrl+] exit, bounded timeouts, kill-on-failure).
- `live_transfer_test.go` — P1 live transfer acceptance: direct SFTP roundtrip,
  recursive `--skip-hidden`, same-asset relay, and local rsync upload through
  `jms ssh-pipe`; exact generated remote-path cleanup via CLI exec.
- `live_mcp_test.go` — P2 live stdio MCP acceptance via the official Go SDK
  client (`TestLiveMCP`): 7-tool/schema check, real config/ls/resolve/exec,
  exec error-path health, SFTP roundtrip and same-asset relay, exact remote
  cleanup, stderr/secret scanning and bounded MCP child shutdown.
- `crypto_config_test.go` — independent Python-compatible v1 AES implementation
  + YAML reader used to verify CLI-written configs.
- `make-fixtures.mjs` — regenerates `testdata/acceptance/*.yaml`.
- `../testdata/acceptance/CHECKLIST.md` — human/agent acceptance checklist,
  fixture data table, results and blockers.
- `../testdata/acceptance/P1_CHECKLIST.md` — P1 terminal/backend acceptance
  checklist plus P1 transfer (SFTP/ssh-pipe) acceptance, skip conditions and
  results tables (lead updates after real run).
- `../testdata/acceptance/P2_CHECKLIST.md` — P2 real stdio MCP acceptance
  checklist, gates, commands, expected evidence, cleanup/safety rules,
  placement for release/version checks and results table (lead updates).
- `../testdata/acceptance/TUNNEL_CHECKLIST.md` — tunnel/`serve`/`--via tunnel`/
  `stat` real-run evidence, temporary helper/test-artifact cleanup rules and
  NOT RUN list; not produced by this harness.
- `../docs/go-tunnel.md` — tunnel/`serve`/`stat` design and protocol details
  (Chinese), including package-test coverage and limitations.

## Current status

See `testdata/acceptance/CHECKLIST.md` for the dated results/blocker record.
Do not claim a live-server pass unless it was actually run with `JMS_TEST_*`
and recorded there (or in a linked run log); the default state of live items
without credentials is **blocked**, not passed.

As of 2026-12-27:

- **P1 terminal/backend harness updated (Task-12; live NOT RUN by verifier):**
  added `TestLiveExecWS`, `TestLiveLoginSSH`, `TestLiveLoginWS`; removed the
  obsolete "`-b ws` not implemented" assertions from the fake and live SSH
  tests. Fake WS/login backends are not implemented and are not required:
  real WS/login acceptance is live-only and conditional on `JMS_E2E=1` +
  `JMS_TEST_*` including OTP and asset. The verifier ran no live/keychain
  tests; the lead runs them and records results in
  `testdata/acceptance/P1_CHECKLIST.md`.
  CLI/WS/login code landed and backend registration is wired via
  `internal/cli/backends.go`; `cmd/jms` builds and its unit tests pass. An
  earlier `TestHeartbeatContinuesDuringLongExecute` panic in
  `internal/transport/ws` was fixed by the backend owner before the lead's
  real run; WS package unit tests pass. The `cmd/jms` binary builds and the
  e2e harness is unaffected.
- **P1 transfer harness added (Task-16; live NOT RUN by verifier):** new
  `live_transfer_test.go` with `TestLiveSFTPDirectRoundTrip`,
  `TestLiveSFTPRecursiveSkipHidden`, `TestLiveSFTPRelay` and
  `TestLiveSSHPipeRsyncUpload`; CLI `sftp`/`ssh-pipe` landed and help/options
  match the harness. At that time `sftp` rejected relay as not implemented;
  relay was wired afterward and the lead's real run passed. No live,
  rsync-upload or keychain tests were run by the verifier; offline checks:
  full no-credential e2e **54 PASS, 12 SKIP,
  0 FAIL (~3.7s)** (the 4 transfer tests skip at missing `JMS_TEST_*`; dummy
  env confirmed OTP-gate skip before network/rsync). Lead runs the transfer
  tests with real `JMS_TEST_*` and local rsync.
- **P2 MCP harness added (Task-21; live NOT RUN by verifier):** new
  `TestLiveMCP` in `live_mcp_test.go` starts the real `jms mcp` child with the
  official MCP Go SDK client; checks exactly 7 tools/schemas and calls all
  seven tools against the real JumpServer (config list, ls, resolve, exec,
  timeout-0 clean error + health, SFTP upload/download, same-asset relay).
  CLI `jms mcp` landed; `mcp --help`, `--version` (`jms version dev`), and
  `go test ./internal/mcp` checked offline. No live/keychain tests were run
  by the verifier; dummy env without OTP confirmed `TestLiveMCP` skips before
  starting the child. Offline full no-credential e2e: **54 PASS, 13 SKIP,
  0 FAIL (~3.7s)**. MCP transfer default chroot `/` (vs CLI sftp `./`) uses
  relative HOME paths; the lead's subsequent real run confirmed md5/path
  behavior and MCP relay, with all seven tools passing (see
  `testdata/acceptance/P2_CHECKLIST.md`).
- Local fake protocol/regression checks (NOT acceptance evidence): **PASS** —
  `JMS_E2E=1 go test ./e2e -run '^TestFake' -v -count=1` → 54 PASS, 0 FAIL,
  ~3.6s; full no-credential run `JMS_E2E=1 go test ./e2e -v -count=1` →
  54 PASS, 13 SKIP (4 P0 live + CLI keyring + 3 P1 terminal/backend + 4 P1
  transfer + P2 MCP), 0 FAIL, ~3.7s.
- Live suite: **RUN BY LEAD with transient credentials** — `TestLiveLS`,
  `TestLiveMFAWithOTP`, `TestLiveConfigAddInteractiveAES` and `TestLiveExecSSH`
  passed. A later lead live rerun found that immediate
  `printf stdout; printf stderr >&2; exit 42` can lose **all** output on KoKo
  (Python lost stdout 3/10 runs; `sleep 0.3` before exit restored stdout 8/8).
  Per this finding, `remote_exit_code` no longer requires captured output;
  a new `remote_exit_code_delayed` subtest (0.3s delay) requires captured
  stdout on stderr and optional stderr routing + exit 42 (see P0-L1). The
  lead's final rerun after Task-6 passed the updated suite; immediate exit 42
  delivered no output on that run (allowed upstream behavior), delayed exit
  delivered remote stdout once on stderr.
- Real keyring (Task-6 follow-up):
  - Package integration test `TestSystemKeyringIntegration` **PASS** on this
    macOS desktop (real OS keyring, unique service `jms-cli-test-<pid>-<ns>`,
    real HOME, temp config, **both migration directions** keyring->AES and
    AES->keyring, 7 exact accounts tracked in the Task-7 extended run, no
    cleanup errors); `CI=1` run skipped before any keychain access.
  - CLI live keychain test `TestLiveConfigAddInteractiveKeyring` **implemented
    but not run by the verifier** (no `JMS_TEST_*`); it skips at the
    missing-variable gate and under `CI=1` at the CI gate before any keychain
    preflight. The lead ran it once on a desktop with transient credentials:
    **PASS** (real HOME, temp config, unique alias/ID, exact cleanup, no
    warning).
  - Lead **manual normal-HOME CLI acceptance PASSED**: keyring-backed
    `config add`, keychain `password`+`otp` entries present, `config list`/`ls`/
    SSH exec via keyring, `config remove -y` removing both entries.
  - **CLI-level real migration is still not separately run:** the CLI live
    keychain test covers add/list/ls/exec/remove only; CLI `jms config migrate`
    against the real keyring was not run. The Store-level AES->keyring
    migration is covered by the real package integration test above.
  - Linux Secret Service remains **NOT RUN / blocked** (no Linux desktop
    keyring here; package/CLI tests skip cleanly).
- Real v1 config copy items: **NOT RUN / human action** (the harness never
  reads the user's real config).
- Ordinary `go test ./...`: **PASS** — e2e is inert and all other packages pass
  (including the real package keyring integration test on this desktop;
  `internal/config` ok in 1.428s).
- If `TestFakeExecSSH` SKIPs with "cannot bind 127.0.0.1:2222", another process
  briefly held the hard-coded KoKo port; free it and rerun. A skip is not a
  pass for exec.

As of 2026-12-28 (tunnel/`serve`/`stat`; **no new e2e tests**):

- The Go `e2e` harness is unchanged: no `TestLiveTunnel*`, `TestLiveStat*`,
  fake tunnel/stat tests, or new env vars were added. The docs author did not
  re-run the full historical suite above; it ran only `CI=1 go test ./e2e`
  (inert, `ok` 0.377s) and `JMS_E2E=1 go test ./e2e -run '^TestFake'`
  (`ok` 3.357s, existing P0/P1/P2 fake tests only).
- The lead's real runs on the earlier matching build (`dev` + revision
  `27f72d4...`)
  are recorded in
  [`testdata/acceptance/TUNNEL_CHECKLIST.md`](../testdata/acceptance/TUNNEL_CHECKLIST.md):
  pre-created `tunnel up --serve-command` helper, `tunnel status`/`down`,
  two reused `exec --via tunnel` processes (separate stdout/stderr and remote
  exit 7), fixed-window `stat` (0 sessions/0 logins with complete page chain),
  raw PTY `login --via tunnel` (`TERM=xterm-256color`, `COLORTERM=truecolor`,
  truecolor SGR, resize, Ctrl+] exit 0), rsync upload via
  `ssh-pipe --via tunnel`, SFTP upload/download/same-asset relay with MD5
  match and exact cleanup, mismatched-helper rejection, `--idle-timeout 0` and
  clean `down`, and auto-start with the helper temporarily installed as `jms`
  on the asset login `PATH`. Cross-server tunnel relay, Linux local CLI,
  live auth-expiry, natural 30-minute idle, and `down --all` with Python owners
  were NOT RUN. Those `27f72d4` runs remain evidence for that revision.
- The final real reverification build is clean commit `fb69299` (local CLI and
  asset helper both `dev` + `fb69299...`). TUN-12 records its final real
  reverification:
  `tunnel up --json` reported `state: ready`, `compatible: true`,
  `protocol_version: 1`, `helper_protocol_version: 2`, daemon PID 34945,
  helper PID 2571497 and asset port 34659; reused `exec --via tunnel`
  returned `final-revalidation-ok` (exit 0) after the new live permission-list
  revalidation; SFTP upload/download matched MD5 and `cmp` OK; a fixed-window
  `stat` around another reuse exec returned 0 sessions/0 logins with complete
  `crossed_since` page evidence; `tunnel down` succeeded. The temporary helper
  `/tmp/jms-tunnel-e2e-final` is being removed after verification by the lead.
  Earlier temporary helper paths/PATH install are also test artifacts, not
  product paths. The final reviewed tree is `93a46dc`, which adds only the
  helper ready-ordering fix (publish in-process ready state before the ready
  line, rollback on write failure); it was verified by helper stress
  (`TestHelperStartupSequenceAndShutdown -count=20`) and helper race
  (`-count=2`) tests, not by rerunning live acceptance (the `fb69299` real flow
  already succeeded).
- Package tests for tunnel/stat (`internal/tunnel/...`, `internal/stat`,
  `internal/cli`, plus `internal/jumpserver` revalidation tests) are local
  regression only and are not copied into acceptance results. The lead reports
  full `go test ./...` and `CI=1 go test -race ./...` pass at `fb69299`, and
  helper stress/race pass after `93a46dc` (docs author also ran the helper
  stress and race commands on `93a46dc`: both ok).

## Known P0 live limitation (P0-L1): fast non-zero exit output is best-effort

Evidence from the lead's live runs on the authorized server (asset
`home_server`), 2026-12-27:

- **Remote stderr loss:** repeated Go CLI runs of
  `printf stdout; printf stderr >&2; exit 42` gave stdout marker + exit 42
  always correct, but the remote stderr marker was intermittently absent
  (3/5 pass vs 2/5 missing stderr). The Python reference against the same KoKo
  showed the stderr marker in only 1/5 runs at DEBUG; the existing Python CLI
  does not display remote stderr on non-zero exit.
- **Fast-exit loss of ALL output:** a later live rerun showed the immediate
  `printf stdout; printf stderr >&2; exit 42` pattern can lose **all** captured
  output (stdout as well as stderr) on KoKo. The Python reference lost stdout
  in 3/10 runs. Adding `sleep 0.3` before exit restored stdout in 8/8 Python
  runs. The remote **exit code was always reliable**.

Conclusion: on a fast non-zero exit, captured remote stdout/stderr delivery
over KoKo's SSH exec channel is upstream best-effort; the exit status is
reliable, and a short delay before exit makes stdout reliable. This is not a
jms-cli defect: the CLI forwards whatever captured streams arrive, keeps
stdout empty on non-zero exit, never mixes streams, and propagates the exit
code unchanged.

Harness policy:

- **Fake tests stay strict** (regression/protocol checks only, **not
  acceptance evidence**): the fake KoKo delivers both streams;
  `TestFakeExecSSH/stderr_separation` and `TestFakeExecSSH/exit_42` require
  both remote markers.
- **Live immediate non-zero exit**
  (`TestLiveExecSSH/remote_exit_code`): require exit 42, empty stdout, and no
  generic `Error:` line. Do **not** require captured stdout or stderr on an
  immediate exit; any output that does arrive must be on stderr, never stdout.
  Delivery is logged.
- **Live delayed non-zero exit**
  (`TestLiveExecSSH/remote_exit_code_delayed`, `sleep 0.3` before `exit 42`):
  require exit 42, empty stdout, the captured remote stdout marker on stderr
  **exactly once** (no mixing/duplication), and no generic `Error:` line. Remote
  stderr is still best-effort: if delivered it must be on stderr only; if
  absent, the test logs the upstream limitation. The 0.3s delay restores
  reliable stdout capture (8/8 in the Python reference).
- **Live exit-0 stderr** (`TestLiveExecSSH/stderr_separation`): still requires
  the exact remote stdout (so remote stderr can never leak into stdout) and
  requires captured remote stdout not to appear in stderr. If the remote
  stderr marker arrives, it must be on stderr only; if KoKo drops it, the test
  logs the upstream limitation instead of failing.

The updated fast/delayed live tests were added in the Task-6 follow-up and
passed in the lead's final rerun against the real server. The primary evidence
is `testdata/acceptance/CHECKLIST.md`; this README summarizes the gating and
safety rules.

For P1 WS exec, the same fast-exit output limitation applies: the success case
in `TestLiveExecWS` delays 0.3s before exiting so KoKo can flush the marker,
while the immediate non-zero case does not require output. Real WS output is
merged; stdout/stderr separation is not asserted for real WS.
