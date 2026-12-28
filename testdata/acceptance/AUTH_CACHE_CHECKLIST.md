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
renews the full session only after a recognized rejected cookie; cache clear
retires an older in-flight save. The merged tree also verifies that two
independent `stat` runs perform only one API login, that renewal performs API
authentication before the form login, and that exporting a handoff snapshot
takes a consistent snapshot of the mutable session state without touching disk.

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

## Additional real-machine tests (22:04–22:10 +08:00)

These ran against the same real JumpServer with installed revision
`6b338c6` and isolated `XDG_CACHE_HOME` directories unless noted. The
WebSocket renewal fix was validated with a build containing commit `8e3d487`.
No credential values were printed.

### Warm shared cache across command families

After one cold `ls` in a fresh cache, all of the following completed with exit
0 inside the fixed window `[2026-12-28T22:04:28+08:00,
2026-12-28T22:04:35+08:00)`:

- `ls` and `stat --json`;
- direct `exec -b ssh` and direct `exec -b ws`;
- SFTP upload and download of a 22-byte file (round-trip comparison matched);
- direct `rsync -e 'jms-go ssh-pipe'` upload;
- direct SSH cleanup of the exact remote test files.

The independent audit window contained **0 platform logins** and 10 asset
sessions (command/normal/SFTP); both queries had `boundary_complete: true` and
`completion: "crossed_since"`. A separate warm-cache MCP process completed the
`initialize` handshake (protocol `2025-06-18`) and `jms_ls` with
`isError: false` and the expected asset. The fixed window
`[2026-12-28T22:09:33+08:00, 2026-12-28T22:09:34+08:00)` around that call had
zero asset sessions, zero platform logins, and complete queries.

### Forced rejection and renewal

- Setting only the cached Bearer to a bogus value did not force a login: the
  valid Web cookie still authenticated the REST API, so the command succeeded
  and kept the bogus Bearer. Rejection recovery is driven by an actual server
  refusal, not by client-side expiry guesses.
- After invalidating both the cached Bearer and cookie, `ls` completed and
  replaced the bogus Bearer with a valid one while leaving the rejected cookie
  untouched. This exercised API authentication recovery on the real server.
- WebSocket tests with the invalid cookie exposed a real deployment detail:
  standalone form login ended at `/core/auth/login/mfa/`; its cookie returned
  401 from an API request. After API authentication plus MFA, the form login
  ended at `/` and its cookie authenticated successfully. The initial
  form-only renewal therefore still got HTTP 302 from KoKo. The fix in
  `8e3d487` performs API authentication/MFA before the form login and then
  retries the handshake with a fresh connection token. With that build,
  `exec -b ws` returned the expected marker and connected with backend `ws`.
- The generated test cache was isolated; no manually configured prompt or
  credential entry was changed.

### Concurrent cold start and cache clear

- Baseline: one cold `ls` with an empty cache produced two platform-login audit
  rows (types `W` and `U`) in its window.
- Four independent `ls` processes started concurrently against one empty cache
  all exited 0. Their window
  `[2026-12-28T22:09:08+08:00, 2026-12-28T22:09:10+08:00)` also contained
  exactly two login rows (types `U` and `W`), with no asset sessions and
  complete queries. Thus all four processes shared one login/MFA sequence.
- With a warm isolated cache, `cache clear home` reported clearing one record;
  `cache status home` then reported no cached state; the next `ls` succeeded
  and recreated one record.

### Authentication logging

With the logging fix in commit `4f13410`, a cold `ls` against an empty isolated
cache exited 0 and wrote exactly one default-level authentication line:
`Authenticating to JumpServer server=home api_login=true web_login=true`.
The next `ls` used the cache, exited 0, and wrote no authentication line at
all (its stderr was empty). Unit regressions also verify that API and
WebSocket recovery emit `Reauthenticating JumpServer session` with their
`reason` and that cache hits emit no authentication event.

## Not run live

- Revoking/expiring a server session and observing one automatic refresh.
- Server-side logout/revocation as the rejection trigger (invalidation above
  modified only the test cache).
- Concurrent cold-start CLI processes with an interactive MFA prompt.
- Clearing a real cache while another process is authenticating.
- Creating a tunnel owner with an empty Web cache and interactive MFA on the
  rebased build.

These remain unverified for live deployment; they must not be reported as
passing acceptance based on the local fake server tests.
