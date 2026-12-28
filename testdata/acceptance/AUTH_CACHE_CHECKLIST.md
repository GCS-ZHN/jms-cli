# Web authentication cache acceptance

Date: 2026-12-28

Scope: reuse JumpServer API Bearer and Django form-login state across
independent `Login` callers. SSH transport reuse and tunnel session handoff are
outside this record.

## Offline evidence

These checks are protocol regressions, not live acceptance:

- `go test ./internal/authcache ./internal/jumpserver ./internal/transport/ws ./internal/cli`
- `go test -race ./internal/authcache ./internal/jumpserver ./internal/transport/ws ./internal/cli`

Covered behavior: encrypted round trip and owner-only files; identity changes
with credentials; corrupt/wrong-key records miss; concurrent cold logins
authenticate once; second Login makes no authentication request; only missing
Bearer or cookie is refreshed; explicit API authentication rejection retries
once; transport/business/permission failures are not replayed; WebSocket
refreshes only a recognized rejected session cookie; cache clear retires an
older in-flight save.

## Live smoke

Environment: the already configured, authorized JumpServer alias on this host.
The test binary was built from the working tree. Each run used a fresh
`XDG_CACHE_HOME` under `/tmp`, so the user's normal authentication cache was
neither read nor written. No credentials or tokens were printed.

1. First independent process: `jms ls @home -n 1` completed successfully from
   an empty cache and created one encrypted authentication record.
2. Second independent process: the same command completed successfully using
   the same isolated cache. `jms cache status home` reported both `cookie` and
   `api` state for the account.

The live run verifies the end-to-end reuse path but did not independently query
JumpServer's login audit log. Request-count evidence for "no second login" is
from the offline protocol tests above.

## Not run live

- Server-side audit query comparing login counts across the two processes.
- Revoking/expiring a server session and observing one automatic refresh.
- Concurrent cold-start CLI processes with interactive MFA.
- Direct WebSocket/exec/SFTP/ssh-pipe acceptance and MCP acceptance using a
  shared cache.
- Clearing a real cache while another process is authenticating.

These remain unverified for live deployment; they must not be reported as
passing acceptance based on the local fake server tests.
