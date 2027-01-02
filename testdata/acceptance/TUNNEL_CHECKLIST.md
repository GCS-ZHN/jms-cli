# Tunnel and stat acceptance checklist

Independent acceptance for the Go implementation of persistent tunnels and
audit snapshots:

- `jms tunnel up|status|down` (local owner lifecycle, status, explicit stop);
- asset-side `jms serve` helper and the version-first startup/RPC handshake;
- `exec` / `login` / `sftp` / `ssh-pipe` with `--via tunnel`;
- `jms stat [server]` (user-scoped audit snapshot).

Companion records: [e2e/README.md](../../e2e/README.md) (black-box harness and
gates), [CHECKLIST.md](CHECKLIST.md) (P0), [P1_CHECKLIST.md](P1_CHECKLIST.md)
(P1 terminal/transfer). Design and protocol details are in
[docs/tunnel.md](../../docs/tunnel.md).

The runs below predate the persistent Web authentication cache. A later build
may reuse cached Bearer/cookie state when `Login` creates a tunnel owner, so
owner creation can add no platform login even without a live owner. This does
not change owner reuse or asset sessions. A warm-cache caveat applies to
platform-login counts; see [AUTH_CACHE_CHECKLIST.md](AUTH_CACHE_CHECKLIST.md).
Earlier observations remain evidence for the revisions named in each row.

Post-rebase integration on clean build `30a2f9b` with the Web cache enabled:
local `jms-go`, owner and helper reported the same `Version=1.1.0-dev` and
revision, `compatible: true`, and `auth: "valid"`. Owner creation succeeded with
a warm cache; its audit window contained one tunnel asset session and zero
platform logins. Two independent `exec --via tunnel` processes succeeded with
empty stderr, and their audit window contained zero asset sessions and zero
platform logins with complete queries. The generated test owner was stopped;
a pre-existing user-owned old-revision tunnel was left untouched. Details are
in [AUTH_CACHE_CHECKLIST.md](AUTH_CACHE_CHECKLIST.md). This supplements, and
does not rewrite, the revision-specific TUN rows below.

**Final reviewed tree is clean commit `93a46dc`** (`fb69299` + the helper
ready-ordering fix). Earlier runs (TUN-1..TUN-11) were observed on `27f72d4`
and remain evidence for that revision; TUN-12 is the final real reverification
on `fb69299`, which adds the daemon self-build check, live asset
permission-list revalidation, separate status protocol fields and the `--via`
help updates. `93a46dc` only changes helper ready-state publication order
(stress/race tested; no live rerun needed). See "Notes and interpretation".

**Current session-recovery contract (TUN-16 real run PASS for the core paths; remaining sub-items NOT RUN):**
creating an owner still performs one foreground login and hands `SessionState`
plus in-memory refresh credentials over inherited stdin. A healthy established
link is now pure data plane: every `--via tunnel` operation and every accepted
forward TCP connection reuses it with no `RevalidateAsset`, no JumpServer API
request and no new connection token. Only establishing or rebuilding a down
link validates the bound asset and creates a token. A 401 or
explicit authentication 403 from link-rebuild `RevalidateAsset` or
`CreateConnectionToken` is renewed inside the owner with those credentials and
the original REST request is retried once; if renewal fails, the next
owner-reusing command recovers in one of two ways. Open-based commands
(`exec`/`login`/`sftp`/`ssh-pipe` via `--via tunnel`) get the authentication
failure from the pre-start Open while rebuilding a down link, run a normal Login (interactive commands may
prompt MFA on a TTY; `ssh-pipe` stays non-interactive and never reads stdin),
verify the fresh session with one lightweight authenticated
`ListAssets(limit=1)` GET, send `RenewSession` over the owner-only local
control endpoint, and retry only the pre-start link rebuild/Open attempt once. `forward up` and
`tunnel up` do not call Open: when reusing an owner they check its internal
pending-refresh diagnostic (not shown in tunnel status) and, if present, do
the same normal Login, `ListAssets(limit=1)` verification, and `RenewSession`
before adding mappings or returning status, with no Open retry. Neither path
recreates the owner, loses forward mappings, or replays started operations.
`tunnel status`/`tunnel up --json` expose only tunnel-owned state (`state` =
`ready`/`degraded`/`shutting_down`; link, daemon/helper/client, counts, idle,
capabilities, forwarding) and no longer have an `auth` field; human output has
no `auth=...`. For compatibility, a legacy internal `state=auth_expired` from
an older protocol-2 owner is normalized to `state=degraded` in the display
projection and never displayed as tunnel state. Automatic renewal or fallback
re-login adds a platform login to audit records. Live TUN-16 evidence on
`1.2.0-dev-authfix` + revision `242fef808ac412688911e56267226f91cccbab19`
covers the real 401 owner automatic renewal, CLI Login + `RenewSession`
hot-swap, unchanged owner/helper PIDs, preserved forward mapping, status
without an `auth` field, and legacy protocol-2 owner visibility/normalization.
It did not wait for natural 24-hour TTL expiry, require interactive MFA
without an OTP secret, run `ssh-pipe --via tunnel` against a real 401,
exercise `forward up`/`tunnel up` proactive refresh or forward data-plane
per-connection 401 auto-renewal (FWD-9 remains NOT RUN), or verify active
streams surviving expiry. Earlier observations above and in the TUN rows below
(including status `auth: "valid"` from older builds) retain their historical
values; those are not the current status schema and are not evidence for
TUN-16's new session-recovery checks.

## Purpose and evidence rules

- **Acceptance must use REAL resources**: the real authorized JumpServer/KoKo
  with the tunnel prerequisites enabled, a real local terminal/PTY, real local
  rsync and files, and a matching `jms` build on the asset. Local fake Koko /
  fake JumpServer / in-memory tests in `internal/tunnel/...` and
  `internal/cli` are **protocol/lifecycle regression only** and are never
  copied into the results table as acceptance passes.
- A **SKIP** is BLOCKED/NOT RUN, never PASS. A real failure is recorded
  (redacted) as FAIL/BLOCKED.
- The lead ran the real acceptance with the user's authorized installed
  configuration (`<server>` server, asset `<asset>`) on the build below. No
  password, OTP secret, cookie, Bearer token or config file was copied into the
  repository, logs or this record; host/username/account values are redacted
  here. The docs-core author did not run live commands or modify the remote
  host; this record transcribes the lead's real runs and saved artifacts.
- The current e2e harness has **no** `TestLiveTunnel*` or `TestLiveStat*`
  tests. Package-level tests are regression coverage; see
  `docs/tunnel.md` §10 for their scope.

## Build and environment

| Item | Observed value |
|---|---|
| Earlier acceptance build | `27f72d4ebe6cb70a5058b3aff67bb73c275c980c` (runs TUN-1..TUN-11; build reported `dev` + this revision) |
| Final real reverification build | `fb69299d27d2e8b441a69a89aec81466a7378adc` (clean commit; runs TUN-12; local CLI and asset helper both reported `dev` + this revision) |
| Final reviewed tree | `93a46dc6c479e8fa95441d8e333c3683519d329f` (`fb69299` + helper ready-ordering fix; stress/race tested, no live rerun) |
| Usage-counter acceptance build | `2f03fb3a73bd93e403b2ecfa22d57d4efcdb02dd` (clean commit `8a36396` + docs; runs TUN-13; local CLI and asset helper both `1.1.0-dev` + this revision) |
| Default-alias ssh-pipe acceptance build | `818e1a63cf52dbb5a7f3473ac6591ae5fc77434d` (clean commit `f6d4a94` + docs; runs TUN-14; local CLI and asset helper both `1.1.0-dev` + this revision) |
| Issue #10 baseline build | `9fa1da1d8e1c548781afc5826f947afe4f615f07` (clean v1.1.0 source; runs TUN-15 baseline; local CLI and temporary asset helper both `1.1.0-dev` + this revision) |
| Issue #10 fixed/tunable build | `b3e4d795469bd6a192924acc0c7cd64fb75b216c` (clean commits `9aeb794` + `b3e4d79`; runs TUN-15 fixed; local CLI and temporary asset helper both `1.1.0-dev` + this revision) |
| v1.1.1 release build | `93e5b1de51f8f76040f4b04b59d2670c878ddf5c` (annotated tag `v1.1.1`, PR #11 merge containing `9aeb794`/`b3e4d79` + release-status docs; built by Release workflow `52544212870`) |
| Session-recovery acceptance build (TUN-16) | `1.2.0-dev-authfix` + revision `242fef808ac412688911e56267226f91cccbab19` (`vcs.modified=true`, built from the uncommitted worktree; local CLI, owner daemon and asset helper all reported this identity) |
| Helper PATH acceptance build (TUN-17) | `1.2.2-dev-pathfix` + revision `a96f47eb0fa6156db1cc84d3ad7258ef142a730f` (`vcs.modified=true`, uncommitted helper-PATH fix; local CLI, owner daemon and temporary asset helper all reported this identity) |
| TUN-16 helper identity / installs | Asset helper SHA256 `23685676531c9bd18f0b0689feb79c3333060f7e510faa427ed668fedaf1e0c2`; installed on the asset at `/usr/local/bin/jms` and the asset user's `~/.local/bin/jms`; local `~/.local/bin/jms` updated to the same build (manual-test installs, not a published release artifact) |
| Local CLI | macOS arm64, built at `27f72d4`, `fb69299`, and installed at `2f03fb3` as `jms-go` for manual testing |
| Asset helper | Linux x86-64, built from the same revision as the local CLI for each live run; `dev` for the first runs, installed at `2f03fb3` as `/usr/local/bin/jms` for manual testing |
| Protocol layers | local CLI/daemon `protocol_version=1`; helper RPC `helper_protocol_version=2`; helper startup protocol `1` |
| Capabilities | `exec`, `pty`, `stdio`, `sftp` |
| Protocol layers (current contract; not observed in the TUN-1..TUN-15 rows) | local CLI/daemon `protocol_version=2` (including the backwards-compatible `RenewSession` request, same-build owner only); helper RPC `helper_protocol_version=3`; helper startup protocol `1` |
| Capabilities (current contract; `tcp` added for forward in v1.2.0) | `exec`, `pty`, `stdio`, `sftp`, `tcp` |
| KoKo prerequisites | `ENABLE_VSCODE_SUPPORT` and `ENABLE_LOCAL_PORT_FORWARD` enabled on the authorized server (no server-side changes were made by `jms`) |
| Test target | `<asset>@<server>` (redacted host/account), with real credentials from the user's installed config |

Build identity is version + verifiable revision; a bare `dev` without a
revision is rejected. The macOS CLI and Linux helper have the same build
identity even though they are different OS/arch artifacts.

### v1.1.0 release verification (2026-12-28)

The v1.1.0 GitHub Release was built by Release workflow run `52323536644` from
annotated tag `v1.1.0` on clean `main` commit
`9c1f83db2207cb221cf648faea12952e0e8fd19b`. All four archives and
`checksums.txt` were downloaded: the local SHA256 values and GitHub asset
digests matched, each archive contains `jms`, `LICENSE`, and `README.md`, and
the bundled `LICENSE`/`README.md` match the repository at the tag. All four
binaries embed Go 1.27.5, module `v1.1.0`, revision `9c1f83db...`, and
`vcs.modified=false`. The darwin_arm64 binary prints `jms version 1.1.0`,
exits 0 for `--help`, `tunnel --help`, and `cache --help`, and has no `mcp`
command (exit 2). The Linux binaries were inspected but not executed on macOS.
The local macOS install was updated through the official installer; `jms`,
`jumpserver`, and `jms-go` report `jms version 1.1.0`.

No new live tunnel run was performed with the v1.1.0 artifact; the live
evidence remains TUN-1..TUN-14 at the revisions named above. The asset helper
previously installed from `818e1a6` (`1.1.0-dev`) is not build-compatible with
the v1.1.0 release and was not changed by this local install; update it to a
matching v1.1.0 helper separately before using tunnels. This release
verification is not a substitute for live acceptance.

### v1.1.1 release verification (2026-12-29)

The v1.1.1 GitHub Release was built by Release workflow run `52544212870`
from annotated tag `v1.1.1` on clean `main` commit
`93e5b1de51f8f76040f4b04b59d2670c878ddf5c` (PR #11 merge, containing the
stdin-backpressure fix `9aeb794`, tunable `--stdin-window` `b3e4d79`, and
release-status docs `81a9d0c`). All four archives and `checksums.txt` were
downloaded: local SHA256 values matched `checksums.txt` and the GitHub asset
digests, each archive contains `jms`, `LICENSE`, and `README.md`, and all four
binaries embed Go 1.27.5, module `v1.1.1`, revision `93e5b1db...`, and
`vcs.modified=false`. The darwin_arm64 binary prints `jms version 1.1.1` and
lists `--stdin-window` in both `tunnel up --help` and `serve --help`. The
local `jms`, `jumpserver`, and `jms-go` installs were updated to the official
v1.1.1 artifact. No new live tunnel run was performed with the final release
artifact; TUN-15 live evidence was collected on clean fixed build `b3e4d79`
(same code as the release merge, differing only in release-status docs and
the merge commit). The asset could not download the GitHub release asset
directly (timeout), so the official Linux amd64 archive and `checksums.txt`
were transferred with `jms sftp`; the asset-side SHA256 matched
`checksums.txt`, and the same extract/install/symlink steps were run as root.
Both the system helper `/usr/local/bin/jms` and the login-PATH-preferred
`~/.local/bin/jms` (plus their `jumpserver` symlinks) now report
`jms version 1.1.1` with module `v1.1.1`, revision `93e5b1db...`, and
`vcs.modified=false`. After the user-local update, `jms tunnel up <asset>`
with the default `jms` helper auto-start reported daemon/helper/client `1.1.1`
+ `93e5b1db...`, `compatible: true`, and `exec --via tunnel` returned
`installed-v1.1.1-ok`; the owner was stopped with `tunnel down --all`. This
release verification is not a substitute for live slow-consumer/NFS acceptance.

### v1.2.0 release verification (2026-12-31, re-published with Windows archive)

The v1.2.0 GitHub Release was re-published by Release workflow run `52898580439`
from annotated tag `v1.2.0` on clean `main` commit
`b4ca054a4b8ef69677dc76a7e0165aba4cf373f1` (PR #15 forward, PR #16 trzsz, and
PR #12 Windows client already merged, test-only bridge close-ordering fix
`e80cde0`, release-status docs `9f72600`, Windows release configuration
`6fa4e3e`, and Windows install docs `b4ca054`; the original v1.2.0 tag on
`9f72600` was replaced per maintainer request to add the Windows archive). The
release has five archives plus `checksums.txt`; all five archive SHA256 values
match `checksums.txt` and the GitHub asset digests. The Windows zip
(`jms-cli_1.2.0_windows_amd64.zip`) was downloaded: it contains `jms.exe`,
`LICENSE`, and `README.md`; `jms.exe` is a PE32+ x86-64 console executable
embedding Go 1.27.5, module `v1.2.0`, `GOOS=windows`, `GOARCH=amd64`, revision
`b4ca054a...`, and `vcs.modified=false`. The four Linux/macOS tar.gz archives
use the same GoReleaser archive configuration verified for the first v1.2.0
publication (`jms`, `LICENSE`, `README.md`). The WinGet manifest is submitted
as microsoft/winget-pkgs PR #522730; that PR has been withdrawn, so no WinGet
distribution is provided. No new live tunnel or forward run was performed with
the final release artifact;
FORWARD_CHECKLIST.md PARTIAL/NOT RUN rows and the Windows
WINDOWS_CHECKLIST.md/FORWARD_CHECKLIST.md/TRZSZ_CHECKLIST.md results remain as
recorded. This release verification is not a substitute for live acceptance.

### v1.2.3 release verification (2027-01-01)

v1.2.3 is the tunnel/forward healthy-link reuse bugfix release (PR #20,
merge `94bffa1`; optimization commit `2537f69`). Healthy links are now pure
data plane: `exec`/`login`/`sftp`/`ssh-pipe --via tunnel` opens and accepted
`forward` TCP connections reuse the established SSH/helper link with no
`RevalidateAsset`, JumpServer API call or new connection token; only link
establish/rebuild validates and creates a token. Concurrent rebuilds share one
validation/rebuild attempt. No new live TUN functional row was added for
v1.2.3: the behavior is covered by offline regression tests (`exec`/`pty`/
`sftp`/`stdio` and sequential/concurrent forward connections; zero API/token/
login on healthy links, permission changes observed only on rebuild, and
singleflight rebuild failure). Real-environment evidence is the benchmark pair
[REPORT-post-opt.md](../../benchmarks/tunnel-forward/REPORT-post-opt.md) and
[REPORT-retest-20270101.md](../../benchmarks/tunnel-forward/REPORT-retest-20270101.md):
measured on clean `1.2.3-dev` builds at revisions `9d6bcf2` and `e2deedf`,
whose production code is identical to `2537f69`; live coverage is the
`forward` TCP data plane only. Raw result files are local and ignored. The
final v1.2.3 release artifact was not separately benchmarked or live-accepted.
Still NOT RUN: live permission revocation/rebuild, forward data-plane 401
renewal (FWD-9), Windows real-machine retest of this optimization, and
per-command live performance benchmarks for `exec`, `login`, `sftp` and
`ssh-pipe --via tunnel` (they share the fast path and are covered by offline
regression). The 4-stream parallel benchmark is a single-round reference;
loaded upload probes show occasional pre-existing stalls. TUN-12's description
of per-operation revalidation below is a historical `fb69299` observation and is
not the current v1.2.3 contract.

Release verification: annotated tag `v1.2.3` points to
`ad210b043e58f1fb80176b0e599b01d7eeca28af` (PR #21 merge commit); Release
workflow `53084009707` succeeded and published the GitHub Release. All five
archives plus `checksums.txt` were downloaded; SHA256 values match both
`checksums.txt` and the GitHub asset digests. The four tar.gz archives contain
`jms`, `LICENSE` and `README.md`; the Windows zip contains `jms.exe`, `LICENSE`
and `README.md`. Binaries report module `v1.2.3`, Go 1.27.5, revision
`ad210b043e58f1fb80176b0e599b01d7eeca28af`, `vcs.modified=false` and the
expected GOOS/GOARCH; the macOS arm64 binary prints `jms version 1.2.3`.

Runs TUN-1..TUN-11 were performed on `27f72d4`. Post-review changes landed in
`fb69299` (daemon self-build verification, live permission-list revalidation,
status protocol fields, pending-open idle guarding, `--via` help updates and
`stat` human-label control-character replacement). TUN-12 re-ran that code end
to end; where behavior changed, TUN-12 is the decisive evidence. The final
reviewed tree `93a46dc` adds only the helper ready-ordering fix (publish
in-process ready state before the ready line, rollback on write failure); it
was verified by helper stress/race tests and not by rerunning live acceptance
(the `fb69299` real flow already succeeded). Earlier scenarios not repeated in
TUN-12 (raw PTY login, rsync upload, mismatch-helper rejection,
`--idle-timeout 0`, auto-start) remain recorded as evidence for `27f72d4`, not
as fresh runs of `fb69299`/`93a46dc`. TUN-13 additionally verifies cumulative
operation usage counters on clean `2f03fb3` (`8a36396` code + documentation),
installed locally and on the asset as `1.1.0-dev` for manual testing.

### Temporary test artifacts (not product paths)

All of the following were **temporary test artifacts or manual-test installs**,
not distributed or installed product paths. Temporary artifacts are removed
after verification by the lead; the TUN-16 worktree binaries may remain as
manual-test installs for the user:

- `/tmp/jms-tunnel-e2e-2359` — temporary Linux helper launcher on the asset
  used through `tunnel up --serve-command`; not on `PATH` and not a server
  installation.
- `/tmp/jms-tunnel-e2e-mismatch` — temporary helper built with
  `Version=9.9.9-version-test` for the mismatch-rejection run.
- `/tmp/jms-tunnel-e2e-final` — temporary matching Linux helper used for the
  final `fb69299` reverification (TUN-12).
- `/usr/local/bin/jms` — first installed temporarily as the matching helper on
  the asset login `PATH` for the auto-start test, then removed. It was later
  reinstalled from `2f03fb3` as `1.1.0-dev` specifically so the user can test
  the tunnel manually; it is not a published release artifact.
- Remote transfer test files under the asset `/tmp` used generated names
  beginning `jms-tunnel-rsync-`, `jms-tunnel-sftp-` and `jms-final-`. TUN-5
  and TUN-6 record exact cleanup; for TUN-6 only the `.r1` and `.r2` files were
  remote (`.down`/`.relaydown` were local download targets). Local `/tmp/jms-*`
  logs/artifacts from these runs are temporary test artifacts only.
- TUN-15 temporary artifacts: asset-home temporary helper binaries
  `jms-issue10-baseline/jms` and `jms-issue10-fixed/jms`, a temporary
  `jms-issue10-slow-rsync.py` throttled stdin forwarder for the slow-consumer
  rsync scenario, and generated remote destination directories
  `/var/tmp/jms-issue10-*`; local `/tmp/jms-issue10/` source tree, binaries,
  logs and temporary baseline clone. All are test artifacts (not product
  paths) and were removed after verification.
- TUN-16 temporary artifacts: the in-process real harness used to invalidate
  the owner's in-memory Bearer and cookie and drive the real CLI against the
  real JumpServer/OTP/KoKo/helper was deleted and is not in the repository; the
  temporary empty `XDG_CACHE_HOME` used to verify the Login/no-Login paths was
  removed. The `1.2.0-dev-authfix` binaries installed at the asset and local
  `~/.local/bin/jms` are manual-test installs of the worktree build, not
  release artifacts.

No automatic helper upload or server configuration change is implemented or
claimed.

## Results

Status values: **PASS** (real run, criteria met), **FAIL** (real run, criteria
not met), **BLOCKED** (prerequisite/environment prevented a real run), **NOT
RUN** (pending). Values such as PIDs, ports and timings are observations from
one run, not fixed constants; each owner creation has new values. Unless noted,
TUN-1..TUN-11 were observed on `27f72d4`; TUN-12 was observed on final
reviewed `fb69299`.

| ID | Item | Status | Redacted evidence / notes |
|---|---|---|---|
| TUN-1 | Pre-created helper: `jms tunnel up <asset>@<server> --serve-command /tmp/jms-tunnel-e2e-2359 --json` | **PASS (lead real run, 2026-12-28)** | Same build `dev` + revision `27f72d4...`; command returned in **1.568 s** with `state: "ready"`, `link: "up"`, `auth: "valid"`, `compatible: true`. Status observed daemon/helper/client versions `dev` with matching revision; local daemon `protocol_version=1` and asset RPC protocol `2` (status now exposes both separately as `protocol_version`/`helper_protocol_version`); capabilities all four. An earlier run observed local daemon PID 28402, asset helper PID 2555744, asset loopback port 35435; later idle=0 run observed different values (see TUN-9). |
| TUN-2 | Reuse for independent `exec --via tunnel` processes | **PASS (lead real run)** | Two separate CLI processes used the existing owner without a new login. One returned the expected hostname/command output; another exercised separate stdout/stderr delivery; a remote command exiting `7` propagated exit status `7`. Operations did not replay or fall back. |
| TUN-3 | Fixed-window `jms stat` around two reused exec operations | **PASS (lead real run)** | The two fixed-window reuse probes wrote `window-command-1`/`window-command-2`. Window `[2026-12-28T00:09:13+08:00, 2026-12-28T00:09:18+08:00)`; `snapshot_at=2026-12-28T00:09:18.068522+08:00` (captured before this command's own login at `00:09:18.106+08:00`). Sanitized JSON: `scope: "current_user"`, `sessions: []`, `logins: []`, summary totals both **0**. Pagination evidence: `/api/v1/terminal/my-sessions/` page returned 460 / historical count 460, oldest `2026-08-01T14:31:59+08:00`; `/api/v1/audits/my-login-logs/` returned 764 / historical count 764, oldest `2026-08-01T14:31:03+08:00`; both `boundary_complete: true`, `completion: "crossed_since"`, duplicate IDs 0. Query returned real records to cross `since` and still reported zero records inside the window. Owner setup happened outside this window (setup creates one asset shell session; see Notes). |
| TUN-4 | Real local PTY `login --via tunnel` | **PASS (lead real run)** | Real local PTY invoked `login --via tunnel`. Remote observed `TERM=xterm-256color`, `COLORTERM=truecolor`, `tput colors` = `256`, and raw truecolor SGR `\x1b[38;2;1;2;3mJMSRGB\x1b[0m` (preserved bytes). Initial `stty size` = `30 100`; after local resize, remote `stty size` = `44 132` and the resized marker command completed. Ctrl+] exited with status **0** and the local terminal was restored. |
| TUN-5 | rsync upload through `jms ssh-pipe --via tunnel` | **PASS (lead real run)** | rsync uploaded a generated file `jms-tunnel-rsync-000934-28511.txt` via the tunnel; child exit 0, rsync reported `sent 181 bytes  received 35 bytes`, remote sha256 matched the local file, and the exact remote file was removed. stdout remained protocol-only; no stderr output was observed. |
| TUN-6 | SFTP upload / download / same-asset relay via `--via tunnel` | **PASS (lead real run)** | Upload, download, relay and relay-download of an 8192-byte random file all completed with MD5 match `08d4eb4075caa75d3a36e1754253e5e1` on both sides and `cmp` OK locally. Transfer summaries: upload/download/relay each 1 file, 8192 bytes, 4 workers; verification rounds passed. The exact remote files were `/tmp/jms-tunnel-sftp-000939-28538.r1` (upload) and `/tmp/jms-tunnel-sftp-000939-28538.r2` (relay); those remote files were cleaned by exact path. `.down` and `.relaydown` were local download destination files, not remote files. Same-asset relay only; cross-server relay is NOT RUN. |
| TUN-7 | Mismatched helper rejection | **PASS (lead real run)** | A helper built from the same source with `Version=9.9.9-version-test` and installed at temporary `/tmp/jms-tunnel-e2e-mismatch` was rejected with exit **1** and a helper build mismatch error; no live owner was created (the owner never reported ready; the RPC token was not accepted). No mismatched owner was reused or taken over. |
| TUN-8 | `--idle-timeout 0` and clean `tunnel down` | **PASS (lead real run)** | `tunnel up ... --idle-timeout 0 --json` reported `state: "ready"`, `idle_disabled: true`, `idle_timeout: "never"`, `idle_for: "0s"`, `active_operations: 0`, capabilities all four, daemon/helper/client revision `27f72d4...`, `compatible: true`. Observed daemon PID **28681**, helper PID **2557665**, asset port **33985** for this run (not fixed values). The subsequent `tunnel down` stopped the owner cleanly. |
| TUN-9 | Auto-start helper installed as `jms` on asset `PATH` | **PASS (lead real run)** | With no live owner and the matching helper temporarily installed as `/usr/local/bin/jms` (confirmed absent before install), the first independent `exec --via tunnel` logged in once (stderr had exactly one `Authenticating to JumpServer` line), started the owner/helper, printed `auto-start-ok`, and exited 0. A second independent `exec --via tunnel` produced `auto-reuse-ok`, exited 0, and wrote **zero** stderr lines (no login). That temporary install was removed after verification; it was later reinstalled from `2f03fb3` for manual testing (TUN-13). This validates auto-start only for a matching helper named `jms` on the asset login `PATH` (on `27f72d4`; not re-run on `fb69299`). |
| TUN-10 | Secret hygiene / isolation | **PASS (observed/reviewed in real runs)** | Real credentials were supplied only through the user's installed configuration; no credential was copied into the repository, acceptance artifacts, command output or this record. Status displayed no tokens/cookies. Remote cleanup used exact generated paths only. Temporary paths `/tmp/jms-tunnel-e2e-2359`, `/tmp/jms-tunnel-e2e-mismatch` and `/tmp/jms-tunnel-e2e-final` were removed after verification; `/usr/local/bin/jms` was reinstalled from `2f03fb3` for manual testing and contains no credentials. |
| TUN-11 | Local automated regression (NOT acceptance evidence) | **PASS (offline, not acceptance)** | Earlier docs-author run on `27f72d4`: `CI=1 go test ./internal/tunnel/... -count=1` → `helper` ok 2.552s, `rpc` ok 3.564s, `runtime` ok 6.553s; `CI=1 go test ./internal/stat ./internal/cli -run <targeted stat/CLI regex> -count=1` → both ok; `CI=1 go test ./e2e -count=1` inert ok 0.377s; `JMS_E2E=1 go test ./e2e -run '^TestFake' -count=1` ok 3.357s (existing P0/P1/P2 fake harness, no tunnel/stat tests). Safe no-network CLI exit checks matched the docs: bad `stat` timestamp exit 1, bad `--page-size` exit 2, unsupported `--via` and `--via tunnel -b ssh` exit 2, `tunnel up`/`down` missing arguments exit 2. On clean `fb69299`, docs author's full `CI=1 go test ./... -count=1` exposed a real helper ready-ordering race in `TestHelperStartupSequenceAndShutdown` (`Server.Ready()` false immediately after the ready line; helper wrote the ready line before publishing `ready`/`isReady`); a subsequent full run passed. This was fixed in **`93a46dc`**: helper now publishes in-process ready state before writing the ready JSON line and rolls back on write failure. Docs author reran on `93a46dc`: `CI=1 go test ./internal/tunnel/helper -run '^TestHelperStartupSequenceAndShutdown$' -count=20` ok (8.226s) and `CI=1 go test -race ./internal/tunnel/helper -count=2` ok (6.207s). Docs author also ran `CI=1 go test -race ./internal/tunnel/... ./internal/stat ./internal/cli -count=1` during final verification → helper 3.792s, rpc 4.694s, runtime 10.604s, stat 1.118s, cli 11.369s all ok. Lead reports full `go test ./...` and `CI=1 go test -race ./...` pass at `fb69299`, and helper stress/race pass after `93a46dc`. Coverage includes framing, version/capability/token rejection, real local PTY/process cleanup, real daemon+Unix socket lifecycle/idle/revalidation, stat pagination/error/redaction, and CLI flag/exit behavior; `revalidate_test.go`/`daemon_identity_test.go` add live-permission/self-build regression; `ssh_e2e_test.go` binds loopback `:2222` for a local fake KoKo and skips if unavailable. No e2e live tunnel/stat test exists. These results are regression only and are not substituted for TUN-1..TUN-10/TUN-12. |
| TUN-12 | Final real reverification (build `fb69299`; final reviewed tree `93a46dc`) | **PASS (lead real run, 2026-12-28)** | Build `fb69299d27d2e8b441a69a89aec81466a7378adc`; local CLI and asset helper both `dev` + same revision. Final reviewed tree `93a46dc` adds only the helper ready-ordering fix (stress/race tested; no live rerun needed). With matching helper at temporary `/tmp/jms-tunnel-e2e-final`, `tunnel up ... --json` reported `state: "ready"`, `link: "up"`, `auth: "valid"`, `compatible: true`, all three version/revision fields `dev` + `fb69299...`, `protocol_version: 1`, `helper_protocol_version: 2`, daemon PID **34945**, helper PID **2571497**, asset port **34659**, `idle_timeout: "30m"`, capabilities all four. Reused `exec --via tunnel` returned `final-revalidation-ok` with exit **0**; this exercised the new live permission-list revalidation against the real JumpServer. SFTP upload/download of 17 bytes matched MD5 `53a2d9477d1f2b76e1cad36880406cd8` on both sides and local `cmp` OK (generated remote path `/tmp/jms-final-002313-34977.remote`; local `.down` destination). Fixed-window `stat` around another reuse exec: `[2026-12-28T00:23:14+08:00, 2026-12-28T00:23:16+08:00)`, `snapshot_at=2026-12-28T00:23:16.651285+08:00` (own login at `00:23:16.703+08:00`), `sessions: []`, `logins: []`, totals **0**; `/api/v1/terminal/my-sessions/` returned 464 / historical 464, oldest `2026-08-01T14:31:59+08:00`; `/api/v1/audits/my-login-logs/` returned 774 / historical 774, oldest `2026-08-01T14:31:03+08:00`; both `boundary_complete: true`, `completion: "crossed_since"`, duplicate IDs 0. `tunnel down` then succeeded. Temporary helper `/tmp/jms-tunnel-e2e-final` is being removed after verification. |
| TUN-13 | Cumulative status usage counters (build `2f03fb3`, `1.1.0-dev`) | **PASS (lead real run, 2026-12-28)** | Local `jms-go` and asset `/usr/local/bin/jms` were both built from `2f03fb3...` with `Version=1.1.0-dev` and `compatible: true`. After starting a 10-minute-idle tunnel, status human/JSON showed all four counters at **0**. Two independent `exec --via tunnel` commands then showed `exec=2`. One real local-PTY `login --via tunnel` ended via Ctrl+] with exit 0 and showed `pty(logins)=1`. One 4096-byte `sftp --via tunnel` upload completed with verification and showed `sftp=1` while `exec` stayed **2**, proving internal SFTP sessions and verification execs were not counted; a subsequent deliberate tunnel-exec cleanup changed `exec` to **3**. One `rsync -e 'jms-go ssh-pipe --via tunnel'` upload showed `stdio=1`. Final JSON: `pty_count: 1`, `exec_count: 3`, `sftp_count: 1`, `stdio_count: 1`, `active_operations: 0`; human line: `operations: pty(logins)=1 exec=3 sftp=1 stdio=1`. The generated remote rsync file was removed by exact path, the tunnel was stopped, and the local/remote matching builds remain installed for manual testing. |
| TUN-14 | `ssh-pipe` host-only target uses default JumpServer alias (build `818e1a6`, `1.1.0-dev`) | **PASS (lead real run, 2026-12-28)** | Local CLI and asset helper were installed from `818e1a6...`; all unit tests/vet passed. Direct openrsync invocation `rsync -avz -e 'jms-go ssh-pipe' <local> <authorized-asset-address>:/tmp/<generated>` (host-only target, no `@server`) uploaded successfully using default alias `<server>`; JumpServer resolved the address to the authorized asset. For tunnel mode, a new owner was started for `<asset>@<server>` without touching a pre-existing user session on another target; `rsync -avz -e 'jms-go ssh-pipe --via tunnel' <local> <asset>:/tmp/<generated>` (host-only target) uploaded successfully and that owner's status showed `stdio=1`. Generated remote files were removed by exact path and the new test owner was stopped with `tunnel down <asset>@<server>`. This validates both direct and tunnel paths defaulting to the configured alias. |
| TUN-15 | Issue #10 tunnel stdin backpressure and `--stdin-window` (baseline `9fa1da1`, fixed/tunable `b3e4d79`) | **PASS (lead real run, 2026-12-29; local ext4 + throttled consumer; NFS NOT RUN)** | Real KoKo tunnel to `<asset>@<server>`, matching local CLI and temporary asset helper for each pair, `compatible: true` and `helper_protocol_version: 2`. **Baseline `9fa1da1`**: fast local-ext4 tree of 1280 files / 160 MiB with default incremental recursion succeeded (7 s), confirming the asset's fast ext4 alone does not always trigger the old queue overflow. Slow-consumer scenario: real rsync over the real tunnel with `--rsync-path='python3 <temp slow forwarder>'` limiting remote stdin consumption to ~320 KiB/s, 128 files / 4 MiB; baseline failed in ~1 s with exit 10, `jms ssh-pipe: fatal: ... rpc: helper error (stdin_overflow): stdin queue is full`, rsync broken pipe, 0 files landed. **Fixed `b3e4d79`** with default helper window (`--stdin-window 1048576` observed in helper argv): same slow scenario exit 0 in ~13 s, 128 files landed, per-file sorted sha256 aggregate `20b692b5200a376bbd59de25ac3a631eab50953d0c0266e8785442694d95796e` matched local. Same fixed owner: fast 1280 files / 160 MiB default incremental recursion exit 0 in ~8 s, aggregate sha256 `9c230e72c46c46ce542fb472bf784dfc8f505c4d68efba6814b5341e848be6e3` matched local. **Tunable flag**: owner recreated with `tunnel up ... --stdin-window 4MiB`; asset helper argv showed `--stdin-window 4194304`; slow rsync scenario exit 0 in ~14 s with 128 files and matching hash. Invalid `--stdin-window 65MiB` exited 2 before owner creation with range error `stdin window must be between 32768 and 67108864 bytes`. Owners were stopped with `tunnel down --all`; generated destinations and temp helpers/scripts were removed by exact path. **NOT RUN**: real NFS destination, 68 GiB / 152k-file full tree, and live high-BDP throughput/benchmark (asset had only local ext4). |
| TUN-16 | Session-expiry recovery: real 401 owner automatic renewal, CLI Login + `RenewSession` hot-swap, legacy owner compatibility | **PASS (lead real run; core scope below; remaining sub-items NOT RUN)** | Build: local CLI, owner daemon and asset helper `1.2.0-dev-authfix` + revision `242fef808ac412688911e56267226f91cccbab19` (`vcs.modified=true`, uncommitted worktree); helper SHA256 `23685676531c9bd18f0b0689feb79c3333060f7e510faa427ed668fedaf1e0c2` installed on asset `/usr/local/bin/jms` and asset `~/.local/bin/jms`; local `~/.local/bin/jms` same build. Target real server alias `<server>`, asset `<asset>` (x86_64 Linux, SSH). **Legacy owner compatibility**: old owner `1.2.0-dev@94cf0bd` (protocol 2) was visible in new CLI `tunnel status`; legacy `state=auth_expired` was normalized to `state=degraded` in display, JSON/human output had no `auth` field, and new CLI `tunnel down` stopped the old owner successfully (protocol 2 compatible). **New owner baseline**: daemon/helper/client matched, `protocol_version=2`, `helper_protocol_version=3`, `compatible=true`, `state=ready`, `link=up`; JSON had no `auth` field and human output no `auth=`. Real `exec --via tunnel` succeeded; real `sftp --via tunnel` upload + download md5 verification round trip succeeded; `forward up -L 127.0.0.1:3080:127.0.0.1:3080 <asset>@<server>` succeeded. **Real 401 in-process harness (deleted, not in repo)**: connected real JumpServer/OTP/KoKo/helper; invalidated both Bearer and cookie in the real owner's memory, first confirming the real server returned 401 (`ErrAuth`); this was not a wait for natural expiry. Scenario A (real username/password/OTP secret retained): real CLI `exec --via tunnel` succeeded without CLI Login (temporary empty `XDG_CACHE_HOME`; stderr had no `Authenticating`/`Reauthenticating`), owner PID and helper ServePID unchanged, CLI status `state=ready` and no `auth` field. Scenario B (refresh credentials removed): real CLI `exec --via tunnel` (empty auth cache) performed real Login (stderr showed `Authenticating to JumpServer`) + `RenewSession` hot-swap and then succeeded; owner/helper PIDs unchanged, forward mapping `f1` (port 3080) preserved, subsequent exec succeeded; CLI `tunnel down` stopped the in-process owner cleanly. **Audit**: the audit window showed 7 login-log records including Web/platform logins; no precise per-event attribution was performed, so do not claim a specific automatic renewal produced exactly one log. **NOT RUN**: natural 24-hour TTL expiry; interactive MFA prompt path without an OTP secret; `ssh-pipe --via tunnel` real 401/non-interactive fallback; `forward up`/`tunnel up` proactive refresh live path; forward data-plane per-connection 401 auto-renewal (FWD-9 remains NOT RUN); existing active stream continuing across expiry. Local runtime/CLI regression covers the code paths; no other live PASS is claimed. |
| TUN-17 | Default helper lookup uses common PATH prefix instead of relying on asset shell profile | **PASS (lead real run + local shell regression)** | Build: local CLI, owner daemon and temporary asset helper `1.2.2-dev-pathfix` + revision `a96f47eb0fa6156db1cc84d3ad7258ef142a730f` (`vcs.modified=true`, uncommitted helper-PATH fix). On real server alias `<server>`, asset `<asset>` (x86_64 Linux, SSH), the matching helper was installed **only** as the bare name `<asset-home>/.local/bin/jms-pathfix`; `command -v jms-pathfix` was empty in the asset's non-interactive shell PATH (no `<asset-home>/.local/bin`). New CLI `tunnel up <asset>@<server> --serve-command jms-pathfix` succeeded with `state=ready`, `compatible=true`, matching daemon/helper version and revision, and real `exec --via tunnel` returned `pathfix-helper-found-ok`. This proves the explicit common PATH prefix (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`, `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`, `/sbin` + inherited PATH) finds a helper without profile PATH configuration. Local shell regression covers `$HOME/.local/bin`, `$HOME/bin`, and existing-PATH fallback; absolute helper paths remain unchanged and `~` is not expanded. Test helper and owner were removed; the v1.2.1 owner and forward mapping were restored. **NOT RUN**: Windows asset helper (unsupported); `--via tunnel` auto-start with default `jms` on a host where `/usr/local/bin/jms` is absent (same code path as the bare `jms-pathfix` lookup). |

## Notes and interpretation

- **Final reviewed tree vs earlier runs:** TUN-1..TUN-11 were observed on
  `27f72d4`. `fb69299` adds the daemon self-build identity check, live
  `permed_accounts`/`permed_protocols` revalidation, separate
  `protocol_version`/`helper_protocol_version` status fields and `--via` help
  updates, pending-open idle guarding, and control-character replacement in
  `stat` human labels. TUN-12 is the final real reverification, run on
  `fb69299`. The final reviewed tree `93a46dc` adds only the helper
  ready-ordering fix (publish in-process ready state before the ready line,
  rollback on write failure), verified by helper stress/race tests; no live
  rerun was needed because the `fb69299` real flow already succeeded. TUN-1..
  TUN-11 remain evidence for `27f72d4` and must not be described as fresh runs
  of `fb69299`/`93a46dc`.
- **Why `stat` zeroes are meaningful here:** both fixed windows were placed
  around reused `exec` operations, after owner creation. In TUN-3 the audit
  query returned historical pages (460 sessions, 764 logins; completed by
  crossing `since`) while the window itself contained zero asset sessions and
  zero platform logins; in TUN-12 the same held with 464 sessions/774 logins.
  In both runs the command's own login occurred after `snapshot_at`. This is a
  measurement of those windows, not a general proof that `stat` or session
  reuse can never fail; see the NOT RUN items below. Creating a tunnel owner
  itself creates one platform login and one asset shell session. That
  platform-login statement applies to the builds listed above, before the Web
  authentication cache was introduced. Automatic renewal or the CLI fallback
  session handoff after an authentication rejection adds one platform login
  to the audit window; the zero-login windows above were measured without
  session expiry/recovery and remain valid for that condition. TUN-16
  observed 7 login-log records in its audit window including Web/platform
  logins, but did not attribute a specific single renewal to exactly one
  record; treat that as an audit-window observation, not precise per-event
  proof.
- **PTY environment:** `TERM=xterm-256color` and `COLORTERM=truecolor` reflect
  the real local terminal that was forwarded through the allowlist; a `dumb`
  or missing local TERM falls back to `xterm-256color` and strips color
  advertising. Arbitrary variables and `PATH` are not forwarded.
- **Auto-start scope:** only tested on `27f72d4` with the helper named `jms` on
  the asset login `PATH`. The pre-created custom-path flow uses
  `tunnel up --serve-command PATH`; no automatic upload or server change is
  claimed. TUN-12 used the pre-created custom helper path.
- **SFTP semantics:** tunnel SFTP runs the asset's trusted system
  `sftp-server` (or the absolute `--sftp-server` override) and bridges raw SFTP
  bytes; filesystem permissions/audit may differ from native KoKo SFTP, while
  chroot rules (`./`, `/`, prefix) are unchanged. The tested system was Linux;
  fixed candidate paths are probed without `PATH`.
- **Status protocol fields:** `protocol_version` is the local CLI/daemon
  protocol (`1`); `helper_protocol_version` is the asset RPC protocol (`2`).
  TUN-12 status JSON explicitly shows both fields, and the human helper line
  prints `protocol=2` (daemon line `protocol=1`). The earlier saved idle=0
  JSON was captured before the separate `helper_protocol_version` display
  field was added. PIDs/ports in the saved artifacts are observations, not
  stable identifiers. These protocol values are historical TUN-12 observations;
  the current contract is local protocol `2` and helper RPC `3`, and current
  status no longer includes an `auth` field (the `auth: "valid"` values in
  earlier rows are historical observations). TUN-16 observed the current
  contract live: local `protocol_version=2`, helper RPC `3`, and no `auth`
  field in tunnel status JSON/human output.
- **Self-build and live permission checks:** at revision `fb69299`, TUN-12
  exercised the then-current permission-list revalidation on every reused
  operation against the real JumpServer (the permission lists at that time
  granted the bound account/protocol). Since v1.2.3 that per-operation behavior
  is replaced: healthy-link reuse performs no revalidation, API call or token
  creation; validation happens only on link establish/rebuild. The daemon
  self-build mismatch and revoked-permission rejection paths are covered by
  local tests (`daemon_identity_test.go`, `revalidate_test.go`,
  `runtime_unit_test.go`); see NOT RUN for what was not exercised live.

## NOT RUN / limitations

The following were **not** separately verified against real resources and must
not be claimed as live-accepted:

- Cross-server `sftp --via tunnel` relay between two real JumpServer-managed
  assets (only one authorized asset/server was available). Same-asset relay
  passed (TUN-6).
- Linux **local CLI** and real desktop GUI terminal behavior; the live runs
  used macOS arm64 local CLI. The asset was Linux and its helper PTY was
  exercised through TUN-4.
- TUN-16 core session-expiry recovery passed on a real 401 (owner automatic
  renewal and CLI Login + `RenewSession` hot-swap with unchanged owner/helper
  PIDs, preserved forward mapping, status without `auth`, and legacy owner
  normalization), but these specific sub-items remain **NOT RUN**: natural
  24-hour TTL expiry; interactive MFA prompt path without an OTP secret;
  `ssh-pipe --via tunnel` real 401/non-interactive fallback; `forward up`/
  `tunnel up` proactive refresh live path; forward data-plane per-connection
  401 auto-renewal (FWD-9 remains NOT RUN); existing active stream continuing
  across expiry. Precise single-login attribution of the TUN-16 audit window
  was also not performed (only observation of 7 login-log records including
  Web/platform logins).
- **Live revoked asset permission** (account/protocol removed from
  `permed_accounts`/`permed_protocols` after owner creation -> `ErrIdentityChanged`,
  not auth expiry); TUN-12 verified live permission lists while valid, and
  local tests cover rejection. v1.2.3 observes revocation only on link rebuild;
  no live revocation-plus-rebuild test was run.
- **Swapped daemon binary** failing its own-build identity check against a real
  parent/asset; the rejection path is covered by
  `internal/tunnel/runtime/daemon_identity_test.go` (no API/socket touched),
  not by a live binary-swap test.
- Natural expiry after the default 30-minute idle timeout, and `tunnel down
  --all` with live Python tunnel owners present; `--idle-timeout 0` and
  explicit `down` passed, and Go-only `--all` behavior is covered by local
  tests.
- `ssh-pipe --via tunnel` creating a brand-new owner against an interactive-MFA
  server (no OTP secret) and all `--via tunnel` commands auto-starting with
  custom helper paths; auto-start was verified for `exec --via tunnel` only
  with `jms` on asset `PATH` (TUN-9, on `27f72d4`).
- Raw PTY login, rsync upload, mismatch-helper rejection, `--idle-timeout 0`
  and auto-start were not re-run on `fb69299`/`93a46dc`; their `27f72d4`
  evidence (TUN-4, TUN-5, TUN-7, TUN-8, TUN-9) remains valid for that revision,
  while TUN-12 covers `fb69299` readiness, reused exec/SFTP/stat/down and live
  permission-list revalidation (historical `fb69299` behavior; see the v1.2.3
  note above).
- Multi-page/window `stat` snapshots on real audit data with many pages,
  real incomplete-pagination error paths, and unknown-status records; local
  `internal/stat` tests cover these. Both live `stat` runs read complete pages
  but the requested windows were empty.
- `jms stat` standalone proof that no asset session was opened; the statement
  rests on code inspection (audit-only API calls, no asset resolution) and the
  observed window result.
- Issue #10 TUN-15 real NFS v3 destination, the ~68 GiB / 152,235-file DVC
  cache tree, and live throughput/memory benchmarks were NOT RUN: the
  authorized asset had only local ext4. TUN-15 did verify the exact
  `stdin_overflow` failure and its fix over the real KoKo tunnel using a real
  rsync with a throttled-stdin remote wrapper on local ext4. Do not cite
  TUN-15 as NFS or full-scale acceptance.

## Real-time telemetry and performance validation - 2027-01-02 (PARTIAL)

Local fake-KoKo regression verifies the helper PING path, probe admission and
status projections. A real benchmark on the configured JumpServer test server
and Linux asset then compared a clean baseline build with the candidate worktree build. The detailed
method, raw result locations, limitations and tables are in
`benchmarks/tunnel-forward/REPORT-telemetry-20270102.md`.

- [x] **TUN-18 live telemetry semantics - PASS for the forward-traffic scope;
  other operation kinds and full helper saturation remain NOT RUN**: while
  candidate forward traffic ran, 197 and then 206 successful paired `tunnel
  status --json` / `forward status --json` queries reported live telemetry.
  The first run had 83 nonzero-rate samples, monotonic peaks and cumulative
  byte totals, probe data on every sample with zero probe failures, and 40
  subsequent zero-rate samples with unchanged totals before shutdown. A
  short run produced 22 per-mapping `telemetry` observations
  (`peak_active=16`, `accepted_total=47`, open-latency p50/p95/max
  23.19/58.32/95.46 ms, n=47). The 64-data-connection plus reserved-PING
  saturation case was verified only by local admission tests, not live;
  exec/PTY/SFTP telemetry and probe-failure behavior were not separately
  exercised live.
- [x] **TUN-19 live performance gate - PARTIAL**: clean pre-change and candidate worktree
  builds each ran three rounds of connect, steady echo, parallel iperf,
  loaded probe and sshping, plus six clean iperf rounds, with raw, direct and
  jms paths in the same runs. Candidate jms p50/p95/max connection latency,
  steady p50/p95, six-round iperf medians (upload 14.09 vs 13.39 MiB/s,
  download 30.31 vs 25.78), parallel throughput, loaded probe and sshping
  showed no repeatable jms-only regression. One of two polling-run load
  outliers (1.18 s probe, one zero bin) did not reproduce and raw also had a
  zero bin in that run; the report retains it. The official KoKo reference
  path was NOT RUN because configured direct-login authentication was
  rejected, CPU usage was not captured, and baseline/candidate builds were
  measured in separate fresh runs (same window and rotated in-run path order,
  not round-interleaved across builds). These unmeasured items are not PASS.
