# Port forwarding acceptance checklist

Independent real-environment acceptance for issue 14:

- `jms forward up|status|down` and `--foreground`;
- owner-held local TCP listeners and helper TCP RPC channels through a real
  JumpServer/KoKo tunnel;
- TCP half-close, concurrency, removal and owner shutdown cleanup.

Status: **PARTIAL — 7 PASS, 2 PARTIAL, 1 NOT RUN**. Local fake-CLI/fake-KoKo
tests are protocol regression only and do not satisfy these rows.

Current session-recovery contract (TUNNEL_CHECKLIST TUN-16 PASS for core owner
renewal/CLI handoff and mapping preservation; forward data-plane 401
auto-renewal and `forward up`/`tunnel up` proactive refresh live paths remain
NOT RUN):
while a forward listener exists, the owner stays alive even when its session
needs a CLI refresh; tunnel status exposes only tunnel-owned state and has no
`auth` field or `auth=...` output. A failed automatic renewal returns an
authentication error for the new local connection only; existing streams,
listeners and mappings stay up. `forward up` does not call Open: when reusing
an owner it checks the internal pending-refresh diagnostic and, if present,
runs a normal Login (interactive MFA allowed), verifies the fresh session with
a lightweight authenticated `ListAssets(limit=1)` GET, and sends the new
session to the same owner via `RenewSession` before adding mappings (no Open
retry). `tunnel up` follows the same proactive refresh path; `forward
status`/`down` and `tunnel status`/`down` never trigger refresh or show an
`auth` field. Automatic renewal or fallback re-login adds a platform login to
the audit window; the FWD-2 zero-login observation was measured without
expiry/recovery and remains valid for that condition. TUN-16's real run
removed the owner's refresh credentials, refreshed via CLI Login +
`RenewSession`, and preserved the existing forward mapping `f1` (port 3080)
while owner/helper PIDs stayed unchanged; it did not exercise a forward
data-plane connection receiving a 401 or the `forward up`/`tunnel up`
proactive refresh path, so those remain NOT RUN.

Healthy-link reuse (v1.2.3): every accepted forward TCP connection on an
established link goes directly through the owner's helper TCP RPC with no
per-connection `RevalidateAsset`, JumpServer API call or new connection token;
only link establish/rebuild validates the bound asset and creates a token.
Offline regression covers sequential and concurrent connections with zero
asset API/token calls and permission changes observed only on link rebuild;
live benchmark evidence covers the forward TCP data plane (see the v1.2.3
section below).

Use only authorized assets and dedicated test TCP services. Do not point
forwarded connections at unrelated production services. Use explicit unique
local ports and remove the test mappings and owner afterwards.

## Prerequisites

- A real JumpServer/KoKo with `ENABLE_VSCODE_SUPPORT` and
  `ENABLE_LOCAL_PORT_FORWARD` enabled, plus an authorized SSH asset/account.
- Matching build identity for local CLI, owner and asset helper. Record the
  build version/revision; a mismatch must fail, not fall back.
- A dedicated TCP service bound on the asset's loopback (for example an HTTP
  or echo test service) and, if possible, a second service reachable only
  from the asset network.
- A protocol/client that can perform a write-half-close and then read the
  response; a plain one-shot echo is insufficient for the half-close row.

## Run record (2026-12-30)

- Local: macOS arm64, `jms` `1.2.0-dev2`, revision
  `94cf0bd75307d1a537a648ffabbc75e221b529a7`, `vcs.modified=true`.
- Asset `<asset>`: Linux x86_64, authorized existing account. The same
  version/revision was built as Linux amd64 and temporarily uploaded as the
  helper; the three participants reported `compatible: true`.
- Wire versions observed: local CLI/owner protocol `2`, helper RPC `3`,
  helper startup protocol `1`. JumpServer/KoKo server version was not
  captured, so this record does not claim a specific KoKo release.
- The initial direct-to-target design failed real half-close: KoKo tore down
  the whole channel on EOF. The final helper TCP RPC path passed the half-close
  checks below. This is a design-result record for the helper path only.

## Checks

- [x] **FWD-1 background listener — PASS**: one `forward up` invocation added
  three ephemeral local mappings; the CLI returned, and HTTP/half-close
  clients continued to work after the controlling CLI exited. `status --json`
  showed effective endpoints, owner PID and identical owner/helper versions.
- [x] **FWD-2 owner reuse — PASS**: owner PID stayed stable while mappings and
  connections were added. In the real audit window starting
  `2026-12-30 21:08:28 +0800`, four forwarded HTTP connections produced
  `sessions.total=0` and `logins.total=0`, with both query boundaries complete.
  Each forward uses a helper RPC `tcp` operation; no extra owner/login is
  created. The local connection count is visible as `active`.
- [x] **FWD-3 raw protocols and half-close — PASS**: real HTTP completed with
  the exact marker body. A target-only request was sent with binary payload,
  the client called `shutdown(SHUT_WR)`, and it received the complete
  `HALF:` response (1031 bytes incl. binary payload). A target-first service
  sent `GREETING\x00binary`, half-closed output, and then received the later
  client bytes `after-target-half-close\x00\xff`; the asset-side file matched.
  The listener stayed usable afterwards.
- [x] **FWD-4 multiple mappings and concurrency — PASS**: three mappings were
  created in one request; 32 concurrent HTTP/half-close clients all passed.
  A mapping configured with `--max-connections 2` showed `active=2` with two
  held connections; a third was not served until one slot was closed, then
  received its correct half-close response. Active returned to zero.
- [x] **FWD-5 foreground lifetime — PARTIAL**: `up --foreground` served a
  half-close connection, then SIGTERM made the CLI exit 0, removed its mapping,
  closed its port and left all background mappings intact. SIGINT/Ctrl+C,
  SIGKILL and terminal-close variants were not separately run.
- [x] **FWD-6 removal and owner stop — PASS**: `forward down --local` on a
  mapping with an active connection removed it and the local socket read EOF
  while other mappings stayed. `forward down TARGET` removed all mappings for
  the target without stopping the owner; `forward down --all` removed the
  remaining mapping and closed its port. `tunnel down` closed the owner's
  final listener and the owner disappeared.
- [x] **FWD-7 target failure — PASS**: a mapping to an unused asset loopback
  port closed only the local client with EOF; the mapping remained present
  with `active=0`. The helper executes no shell for a target. Per-target
  JumpServer ACL / asset-sshd denial is not expected to apply to the helper
  dial path and was not claimed as a policy test.
- [x] **FWD-8 exposure — PARTIAL**: all defaults bound only `127.0.0.1`.
  An explicit ephemeral mapping on the workstation LAN address was created,
  reported `EXPOSED-on-non-loopback` with a warning, and removed cleanly. A
  direct local connection to that LAN address timed out (local firewall/
  network policy), so cross-host reachability was not proven. Status/logs
  contained no payload, token or cookie.
- [ ] **FWD-9 authorization changes — NOT RUN**: no production account or
  permission was changed. Offline tests cover link-rebuild revalidation/revocation,
  healthy-link pure forwarding without API/token calls, and session-renewal/recovery
  logic, and TUNNEL_CHECKLIST TUN-16 PASS
  validates core owner renewal/CLI handoff plus preservation of an existing
  forward mapping through session refresh; it did not live-test forward
  data-plane per-connection 401 auto-renewal, so FWD-9 remains NOT RUN.
- [x] **FWD-10 lifecycle limit — PASS**: stopping the owner removed its
  mapping and listener; `tunnel status --json` remained empty, with no
  automatic login, recreation or mapping restore. A later acceptance owner
  had to be created through the ordinary authentication path and started
  fresh with no prior mappings.

## Evidence to record

The test owner, three loopback-only Python test services, uploaded helper,
remote test directory/files and local acceptance binaries were removed after
this run. No passwords, OTPs, tokens, cookies or real configuration files are
recorded here. HTTP and purpose-built raw TCP services were used; a real
PostgreSQL/MySQL client was not. Still NOT RUN beyond the rows above:
third-party-host target reachability, the permission-revocation live path,
forward data-plane 401 auto-renewal, `forward up`/`tunnel up` proactive
refresh live paths, SIGINT/SIGKILL foreground variants, and another-machine
access to a non-loopback listener. TUNNEL_CHECKLIST TUN-16 covers core owner
session recovery and mapping preservation only; FWD-9 remains NOT RUN.

Local regression coverage lives in `internal/tunnel/runtime/forward_test.go`,
`internal/tunnel/runtime/ssh_e2e_test.go` (fake KoKo),
`internal/tunnel/rpc/tcp_test.go` (helper TCP half-close),
`internal/tunnel/rpc/session_tcp.go`, `internal/tunnel/rpc/server_tcp.go`, and
`internal/cli/forward_test.go`.

## v1.2.3 healthy-link reuse verification (2027-01-01)

v1.2.3 (PR #20, merge `94bffa1`, optimization `2537f69`) makes healthy tunnel
links pure data plane. No new live FWD row was run for v1.2.3; offline
regression covers sequential/concurrent forward connections with zero asset
API/token calls, permission changes observed only on link rebuild, and
singleflight rebuild failure. Real-environment benchmark evidence is
[REPORT-post-opt.md](../../benchmarks/tunnel-forward/REPORT-post-opt.md) and
[REPORT-retest-20270101.md](../../benchmarks/tunnel-forward/REPORT-retest-20270101.md)
(clean `1.2.3-dev` builds `9d6bcf2`/`e2deedf`, production code identical to
`2537f69`): new forward TCP connection first-byte p50 12.2/22.2/27.2 ms
sequential/8/16-way versus 102.7/179.7/276.5 ms on v1.2.2; steady 64 B echo
p50 6.58 ms versus direct SSH 5.27 ms. Scope: `forward` TCP data plane only;
the 4-stream parallel run is single-round and loaded upload probes retain
occasional pre-existing stalls. Final v1.2.3 artifacts were not separately
benchmarked or live-accepted; FWD-9 and live permission revocation/rebuild
remain NOT RUN; Windows real-machine was not retested for this optimization.
Raw results are local and ignored. Release workflow `53084009707` succeeded for
annotated tag `v1.2.3`; artifact checksum/content/build-identity verification
is recorded in the TUNNEL_CHECKLIST.md v1.2.3 section.

## Windows client acceptance — round-1 NOT RUN; round-2 PASS

The Windows amd64 client uses the same owner-held TCP listeners, helper TCP RPC
`tcp` operation, explicit TCP half-close and local control protocol as
Linux/macOS; only the local control transport differs (named pipe + peer SID
verification). These rows require a real Windows host and matching Linux/macOS
asset helper; they were not run at the original `1.2.0-dev2` acceptance
revision. The round-2 real-machine result at `0f906b48` (all nine rows PASS,
with scope exclusions) is recorded at the end of this section.

- [ ] **WIN-FWD-1 build and command surface**: `jms forward --help` and
  `up/status/down` flags match the documented contract.
- [ ] **WIN-FWD-2 persistent listener**: `forward up -L 0:127.0.0.1:<port>
  TARGET` returns an effective loopback port, survives CLI exit, and a local
  client reaches the asset test service.
- [ ] **WIN-FWD-3 owner reuse**: repeated forward operations reuse the owner;
  no new asset/helper session is created.
- [ ] **WIN-FWD-4 TCP half-close in both directions**: client-first and
  target-first write-half-close retain the opposite direction and all bytes.
- [ ] **WIN-FWD-5 status/down selectors**: `forward status --json`, `down
  --local`, `down TARGET`, `down --all` and `tunnel down` behave as documented;
  removing mappings does not stop the owner unless requested.
- [ ] **WIN-FWD-6 foreground cleanup**: Ctrl+C/SIGTERM closes the CLI control
  connection and the owner removes only its foreground mappings; abrupt CLI
  termination is cleaned up through the named-pipe EOF path.
- [ ] **WIN-FWD-7 limits and failures**: per-mapping connection limit,
  unreachable target, nonexistent target service, local bind conflict and
  atomic rollback behave as documented.
- [ ] **WIN-FWD-8 exposure warning**: explicit non-loopback bind is reported as
  exposed; a cross-host connection is only claimed after real testing.
- [ ] **WIN-FWD-9 cleanup/security**: no listener remains after `down`/owner
  exit; state/logs contain no payload, token or cookie; named-pipe ACL/peer
  checks and LockFileEx behavior are verified on Windows.

Round-2 real-machine result at revision `0f906b48`: **all nine WIN-FWD rows
PASS**, with scope exclusions for LAN/cross-host reachability and adversarial
runtime probing of ACL/SID behavior (source-reviewed). Evidence:
<https://github.com/GCS-ZHN/jms-cli/pull/12#issuecomment-8241337218>.
CI compiles and runs the portable forward tests on `windows-latest`, but those
are regression evidence, not acceptance.

## Real-time forward telemetry and performance validation - 2027-01-02 (PARTIAL)

Local owner/list integration verifies payload totals, mapping peak/accepted
counts, open latency, sampler behavior and read-only snapshots. A real test
against the configured JumpServer test server and matching helper is recorded
in `benchmarks/tunnel-forward/REPORT-telemetry-20270102.md`.

- [x] **FWD-11 live mapping telemetry - PASS for the observed telemetry path;
  failure/removal subtests remain automated-only**: during a real candidate
  run, 22 successful `forward status --json` observations contained
  per-mapping `telemetry`. The last observed mapping reported
  `peak_active=16`, `accepted_total=47`, open p50/p95/max
  23.19/58.32/95.46 ms (n=47), and directional traffic. Load runs also
  recorded 197 and 206 successful paired status queries. Failed-target
  accounting, mapping removal statistics and old-owner absence were not
  separately exercised live; local integration tests cover them.
- [x] **FWD-12 live performance gate - PARTIAL**: baseline and candidate jms
  forward paths were measured with raw/direct controls in the same runs.
  Three-round connect latency, steady echo, parallel throughput, loaded probe,
  sshping, six-round iperf and two candidate load runs with both status
  commands polled about once per second were completed. No repeatable
  jms-only regression remained; one first polling-run jms upload outlier
  (1.18 s probe, one zero bin) did not reproduce and raw also had a zero bin
  in that run. The detailed results and failure attempts are in the report.
  The KoKo reference path was NOT RUN after configured direct-login
  authentication was rejected; CPU was not captured and the pre/post builds
  were separate runs rather than round-interleaved. These items are not PASS.
