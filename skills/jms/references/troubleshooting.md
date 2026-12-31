# Troubleshooting, fallback, and limits

Read this when a command fails, when deciding whether to fall back from tunnel
mode, or before claiming a capability is supported. Tunnel-specific details
are in [tunnels](tunnel.md); transfer-specific details are in
[transfers](transfers.md).

## Fallback decision

Apply this order for the four tunnel-capable commands (`exec`, `login`,
`sftp`, `ssh-pipe`):

1. **Known unsupported**: If the JumpServer does not enable VS Code tunnels
   (`ENABLE_VSCODE_SUPPORT`) or local SSH port forwarding
   (`ENABLE_LOCAL_PORT_FORWARD`), do not try tunnel mode; use direct mode.
   Tunnel setup cannot succeed in that environment.
2. **Unknown support**: Make one tunnel-first attempt. If it fails at setup
   for a tunnel-specific reason (feature disabled, helper missing, build
   mismatch), stop trying tunnel for that target and use direct mode.
3. **Never fallback after the operation starts**: if a command, PTY session,
   transfer, or rsync stream was already running and then timed out,
   disconnected, or failed ambiguously, do not replay it or restart it
   automatically. Report what is known and let the user decide.
4. **Do not bypass auth/permission failures**: direct mode uses the same
   JumpServer/asset permissions. A permission denial, revoked account, or
   authentication failure is not a reason to switch transports or try another
   asset/account without asking. Report the error.
5. **TTY and MFA constraints still apply on direct mode**: `login` needs a real
   TTY; `ssh-pipe` never prompts for MFA on either route; `exec`/`sftp` may
   prompt on a TTY. Non-interactive agents need a configured OTP secret or a
   usable Web authentication cache for direct fallback.

Direct command forms:

```bash
jms exec <target> '<command>'
jms login <target>
jms sftp <flags> <src> <dst>
rsync -avz -e 'jms ssh-pipe' ./dir/ <target>:/path/
```

Remove only `--via tunnel`; do not add `-b/--backend` together with it. On
direct `exec`/`login`, an explicit `-b ssh|ws` is optional; omit it to keep
`auto`.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | Runtime, configuration, authentication, connection, transfer, or verification failure; `login` non-TTY |
| `2` | Invalid usage: unknown flag/command, bad argument, invalid backend, unsupported `--via` |
| `N` | Remote exit status propagated unchanged by `exec` and `ssh-pipe` |

`stat` has two special cases: invalid flags, `--page-size`/`--max-pages`
values, timezone, or argument count are exit `2` before config/network access;
invalid timestamps, reversed windows, and future `until` are exit `1` before
config/network access. Authentication/API/incomplete-page errors are also exit
`1`.

`exec` and `ssh-pipe` can therefore exit `2` because the remote command did,
not because jms misparsed flags. Capture the exit status and interpret it in
context.

## Common failures

### Config or server selection

- **Config file not found / no servers configured**: the user has not created
  a config, or a different `--config PATH` is needed. Do not fabricate config
  or credentials. Ask the user to run `jms config add <alias>` (interactive)
  or point to the correct config file.
- **Unknown server alias**: run `jms config list` to see aliases and the
  default. When no alias is present, the default is used; if multiple servers
  exist and the user did not specify one, ask rather than guessing.
- **Keyring read failure / AES decryption failure**: the stored secret cannot
  be read (backend mismatch, locked/unavailable keyring, changed host/username,
  or corrupted file). Do not edit secrets or switch backends to force access;
  have the user fix credentials with `jms config add <alias>`.

### Authentication and MFA

- **Login/MFA required**: the server requires an interactive code, no OTP
  secret is configured, and a usable Web authentication cache does not
  satisfy login. Agents without a TTY cannot complete this. Ask the user to
  run the command in a terminal or configure an OTP secret via the interactive
  config flow.
- **Auth failure / 401 / expired session**: stop and report; do not retry
  credentials in a loop or try other accounts. A tunnel owner first renews
  automatically with its in-memory credentials; tunnel status does not show
  an auth field. If renewal fails, the owner keeps its SSH link, existing
  streams and forward mappings. After the user addresses authentication,
  Open-based commands run a normal Login (interactive commands may prompt MFA;
  `ssh-pipe` never prompts), hand the fresh session to the same owner via
  `RenewSession` and retry Open once; `forward up`/`tunnel up` check the
  internal pending-refresh diagnostic on reuse and refresh in place before
  continuing without an Open retry. The CLI verifies the fresh Login session
  with a lightweight authenticated `ListAssets(limit=1)` GET before
  `RenewSession`. Do not rebuild the owner just for an authentication failure.
- **MFA on `ssh-pipe`**: this path never prompts. It fails cleanly if MFA is
  interactive-only. For direct `ssh-pipe`, a configured OTP secret or usable
  Web authentication cache is required; for `ssh-pipe --via tunnel`, a
  pre-created owner also avoids prompting, but if its session needs refresh
  the CLI fallback Login stays non-interactive (OTP or cache) and can fail
  cleanly. Use a user TTY for interactive setup.
- **Stale cached authentication / unexpected MFA prompt**: inspect
  `jms cache status [server]`. If the user wants a fresh login or the auth
  state is stale, run `jms cache clear [server]` (or an unfiltered clear);
  later commands may then prompt for MFA again. Clearing the cache does not
  change config/keyring entries, running tunnels, or open sessions; do not
  clear it merely to hide an authentication failure.

### Asset resolution and permission

- **Asset not found**: verify the name and server with
  `jms ls [server] [-q KEYWORD]`; do not guess another target. If it exists
  only on another configured server, use `<asset>@<server>`.
- **Account/protocol permission failure**: the bound account or protocol may
  not be permitted for that asset, or permissions changed. Use `--account`/
  `--protocol` only when the user knows the right values; do not probe
  unauthorized combinations. Direct mode does not grant extra permission.
- **Identity/permission changed on a tunnel**: the owner refuses the operation
  rather than silently rebinding. Tell the user to review JumpServer
  permissions. A changed binding needs a new owner only after permissions are
  fixed; an authentication renewal failure alone is recovered by the next
  operation's in-place session handoff and does not require recreating the
  owner.

### Tunnel setup

- **Missing server features**: if VS Code support or port forwarding is
  disabled, tunnel cannot be established. Use direct mode; do not retry.
- **Helper not found**: the asset needs matching `jms` as `jms` in a common
  lookup directory (`$HOME/.local/bin`, `$HOME/bin`, `/usr/local/bin`,
  `/opt/homebrew/bin`, `/usr/bin`, `/bin`, `/usr/local/sbin`, `/usr/sbin`,
  `/sbin`) or on its login `PATH`; bare helper names prepend that common PATH
  prefix to the inherited PATH. Alternatively the user must pre-create the
  owner with `--serve-command /absolute/path` (paths containing `/` run as
  given and `~` is not expanded); other commands cannot pass that flag. `jms`
  never uploads helpers. Otherwise use direct mode.
- **Build/revision/protocol mismatch**: tunnel participants must be the same
  build. A mismatched owner is not taken over. Use a matching build for
  tunnel mode, or direct mode; do not kill/delete owner state manually.
- **`tunnel` command absent**: the installed binary predates tunnel support
  (including the v1.0.0 release artifact). Use a build that includes it.
- **Ambiguous owner for status/down**: add `--account` and/or `--protocol`; do
  not use `--all` as a guess.
- **MFA prompt during owner creation**: ask the user to create the owner in a
  TTY or configure OTP. Do not feed stdin. `ssh-pipe --via tunnel` needs a
  non-interactive login path (OTP or usable cache) or a pre-created owner
  whose session does not need an interactive refresh.

### Execution and transfer

- **Remote non-zero exit / no output**: jms reports the remote status on
  `exec`/`ssh-pipe`. On non-zero `exec`, captured stdout/stderr are written to
  stderr. For very fast non-zero exits, KoKo may drop output; the exit code is
  still reliable. If output matters, a short delay before exit or redirecting
  `2>&1` can help. Do not claim the command produced nothing solely from empty
  output.
- **WebSocket output looks merged or cleaned**: `ws` has one merged stream and
  strips ANSI/newlines; it cannot separate stderr. Use SSH (or tunnel) when
  separate streams matter. `auto` only falls back to WS during connection
  setup, never after a command starts.
- **SFTP MD5 verification failure**: the engine retries failed chunks and
  reports the error; do not switch to `--no-verify` or retry blindly. Inspect
  stderr, confirm the destination/permissions/disk space, and report the
  failure. `--no-verify` is only with explicit user acceptance.
- **rsync download hang**: `ssh-pipe` can hang on downloads larger than about
  4 KB because of KoKo half-close behavior. Use `jms sftp` for downloads; do
  not retry the hang or claim rsync downloads are supported.
- **Tunnel-mode rsync `stdin_overflow` on slow destinations**: upgrade the
  local CLI, owner and asset helper to matching fixed builds. Current builds
  apply byte-credit stdin backpressure; for a slow/high-latency target,
  recreate the owner with a larger `jms tunnel up --stdin-window 4MiB
  <target>` (default `1MiB`, max `64MiB`). On old builds only,
  `rsync --no-inc-recursive` is an interim workaround.
- **Corrupted stdout on `ssh-pipe`**: stdout must contain only rsync protocol
  bytes. Stop logging or wrapping it; run the bridge only as rsync's `-e`
  transport with its own stdout intact.
- **Windows rsync `-e`**: do not use Windows rsync (including cwRsync/Cygwin)
  as `jms ssh-pipe`'s local `-e` transport. It can pass invalid Win32 standard
  handles to native `jms.exe`, which cannot recover the pipes. Use `jms sftp`
  or `--via tunnel` for file transfers on Windows.

## Known limits to state accurately

- Linux and macOS (amd64/arm64) and the Windows amd64 client are released
  (Windows client only; Windows assets, Windows arm64 clients, and an
  asset-side Windows helper are unsupported). Real Windows acceptance still
  has open items in `testdata/acceptance/WINDOWS_CHECKLIST.md`. Interactive
  login requires a real local terminal (Unix TTY or Windows console).
- The v1.0.0 release artifact does **not** include `tunnel`, `serve`,
  `--via tunnel`, or `stat`; those are mainline changes after v1.0.0.
- Tunnel mode requires both server features, a matching helper build, and
  matching CLI/owner/helper versions + revisions. The helper is never uploaded
  by jms and is auto-started only when `jms` is in a common lookup directory or
  on the asset login `PATH`; use `tunnel up --serve-command /absolute/path` for
  other helper locations.
- Python tunnel owners are never touched by `tunnel down`; mixed Python/Go
  builds are rejected. Do not expect interoperability.
- Cross-server relay between two real JumpServers has not been live-tested,
  directly or through tunnels. Same-asset tunnel relay has live coverage.
- Tunnel SFTP uses the asset's trusted system `sftp-server` (or configured
  absolute path), so filesystem permissions and audit records can differ from
  native KoKo SFTP; chroot semantics are unchanged.
- `stat` covers only the current authenticated user's audit records and does
  not count underlying SSH authentications. Multi-page real windows and live
  incomplete-pagination errors were not separately live-tested (covered by
  local tests). Creating an owner always adds one asset shell session and adds
  a platform login only when authentication is actually required (a warm Web
  cache may avoid it). When no session expiry/recovery occurs, reused
  operations add neither asset sessions nor platform logins; automatic renewal
  or the fallback session handoff adds one platform login but neither
  recreates the owner nor adds an asset session.
- `ws` output is merged/cleaned and is not byte-equivalent to SSH; fast-exit
  output loss is a KoKo behavior.
- Unreleased tree acceptance records are in the repository; do not present
  local fake tests or offline checks as live acceptance.

## Cleanup and reporting

- Prefer `jms tunnel down <target>` over `--all`. Stop only the owner you
  created when the user asks; leaving it to idle out at the default 30 minutes
  is also valid if reuse is expected.
- Remove only local temporary files and exact remote temporary paths that you
  created. Never delete pre-existing remote files or broad directories to
  "clean up".
- Report the transport actually used (tunnel or direct), any fallback reason,
  the remote exit status when known, whether verification ran, and any
  remaining partial/unknown state. Do not report success from a summary line
  alone when the exit status or verification failed.
- Do not print, copy, or commit credentials, config secrets, tokens, cookies,
  or raw owner state. Status/audit output is safe to summarize but still
  contains host/asset names; share only what the user needs.
