# Troubleshooting, fallback, and limits

Read this when a command fails, before claiming a capability is supported, or
before reporting a limitation. The fallback/transport decision is in
`SKILL.md`; exit codes are in [commands](commands.md); tunnel and forward
mechanics are in [tunnels](tunnel.md); transfer caveats are in
[transfers](transfers.md).

## Failure quick guide

| Symptom | Meaning / action |
|---|---|
| Config file not found or no servers configured | Do not fabricate config or credentials. Ask the user to run `jms config add <alias>` (interactive) or point to the correct `--config PATH`. `config update` requires an existing config and alias. |
| Unknown server alias | Run `jms config list`; when no alias is present the default is used. If multiple servers exist and the user did not choose one, ask rather than guessing. |
| Keyring read failure or AES decryption failure | The stored secret cannot be read (backend mismatch, unavailable keyring, changed host/username, corrupted file). Do not edit secrets or switch backends to force access; have the user fix credentials with `jms config update <alias>` for an existing alias (or `jms config add <alias>` to create/replace one). `config update` validates the full login before writing and keeps the recorded backend. |
| Interactive MFA required | No OTP secret is configured and no usable Web cache satisfies login. Agents without a TTY cannot complete it; ask the user to run the command in a terminal or configure an OTP secret (`jms config update <alias>` for an existing alias, `jms config add <alias>` otherwise). Never feed stdin. |
| Authentication failure / 401 | Stop and report; do not loop credentials, try other accounts, or switch transports to bypass it. A tunnel owner's auth failure does not remove its listeners/mappings and is not a reason to recreate the owner; a later command may authenticate again. `tunnel status`/`down` and `forward status`/`down` do not log in or trigger renewal. |
| Asset not found or account/protocol permission failure | Verify the name and server with `jms ls [server] [-q KEYWORD]`; do not guess another target. Use `--account`/`--protocol` only when the user knows the right values; do not probe unauthorized combinations. |
| Tunnel setup reports missing VS Code/port-forwarding support, missing helper, or build mismatch | A required prerequisite is missing; tunnel cannot work for that target. Stop trying tunnel and use direct mode. Do not take over, kill, or delete an incompatible owner. `jms` never uploads helpers. |
| `tunnel`/`forward`/`stat` missing from `jms --help` | Installed binary predates the feature (version gates in `SKILL.md`). Upgrade; do not invent flags. |
| Ambiguous owner for status/down | Add `--account` and/or `--protocol` when a target is given; do not use `--all` to guess. With no target, `tunnel status`/`forward status` and `tunnel down --all` accept no `--account`/`--protocol`. |
| `forward down --all` fails | An incompatible owner was encountered; the whole operation fails and removes no mappings. Resolve the owner/build mismatch, or use targeted `--local`/target removal. |
| MFA prompt during owner creation | Ask the user to run `jms tunnel up` in a TTY or configure OTP. `ssh-pipe --via tunnel` needs a non-interactive login path or a pre-created owner. |
| Remote non-zero exit / no output | `exec`/`ssh-pipe` report the remote status; on non-zero `exec`, captured stdout/stderr go to stderr. For very fast non-zero exits KoKo may drop output; the exit code is still reliable. A short delay or `2>&1` may help; do not claim the command produced nothing solely from empty output. |
| WebSocket output merged or cleaned | `ws` has one merged, ANSI/newline-cleaned stream and cannot separate stderr. Use SSH or tunnel when separate streams matter; `auto` only falls back during connection setup. |
| SFTP MD5 verification failure | The engine retries failed chunks and reports the error; do not switch to `--no-verify` or retry blindly. Inspect stderr and the destination, permissions, and disk space; `--no-verify` only with explicit user acceptance. |
| rsync download hangs | `ssh-pipe` downloads larger than about 4 KB can hang because of KoKo half-close behavior. Use `jms sftp`; do not retry the hang or claim rsync downloads are supported. |
| Tunnel rsync `stdin_overflow` on slow destinations | Upgrade CLI, owner, and helper to matching fixed builds; current builds use byte-credit backpressure. Recreate the owner with a larger `jms tunnel up --stdin-window 4MiB <target>` when needed. |
| Windows rsync `-e` | Never use Windows rsync (including cwRsync/Cygwin) as `jms ssh-pipe`'s local `-e` transport, even with `--via tunnel`; it can pass invalid Win32 handles to native `jms.exe`. Use `jms sftp`. |

## Known limits to state accurately

- Linux/macOS (amd64/arm64) and the Windows amd64 client are released; Windows
  assets, Windows arm64, and asset-side Windows helpers are unsupported.
  Interactive login needs a real terminal. Some Windows and tunnel/forward/stat
  acceptance items remain PARTIAL/NOT RUN; local fakes/offline checks are
  regression only, never live acceptance.
- Tunnel mode needs both server features, a matching helper, and matching
  CLI/owner/helper versions plus revisions. The helper is never uploaded and is
  auto-started only from a common lookup directory or the asset login `PATH`;
  use `tunnel up --serve-command /absolute/path` for other locations. Python
  and mixed-version/revision-less builds do not interoperate; Python owners are
  never touched by `tunnel down`.
- Cross-server relay between two real JumpServers has not been live-tested
  (direct or tunnel); same-asset relay has live coverage. Tunnel SFTP uses the
  trusted system `sftp-server` (or configured absolute path), so permissions
  and audit records can differ from native KoKo SFTP; chroot is unchanged.
- `stat` covers only the current user's audit records, not underlying SSH
  authentications. Multi-page real windows and live incomplete-pagination
  errors were not separately live-tested (local tests cover them). Creating an
  owner adds one asset shell session and a platform login only when auth is
  actually required (a warm Web cache may avoid it).
- `ws` output is merged/cleaned and not byte-equivalent to SSH; fast-exit output
  loss is KoKo behavior, and `ws` login does not support trzsz. The archived
  Python implementation is outside this skill.

## Cleanup and reporting

- Prefer targeted `tunnel down`/`forward down` over `--all`; stop only the
  owner/mappings you created when the user asks. Leaving a tunnel to idle out at
  the default 30 minutes is valid if reuse is expected.
- Remove only local temporary files and exact remote temporary paths you
  created; never delete pre-existing remote files or broad directories.
- Report the transport used (tunnel or direct), any fallback reason, the remote
  exit status, whether verification ran, and any remaining partial/unknown
  state. Do not report success from a summary line alone when the exit status
  or verification failed. Do not print, copy, or commit secrets, tokens,
  cookies, or raw owner state; status/audit output is safe to summarize but
  still contains host/asset names, so share only what the user needs.
