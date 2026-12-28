# Web authentication cache acceptance

Date: 2026-12-28

Scope: reuse JumpServer API Bearer and Django form-login state across
independent `Login` callers, including reuse by CLI commands after the rebase
onto the tunnel/stat mainline. SSH transport reuse and the tunnel owner's
in-memory session handoff remain separate mechanisms.

## Offline evidence

These checks are protocol regressions, not live acceptance:

- `CI=1 go test ./...`, `go vet ./...`, and `gofmt -l .`
- `CI=1 go test -race ./internal/authcache ./internal/jumpserver ./internal/cli ./internal/stat ./internal/tunnel/runtime`

Covered behavior: encrypted round trip and owner-only files; identity changes
with credentials; corrupt/wrong-key records miss; concurrent cold logins
authenticate once; second Login makes no authentication request; only missing
Bearer or cookie is refreshed; explicit API authentication rejection retries
once; transport/business/permission failures are not replayed; WebSocket
refreshes only a recognized rejected session cookie; cache clear retires an
older in-flight save. The merged tree also verifies that two independent `stat`
runs perform only one API login, and that exporting a handoff snapshot takes a
consistent snapshot of the mutable session state without touching disk.

## Live smoke

Environment: the already configured, authorized JumpServer alias on this host.
Isolated-cache checks used a binary built from clean commit `eb2f2d6` with
`Version=1.1.0-dev` and embedded revision
`eb2f2d65f163ef2b94237f67b8f5135d4366fd67`; each run set a fresh
`XDG_CACHE_HOME` under `/tmp`. Final installed checks used `jms-go` and the
asset helper built from clean commit `30a2f9b` with the same version and
embedded revision `30a2f9b7429beed9f7e15b3b7a979b8748f178f4`. No credentials
or tokens were printed.

1. First independent process: `jms ls @home -n 1` completed successfully from
   an empty cache and created one encrypted authentication record.
2. Later independent processes: `jms ls` and `jms stat home --json` completed
   successfully using the same isolated cache. `jms cache status home` reported
   both `cookie` and `api` state for the account.
3. A direct warm `jms exec` returned remote `Linux x86_64` output and the
   expected marker, confirming the cached API state is also used by a command
   that then opens its own SSH asset session.
4. A subsequent `stat` used the independent server audit endpoints with the
   fixed window `[2026-12-28T20:28:28+08:00, 2026-12-28T20:28:34+08:00)`.
   The window covered the warm `ls` and warm `stat`; `snapshot_at` was
   `2026-12-28T20:28:37.501503+08:00` (after the window). It returned zero
   asset sessions and zero platform logins, and both audit queries were
   `boundary_complete: true` with `completion: "crossed_since"`.

The fixed-window audit therefore independently confirms that the two warm
commands made no platform login and opened no asset session. The cold login
at 20:28:27 occurred before the window.

5. The final installed `jms-go` created its normal owner-only cache on a cold
   `ls`. A later warm `ls` ran inside the fixed window
   `[2026-12-28T20:31:21+08:00, 2026-12-28T20:31:24+08:00)`; a subsequent
   `stat` returned zero sessions and zero logins, with both audit queries
   `boundary_complete: true` and `completion: "crossed_since"`.

## Tunnel integration check

- Local `jms-go`, the daemon it started, and the asset helper all reported
  `Version=1.1.0-dev` and revision `30a2f9b...`; `tunnel status --json`
  reported `compatible: true`, `auth: "valid"`, local wire protocol 1 and
  helper RPC protocol 2.
- `jms tunnel up home_server@home` with a warm Web cache succeeded. A fixed
  server-audit window `[2026-12-28T20:31:31+08:00,
  2026-12-28T20:31:35+08:00)` covering owner creation returned one tunnel asset
  session and zero platform logins. This is the expected interaction: the
  cached Web login avoids a new platform login while owner creation still
  creates its asset shell session.
- Two independent `jms-go exec --via tunnel home_server@home` processes printed
  their distinct markers with empty stderr. The fixed window
  `[2026-12-28T20:31:43+08:00, 2026-12-28T20:31:46+08:00)` returned zero
  asset sessions and zero platform logins; both queries were complete. This
  exercises the in-memory owner handoff after a cached Web login.
- The generated test owner was stopped with `tunnel down home_server@home`.
  A pre-existing user-owned owner from the older `2f03fb3` build was left
  untouched; it is not evidence for this revision.
- The initial isolated candidate attempt encountered a transient asset KoKo
  TCP timeout. A later retry with the final build succeeded as recorded above.

## Not run live

- Revoking/expiring a server session and observing one automatic refresh.
- Concurrent cold-start CLI processes with interactive MFA.
- Direct WebSocket, ssh-pipe, and MCP acceptance using a shared cache.
- Clearing a real cache while another process is authenticating.
- Creating a tunnel owner with an empty Web cache and interactive MFA on the
  rebased build.

These remain unverified for live deployment; they must not be reported as
passing acceptance based on the local fake server tests.
