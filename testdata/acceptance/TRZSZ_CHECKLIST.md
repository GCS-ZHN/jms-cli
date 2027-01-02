# Interactive trzsz acceptance

This record covers native terminal `trz`/`tsz` transfers inside `jms login`.
Local test scripts and remote helper binaries were placed in explicitly
created temporary directories and removed after the run.

| ID | Check | Result |
|---|---|---|
| TRZ-1 | Default `jms login <asset>@<server>` over SSH opens a shell and `Ctrl+]` exits 0 with the trzsz stream filter installed | PASS |
| TRZ-2 | Remote `tsz` download through `--download-path` transfers a 2 MiB random binary file with embedded control bytes; local SHA-256 matches | PASS |
| TRZ-3 | Download without `--download-path` calls the local chooser callback and completes when the callback returns a directory | PASS, with a test-only chooser substitute |
| TRZ-4 | Remote `trz` upload invokes the local chooser callback, uploads a 1 MiB random binary file, remote SHA-256 matches, and `Ctrl+]` exits 0 | PASS, with a test-only chooser substitute |
| TRZ-5 | Real macOS native chooser in iTerm2 saves a `tsz` download to the selected folder and selects a local file for `trz` upload; both downloaded and uploaded files match their source SHA-256 | PASS |
| TRZ-6 | `--via tunnel` download with `--download-path` and upload through a test chooser substitute; hashes match | PASS |
| TRZ-7 | Nested SSH (localhost), Docker container, and isolated tmux sessions: `tsz` download with `--download-path` and `trz` upload through a test chooser substitute; hashes match | PASS |
| TRZ-8 | WebSocket login | Unsupported by design; WebSocket input is converted to UTF-8 |
| TRZ-9 | ZMODEM `rz`/`sz` | Not implemented |
| TRZ-10 | Local confirmation of remote-requested overwrite | NOT IMPLEMENTED in this version; upstream overwrite semantics apply |
| TRZ-11 | Press Ctrl+] during an active 32 MiB download: transfer completes with matching SHA-256, then the session exits 0 without a second keypress | PASS |
| TRZ-12 | Linux native desktop chooser (including no-`zenity` failure path) | NOT RUN — no Linux desktop available |

The remote test binaries were built from trzsz-go v1.2.2 for Linux amd64.
The chooser substitutes were executables visible only to the test process;
they returned a fixed local path so the real `trz`/`tsz` protocol and
JumpServer PTY path could be exercised without claiming native UI coverage.
No credentials or session material are recorded here.

## Windows client acceptance — NOT RUN

The Windows amd64 client wires the same local trzsz filter into the Windows
console relay for SSH and tunnel logins, including `--trzsz` (default),
`--no-trzsz` and `--download-path`. The filter uses trzsz-go's native Windows
dialog support for the local folder/file chooser. The Windows console relay
honours `ExitByteGuard` so protocol bytes are not mistaken for `Ctrl+]` while a
transfer is active. WebSocket remains unsupported by design.

These rows require a real Windows host (Windows Terminal and classic conhost)
and a matching Linux/macOS asset helper for tunnel login:

- [ ] **WIN-TRZ-1 flags**: `login --help` shows `--trzsz`, `--no-trzsz`,
  `--download-path`; default enables the filter, `--no-trzsz` disables it.
- [ ] **WIN-TRZ-2 download with `--download-path`**: real remote `tsz` saves a
  binary file (including control bytes) to the selected local directory; local
  SHA-256 matches the source.
- [ ] **WIN-TRZ-3 native Windows folder chooser**: remote `tsz` without
  `--download-path` opens the Windows folder dialog and saves only after a
  folder is chosen; cancel is handled cleanly.
- [ ] **WIN-TRZ-4 native Windows file chooser**: remote `trz` opens the Windows
  file picker, uploads the selected local file, and remote SHA-256 matches.
- [ ] **WIN-TRZ-5 exit-byte guard**: `Ctrl+]` pressed during an active transfer
  is consumed and remembered; the session exits 0 after the transfer finishes
  and restores console modes. `Ctrl+C` remains forwarded to cancel.
- [ ] **WIN-TRZ-6 routes**: SSH login and `--via tunnel` login both work;
  WebSocket login continues without trzsz and reports it.
- [ ] **WIN-TRZ-7 terminal restore and cancellation**: `Ctrl+C` cancels an
  active transfer without killing the local session, and console state is
  restored after success, cancel, or remote disconnect.
- [ ] **WIN-TRZ-8 filenames and overwrite**: Unicode/space filenames round-trip;
  upstream overwrite semantics (`tsz -y`) remain documented and are not
  presented as a jms confirmation feature.

Round-2 real-machine result at revision `0f906b48`: **5 PASS / 2 PARTIAL /
1 BLOCKED**. The native folder/file dialogs opened but could not be completed
under the delegated UI session; control keys, resize, mode/codepage
restoration, `--download-path`, `--via tunnel`, Unicode names and `--no-trzsz`
were exercised on a real Windows pseudoconsole (ConPTY). Evidence:
<https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8241337218>. CI
Windows tests cover the pure filter/guard helpers but are not acceptance
evidence for the native dialogs or real transfer path.
