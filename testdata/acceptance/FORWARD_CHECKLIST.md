# Port forwarding acceptance checklist

Independent real-environment acceptance for issue 14:

- `jms forward up|status|down` and `--foreground`;
- owner-held local TCP listeners and helper TCP RPC channels through a real
  JumpServer/KoKo tunnel;
- TCP half-close, concurrency, removal and owner shutdown cleanup.

Status: **PARTIAL — 7 PASS, 2 PARTIAL, 1 NOT RUN**. Local fake-CLI/fake-KoKo
tests are protocol regression only and do not satisfy these rows.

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
- Asset `home_server`: Linux x86_64, authorized existing account. The same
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
  permission was changed. Offline tests cover live revalidation/revocation
  and auth-expired behavior, but this row is not a real-environment PASS.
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
third-party-host target reachability, session-expiry/permission-revocation
live paths, SIGINT/SIGKILL foreground variants, and another-machine access to
a non-loopback listener.

Local regression coverage lives in `internal/tunnel/runtime/forward_test.go`,
`internal/tunnel/runtime/ssh_e2e_test.go` (fake KoKo),
`internal/tunnel/rpc/tcp_test.go` (helper TCP half-close),
`internal/tunnel/rpc/session_tcp.go`, `internal/tunnel/rpc/server_tcp.go`, and
`internal/cli/forward_test.go`.
