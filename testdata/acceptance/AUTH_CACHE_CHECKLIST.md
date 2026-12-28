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
Candidate binaries were built from clean rebased commit `eb2f2d6` with
`Version=1.1.0-dev` and embedded revision
`eb2f2d65f163ef2b94237f67b8f5135d4366fd67`. Each Web-cache run used a fresh
`XDG_CACHE_HOME` under `/tmp`, so the user's normal authentication cache was
neither read nor written. No credentials or tokens were printed.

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

## Tunnel integration check

- The new candidate and matching Linux helper both carried
  `Version=1.1.0-dev` and revision `eb2f2d6...`; the helper was installed on
  the asset for this check.
- `jms tunnel up home_server@home` on the new build reached the configured
  JumpServer and passed Web-cache authentication, but asset KoKo connection
  setup timed out at TCP port 2222. It exited 1 before creating a new owner.
  The pre-existing tunnel owner for another target (built from the older
  `2f03fb3` helper revision) was active and was not modified or stopped.
- Result: **BLOCKED by asset connectivity**, not counted as a pass for new-build
  tunnel owner creation or its in-memory handoff. Unit tests and the full
  non-live suite cover the rebased code path; actual new-build tunnel reuse
  remains unverified until the asset port is reachable.

## Not run live

- Revoking/expiring a server session and observing one automatic refresh.
- Concurrent cold-start CLI processes with interactive MFA.
- Direct WebSocket, SFTP, ssh-pipe, and MCP acceptance using a shared cache.
- Successful new-build tunnel creation and handoff after the rebase; the
  attempt is recorded as BLOCKED above.
- Clearing a real cache while another process is authenticating.

These remain unverified for live deployment; they must not be reported as
passing acceptance based on the local fake server tests.
