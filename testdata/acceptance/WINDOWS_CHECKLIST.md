# Windows client acceptance checklist

Independent acceptance for the Go implementation of the Windows **client**.
Windows assets, Windows arm64, and an asset-side Windows helper are out of
scope. The asset-side `jms serve` helper remains Linux/macOS.

- Host target: Windows 10 22H2 or Windows 11, amd64;
- terminals: Windows Terminal and the classic conhost (PowerShell/cmd window);
- server: a real authorized JumpServer/KoKo with the tunnel prerequisites for
  the tunnel checks;
- local tools: a real Windows build of `jms`, and a real rsync installation for
  the ssh-pipe checks.

Companion records: [CHECKLIST.md](CHECKLIST.md) (P0),
[P1_CHECKLIST.md](P1_CHECKLIST.md) (terminal/transfer),
[TUNNEL_CHECKLIST.md](TUNNEL_CHECKLIST.md) (tunnel), and
[e2e/README.md](../../e2e/README.md). Issue 1 is an unverified report from the
archived Python branch; it is background only and is not acceptance evidence.
No real credentials, OTP secrets, cookies, bearer tokens, connection tokens,
or copied configuration files may appear in this record.

## Purpose and evidence rules

- Prefer real resources: a real Windows console, real JumpServer/KoKo, real
  rsync/files, and a real Windows user profile. Unit tests, fake servers,
  in-memory sessions, and cross-compilation from macOS/Linux are regression
  evidence only.
- A **SKIP** is BLOCKED/NOT RUN, never PASS. Record a real failure, with
  secrets redacted, as FAIL.
- Real OS-keyring checks use the real user profile and a unique test service;
  never copy or enumerate unrelated credential-manager entries.
- Until a row is run on a real Windows machine it stays **NOT RUN**. The
  current development host is macOS and cannot validate Windows console,
  named-pipe, ACL, or Credential Manager behavior.

## Preconditions

- Build from a clean checkout with `CGO_ENABLED=0 GOOS=windows GOARCH=amd64`.
- Use a real Windows user profile; keep test configuration under a unique
  profile/config path unless the row explicitly tests the default location.
- Record the exact revision and `jms --version` output in every run. The local
  CLI and the asset helper used by tunnel must be the same build.

## Build and startup

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-1 | `go build -o bin\jms.exe .\cmd\jms` on Windows | Succeeds with `CGO_ENABLED=0`; produces a native Windows binary | NOT RUN |
| WIN-2 | `jms --version`, `jms --help` | Version and command help print without touching network/config | NOT RUN |
| WIN-3 | `jms help <command>` for all documented commands | Help renders; platform-unsupported behavior is explained | NOT RUN |

## Configuration, keyring, and authentication cache

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-4 | `config add` with keyring backend | Credential Manager stores the entries under the `jms-cli` service; YAML contains no plaintext secret | NOT RUN |
| WIN-5 | `config add` with AES backend, then resolve | AES encrypted secret round-trips; file is under `%APPDATA%\jms\config.yaml` by default | NOT RUN |
| WIN-6 | `config update`, `list`, `remove`, `migrate`, `set-default` | Preserve documented behavior and exit codes; no broad credential deletion | NOT RUN |
| WIN-7 | `jms ls` / `jms stat` with default config path and explicit `--config` | Works from `%APPDATA%`; explicit path wins | NOT RUN |
| WIN-8 | Auth cache warm hit/cold miss, `cache status`, `cache clear` | Cache is under the per-user local cache directory; clear removes only cache state | NOT RUN |
| WIN-9 | Inspect auth cache directory ACL and files | Only the current user (plus SYSTEM/Administrators as allowed) can read/write; reparse points are rejected | NOT RUN |
| WIN-10 | Concurrent Windows processes using the same auth cache | LockFileEx serialization works; no corrupt records or stuck lock | NOT RUN |

## Non-interactive SSH and WebSocket commands

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-11 | `jms exec` over SSH with stdout/stderr and non-zero remote exit | Streams stay separate; remote exit code propagates | NOT RUN |
| WIN-12 | `jms exec` over WS (`-b ws`) | Output/exit behavior matches the existing WS contract | NOT RUN |
| WIN-13 | Ctrl+C / termination during a non-interactive command | Command is cancelled, observed cleanup runs, no hanging process | NOT RUN |
| WIN-14 | `jms stat` with a fixed real audit window | Complete pagination validation and whitelist redaction match Unix | NOT RUN |

## SFTP and local paths

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-15 | Download to `C:\...` and upload from `C:\...` | Drive-qualified paths are treated as local, not as `<asset>:<path>` | NOT RUN |
| WIN-16 | Paths with spaces, Unicode, and nested directories | Transfer and chroot behavior match Unix rules | NOT RUN |
| WIN-17 | UNC path as a local side, where available | UNC local path is accepted where the OS permits it | NOT RUN |
| WIN-18 | Remote-to-remote `sftp` relay | Both endpoints resolve and transfer correctly | NOT RUN |
| WIN-19 | One-letter asset name ambiguity (`C:/path`) | Local path wins; `C@server:/path` addresses the remote asset | NOT RUN |
| WIN-20 | Recursive transfer, parallel workers, md5 verification, retries | Same transfer policy and summary as Unix | NOT RUN |

## ssh-pipe and local rsync

Environment note from the first Windows run: a cwRsync/Cygwin `rsync -e`
launched a native `jms.exe` with invalid Win32 stdin/stdout/stderr handles, so
no jms-side bridge can recover the pipe. **Do not use Windows rsync with
`ssh-pipe`**; use `jms sftp` or `--via tunnel` for transfers instead. jms
reports a clear diagnostic. This is an external rsync/launch limitation, not a
reason to mark the row PASS with Windows rsync.

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-21 | Real rsync with `-e "jms ssh-pipe"` upload/download | Only rsync protocol bytes on stdio; transfer succeeds | NOT RUN |
| WIN-22 | Classic and openrsync argument forms | Parsing and default-server rules match Unix | NOT RUN |
| WIN-23 | ssh-pipe failure and remote exit code | Single redacted fatal line on stderr when applicable; exit code propagates | NOT RUN |

## Interactive login (SSH and WS)

Run every row in both Windows Terminal and a classic conhost window.

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-24 | `jms login` SSH then run a shell | Remote shell starts; local console is in the session | NOT RUN |
| WIN-25 | `jms login -b ws` | WebSocket shell works through the same console relay | NOT RUN |
| WIN-26 | UTF-8 Chinese/Unicode output | Renders correctly with no mojibake | NOT RUN |
| WIN-27 | ANSI colors, cursor movement, clear/progress sequences, OSC title | Interpreted by the console, never displayed as literal escape text | NOT RUN |
| WIN-28 | Backspace, Enter, Tab, arrows, Home/End/Delete/PageUp/PageDown, F1-F12 | Remote line editing and function keys work | NOT RUN |
| WIN-29 | Hold Backspace/arrow/character keys | Repeat events are delivered, not collapsed | NOT RUN |
| WIN-30 | Resize the terminal window | Remote PTY receives updated rows/columns; layout remains usable | NOT RUN |
| WIN-31 | Ctrl+C inside the session | Byte goes to the remote shell; local jms does not terminate | NOT RUN |
| WIN-32 | Ctrl+] exits | Session ends cleanly; exit status is zero | NOT RUN |
| WIN-33 | Normal exit, remote EOF, local error, context cancellation | Console modes and output code page are restored | NOT RUN |
| WIN-34 | Forced second termination signal | Process terminates; cannot claim console restoration | NOT RUN |
| WIN-35 | Interactive with redirected stdin/stdout | Clear non-terminal error; no remote session leak | NOT RUN |
| WIN-45 | Full-screen apps (`less`, `htop`, `vim`, `tmux`) | Application cursor/keypad modes (DECCKM/DECKPAM) produce the expected SS3 sequences; leaving the app restores normal sequences | NOT RUN |
| WIN-46 | Ctrl+Break in a session | Documented behavior: local cancellation only; Ctrl+C remains forwarded to the remote shell | NOT RUN |

## Tunnel (Windows local owner and client)

| ID | Check | Expected | Status |
|---|---|---|---|
| WIN-36 | `tunnel up` against a real matching Linux/macOS asset helper | Owner starts, identity/protocol checks pass, one asset session is created | NOT RUN |
| WIN-37 | `tunnel status`, `tunnel down` | Same documented human/JSON fields and target rules as Unix | NOT RUN |
| WIN-38 | Owner survives CLI exit; later commands reuse it | No duplicate owner/asset session for a reused owner | NOT RUN |
| WIN-39 | `exec/login/sftp/ssh-pipe --via tunnel` | Operations reuse the owner; no replay after an operation starts | NOT RUN |
| WIN-40 | Inspect local control endpoints | Named pipes only, no local TCP listener; ACL user-only; peer identity checked | NOT RUN |
| WIN-41 | Stale/mismatched build or protocol owner/helper | Rejected clearly; no takeover and no silent protocol downgrade | NOT RUN |
| WIN-42 | Target lock contention and clean shutdown | Second owner is rejected; down/idle exit releases locks and child resources | NOT RUN |
| WIN-43 | `jms serve` on Windows | Clearly unsupported: it is an asset-side Unix helper | NOT RUN |
| WIN-44 | Permission revocation, auth expiry, idle timeout | Same revalidation and auth-expired behavior as Unix; no secrets in error/log output | NOT RUN |

## Port forwarding

The Windows client uses the same owner-held TCP listeners, helper RPC `tcp`
operation, explicit TCP half-close and local control protocol as Linux/macOS.
Use the `WIN-FWD-1` through `WIN-FWD-9` rows in
[FORWARD_CHECKLIST.md](FORWARD_CHECKLIST.md). At revision `0f906b48` all nine
rows were **PASS** on a real Windows host, with LAN/cross-host and adversarial
ACL-runtime scope exclusions noted in the report; see the round-2 run below.
CI regression tests remain non-acceptance evidence.

## Interactive trzsz

`login` on Windows uses the same `--trzsz` (default), `--no-trzsz` and
`--download-path` integration as Linux/macOS, with the native Windows file
dialog provided by trzsz-go. See `WIN-TRZ-1` through `WIN-TRZ-8` in
[TRZSZ_CHECKLIST.md](TRZSZ_CHECKLIST.md). At revision `0f906b48` the round-2 run recorded
**5 PASS / 2 PARTIAL / 1 BLOCKED**: native chooser rows were blocked by the
delegated session's UI consent, while control keys, resize and mode/codepage
restoration were verified on a real Windows pseudoconsole (ConPTY).

## Completion

Windows support is not declared complete until WIN-1 through WIN-46 that
apply to the selected scope have real PASS evidence on a Windows machine (or
are explicitly recorded as outside scope). Cross-compilation, CI unit tests,
issue 1, and fake-server tests do not substitute for this checklist.

## Real-machine run history

### 2026-12-30 — revision `63a9e4b89d0d2c3a2bc1ce550e3f3c14ae9112c9`

Windows 10 Enterprise 22H2 x64, classic conhost, real JumpServer asset and a
matching Linux tunnel helper. Result: **36 PASS, 7 FAIL, 3 BLOCKED**.
Full redacted commands, evidence, and follow-up analysis:
<https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8208815200>,
<https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8209188486>, and
<https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8209384857>.

- PASS included all interactive console rows except the forced second-signal
  and multi-process blocked rows: UTF-8, ANSI/VT, Backspace/arrows, F1-F12,
  key repeat, resize, Ctrl+C forwarding, Ctrl+] exit, console-mode
  restoration, DECCKM/full-screen apps, classic conhost, and named-pipe tunnel
  start/status/reuse plus `--via tunnel` exec/sftp.
- FAIL: WIN-11/WIN-12/WIN-13/WIN-14 (shared transport, WS marker, shared exec
  signal handling, and an API deadline); WIN-21/WIN-39 (cwRsync `-e` passes
  invalid Win32 handles to native jms; external to the bridge); WIN-42
  (Windows tunnel down→immediate-up stale target-lock window).
- BLOCKED: WIN-34 (forced second interrupt), WIN-41 (mismatched build fixture),
  WIN-44 (permission revocation/idle timeout not authorized).

The status column above remains the checklist baseline for the next head;
each re-run must record its own revision and results.

Follow-up after that run: `exec` now installs termination-signal handling so a
first Ctrl+C cancels the context and closes the remote session; `ssh-pipe`
preflights invalid Windows standard handles with an explicit cwRsync/Cygwin
diagnostic; and `tunnel down` waits for the per-target lock to be released
(unless a different live owner has already replaced the old one). WIN-13,
WIN-21/WIN-39, and WIN-42 need re-testing on the new head. WIN-11/WIN-12/
WIN-14 remain shared transport/deployment observations tracked in the PR
discussion.

### 2026-12-31 — revision `0f906b48b16f6a9196429ac4143456ebb3241dff`

Windows 10 22H2 x64 real re-acceptance, clean detached build; real JumpServer
asset and matching Linux helper. Report:
<https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8241337218> and the
WIN-21 follow-up <https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8241167026>.

- **WIN-42 PASS**: down returned cleanly and immediate up started a new
  compatible owner/helper without a stale-lock error.
- **WIN-13 PARTIAL**: the first real Ctrl+C now exits 1 with `context canceled`
  (local signal handling works), but direct KoKo SSH exec leaves the remote
  `sleep 60` running. `exec --via tunnel` cancels and cleans up the remote
  process. Direct KoKo exec also still merges streams/returns 0 on this
  deployment (WIN-11); this is shared server/transport behavior, not a Windows
  switch.
- **WIN-21 diagnostic still FAIL at this revision**: the x/sys preflight did
  not fire because cwRsync's child shows valid x/sys handles while Go's
  `os.Stdin` handles are invalid. The guard now checks the actual
  `os.Stdin/Stdout/Stderr` handles and adds a read-error classification
  fallback; retest is pending on the current head.
- **WIN-FWD-1..9 PASS**: persistent listener, owner reuse, binary-safe TCP
  half-close both directions, connection limit, rollback, foreground cleanup,
  exposure warning and cleanup. LAN/cross-host reachability and adversarial
  ACL/SID runtime probing remain scope exclusions.
- **WIN-TRZ**: 5 PASS / 2 PARTIAL / 1 BLOCKED. Downloads/uploads, Unicode
  names, `--via tunnel`, WebSocket warning and overwrite behavior passed;
  native folder/file dialogs opened but could not be completed under the
  delegated UI session; ConPTY verification covered Ctrl+] / Ctrl+C, resize,
  mode/codepage restoration and `--no-trzsz`.
- **WIN-41 PASS** with mismatched-build fixtures; **WIN-34** remains BLOCKED
  (first signal ends the process before a second). WIN-11/WIN-12/WIN-14
  unchanged shared/deployment observations. WIN-TRZ-3/4 and WIN-34 remain
  open/blocked in the round-2 report.
