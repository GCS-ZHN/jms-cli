# Release history and verification status

**English** | [简体中文](releases_zh.md)

This is the maintained record of published Go releases and the evidence
attached to them. Release procedure is in [CONTRIBUTING.md](../CONTRIBUTING.md);
current behavior is in [usage](usage.md), [tunnel design](tunnel.md) and
[DEVELOP.md](../DEVELOP.md). Acceptance evidence lives in
[testdata/acceptance/](../testdata/acceptance/).

Tag names follow `vX.Y.Z` and are annotated; releases are built from `main` by
the GoReleaser workflow. Each release publishes Linux/macOS `amd64`/`arm64`
`tar.gz` archives, a Windows `amd64` client `zip` (since v1.2.0), and
`checksums.txt`. The project is released on GitHub Releases only.

Since v1.3.0, stable releases produced with the signed updater publish an
additional `release.manifest` and detached ECDSA P-384 signatures. The manifest
is the trusted source for installers and `jms update`; `checksums.txt` remains
for legacy installers and manual inspection. The update mechanism was not
present in v1.2.3 and earlier, so those binaries cannot update themselves.

## Versions at a glance

| Version | Type | Summary |
|---|---|---|
| **v1.3.0** (current) | Feature | Signed P-384 self-update (`jms update`) and verified Linux/macOS/Windows installers; in-place `jms config update` CLI and library `Store.Update`; deferred `Ctrl+]` exit during active `trz`/`tsz` transfers. Tunnel/forward data plane and protocol versions are unchanged from v1.2.3. |
| v1.2.3 | Bugfix | Healthy tunnel/forward links become a pure data plane: no per-operation or per-connection asset revalidation, JumpServer API calls or token creation; validation and token creation happen only on link establish/rebuild, and concurrent rebuilds share one attempt. Removes the v1.2.2 per-connection penalty measured on `forward`. |
| v1.2.2 | Bugfix | Bare helper names (default `jms`) are resolved with an explicit common `PATH` prefix (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`, `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`, `/sbin`) plus the inherited `PATH`; explicit paths containing `/` run as given. |
| v1.2.1 | Bugfix | Tunnel Web-session expiry: the owner renews a rejected API session with in-memory refresh credentials; on renewal failure the next reusing command logs in once and hot-swaps the session through `RenewSession` without recreating the owner, losing forward mappings or replaying started operations. `tunnel status` has no `auth` field. |
| v1.2.0 | Feature | Owner-managed local TCP port forwarding (`jms forward up|status|down`); native interactive `trz`/`tsz` transfers in `jms login`; Windows `amd64` client. Local control protocol 1→2, helper RPC 2→3. |
| v1.1.1 | Bugfix | Optional byte-credit stdin backpressure for tunnel `ssh-pipe`/rsync uploads, byte-bounded queues, `FrameStdinClosed`, and `--stdin-window SIZE` (default 1 MiB, 32 KiB..64 MiB). |
| v1.1.0 | Feature | Reusable tunnels (`tunnel up|status|down`, `serve`, `--via tunnel`), `jms stat`, encrypted Web-login reuse, the `jms` agent skill; local MCP server removed. |
| v1.0.0 | First Go release | Go implementation replaced Python (P0/P1/P2 complete). |
| v0.1.0 / v0.2.0 | Historical Python | Archived tags only; Python source and tooling were removed from `main`. |

## Verification notes

These notes distinguish artifact verification from real-machine acceptance;
unlisted acceptance rows remain PARTIAL/NOT RUN in the corresponding checklist.
Local fake-service tests are regression only, never acceptance evidence.

- **v1.2.3** — annotated tag `v1.2.3` → `ad210b043e58f1fb80176b0e599b01d7eeca28af`
  (PR #21 merge commit, including the fast-path change `2537f69` from PR #20);
  Release workflow `53084009707` succeeded. All five archives matched
  `checksums.txt` and the GitHub asset digests; archive contents (`jms`/`jms.exe`,
  `LICENSE`, `README.md`) and build identity were checked (`Version=1.2.3`,
  Go 1.27.5, revision `ad210b04...`, `vcs.modified=false`, expected
  OS/architecture; the local `darwin_arm64` artifact reports
  `jms version 1.2.3`). English release notes are in the GitHub Release.
  Benchmarks: [REPORT-post-opt.md](../benchmarks/tunnel-forward/REPORT-post-opt.md)
  and
  [REPORT-retest-20270101.md](../benchmarks/tunnel-forward/REPORT-retest-20270101.md)
  were measured on clean `1.2.3-dev` builds `9d6bcf2` and `e2deedf`, whose
  production code equals `2537f69`; the final release artifacts were not
  re-benchmarked and Windows real-machine acceptance was not re-run for this
  optimization. Live acceptance still leaves FWD-8 (exposure; cross-host/LAN
  reachability) PARTIAL, FWD-9 (authorization changes; forward data-plane 401
  auto-renewal) NOT RUN, and live permission-revocation rebuild plus several
  tunnel session-expiry sub-items NOT RUN. Raw results/logs are local-only
  (`results/` ignored).
  Local and asset-side installations were not updated as part of this release.
- **v1.2.2** — annotated tag `v1.2.2` → `65e7b05` (PR #19 merge commit,
  including `8962a4d` and release-state docs `d485996`); Release workflow
  `52971650408` succeeded; the four Linux/macOS archives plus the Windows zip
  and `checksums.txt` matched GitHub digests. TUN-17 passed on `1.2.2-dev-pathfix` + revision
  `a96f47eb0fa6156db1cc84d3ad7258ef142a730f` (`vcs.modified=true`); the
  released artifacts were not re-run through TUN-17. Windows real-machine
  helper lookup was not separately accepted (shared Go code; cross-build,
  vet, test compilation and CI `windows-latest` passed).
- **v1.2.1** — annotated tag `v1.2.1` → `d56ade9` (PR #18 merge commit,
  including `0801b21` and `9c81972`); Release workflow `52961038347`
  succeeded; artifacts matched `checksums.txt`/GitHub digests (archive
  binaries not unpacked locally). TUN-16 passed on `1.2.0-dev-authfix` +
  revision `242fef8` (`vcs.modified=true`); released artifacts were not
  re-run through TUN-16. Windows real-machine session-expiry recovery was not
  separately accepted. Remaining TUN-16 sub-items (natural 24-hour TTL expiry,
  interactive MFA without an OTP secret, `ssh-pipe --via tunnel` real 401
  fallback, proactive `forward up`/`tunnel up` refresh, forward data-plane
  401, active streams across expiry) stay NOT RUN.
- **v1.2.0** — annotated tag `v1.2.0` → `b4ca054`, re-created on 2026-12-31 to
  add the Windows archive (the earlier `9f72600` tag was replaced). Release
  workflow `52898580439` succeeded; five archives and `checksums.txt` matched
  digests. The Windows zip (`jms.exe`, `LICENSE`, `README.md`;
  `Version=1.2.0`, revision `b4ca054a`, `vcs.modified=false`, Go 1.27.5) was
  downloaded and checked; Linux/macOS archives reused the first release's
  verified GoReleaser configuration. Main CI `52898376054` and PR #12 final
  head `63c32b1` CI `52892997526` were green. The WinGet manifest PR was
  withdrawn; no WinGet release. Acceptance records for this release (forward
  PARTIAL 7 PASS/2 PARTIAL/1 NOT RUN, Windows rows, trzsz rows) stay as
  recorded in the checklists.
- **v1.1.1** — annotated tag `v1.1.1` → `93e5b1d` (PR #11 merge commit,
  including `9aeb794`, `b3e4d79`, `81a9d0c`); Release workflow `52544212870`
  succeeded; four archives and `checksums.txt` matched digests and contents
  (`jms`, `LICENSE`, `README.md`); build identity was `Version=1.1.1`,
  revision `93e5b1d`. TUN-15 proof was on the code-identical `b3e4d79`; the
  final release artifacts were not re-run through slow-consumer rsync. Real
  NFS and the 68 GiB/152k-file full tree remain NOT RUN. Local and asset-side
  installations were updated to v1.1.1 and helper auto-start was verified
  (`daemon`/`helper` `1.1.1` + `93e5b1d`, `compatible: true`).
- **v1.1.0** — annotated tag `v1.1.0` → `9c1f83d`; Release workflow
  `52323536644` succeeded; four archives and `checksums.txt` matched digests,
  contents and build identity (`Version=1.1.0`, revision `9c1f83d`). At that
  time the asset-side helper installation still carried a `1.1.0-dev` build and
  had to be updated to a matching build before tunnel use.
- **v1.0.0** — first Go release; the Python implementation is archived under
  the `v0.1.0` and `v0.2.0` tags and is not maintained.

## Release status table

| Release | Tag commit | Release workflow | Acceptance evidence |
|---|---|---|---|
| v1.2.3 | `ad210b0` | `53084009707` | Benchmarks on code-identical `9d6bcf2`/`e2deedf`; final artifacts not re-benchmarked |
| v1.2.2 | `65e7b05` | `52971650408` | TUN-17 on code-identical dev build |
| v1.2.1 | `d56ade9` | `52961038347` | TUN-16 on code-identical dev build |
| v1.2.0 | `b4ca054` | `52898580439` | Forward/Windows/trzsz checklists |
| v1.1.1 | `93e5b1d` | `52544212870` | TUN-15 on code-identical `b3e4d79` |
| v1.1.0 | `9c1f83d` | `52323536644` | TUN-1..TUN-12 on earlier revisions; see TUNNEL_CHECKLIST |

`main` may contain unreleased changes; build from source for those. Release
notes are published in English on GitHub Releases.
