# P1 terminal/backend + transfer acceptance checklist

Independent acceptance for the Go rewrite P1 terminal/backend surface:
`jms exec -b ws` (real KoKo WebSocket backend) and `jms login -b ssh|ws`
(real interactive PTY), plus the P1 transfer surface: `jms sftp` (direct
upload/download, recursive/skip-hidden, same-asset relay) and the
`jms ssh-pipe` rsync bridge (local rsync upload). Companion to `e2e/README.md`
and the P0 record in `CHECKLIST.md`.

## Purpose and evidence rules

- **Acceptance must use REAL resources**: the authorized real JumpServer (and
  KoKo SSH/WS/SFTP services), a real local PTY for `login`, and real local
  files/rsync for transfer. No fake output or fake backend may be used as
  acceptance evidence.
- Local fake tests (`TestFake*`) are regression/protocol checks only and are
  **not** acceptance evidence. There is no fake WebSocket server and no fake
  login terminal in the harness; real WS/login acceptance lives only in the
  conditional live tests and always skips when prerequisites are missing.
- A **SKIP** is BLOCKED, never PASS. A clean failure from the real CLI is
  recorded verbatim (redacted) and marked FAIL or BLOCKED as appropriate — it
  is never converted into a fake pass.
- The verifier did **not** run live or keychain tests for this task. The lead
  runs the commands below against the authorized server and records redacted
  results in the results table.

## Safety, isolation and cleanup

- Live tests are gated by `JMS_E2E=1` plus `JMS_TEST_HOST`,
  `JMS_TEST_USERNAME`, `JMS_TEST_PASSWORD`, `JMS_TEST_OTP` (base32 TOTP
  secret) and `JMS_TEST_ASSET` (existing safe POSIX asset that permits an
  interactive shell). Missing variables skip with variable **names** only;
  values are never printed.
- Credentials come only from `JMS_TEST_*` and are written to a temp v1 config
  under `t.TempDir()` (0600) for login/WS exec; no interactive config prompts
  are needed and credentials are never placed on argv. The child CLI does not
  receive `JMS_TEST_*`; its env is the harness temp-HOME env with explicit
  `--config <temp>`.
- No keyring is used or touched by any P1 live test. Do not include the CLI
  keyring test in P1 runs.
- No real user config or installed CLI config/secret file is read; every
  command passes `--config` pointing at a temp file created by the harness.
  The user's real config/keychain is never modified.
- PTY login tests use bounded timeouts: marker timeout 45s, exit timeout 15s;
  on failure the child is killed (`wait`/`Kill` and a deferred kill-safe wait)
  so CI can never hang. Temp dirs are cleaned by `t.TempDir()`.
- WS exec runs under the noninteractive harness (temp HOME, 90s harness
  guard); config reads must not mutate the temp config (bytes/0600 checked).
- Transfer tests use unique remote names `jms-p1-xfer-<kind>-<randomhex>`
  relative to the asset HOME (no leading slash; SFTP chroot default `./`).
  `t.Cleanup` removes ONLY those exact generated paths through the real CLI
  SSH exec channel (`rm -f -- '<file>'` or `rm -rf -- '<dir>'`), with strict
  name validation and no wildcards/scanning. Pre-existing files are never
  touched. If rare cleanup fails it is reported; tests never substitute fake
  transfer backends. The local rsync uses a temp source tree; `ssh-pipe`
  receives only the temp `--config`.

## Environment variables

| Variable | Required for P1 live | Meaning |
| --- | --- | --- |
| `JMS_E2E` | yes (`1`) | Enables the e2e package (TestMain gate). Without it `CI=1 go test ./e2e` is inert. |
| `JMS_TEST_HOST` | yes | Real JumpServer URL/hostname. |
| `JMS_TEST_USERNAME` | yes | Real login username. |
| `JMS_TEST_PASSWORD` | yes | Real login password (never printed/forwarded to child env). |
| `JMS_TEST_OTP` | yes | Base32 TOTP secret (not a one-time code); used in the temp config for MFA. |
| `JMS_TEST_ASSET` | yes | Existing POSIX asset (e.g. `home_server`) with an interactive shell and SFTP support (protocol `ssh` / connect_method `web_sftp`); used for WS exec, login and all transfer tests. |

Transfer tests additionally need a local executable `rsync` for the ssh-pipe
upload test (this host: `/opt/homebrew/bin/rsync` 3.4.4; test skips cleanly if
rsync or `ssh-pipe` is unavailable/unsupported). No new env var is required.

## Commands

```bash
export PATH=/tmp/jms-go-toolchain/go/bin:$PATH GOTOOLCHAIN=local

# 0. Harness compile / inert unit check (no network, no keyring, no live tests):
go vet ./e2e
CI=1 go test ./e2e

# 1. Local fake regression checks ONLY (NOT acceptance evidence; no WS fake):
JMS_E2E=1 go test ./e2e -run '^TestFake' -v -count=1

# 2. P1 live acceptance (REAL JumpServer + REAL local PTY; run by lead only):
JMS_E2E=1 \
JMS_TEST_HOST='https://jump.example.com' \
JMS_TEST_USERNAME='alice' \
JMS_TEST_PASSWORD='...' \
JMS_TEST_OTP='...' \
JMS_TEST_ASSET='home_server' \
go test ./e2e -run '^TestLive(ExecWS|LoginSSH|LoginWS)$' -v -count=1

# Individual P1 live tests:
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveExecWS$' -v -count=1
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveLoginSSH$' -v -count=1
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveLoginWS$' -v -count=1

# 2b. P1 transfer live acceptance (REAL SFTP + REAL local rsync via ssh-pipe):
JMS_E2E=1 \
JMS_TEST_HOST='https://jump.example.com' \
JMS_TEST_USERNAME='alice' \
JMS_TEST_PASSWORD='...' \
JMS_TEST_OTP='...' \
JMS_TEST_ASSET='home_server' \
go test ./e2e -run '^TestLive(SFTPDirectRoundTrip|SFTPRecursiveSkipHidden|SFTPRelay|SSHPipeRsyncUpload)$' -v -count=1

# Individual P1 transfer tests:
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveSFTPDirectRoundTrip$' -v -count=1
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveSFTPRecursiveSkipHidden$' -v -count=1
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveSFTPRelay$' -v -count=1
JMS_E2E=1 ...same env... go test ./e2e -run '^TestLiveSSHPipeRsyncUpload$' -v -count=1

# Preserved existing live P0 tests (run separately; not part of this P1 run):
JMS_E2E=1 ...same env... \
  go test ./e2e -run '^TestLive(LS|MFAWithOTP|ConfigAddInteractiveAES|ExecSSH)$' -v -count=1
```

Do not run the CLI keyring live test as part of P1 acceptance; it is gated and
documented in `e2e/README.md` §3b / `CHECKLIST.md`.

## Skip conditions and expected behavior

| Test | Behavior / expected pass criteria | Skip conditions |
| --- | --- | --- |
| `TestLiveExecWS/stdout_marker` | Real `jms exec -b ws <asset>@live <printf marker; sleep 0.3>`. Exit 0; unique marker present in **stdout**; no password/OTP/TOTP code/Bearer/cookie/`enc:v1:` in output; temp config unchanged/0600. Marker is assembled with `printf '%s'` pieces so shell echo cannot contain the full marker. WS output is merged — no stdout/stderr separation assertion. | `JMS_E2E != 1` (inert), missing any of `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET`. |
| `TestLiveExecWS/remote_exit_42_immediate` | Real `jms exec -b ws <asset>@live "printf ...; sh -c 'exit 42'"`. A subshell is used instead of a bare `exit 42` because the WS marker protocol appends `; __rc=$?; echo <marker>; echo __JMSRC:...` after the command — a bare `exit` would terminate the interactive shell before the marker/exit capture. Exit code 42; no generic `Error:` line. Immediate non-zero output is best-effort (P0-L1), so the marker is **not required** and stream routing is not asserted for WS. Marker delivery is logged. | same as above |
| `TestLiveLoginSSH/clean_exit` | Real `jms login --config <temp> -b ssh <asset>@live` under a real PTY. Remote shell marker from split `printf` probe must appear; then `exit` closes the remote shell and CLI exits **0** within the bounded exit timeout; no secrets/credential patterns; temp config unchanged/0600. | `JMS_E2E != 1`, missing `JMS_TEST_*` including OTP/ASSET; non-Linux/macOS build. |
| `TestLiveLoginSSH/ctrl_bracket_exit` | Same login; after marker, send Ctrl+] (0x1d). CLI must exit **0** within 15s (no hang); marker seen; no secrets. | same |
| `TestLiveLoginWS/clean_exit` | Same as SSH clean-exit but `-b ws`. WS output is merged; only the shell marker in the combined PTY stream is required. | same |
| `TestLiveLoginWS/ctrl_bracket_exit` | Same as SSH Ctrl+] exit but `-b ws`; CLI exits 0 within 15s. | same |
| Fake suite (`TestFake*`) | Regression only (not acceptance): SSH fake exec tests, config/list/auth etc. Obsolete "`-b ws` not implemented" assertions were removed; no fake WS backend is provided. | `JMS_E2E != 1`; port 2222 busy for fake KoKo exec tests (documented skip, not pass). |

### Marker, timeout and failure handling

- Login probe: the driver first waits for the CLI's `Starting interactive
  session; press Ctrl+] to exit` cue (fallback after 15s if wording changes),
  then sends `printf '\nJMS-LOGIN-%s\n' <random-tail>`, retrying every 1.5s
  (up to the 45s marker timeout) to avoid depending on prompt wording or
  auth/asset timing. The leading newline prevents PTY line-wrap splitting and
  `%s` keeps the full marker out of shell echo. Only remote `printf` output
  produces the contiguous marker.
- After the marker, login exits via `exit\n` or raw Ctrl+] byte `0x1d`; wait is
  bounded at 15s. Any marker timeout, early CLI exit, exit timeout or nonzero
  CLI exit kills the child and fails with the redacted PTY output (never
  hangs, never fakes a result). If the asset/server cannot provide a POSIX
  interactive shell, record the exact clean failure and mark the item
  **BLOCKED** instead of substituting fake behavior.
- WS success adds `sleep 0.3` before exit so KoKo can flush output; WS
  immediate non-zero exit does not require captured output (P0-L1). WS
  marker-protocol shell echo is tolerated because the marker is assembled
  from `%s` pieces; exit code is the reliable non-zero signal.
- Terminal state restoration is owned by the CLI console relay; from the PTY
  harness we can only assert bounded exit 0 after clean exit/Ctrl+] and no
  hang. Raw-mode restoration itself is covered by the CLI/console package
  tests, not by this black-box PTY check.

## Known limitations / notes

- **WS merged output:** real KoKo WS has no separate remote stderr channel.
  `TestLiveExecWS` requires the marker in stdout on success and deliberately
  does not assert stdout/stderr separation or a particular stream for
  non-zero output. SSH separation assertions remain in `TestLiveExecSSH` and
  fake/WS protocol tests.
- **Fast-exit output limitation (P0-L1):** immediate non-zero exit can lose
  captured stdout/stderr on KoKo; the exit code is reliable. WS success uses a
  0.3s delay; immediate WS non-zero does not require output.
- **Login under WS/SSH** requires an asset with a POSIX shell and KoKo
  interactive support; the remote prompt/banner wording is intentionally not
  asserted (only the unique marker). Asset `JMS_TEST_ASSET` must be safe for
  harmless `printf`, `exit`, and interactive login.
- **CLI/login/WS implementation may still be landing** while this harness is
  prepared (see mismatch log below). Tests are written against the P1
  contract; re-inspect and adapt only the harness if actual flags/output
  differ, and report contract/implementation mismatches.

## P1 transfer acceptance (SFTP + ssh-pipe)

Real resources only: the authorized JumpServer via `JMS_TEST_*`, real local
files under `t.TempDir()`, and the real local rsync for the ssh-pipe test. No
fake SFTP/bridge backend is used; engine/bridge unit tests with an in-process
test SSH server are regression only and never acceptance evidence.

Remote isolation and cleanup rules:

- Every remote artifact is a fresh top-level relative name
  `jms-p1-xfer-<kind>-<randomhex>` in the asset HOME (no leading slash; SFTP
  chroot default `./`). Nothing else is read, overwritten or removed.
- `t.Cleanup` removes only the exact generated names through the real CLI SSH
  exec channel: `rm -f -- '<file>'` for generated files and
  `rm -rf -- '<dir>'` for generated directories. Names are strictly validated
  (`jms-p1-xfer-` prefix, `[a-z0-9-]` only, no slash/`..`) before any cleanup
  command is built; there are no wildcards or directory scans.
- Cleanup runs even if the test fails after creating remote paths. A cleanup
  failure is logged/reported; the test never silently ignores it. If the
  network dies before cleanup, the only possible leftovers are those exact
  unique names (never pre-existing files).
- Temp config is created from `JMS_TEST_*` in a temp HOME with `--config
  <temp>`; no keyring, no real config, no `JMS_TEST_*` forwarded to children.
  Transfer tests require `JMS_E2E=1` + `JMS_TEST_*` including OTP and asset
  (shared P1 gate) and skip before any network activity otherwise.

### Transfer behavior and expected evidence

| ID | Test | Real operation | Expected pass evidence | Skip / blocked conditions |
| --- | --- | --- | --- | --- |
| P1-T1 | `TestLiveSFTPDirectRoundTrip` | Generate 8 KiB random local file; `jms sftp <local> home_server@live:jms-p1-xfer-file-<hex>` (default md5 verification); `jms sftp home_server@live:<same remote> <different local>`; cleanup exact remote file via CLI exec `rm -f`. | Both CLI exits 0; downloaded bytes equal uploaded bytes; no password/OTP/TOTP/Bearer/cookie/`enc:v1:` patterns; temp config unchanged and 0600. | Missing `JMS_E2E`/`JMS_TEST_*` (incl. OTP/asset). A real CLI/SFTP failure is a clean FAIL, not skipped. |
| P1-T2 | `TestLiveSFTPRecursiveSkipHidden` | Local tree: visible top file, `sub/` visible file, hidden top file, hidden nested file, `.hiddendir/` file. Upload `jms sftp -R --skip-hidden <localDir> home_server@live:jms-p1-xfer-dir-<hex>`; download back `jms sftp -R home_server@live:<remoteDir> <newLocalDir>` **without** `--skip-hidden`; cleanup exact remote directory `rm -rf -- '<remoteDir>'`. | Both exits 0; visible top + nested files downloaded with exact content; all hidden files/dir absent from downloaded tree (therefore absent remotely); temp config unchanged/0600. | Same as T1. If directory transfer hits a remote/server limitation, record exact redacted failure and mark BLOCKED — no fake fallback. |
| P1-T3 | `TestLiveSFTPRelay` | Local random 4 KiB file -> `jms sftp` upload to `home_server@live:jms-p1-xfer-relay-src-<hex>` -> same-asset relay `jms sftp home_server@live:<src> home_server@live:jms-p1-xfer-relay-dst-<hex>` -> `jms sftp` download destination -> compare bytes; cleanup both exact generated files with `rm -f`. | Relay CLI exit 0; downloaded destination bytes equal original; no secret patterns; temp config unchanged/0600. | If CLI reports relay not supported/not implemented yet, test SKIPs with the exact redacted error → record **BLOCKED / NOT RUN**, never pass. Cross-server relay is not covered (one authorized server/asset). |
| P1-T4 | `TestLiveSSHPipeRsyncUpload` | Local temp tree with top-level + nested file (unique names/content). Run local rsync: `rsync -r -e "<jms> ssh-pipe --config <temp>" <localDir>/ home_server@live:jms-p1-xfer-rsync-<hex>/`. Require rsync exit 0; verify both files by `jms sftp` downloads and byte comparison; cleanup exact remote directory `rm -rf -- '<remoteDir>'`. | rsync exit 0; rsync stdout not polluted by CLI log lines (`level=INFO`/`msg=`); rsync stderr has no CLI `Error:` fatal line; downloaded files match local bytes; no secret patterns; temp config unchanged/0600. | Test skips if no local rsync found or `ssh-pipe` command is missing/unsupported/not implemented (record BLOCKED with exact redacted output). Do not fake. |
| P1-T5 | Cross-cutting safety across T1–T4 | Check every CLI/rsync output for configured password/OTP/TOTP codes/Bearer/session cookie/`enc:v1:`; check temp config bytes + 0600; cleanup exact generated names. | No secret/credential pattern in any captured output; config unchanged/0600; cleanup succeeds for every generated path (failure logged/failed test). | N/A — asserted inside each test. |

### Transfer results table (lead updates after real run)

Status values as above: **PASS / FAIL / BLOCKED / NOT RUN**. Never copy fake or
local engine-test results here.

| ID | Item | Status | Redacted evidence / notes |
| --- | --- | --- | --- |
| P1-T1 | `TestLiveSFTPDirectRoundTrip` (default md5) | **PASS (lead real run, 2026-12-27)** | Real CLI upload+download with default md5 verification passed in ~4.52s; 8 KiB random bytes matched; temp config unchanged/0600; exact remote file cleanup succeeded. |
| P1-T2 | `TestLiveSFTPRecursiveSkipHidden` | **PASS (lead real run, 2026-12-27)** | Real recursive upload with `--skip-hidden` and recursive download passed in ~4.50s; visible top/nested files matched; hidden files and `.hiddendir` absent; exact remote directory cleanup succeeded. |
| P1-T3 | `TestLiveSFTPRelay` (same-asset) | **PASS (lead real run, 2026-12-27); cross-server NOT RUN** | CLI relay wired; real same-asset relay (`home_server@live` → `home_server@live`) passed in ~8.80s with downloaded bytes matching and exact cleanup. Cross-server relay remains untested because only one authorized server/asset is configured. |
| P1-T4 | `TestLiveSSHPipeRsyncUpload` | **PASS (lead real run, 2026-12-27)** | Real local `/opt/homebrew/bin/rsync` 3.4.4 upload via `ssh-pipe` passed in ~5.63s; rsync exit 0; both uploaded files verified by SFTP download byte-for-byte; rsync stdout had no CLI log pollution; cleanup succeeded. rsync DOWNLOAD remains excluded (upstream half-close limitation). |
| P1-T5 | Cleanup/config/no-secret checks | **PASS (asserted inside T1–T4)** | No secret/credential patterns reported; temp config unchanged and 0600; cleanup failures would fail/log the test; none observed in the final run. |

### Transfer limitations (recorded)

- **Cross-server relay is blocked**: only one authorized server/asset is
  configured (`home_server@live`); same-asset relay is the only real relay
  coverage. A second configured server/asset is required for cross-server
  acceptance.
- **rsync download is out of scope**: the known upstream rsync-over-ssh-pipe
  half-close limitation (>4KB downloads may hang) is excluded from the P1
  migration gate; only rsync upload is tested. Use `jms sftp` for downloads.
- **rsync flavor**: the test targets the documented local classic rsync 3.4.4
  (`/opt/homebrew/bin/rsync`), which invokes `-e` as `-l <asset> <server>
  <remote command...>`. A host with openrsync or a different remote-shell
  argument convention may need the openrsync form tested separately.
- **SFTP flags**: default md5 verification and chroot `./` are exercised.
  `--no-verify`, `--policy files_only`, `--split-policy split-files`, `-j`,
  `--account`, `--protocol` are engine/unit-test areas and are not claimed as
  live acceptance here.
- **Directory layout**: the transfer engine copies the contents of the local
  directory into the remote directory (visible top + nested paths directly
  under `<remoteDir>`); tests assert that layout.
- **Cleanup depends on the network**: if the connection is lost after upload
  and before cleanup, the exact unique generated path may remain; cleanup
  failure is reported and can be removed manually with
  `rm -rf -- 'jms-p1-xfer-...'` for that exact generated name only.
- **Binary/terminal output**: SFTP/verify progress goes to CLI stderr; rsync
  stdout is checked for CLI log pollution. Remote `cat` output is not used for
  verification because of the P0-L1 fast-exit output limitation.

## Implementation inspection / mismatch log

- **2026-12-27 (harness prep):** `internal/cli/login.go` (`login [flags]
  <target>`, `-b auto|ssh|ws`, `--account`, `--protocol`, hidden `--config`),
  `internal/cli/backend.go` (`auto|ssh|ws`, `websocket` alias), `console.Relay`
  (Ctrl+] 0x1d, raw mode, resize, restore) and SSH interactive support were
  present. At that check:
  - `internal/transport/ws` did **not** exist yet, so `exec -b ws` / `login
    -b ws` could not open a WebSocket terminal.
  - The CLI binary imported no backend package (no `internal/transport/ssh`
    or ws import), so the transport registry was empty: `exec` failed with
    `transport: unknown backend: ssh` / auto `no backend available`. This was
    reported to the lead; re-run the fake/compile checks after backend
    registration lands.
  - Login logs `Starting interactive session; press Ctrl+] to exit` and
    returns 0 when the relay returns nil; the PTY driver does not depend on the
    exact wording (it retries the split printf probe).
- Re-inspect this section and update it once CLI/WS/login are complete. The
  verifier does not edit production code.

### 2026-12-27 (later inspection — CLI/WS/login landed)

- Backend registration is now wired via `internal/cli/backends.go` (blank
  imports of `internal/transport/ssh` and `internal/transport/ws`), and
  `cmd/jms/main_test.go` asserts both are linked. The earlier "unknown
  backend: ssh / no backend available" failure is resolved in the current
  worktree.
- `internal/transport/ws` landed (`ws.go`, `execute.go`, `interactive.go`):
  WS output is cleaned/merged into `Stdout`; `Execute` appends
  `; __rc=$?; echo <marker>; echo __JMSRC:${__rc}__` and waits for the marker
  twice; interactive uses `console.Relay` (Ctrl+], resize, restore).
  Consistent with this harness: WS success marker is split through `printf %s`
  (no echo false-positive); non-zero uses `sh -c 'exit 42'` so the shell
  survives for the marker/exit capture; no stdout/stderr separation assertion
  is made for real WS.
- `jms login --help` / `exec --help` in the current build match the contract
  (`login [flags] <target>`, `-b auto|ssh|ws`, `websocket` alias,
  `--account`, `--protocol`, hidden `--config`; `exec` flags before target,
  rest remote command). `cmd/jms` and `internal/cli` unit tests passed locally.
- **Finding (not e2e scope, later check):** the earlier `ws_test.go:540`
  compile error is gone, but `go test ./internal/transport/ws` now fails with
  `TestHeartbeatContinuesDuringLongExecute` panicking (`close of closed
  channel` at `ws_test.go:925`). `go build ./cmd/jms` and the e2e harness are
  unaffected; WS package unit tests still need a fix/rerun before claiming WS
  backend unit-test readiness. Reported to the lead.
- Real-server P1 behavior (WS exec/login, SSH login, Ctrl+] exit) has **not**
  been run by the verifier; the items remain NOT RUN below.

### 2026-12-27 (transfer harness — CLI sftp/ssh-pipe landed)

- `internal/cli/sftp.go` matches the documented P1 surface: hidden
  `--config`, `--account`, `-j/--parallel` default 4, `-p/--policy`,
  `--split-policy` default seek, `--chroot` default `./`, `--no-verify`,
  `-R/--recursive`, `--skip-hidden`; `<src> <dst>` with direction detected;
  status/verification lines to stderr, completion summary to stdout; remote
  spec `<asset>[@server]:<path>`; default md5 verification.
- **Relay mismatch (resolved after harness preparation):** at that inspection
  point `jms sftp` explicitly rejected remote-to-remote specs with exit 1 and
  the help text "Remote-to-remote relay is not implemented in this build".
  `TestLiveSFTPRelay` detected this in `sftp --help` and skipped early as
  BLOCKED/NOT RUN, before uploading anything. Relay was wired afterward and
  the lead's real same-asset relay run passed (see final results below).
  Cross-server relay remains untested (one authorized asset).
  The relay engine (`internal/transfer/relay.go`) is committed; its
  local/fake-server tests are regression only, not acceptance.
- `internal/cli/sshpipe.go` matches the contract: manual flag parsing,
  classic `-l <asset> <server> <remote cmd...>` and openrsync
  `<asset>@<server> <remote cmd...>` forms, `--config`/`--log-level` only
  before the first positional, stdout protocol-only, single
  `jms ssh-pipe: fatal: ...` line on failure with exit 1.
  `TestLiveSSHPipeRsyncUpload` uses `-e "<jms> ssh-pipe --config <temp>"` with
  target `<asset>@live:<dir>/` (classic rsync 3.4.4 invokes
  `-l <asset> <server> ...`), requires rsync exit 0, checks stdout for CLI log
  pollution, verifies files via `jms sftp` downloads, and cleans up only the
  generated remote dir.
- Offline checks (verifier, no live/rsync/keychain): `go vet ./e2e` clean;
  `CI=1 go test ./e2e` inert `ok`; full no-credential e2e 54 PASS, 12 SKIP,
  0 FAIL (all P1 transfer tests skip missing creds; dummy-env run confirmed
  OTP-gate skip before network). `cmd/jms` builds. Transfer live tests remain
  **NOT RUN** pending lead's real run.

## P1 results table (lead updates after real run)

Status values: **PASS** (real run, criteria met), **FAIL** (real run, criteria
not met; include exact redacted error), **BLOCKED** (could not validate: missing
prereq/asset interactive limitation; record exact redacted output and reason),
**NOT RUN** (pending). Never copy fake results into this table.

| ID | Item | Expected evidence | Status | Redacted evidence / notes |
| --- | --- | --- | --- | --- |
| P1-0 | Harness compile/inert checks (`go vet ./e2e`, `CI=1 go test ./e2e`) | vet clean; `ok` inert, no network/keyring | **PASS (verifier, 2026-12-27)** | `go vet ./e2e` clean; `CI=1 go test ./e2e` → `ok ... 0.339s` (inert; no CLI build/network/keyring). |
| P1-1 | `TestLiveExecWS/stdout_marker` | exit 0, marker in stdout, no secret patterns | **PASS (lead real run, 2026-12-27)** | Real `exec -b ws` returned exit 0 with the unique marker in stdout; no secret leaks; temp config unchanged/0600. Subtest ~1.42s. |
| P1-2 | `TestLiveExecWS/remote_exit_42_immediate` | exit 42, no generic `Error:`; output optional | **PASS (lead real run, 2026-12-27)** | Exit 42 propagated; no generic `Error:` line; marker was delivered on this run (not required); subtest ~1.17s. |
| P1-3 | `TestLiveLoginSSH/clean_exit` | shell marker, `exit`, CLI exit 0 within bounds | **PASS (lead real run, 2026-12-27)** | Real PTY login -b ssh: marker_seen=true, exit=0, elapsed 2.33s. |
| P1-4 | `TestLiveLoginSSH/ctrl_bracket_exit` | shell marker, Ctrl+] (0x1d), CLI exit 0 within bounds | **PASS (lead real run, 2026-12-27)** | Real PTY login -b ssh: marker_seen=true, exit=0, elapsed 1.23s after Ctrl+]. |
| P1-5 | `TestLiveLoginWS/clean_exit` | shell marker, `exit`, CLI exit 0 within bounds | **PASS (lead real run, 2026-12-27)** | Real PTY login -b ws: marker_seen=true, exit=0, elapsed 1.42s. |
| P1-6 | `TestLiveLoginWS/ctrl_bracket_exit` | shell marker, Ctrl+] (0x1d), CLI exit 0 within bounds | **PASS (lead real run, 2026-12-27)** | Real PTY login -b ws: marker_seen=true, exit=0, elapsed 1.33s after Ctrl+]. |
| P1-7 | Existing live SSH/MFA/AES suite preserved | previous P0 live expectations still pass | **PASS (lead final integrated run, 2026-12-27)** | Reran live LS, MFA, interactive AES config add, and SSH exec (stdout/stderr, immediate+delayed exit, timeout, unknown asset) after P1 integration; all passed. Prior evidence remains in `CHECKLIST.md`. |
| P1-8 | Fake protocol/regression suite (not acceptance) | `TestFake*` green; local engine/bridge tests are regression only | **PASS (verifier, regression only)** | `JMS_E2E=1 go test ./e2e -run '^TestFake' -v -count=1` → 54 PASS, 0 FAIL. Full no-cred run after adding transfer tests: 54 PASS, 12 SKIP (8 previous + 4 transfer), 0 FAIL, 3.665s; dummy-env run confirmed transfer tests skip at missing `JMS_TEST_OTP` before any network/rsync. **Not acceptance evidence.** |

### Results / blockers record

Append one dated block per real P1 run. Never paste credentials or full
unredacted config/PTY output. Include the exact command with env values elided,
exit codes, elapsed time for login marker/exit, and whether the marker/exit
paths were observed.

- **2026-12-27 — P1 harness prepared (verifier):** tests and this checklist
  added; no live or keychain tests run. P1 live items are **NOT RUN / pending
  lead run**. No live pass is claimed.
- **2026-12-27 — verifier local checks (no live/keychain):** `go vet ./e2e`
  clean; `CI=1 go test ./e2e` inert `ok`; fake suite 54 PASS / 0 FAIL;
  full no-cred e2e 54 PASS, 8 SKIP, 0 FAIL; P1 live tests skip at
  `missing JMS_TEST_OTP` with dummy env and never contact the network. CLI/WS/
  login code landed and backend registration is wired; `internal/transport/ws`
  unit tests currently fail (`TestHeartbeatContinuesDuringLongExecute` panic,
  `ws_test.go:925`), reported. P1 live
  items remain **NOT RUN**; lead to run the commands above with real
  `JMS_TEST_*` on a desktop/authorized host and record redacted output.
- **2026-12-27 — lead real P1 terminal/backend run:** command
  `JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... JMS_TEST_OTP=... JMS_TEST_ASSET=home_server go test ./e2e -run '^TestLive(ExecWS|LoginSSH|LoginWS)$' -v -count=1`
  against the authorized JumpServer. Result: **PASS** for `TestLiveLoginSSH`
  (clean_exit + ctrl_bracket_exit), `TestLiveLoginWS` (both exit modes) and
  `TestLiveExecWS` (stdout marker + immediate exit 42). No secrets were
  reported by the harness scans; no keyring was touched. WS package unit tests
  were fixed by the backend owner before this run; the earlier
  `TestHeartbeatContinuesDuringLongExecute` failure is resolved (ws package
  race tests pass). Residual: This run validates the terminal/backend portion
  only; SFTP/ssh-pipe and the P0 SSH live suite are tracked separately.
- **2026-12-27 — verifier transfer harness checks (offline only):**
  `go vet ./e2e` clean; `CI=1 go test ./e2e` inert ok; full no-credential e2e
  54 PASS, 12 SKIP, 0 FAIL (P1 SFTP/rsync tests skip missing `JMS_TEST_*`;
  dummy-env run confirmed OTP-gate skip before network/rsync). CLI `sftp` and
  `ssh-pipe` landed and their help/options match the harness; relay is
  explicitly not implemented in the current CLI (`TestLiveSFTPRelay` skips as
  BLOCKED). No live/rsync/keychain tests run by verifier; transfer items
  remain **NOT RUN** pending lead's real run.
- **2026-12-27 — lead final real P0+P1 run (excluding keyring):** after relay
  CLI wiring and the test's whitespace-guard fix, built `bin/jms` and ran:
  `JMS_E2E=1 JMS_TEST_HOST=... JMS_TEST_USERNAME=... JMS_TEST_PASSWORD=... JMS_TEST_OTP=... JMS_TEST_ASSET=home_server go test ./e2e -run '^TestLive(LS|MFAWithOTP|ConfigAddInteractiveAES|ExecSSH|ExecWS|LoginSSH|LoginWS|SFTPDirectRoundTrip|SFTPRecursiveSkipHidden|SFTPRelay|SSHPipeRsyncUpload)$' -v -count=1`
  — **PASS** in ~43s. All P0 live tests still passed; WS exec; both SSH and
  WS interactive login clean-exit and Ctrl+]; direct SFTP binary roundtrip
  with md5; recursive + hidden exclusion; same-asset relay; and real rsync
  upload through `ssh-pipe` all passed. Transfer durations in that run:
  direct 4.52s, recursive 4.50s, relay 8.80s, rsync upload 5.63s. No keyring
  was touched. Cross-server relay remains untested (one authorized asset).
  rsync download remains excluded under the documented upstream KoKo
  half-close limitation.
