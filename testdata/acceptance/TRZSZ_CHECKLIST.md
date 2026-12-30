# Interactive trzsz acceptance

This record covers native terminal `trz`/`tsz` transfers inside `jms login`.
Local test scripts and remote helper binaries were placed in explicitly
created temporary directories and removed after the run.

| ID | Check | Result |
|---|---|---|
| TRZ-1 | Default `jms login home_server@home` over SSH opens a shell and `Ctrl+]` exits 0 with the trzsz stream filter installed | PASS |
| TRZ-2 | Remote `tsz` download through `--download-path` transfers a 2 MiB random binary file with embedded control bytes; local SHA-256 matches | PASS |
| TRZ-3 | Download without `--download-path` calls the local chooser callback and completes when the callback returns a directory | PASS, with a test-only chooser substitute |
| TRZ-4 | Remote `trz` upload invokes the local chooser callback, uploads a 1 MiB random binary file, remote SHA-256 matches, and `Ctrl+]` exits 0 | PASS, with a test-only chooser substitute |
| TRZ-5 | Real macOS native chooser in iTerm2 saves a `tsz` download to the selected folder and selects a local file for `trz` upload; both downloaded and uploaded files match their source SHA-256 | PASS |
| TRZ-6 | `--via tunnel` transfer | NOT RUN |
| TRZ-7 | Nested SSH, container, and tmux targets | NOT RUN |
| TRZ-8 | WebSocket login | Unsupported by design; WebSocket input is converted to UTF-8 |
| TRZ-9 | ZMODEM `rz`/`sz` | Not implemented |
| TRZ-10 | Local confirmation of remote-requested overwrite | NOT IMPLEMENTED in this version; upstream overwrite semantics apply |

The remote test binaries were built from trzsz-go v1.2.2 for Linux amd64.
The chooser substitutes were executables visible only to the test process;
they returned a fixed local path so the real `trz`/`tsz` protocol and
JumpServer PTY path could be exercised without claiming native UI coverage.
No credentials or session material are recorded here.
