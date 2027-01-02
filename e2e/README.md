# jms CLI black-box acceptance harness (`e2e/`)

Opt-in black-box acceptance for the Go `jms` CLI. `TestMain` builds the
**real CLI binary** and invokes it as an external process; the harness never
imports production packages and never reads the user's installed `jms`/
`jumpserver` config, secret files or production keychain entries.

This document covers the harness: scope, gates, commands, assertions and
limitations. User-facing behavior is in [docs/usage.md](../docs/usage.md);
architecture and repository-wide test rules are in [DEVELOP.md](../DEVELOP.md).

## Scope and evidence rules

- The harness covers the **P0/P1 command surface only** (P0/P1 are the
  historical migration phases): `config add|update|list|remove|set-default|migrate`,
  `ls`, `exec`, interactive `login`, `sftp`, and `ssh-pipe` (through rsync).
  `config update` is exercised by the opt-in live config tests
  (`TestLiveConfigAddInteractiveAES` and `TestLiveConfigAddInteractiveKeyring`);
  local fake/unit coverage lives in the `internal/cli` regression tests.
- Acceptance evidence must come from **real resources with isolation**: a real
  authorized JumpServer/KoKo, a real local PTY, real local files/rsync and,
  where relevant, the real OS keyring. Local fake backends are protocol and
  regression checks only, **never acceptance evidence**.
- A **SKIP is BLOCKED/NOT RUN, never PASS**. Tests skip cleanly when a
  prerequisite is absent (no credentials, CI/CD, no usable keyring/desktop
  session); a failure with credentials present is recorded redacted.
- Tests clean up only freshly generated, validated remote paths or exact
  keyring accounts. They never touch pre-existing data, the user's config or
  production keychain entries, and never use wildcard deletion.

## Coverage matrix

| Family | Tests | What it proves | What it does NOT prove |
| --- | --- | --- | --- |
| **Local fake (regression/protocol only, NOT acceptance evidence)** | `TestFake*` | The real CLI binary implements the documented P0 contract against a local fake JumpServer + fake KoKo SSH server: commands/flags, dual auth, MFA/TOTP, asset selection, token request, SSH exec channel, stdout/stderr, exit codes, config v1 read/v2 write, migration, `0600`, secret hygiene, safe failures, PTY `config add`. | Real JumpServer/KoKo, network paths, real OS keyring, server latency/timeouts, WebSocket, SFTP/rsync transfers. |
| **P0 live (conditional real acceptance)** | `TestLiveLS`, `TestLiveMFAWithOTP`, `TestLiveConfigAddInteractiveAES`, `TestLiveExecSSH` | Real dual login, MFA/TOTP, asset listing, interactive AES config add, real login → resolve → token → KoKo SSH exec (output, exit codes, timeout, unknown asset). | Anything when `JMS_TEST_*` prerequisites are absent: those tests **SKIP**. |
| **P1 terminal/backend live (conditional real acceptance)** | `TestLiveExecWS`, `TestLiveLoginSSH`, `TestLiveLoginWS` | Real `exec -b ws` against KoKo's WebSocket terminal and real interactive `login -b ssh`/`-b ws` under a real local PTY (shell marker, clean exit, Ctrl+] exit, bounded timeouts). | Anything when `JMS_E2E=1` + `JMS_TEST_*` (including OTP and asset) are absent. No fake WebSocket or login terminal exists; those paths are live-only. |
| **P1 transfer live (conditional real acceptance)** | `TestLiveSFTPDirectRoundTrip`, `TestLiveSFTPRecursiveSkipHidden`, `TestLiveSFTPRelay`, `TestLiveSSHPipeRsyncUpload` | Real SFTP upload/download with default md5, recursive `--skip-hidden`, same-asset relay, and real local rsync upload via `jms ssh-pipe`. Cleanup removes only exact generated `jms-p1-xfer-*` paths. | Anything when prerequisites are absent, or when local rsync/`ssh-pipe`/CLI relay is unavailable (clean skip = BLOCKED). No fake transfer backend exists. Cross-server relay and rsync download are out of scope. |
| **Real OS keyring (conditional real integration)** | `internal/config TestSystemKeyringIntegration`; `TestLiveConfigAddInteractiveKeyring` | Real OS keyring Store workflow including `Update` (unique test service) and real CLI keychain add/update flow (real HOME, temp config, unique alias). | Anything under CI/CD or without a usable desktop keyring: these **SKIP** before touching the keychain. |

The fake accepts only the documented protocol, records protocol deviations as
failures, and tracks every credential it sees for leak scanning. It is
deliberately strict: a fake-test failure is either a CLI regression or a
contract mismatch to resolve with the lead.

## Not covered by this harness

- **Tunnel, `serve`, `forward` and `stat`**: no `TestLiveTunnel*`/`TestLiveStat*`
  tests, no fake tunnel/stat scenarios, and no e2e env vars for them. Real
  acceptance is in
  [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md) and
  [FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md); design,
  protocols, package-test scope and NOT RUN list are in
  [docs/tunnel.md](../docs/tunnel.md) (§10 "Code and test locations",
  §11 "Acceptance scope and NOT RUN").
- Package-level tunnel/stat tests are offline regression only, **not acceptance
  evidence**: `CI=1 go test ./internal/stat ./internal/cli` and
  `CI=1 go test ./internal/tunnel/...`. `internal/tunnel/runtime`'s
  `ssh_e2e_test.go` binds loopback `127.0.0.1:2222` for a local fake KoKo and
  skips if busy; `internal/tunnel/rpc` PTY tests use a real local PTY on
  Linux/macOS. They use no `JMS_TEST_*` credentials. Security regression also
  includes `internal/jumpserver/revalidate_test.go` and
  `internal/tunnel/runtime/daemon_identity_test.go`.
- Also not exercised here: `cache status|clear`, `--via tunnel`, native
  `trz`/`tsz` transfers (`--trzsz`/`--no-trzsz`/`--download-path`), and
  `forward`/`stat`/`serve`. See the AUTH_CACHE, TRZSZ, FORWARD and TUNNEL
  checklists and [docs/usage.md](../docs/usage.md).
- **Windows live behavior**: no real Windows live runs; `cli_fake_exec_test.go`,
  `live_login_test.go` and PTY files are Linux/macOS build targets. CI's
  `windows-latest` job runs unit `vet`/`test`/`build` with `CI=1` only (no e2e,
  no keyring). Real checks: [WINDOWS_CHECKLIST.md](../testdata/acceptance/WINDOWS_CHECKLIST.md)
  and [TRZSZ_CHECKLIST.md](../testdata/acceptance/TRZSZ_CHECKLIST.md).

## Prerequisites

- Go **1.27.5+** (`go.mod`) with `go` on `PATH`. If the toolchain is in a
  non-standard location, prepend it to `PATH` and set `GOTOOLCHAIN=local`.
- A POSIX/Linux-like live asset for `TestLiveExecSSH` and the P1 live tests:
  the tests run `printf`, `exit` and `sleep` through the remote shell; login
  tests need an asset that permits an interactive shell; transfer tests need
  SFTP and writable asset HOME.
- A local `rsync` for `TestLiveSSHPipeRsyncUpload` (`/opt/homebrew/bin/rsync`
  or `rsync` on `PATH`); missing/unsupported -> clean SKIP (BLOCKED).
- Real keyring tests: macOS desktop, or a Linux desktop session with
  `DBUS_SESSION_BUS_ADDRESS` and a running Secret Service provider (for example
  `gnome-keyring-daemon` or `keepassxc --secret-service`).
- Node is needed only to regenerate `testdata/acceptance/*.yaml` fixtures
  (`node e2e/make-fixtures.mjs`); tests read the checked-in fixtures.

## Running

### Ordinary unit CI is unaffected

```bash
go test ./...          # e2e inert without JMS_E2E=1
make test              # CI=1 go test ./...
make test-race         # CI=1 go test -race ./...
```

`e2e` is gated by `JMS_E2E=1` in `TestMain`. Without it the package's tests
compile (catching harness syntax/type errors), print one stderr line and exit 0
without building the CLI, touching the network or reading any config:

```
e2e: skipped (set JMS_E2E=1 to run the P0/P1 black-box harness; see e2e/README.md)
```

`CI=1` makes real OS-keyring tests skip. CI (`.github/workflows/ci.yml`) runs
`CI=1 go test -race ./...` on Ubuntu and macOS and `CI=1 go test ./...` on
Windows, with no server credentials. `make e2e-fake` runs the local fake suite.

### Local fake suite (NOT acceptance evidence; no credentials, no network)

```bash
JMS_E2E=1 go test ./e2e -run '^TestFake' -v -count=1
make e2e-fake
```

`TestMain` builds `./cmd/jms` into a temp dir (120s build timeout). Set
`JMS_E2E_BIN=/abs/path/to/jms` to use a prebuilt binary (must exist and not be
a directory, else `TestMain` exits 2). Every test gets temp XDG dirs and a temp
`--config`; all except the CLI keychain test also get a fresh temp HOME, so the
user's default config is never touched.

Fake exec tests bind `127.0.0.1:2222` because the SSH backend hard-codes KoKo
port 2222. If that port is busy, `TestFakeExecSSH` skips with a clear message
instead of giving a false result; a skip is not a pass for exec.

### Live-server suite (credentials supplied transiently)

Live tests are driven only by these variables, **never** by the installed CLI's
config, secret files or keychain:

| Variable | Required | Meaning |
| --- | --- | --- |
| `JMS_TEST_HOST` | yes | JumpServer base URL or hostname (e.g. `https://jump.example.com`). Passed to the temp config as `host`. |
| `JMS_TEST_USERNAME` | yes | JumpServer login username. |
| `JMS_TEST_PASSWORD` | yes | JumpServer login password. Only written to the temp config / PTY input; never to CLI argv or child env. |
| `JMS_TEST_OTP` | per test | Base32 TOTP **secret** (not a 6-digit code). Required by `TestLiveMFAWithOTP`, `TestLiveConfigAddInteractiveAES`, all `requireLiveP1` tests (WS exec, login, all four transfer tests) and the CLI keychain test; optional for `TestLiveLS` and `TestLiveExecSSH`. |
| `JMS_TEST_ASSET` | per test | Existing, safe POSIX asset name. Required for `TestLiveExecSSH` and all P1 live tests (login tests need an interactive shell); optional for `TestLiveLS` (enables the keyword-search subtest) and `TestLiveConfigAddInteractiveKeyring` (enables the SSH-exec sub-check). |

```bash
# Supply these transiently (shell or private env file); never commit them and
# avoid `set -x` / shell history.
JMS_E2E=1 \
JMS_TEST_HOST="https://jump.example.com" JMS_TEST_USERNAME="alice" \
JMS_TEST_PASSWORD="..." JMS_TEST_ASSET="<asset>" JMS_TEST_OTP="..." \
go test ./e2e -run '^TestLive(LS|MFAWithOTP|ConfigAddInteractiveAES|ExecSSH)$' -v -count=1

# P1 terminal/backend live (real server + real local PTY; OTP and asset required):
JMS_E2E=1 go test ./e2e -run '^TestLive(ExecWS|LoginSSH|LoginWS)$' -v -count=1

# P1 transfer live (real SFTP + local rsync; OTP and asset required):
JMS_E2E=1 go test ./e2e -run '^TestLive(SFTPDirectRoundTrip|SFTPRecursiveSkipHidden|SFTPRelay|SSHPipeRsyncUpload)$' -v -count=1

# CLI keychain test (separate, gated; run explicitly once on a desktop):
JMS_E2E=1 go test ./e2e -run '^TestLiveConfigAddInteractiveKeyring$' -v -count=1
```

Running the whole package (`JMS_E2E=1 go test ./e2e -v -count=1`) with live
credentials on a desktop also runs the keychain test whenever its gates pass;
use `-run` to select suites if that is not intended.

Notes:

- `go test` may print package paths; the harness never prints a `JMS_TEST_*`
  value, and failure messages show only redacted CLI output. The child CLI never
  receives `JMS_TEST_*` (or inherited `JMS_*`): normal live tests use a rebuilt
  temp-HOME environment; the keychain test keeps real HOME but uses a temp
  config and unique alias, passing only keyring/session plumbing.
- Missing required variables produce `SKIP` with the missing **names**, not
  values; treat that as blocked, not passed. If credentials are present but the
  server is unreachable or TLS fails, the tests **fail** and print the clean CLI
  error; record the exact command and error and do not claim the live path passed.
- Live tests write only a temp v1 config under `t.TempDir()` (`0600`), never the
  user's config, and re-check bytes/mode after live commands. Time bounds: CLI
  run 90s; rsync upload 120s; CLI build 120s; interactive config add 60s live /
  30s fake / 120s keychain; cleanup CLI 30s; live login marker 45s and exit 15s.
  Timeout or abnormal termination kills the child and reports redacted output.

### Environment variable summary

| Variable | Default | Effect |
| --- | --- | --- |
| `JMS_E2E` | unset | Must be `1` to run any e2e test. Otherwise `TestMain` prints the skip notice and exits 0 without building the CLI. |
| `JMS_E2E_BIN` | unset | Path to a prebuilt `jms` binary. When unset, `TestMain` runs `go build -o <tmp>/jms ./cmd/jms` from the repo root. |
| `JMS_TEST_*` | unset | Live-server inputs (table above). Never forwarded to the CLI child; values never printed. |
| `CI`, `GITHUB_ACTIONS`, `GITLAB_CI`, `JENKINS_URL`, `CIRCLECI`, `BUILDKITE`, `TF_BUILD`, `CODEBUILD_BUILD_ID`, `TRAVIS`, `DRONE`, `TEAMCITY_VERSION`, `AZURE_PIPELINES` | unset | Any one set makes the real-keyring tests skip **before** any keychain access. |
| `DBUS_SESSION_BUS_ADDRESS` | unset | On Linux, required for real-keyring tests; absent -> skip. |

No other environment variable is honored. There is no opt-in variable for real
keyring tests (`JMS_TEST_KEYRING` is obsolete), and no e2e variable exists for
tunnel/`serve`/`forward`/`stat`.

## Real OS keyring tests

The strict isolation rules exist because a temp HOME with the real macOS
keychain produced an `"A keychain cannot be found to store '<id>:password'"`
dialog. **Never run the CLI against the real system keyring with a temp HOME**,
and never automate real-keychain access without the gates below.

### 3a. Package integration: `TestSystemKeyringIntegration` (auto on desktop)

`internal/config/keyring_system_test.go` is a **real** keyring test (not a
fake) that runs by default on macOS/Linux desktops with no opt-in env var.
Before any keychain access it skips if: any CI/CD marker is set (env table
above); the OS is not macOS/Linux or on Linux `DBUS_SESSION_BUS_ADDRESS` is
unset; or a preflight on the **unique throwaway service**
`jms-cli-test-<pid>-<nanos>` (never production `jms-cli`, real HOME) cannot
`Set`/`Get`/`Delete` one exact probe account.

Workflow (temp config, dummy non-real credentials): `Add(BackendKeyring)`
stores metadata only (`credential_backend: keyring`, opaque `id`, no
password/OTP, `0600`) and `Resolve` returns the dummy credentials;
`Migrate(BackendAES)` writes a fresh ID + `enc:v1:` and removes the old keyring
accounts; `Migrate(BackendKeyring)` returns to metadata-only YAML with a fresh
ID whose exact `<id>:password`/`<id>:otp` accounts resolve to the original
values; `Update` replaces host/username/password/OTP under a fresh ID and
removes the superseded exact accounts; `Update(ClearOTPSecret)` rotates the ID
again while keeping the password and removing the OTP account; `Remove` (plus
a separate keyring-backed `Add` + `Remove`) deletes metadata and the exact
accounts. `t.Cleanup` deletes only accounts this run created (best-effort): no
`DeleteAll`, no service enumeration, no alias/host selectors; the user's real
config is untouched (temp `--config`).

```bash
go test ./internal/config -run '^TestSystemKeyringIntegration$' -v -count=1
CI=1 go test ./internal/config -run '^TestSystemKeyringIntegration$' -v -count=1  # CI gate: no keychain access
```

Last recorded result (2027-01-02, macOS desktop, extended with `Update`):
**PASS** in 1.12s; 11 exact accounts tracked; no cleanup errors; both Store
migration directions and keyring `Update` (rotate secrets/host, then clear
OTP) passed; `CI=1` skipped before any keychain access. The previous
2026-12-27 run (7 accounts, no `Update`) also passed. Linux Secret Service
remains **NOT RUN / blocked**. Evidence:
[CHECKLIST.md](../testdata/acceptance/CHECKLIST.md) item A5.

### 3b. CLI live keychain test: `TestLiveConfigAddInteractiveKeyring`

`e2e/cli_live_keyring_test.go` skips before any keychain access unless: no
CI/CD marker is set (checked first); `JMS_E2E=1` and
`JMS_TEST_HOST`/`USERNAME`/`PASSWORD`/`OTP` are present; the OS is macOS/Linux
(Linux also needs a D-Bus session bus); and a unique-service preflight
(`jms-cli-e2e-test-<pid>-<nanos>`, exact probe `Set`/`Get`/`Delete`) succeeds.
`JMS_TEST_ASSET` enables the extra SSH-exec sub-check; otherwise it still
verifies interactive `config add`, interactive in-place `config update` (fresh
generated ID, backend/default preserved), `config list` and `ls`.

Isolation and cleanup:

- **Real HOME is preserved** for the CLI child (never temp HOME); only
  `--config` and XDG dirs are temp. No `JMS_*` env is forwarded; credentials
  enter only via PTY prompts.
- Unique alias `e2e-kr-<hex>`; the Store generates a random 32-hex opaque ID.
  Only that generated ID's exact `<id>:password`/`<id>:otp` accounts are
  created/deleted (the update step rotates the generated ID). Verification is
  **CLI-only** (`config add`, `config update`, `config list`, `ls`, optional
  `exec`, `config remove`): never the `security` CLI (no `-w`), enumeration or
  `DeleteAll`.
- Cleanup always runs in `t.Cleanup` via `config remove -y` on this alias/temp
  config; if that fails or warns, the fallback deletes **only** the two exact
  accounts for the generated 32-hex ID (validated shape, read from this test's
  temp config) on service `jms-cli`. A cleanup warning fails the test.

```bash
# Opt-in real keychain CLI test (desktop, real HOME). Do NOT run routinely.
JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... \
JMS_TEST_OTP=... JMS_TEST_ASSET=... \
go test ./e2e -run '^TestLiveConfigAddInteractiveKeyring$' -v -count=1
```

Last recorded: 2027-01-02, **PASSED** (3.15s, unique alias/generated ID,
interactive add followed by in-place update, cleanup via `config remove -y`, no
warning). The earlier 2026-12-27 run (add-only) also passed. With credentials
absent it skips at the missing-variable gate; under `CI=1` it skips at the CI
gate. CLI-level real **migration** is not covered here (Store-level migration
both ways is covered by 3a); see
[CHECKLIST.md](../testdata/acceptance/CHECKLIST.md) items C5 and C9.

### Keyring naming and manual checks

Service `jms-cli`; the account is the opaque per-server `id` plus field, i.e.
`<id>:password` and, when configured, `<id>:otp` (alias/host are not part of
it). Check existence without revealing a value (manual/human runs only; exit 0
= present, non-zero = absent):

- macOS: `security find-generic-password -s jms-cli -a '<id>:password' >/dev/null 2>&1; echo $?`
  **Never** pass `-w`, which prints the secret.
- Linux: `secret-tool search service jms-cli >/dev/null 2>&1; echo $?` (items
  use `service=jms-cli`, `username=<account>`; discard output — it can include
  the secret).

If the keyring is usable (manual/owner run): YAML must contain no password/OTP
fields, `credential_backend: keyring`, and a persistent opaque `id`; `config
list`/`ls` must work; on macOS the lookups (no `-w`) must show the password/`otp`
entries; `config remove -y` must remove the entry. If the keyring is
unavailable/denied, an **explicit** `--credential-backend keyring` request must
fail cleanly (exit 1, keyring/backend explanation, no keyring-backed config);
record this only as environment evidence, not keyring success.

A manual/repro run is recorded in
[CHECKLIST.md](../testdata/acceptance/CHECKLIST.md) (B4/C5): run interactively
with the **real HOME** (never isolated/temp), a unique generated alias and temp
`--config`; never use `set -x` or `security -w`; clean up only with `config
remove -y` for that alias. The lead's 2026-12-27 manual path passed; the
automated checks in 3a and 3b remain the primary keyring evidence.

## What the tests assert (pass/fail criteria)

A test **passes** only when all its assertions hold. `go test` exit 0 with `ok`
means every non-skipped test passed; skipped live tests are not passes. Failure
output is redacted and names the offending stream; a "secret leaked" failure
means a known credential appeared verbatim in CLI output.

### CLI contract exercised

- **Commands/flags:** `config add|update|list|remove|set-default|migrate`, `ls`,
  `exec`, `login`, `sftp`, `ssh-pipe` (via rsync) with hidden `--config`,
  `-l debug`, and `--set-default`, `--credential-backend`, `-y`, `-q`, `-n`,
  `-b`, `-t`, `--account`, `-R`, `--skip-hidden`. Flags for `exec`/`login`
  appear before `<target>`; every token after an `exec` target is remote
  command text verbatim (including leading `-`). Target syntax is
  `<asset>[@server]`; the last `@` splits, `@server`/`server` for `ls`,
  leading/trailing `@` treated as asset text. Not every current flag is
  exercised (`--via`, `--protocol`, `--trzsz`/`--no-trzsz`, `--download-path`);
  [docs/usage.md](../docs/usage.md) is the complete reference. `config update`
  is exercised only by the opt-in live config tests (AES/keyring), plus the
  `internal/cli` regression tests; the local fake tests do not cover it.
- **Exit codes:** success `0`; runtime/auth/config/connection errors `1`;
  usage/unknown flag/subcommand `2`; remote non-zero exit `N` propagated as `N`
  (tested with 42, 7 and shell-missing 127). Timeout -> `1` and prompt return.
  `login` returns `0` after a clean remote-shell exit or a Ctrl+] disconnect.
  `-b ws` is a real backend; unknown backend names are a usage error (exit 2).
  `auto` tries SSH then WS only during connection setup. Usage errors must not
  contact the server (fake asserts zero auth/token calls).
- **stdout/stderr:** success sends remote stdout to stdout (one trailing
  newline) and remote stderr to stderr, never mixed. On non-zero remote exit,
  captured stdout **and** stderr go to stderr, stdout is empty, no generic
  `Error:` line. Logs and usage errors go to stderr only; failed commands never
  write stdout. **P0-L1:** KoKo delivers remote stderr best-effort and a fast
  non-zero exit can lose all output; the fake guarantees delivery and strict
  separation; live tests require the stdout marker and exit code but not remote
  stderr (if it arrives it must be stderr-only). See "Known live limitation".
- **P1 WebSocket output:** WS output is **merged** (no separate stderr); marker
  protocol may add shell echo. Real WS exec success requires exit 0 + unique
  marker in stdout; separation is never asserted. Immediate non-zero requires
  exit 42 and no generic `Error:`, not output.
- **P1 login (real PTY):** a real PTY drives `login -b ssh|ws`; a split `printf`
  probe marker must appear, then both `exit` and Ctrl+] (0x1d) must exit 0
  within bounds (marker 45s, exit 15s); on failure the child is killed and
  redacted output recorded; temp config stays byte-identical and `0600`.
- **P1 SFTP:** `jms sftp [flags] <src> <dst>` uses `<asset>[@server]:<path>`
  relative to HOME; exercised flags: `--config`, `-R/--recursive`, `--skip-hidden`
  (defaults `-j 4`, `--policy full`, `--split-policy seek`, `--chroot ./`, md5
  on). Live covers a random-binary md5-checked upload/download roundtrip, a
  recursive `-R --skip-hidden` upload whose downloaded-back tree must omit
  hidden files/dirs, and a same-asset relay of two remote specs with byte
  comparison. Exits 0, bytes match, no secret patterns, temp config
  unchanged/`0600`, generated relay paths cleaned. Relay skips as BLOCKED if
  reported unsupported; cross-server relay is not covered.
- **P1 ssh-pipe rsync upload:** local classic rsync (`/opt/homebrew/bin/rsync`
  or PATH) runs `-r -e "<jms> ssh-pipe --config <temp>"` to
  `<asset>@<server>:<unique-remote-dir>/` via classic `-l <asset> <server> <cmd...>`
  form. Requires rsync exit 0; rsync stdout must have no CLI logs
  (`level=INFO`/`msg=`), stderr no CLI `Error:`; files are verified by `jms sftp`
  downloads; only the exact generated dir is removed. Skips as BLOCKED if rsync
  is absent, `ssh-pipe` unsupported, or the binary/config path has whitespace.
  rsync download is **not** tested (upstream half-close limitation).
- **P1 remote-path cleanup:** transfer tests generate top-level relative names
  `jms-p1-xfer-<kind>-<randomhex>` in asset HOME, validate them (`jms-p1-xfer-`
  prefix, `[a-z0-9-]` only, no slash/`..`, max 120), and remove only those via
  the real CLI exec channel (`rm -f -- '<file>'`, `rm -rf -- '<dir>'`) in
  `t.Cleanup`; no wildcards, scanning or pre-existing files; failures reported.
- **Secrets:** configured password, OTP secret, TOTP codes, Bearer token,
  session cookie, CSRF cookie, connection-token IDs/values and `enc:v1:`
  ciphertext must never appear in stdout or stderr, including at `-l debug`.
  The harness collects these from the fake server and the live password/OTP
  secret, scans every stream, and also rejects `enc:v1:`, `Bearer ` and
  `jms_sessionid=` patterns. Failure output is redacted.
- **Config storage and migration:** new/updated config is v2 (`version: 2.x`,
  `default`, `servers.<alias>` with opaque `id`, `host`, `username`,
  `credential_backend`, AES-only `enc:v1:` password/optional OTP); explicit
  `--credential-backend aes` writes `0600`, no plaintext, no ciphertext in output.
  v1 plaintext and Python-compatible `enc:v1:` configs work (independent
  AES-256-GCM/PBKDF2 round-trip in `e2e/crypto_config_test.go`). `config list` is
  metadata-only (no rewrite/mode change/ciphertext/keyring resolution, even for
  a keyring fixture lacking an entry); reads never mutate config; malformed or
  missing config exits 1 unchanged/not created. `config migrate
  --credential-backend aes` on v1 encrypted/plaintext fixtures produces v2,
  preserves default/credentials (independent decryption), encrypts plaintext,
  keeps `0600`, prints no secrets.
- **Asset handling:** `ls` lists name/address; `-n` honors a limit; `-q` sends
  `search` and filters; unknown server exits 1 without login. `exec` resolves
  exact name over first search hit, selects `@USER`/named alias, prefers `ssh`,
  sends `protocol=ssh`/`connect_method=web_cli`/selected account to the token
  API, uses `JMS-{token.ID}`/token value as a one-use KoKo token, and runs the
  command over an SSH **exec** channel (fake rejects PTY).
- **MFA:** both `code == "mfa_required"` and `error == "mfa_required"` are
  accepted (fake subtests `mfa_code`, `mfa_error`, `mfa_both`); TOTP from the
  configured secret is submitted to `/api/v1/authentication/mfa/challenge/` as
  `{"type":"otp","code":...}` and accepted; MFA without a secret exits 1 cleanly
  with no challenge request; form-login session cookie is required; API 401 and
  a malformed `enc:v1:` value fail cleanly (the latter without server contact).
- **PTY `config add`:** fake and live: login validated before save, saved v2
  config, `0600` (new parent dir `0700`), independent decryption, default
  marker, list output, no secret/ciphertext in output; empty OTP stored as none.
- **Fake server facts:** validates documented shapes, records deviations, uses
  one-use KoKo tokens, runs commands via `/bin/sh -c` in a temp workdir, rejects
  `pty-req`, fails on any recorded violation (`assertClean`). Dated live
  results: [CHECKLIST.md](../testdata/acceptance/CHECKLIST.md),
  [P1_CHECKLIST.md](../testdata/acceptance/P1_CHECKLIST.md).

## Known live limitation (P0-L1): fast non-zero exit output is best-effort

Evidence from real runs on the authorized server (asset `<asset>`), 2026-12-27:

- **Remote stderr loss:** repeated `printf stdout; printf stderr >&2; exit 42`
  runs gave stdout marker + exit 42 always correct, but remote stderr was
  intermittently absent (2/5 missing); the Python reference showed it in only
  1/5 DEBUG runs. The existing Python CLI does not display remote stderr on
  non-zero exit.
- **Fast-exit loss of ALL output:** a later rerun showed the immediate pattern
  can lose **all** captured output (stdout and stderr) on KoKo; the Python
  reference lost stdout in 3/10 runs and `sleep 0.3` before exit restored it in
  8/8 runs. The remote **exit code was always reliable**.

Conclusion: on a fast non-zero exit, captured output delivery over KoKo's SSH
exec channel is upstream best-effort; the exit status is reliable and a short
delay before exit makes stdout reliable. This is not a jms-cli defect: the CLI
forwards whatever arrives, keeps stdout empty on non-zero exit, never mixes
streams, and propagates the exit code unchanged.

Harness policy:

- **Fake tests stay strict** (regression only): the fake delivers both streams;
  `TestFakeExecSSH/stderr_separation` and `exit_42` require both markers.
- **Live immediate non-zero exit** (`TestLiveExecSSH/remote_exit_code`): require
  exit 42, empty stdout, and no generic `Error:` line. Do **not** require
  captured stdout or stderr; any output that does arrive must be on stderr,
  never stdout. Delivery is logged.
- **Live delayed non-zero exit** (`TestLiveExecSSH/remote_exit_code_delayed`,
  `sleep 0.3` before `exit 42`): require exit 42, empty stdout, the remote
  stdout marker on stderr **exactly once** (no mixing/duplication), and no
  generic `Error:`. Remote stderr remains best-effort (stderr-only if delivered).
- **Live exit-0 stderr** (`TestLiveExecSSH/stderr_separation`): require exact
  remote stdout (so remote stderr cannot leak into it) and no captured stdout
  in stderr; a delivered stderr marker must be stderr-only, and a dropped one is
  logged, not failed.
- **P1 WS exec:** the same fast-exit limitation applies. `TestLiveExecWS`
  success delays 0.3s so KoKo can flush the marker; the immediate non-zero case
  does not require output; real WS output is merged (no separation assertion).

Primary evidence: [CHECKLIST.md](../testdata/acceptance/CHECKLIST.md).

## File map

- `harness_test.go` — `TestMain` gating/build (`JMS_E2E`, `JMS_E2E_BIN`),
  isolated child env, CLI runner (90s bound), secret redaction/scanning, fixture
  helpers; `config_add_steps_test.go` — shared PTY answer script for `config add`.
- `pty_session_test.go`, `pty_{darwin,linux,other}_test.go`,
  `pty_session_other_test.go` — real local PTY allocation and scripted
  interactive driver (Linux/macOS; other platforms skip).
- `proc_unix_test.go`, `proc_other_test.go` — `detachProcess` starts
  non-interactive CLI runs in a new Unix session so unexpected prompts fail
  fast; no-op elsewhere.
- `fake_jumpserver_test.go`, `fake_helpers_test.go` — fake JumpServer
  REST/form/MFA/token server, fake KoKo SSH exec server (port 2222, exec only;
  rejects PTY), shared setup and secret sync.
- `cli_fake_config_test.go`, `cli_fake_runtime_test.go`,
  `cli_fake_exec_test.go` — config fixture/list/migration/PTY add, `ls` and
  auth/MFA/error paths, full fake SSH exec contract, exit codes, timeout, usage
  errors (`cli_fake_exec_test.go` is Linux/macOS-only).
- `cli_live_test.go`, `cli_live_keyring_test.go` — env-gated P0 live acceptance
  (`TestLiveLS`, `TestLiveMFAWithOTP`, `TestLiveConfigAddInteractiveAES`,
  `TestLiveExecSSH`) and the gated CLI real-keychain test (preflight and
  exact-account cleanup fallback).
- `live_p1_test.go`, `live_login_test.go`, `live_transfer_test.go` — P1 live
  `exec -b ws` + `requireLiveP1` gate; real-PTY login driver (Linux/macOS);
  SFTP direct/recursive/relay and local rsync upload via `jms ssh-pipe` with
  exact remote-path cleanup.
- `crypto_config_test.go` — independent Python-compatible v1 AES/PBKDF2
  implementation + YAML reader for verifying CLI-written configs;
  `make-fixtures.mjs` — regenerates `testdata/acceptance/*.yaml` fixtures.
- `../testdata/acceptance/` — `CHECKLIST.md` (P0) and `P1_CHECKLIST.md`
  (P1 terminal/transfer) checklists, fixtures, skip conditions and results; plus
  related live records `TUNNEL_CHECKLIST.md`, `FORWARD_CHECKLIST.md`,
  `AUTH_CACHE_CHECKLIST.md`, `WINDOWS_CHECKLIST.md`, `TRZSZ_CHECKLIST.md` (not
  produced by this harness).
- `../docs/tunnel.md` — tunnel/`serve`/`forward`/`stat` design, protocols,
  package-test scope and NOT RUN list (Chinese: `docs/tunnel_zh.md`);
  `../docs/history.md` — condensed migration/history (replaces the former
  P0/P1 migration and issue-#10 records); `../DEVELOP.md` — architecture and
  repository-wide testing rules.

## Current status

- The harness has **not** added tunnel/`serve`/`forward`/`stat` e2e tests; the
  fake suite still exercises only the P0/P1 commands above. There are no
  tunnel/stat live harness tests to report as passing.
- Local verification when this README was updated (2027-01-01, Go 1.27.5,
  macOS; no live variables): `JMS_E2E=1 go test ./e2e -run '^TestFake' -v
  -count=1` -> 8 top-level `TestFake*` tests, 54 PASS lines including subtests,
  0 FAIL; `JMS_E2E=1 go test ./e2e -v -count=1` -> 54 PASS, 12 SKIP (4 P0 live +
  CLI keychain + 3 P1 terminal/backend + 4 P1 transfer), 0 FAIL. Local results
  are **not acceptance evidence**; no live, keychain, tunnel/forward or Windows
  acceptance was run for this audit.
- Dated real-server, keyring, tunnel/forward, Windows and trzsz results are in
  the checklists under [testdata/acceptance/](../testdata/acceptance/). Do not
  claim a live-server pass unless it was actually run with `JMS_TEST_*` (or the
  documented manual procedure) and recorded there; the default state of live
  items without credentials is **blocked**, not passed.
- Release and verification history: [docs/releases.md](../docs/releases.md) and
  [docs/history.md](../docs/history.md). Benchmark reports:
  [benchmarks/tunnel-forward/](../benchmarks/tunnel-forward/).
