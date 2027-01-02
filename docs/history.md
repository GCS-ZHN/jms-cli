# Project history

This is a concise record of the project's major stages. It is not a specification: current behavior lives in [tunnel.md](tunnel.md), [DEVELOP.md](../DEVELOP.md) and [usage.md](usage.md); real acceptance evidence remains in `testdata/acceptance/*CHECKLIST.md`.

## Python to Go migration

The project started in Python. The mainline is now Go; the Python `v0.1.0` and `v0.2.0` sources remain only in the existing tags, and Python source, tests and tooling were removed from `main` when the Go mainline landed. The migration was staged as P0, P1 and P2.

### P0: foundation

P0 delivered the minimal end-to-end loop on Linux and macOS only: credential storage,
login/MFA, asset lookup and connection tokens, KoKo SSH `exec`, and the `config` / `ls` /
`exec` commands. WebSocket execution, interactive PTY, SFTP and `ssh-pipe` did not exist
yet.

Key P0 decisions: credentials live in `config.yaml` only; schema v2 gives each server a
random `id` with a `keyring` or AES file backend, keyring accounts are exactly
`<id>:password` and `<id>:otp`, deletion uses the recorded ID (never service enumeration or
bulk deletion), reads never silently downgrade, and the AES fallback (PBKDF2(host,
username) + AES-256-GCM) is file protection only. Python v0.2.0 cannot read a v2 keyring
configuration.

P0 was accepted on a real authorized JumpServer (TOTP/MFA, asset listing and search, token
creation, interactive AES `config add`, SSH exec stdout, exit code 42 propagation,
delayed-exit output routing and timeout). The real macOS Keychain CLI flow also passed,
including real keyring migration at the store layer. Not individually verified then: Linux
Secret Service, AES-to-keyring migration through the CLI, and a real `-l debug` rerun. For an immediately exiting non-zero remote command, KoKo's upstream output forwarding is best-effort: stdout/stderr may be lost while the exit code stays reliable (upstream behavior). Local fake services were used only for protocol regressions, never as acceptance evidence. Details: [CHECKLIST.md](../testdata/acceptance/CHECKLIST.md), [e2e/README.md](../e2e/README.md).

### P1: terminals and transfer

P1 added the terminal and transfer surface: the backend registry (`ssh` and `ws`
self-register; `auto` falls back SSH to WS only during connection setup and never retries a
command already sent), SSH interactive PTY (`login`, Ctrl+C forwarded, Ctrl+] to exit,
SIGWINCH resize, terminal restore), the KoKo WebSocket terminal (marker-based output and
exit code, JSON PING keepalive, merged stdout/stderr, ANSI cleaning), the shared local
console, the SFTP engine (parallelism, chunking, md5, retries, chroot, split-files merge),
remote-to-remote relay, and the `ssh-pipe` stdio bridge (stdin EOF becomes channel EOF;
bytes stay transparent; stdout carries rsync protocol bytes only).

P1 was accepted on a real authorized server on 2026-12-27: P0 regression, real WS `exec`,
real-PTY SSH and WS `login`, 8 KiB upload/download with md5, recursive hidden-file policy,
same-asset relay, and rsync 3.4.4 upload through `ssh-pipe` verified by SFTP download. Not
covered then: cross-server relay on real infrastructure (only one authorized server; local
protocol test servers covered the engine), rsync download direction (the KoKo half-close
limitation was carried forward, not fixed), Windows and real Linux behavior. Evidence:
[P1_CHECKLIST.md](../testdata/acceptance/P1_CHECKLIST.md),
[e2e/README.md](../e2e/README.md).

### P2: library, releases and cleanup

P2 completed the public Go library (the root `jms` package facade), release configuration
and Go CI/CD, and the Python mainline cleanup. Python v0.2.0 stayed available only through
its existing tag. Go `v1.0.0` was the first Go release; the current release is `v1.3.0`.

## Issue #10: tunnel rsync stdin backpressure

**Background.** `jms ssh-pipe --via tunnel` carrying `rsync` uploads failed against slow
targets (NFS v3 in the issue; default incremental recursion made it easier to trigger): when
the helper's stdin queue filled, it reported
`rpc: helper error (stdin_overflow): stdin queue is full`, cancelled the operation, and
rsync failed with broken pipe and exit 10. The issue included a 40-file/17 MB NFS upload
failing after ~4.2 s with 0 files landed while direct `jms ssh-pipe` completed 40/40 files,
plus a follow-up where default incremental recursion failed after ~595 files on local ext4
while `--no-inc-recursive` transferred 1217 files/522 MB. See
[GitHub issue #10](https://github.com/GCS-ZHN/jms-cli/issues/10).

**Root cause.** The owner-to-helper RPC stdio path had no byte-level backpressure. The
helper's `controlLoop` received `FrameStdin` and enqueued it without blocking into a
32-frame (~1 MiB) queue; a full queue was treated as a fatal protocol error rather than
temporary backpressure. The local CLI-to-owner 256 KiB credit only limited the local hop:
it returned credit when the next hop accepted the write, not when the helper actually wrote
to the child's stdin. The direct path relied on SSH channel flow control, so it slowed down
instead of aborting. A larger static queue only delays overflow and grows helper memory;
blocking `enqueueStdin` would block `controlLoop` itself and delay CANCEL, PING and RESIZE on
stalled targets. `--no-inc-recursive` was only a client-side workaround in v1.1.0.

**Fix and protocol.** v1.1.1 added optional negotiated byte-credit flow control on the
helper RPC stdin path:

- The client requests it with `stdin_flow_control: true` in `HELLO`; the helper returns the
  initial credit as `stdin_window` in `ACK`. The helper returns credit with the new
  `FrameStdinWindow` (frame type 14) only after bytes have actually been written to the
  child process stdin, and uses `FrameStdinClosed` (frame type 15) to wake a blocked writer
  when the remote closes stdin without terminating a process that can still output.
- The helper stdin buffer became a byte-bounded (default 1 MiB), lazily grown ring buffer;
  the runtime daemon's stdin relay also became a byte-bounded (256 KiB) queue rather than
  32 frame slots. EOF markers consume no byte window, and `Write`/`CloseWrite` are ordered
  by a write mutex so EOF never overtakes data.
- `controlLoop` stays non-blocking; legacy or non-conforming peers degrade to the old
  protocol and remain protected by the 1 MiB byte bound. `tunnel up` / `serve` gained
  `--stdin-window SIZE` (default 1 MiB, range 32 KiB to 64 MiB), which affects only the
  helper RPC hop and requires restarting owners with the new value; status schema was
  unchanged.
- At the time `ProtocolVersion` stayed compatible: local `protocol_version` 1 and helper
  RPC 2, with new fields and frames used only after negotiation. v1.2.0 later raised these
  to 2 and 3 for other reasons.

**Validation.** Offline deterministic slow-consumer tests (and protocol tests) reproduced
the baseline failure and passed with the fix (offline tests are regression evidence only).
Live **TUN-15** (2026-12-29, real KoKo tunnel, real rsync): baseline `9fa1da1` reproduced `stdin_overflow` (exit 10, 0 files) with a slow remote
consumer (~320 KiB/s, 128 files/4 MiB); fixed build `b3e4d79` completed the same scenario
with exit 0 and a matching sorted sha256 aggregate in ~13 s, and transferred 1280 files/160
MiB with default incremental recursion in ~8 s with a matching hash. A recreated owner with
`--stdin-window 4MiB` passed again (helper argv showed `4194304`), and invalid
`--stdin-window 65MiB` was rejected with exit 2 before owner creation. **NOT RUN:** a real
NFS v3 destination, the ~68 GiB / 152,235-file full tree, and throughput/RSS benchmarks; the
asset had only local ext4, so the throttled-consumer run was not NFS or full-scale evidence.
TUN-15 ran on code identical to the release; the final v1.1.1 artifacts were not separately
rerun against slow-consumer rsync. Records:
[TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md) (TUN-15),
[tunnel.md](tunnel.md), and release **v1.1.1** (annotated tag `v1.1.1` → `93e5b1d`,
2026-12-29). The lesson kept: backpressure belongs where bytes are actually consumed, the
control plane must stay responsive, and bounded memory must be counted in bytes.

## Release timeline

- **v1.0.0** — first Go release.
- **v1.1.0** — `tunnel up|status|down`, `jms serve` and `--via tunnel`; `jms stat`; Web
  login-state cache; the `skills/jms` skill; local MCP server removed. Library contract
  unchanged.
- **v1.1.1** — issue #10 stdin backpressure and `--stdin-window` (above).
- **v1.2.0** — `jms forward up|status|down` (issue #14), interactive local trzsz for `login`
  (issue #13; SSH/tunnel default, `--no-trzsz` / `--download-path`, not over WebSocket,
  ZMODEM not implemented), and the Windows amd64 client (issue #9; zip archive; asset-side
  helper stays Linux/macOS). Local protocol 1→2, helper RPC 2→3; re-released 2026-12-31 for
  the Windows archive.
- **v1.2.1** — tunnel Web session recovery: owner automatic renewal with in-memory refresh
  credentials, plus CLI `Login` and `RenewSession` hot-swap without rebuilding the owner,
  losing forward mappings or replaying started work; `tunnel status` has no `auth` field.
  TUN-16 core real-401 paths passed; its other sub-items remained NOT RUN.
- **v1.2.2** — default helper lookup uses an explicit common `PATH` prefix for bare
  `--serve-command` names instead of relying on asset shell profiles; explicit paths
  containing `/` are unchanged and `~` is not expanded (TUN-17).
- **v1.2.3** — healthy-link fast path: every `--via tunnel` operation and each new forward
  TCP connection reuses the established SSH/helper link without `RevalidateAsset`,
  JumpServer API calls or connection tokens; validation happens only on link create/rebuild,
  and concurrent rebuild attempts share one result. Benchmarks are in
  `benchmarks/tunnel-forward/` (`REPORT.md` is the v1.2.2 baseline; `REPORT-post-opt.md` and
  `REPORT-retest-20270101.md` cover the optimization). Final v1.2.3 artifacts were not
  separately benchmarked or live-accepted; the Windows asset-side helper remains unsupported.
- **v1.3.0** — signed P-384 self-update (`jms update`) and verified installers using a versioned
  signed release manifest; in-place `jms config update` CLI and library `Store.Update`; `Ctrl+]`
  pressed during an active `trz`/`tsz` transfer is deferred until the transfer completes.
  Tunnel/forward data plane and protocol versions are unchanged from v1.2.3.
