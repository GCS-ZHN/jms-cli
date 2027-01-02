# Setup, credentials, and assets

Read this when a task needs configuration, authentication, MFA, server
selection, or asset discovery. `jms` is a client of JumpServer v4; it cannot
create users, grant permissions, or manage assets on the JumpServer side.

## Supported platforms and config location

- Linux and macOS (amd64/arm64) and the Windows amd64 client are released
  (Windows client only; Windows assets, Windows arm64 clients, and an
  asset-side Windows helper are not supported). Real Windows acceptance still
  has open items in `testdata/acceptance/WINDOWS_CHECKLIST.md`.
- Windows amd64 is distributed as a GitHub Releases zip archive
  (`jms-cli_<version>_windows_amd64.zip`); `scripts/install.ps1` installs the
  latest release from PowerShell into `%ProgramFiles%\jms` (elevated) or
  `%LOCALAPPDATA%\Programs\jms`, creating `jms.exe` and a `jumpserver.exe` copy.
- `jms login` and the interactive `config add` / MFA prompts require a real
  local terminal (Unix TTY or Windows console; redirected interactive
  stdin/stdout is rejected on Windows).
- Config is one YAML file, selected in this order:
  1. explicit `--config PATH` (a hidden global option accepted by every
     command);
  2. otherwise `$XDG_CONFIG_HOME/jms/config.yaml` when `XDG_CONFIG_HOME` is
     set (on macOS too);
  3. otherwise `~/Library/Application Support/jms/config.yaml` on macOS,
     `~/.config/jms/config.yaml` on Linux, or `%APPDATA%\jms\config.yaml` on
     Windows.
- There is no auto-discovery of `./config.yaml` and no `.env` support.

For any command, place global options before the command when in doubt:

```bash
jms --config /path/to/config.yaml config list
jms --log-level debug ls @prod
```

## Configuration commands

```bash
jms config add <alias> [--set-default] [--credential-backend auto|keyring|aes]
jms config list
jms config remove <alias> [-y|--yes]
jms config set-default <alias>
jms config migrate [alias] [--credential-backend auto|keyring|aes]
```

- `config add` is **interactive**. It prompts for host, username, hidden
  password (twice), and an optional hidden OTP secret, then validates the full
  dual login (including MFA) before writing anything. The first server becomes
  the default; pass `--set-default` to make the server being added the default.
  On validation failure, nothing is saved.
- `config list` prints alias, host, username, and the default marker from
  metadata only. It never resolves or decrypts secrets or touches the OS
  keyring, so it is safe for agents to run.
- `config remove` removes exactly one alias and asks for confirmation unless
  `-y/--yes` is passed. There is no batch delete; never use it to "clean up"
  credentials without explicit user approval.
- `config set-default` changes which server is used when `@<server>` is
  omitted.
- `config migrate` upgrades legacy v1 files to v2 and moves credentials for
  one alias (or all when omitted) to the requested backend. `auto` prefers the
  OS keyring and falls back to AES.

**Agent rule:** do not run `config add` or answer its prompts on the user's
behalf. If no config exists, tell the user to run `jms config add <alias>` in
their own terminal. Do not ask for a password or OTP secret in chat.

## Credential backends

- `keyring`: stores the password and optional OTP secret in the OS keyring
  (macOS Keychain or Linux Secret Service); YAML contains metadata only.
  Explicit `keyring` fails if unavailable instead of silently falling back.
- `aes`: stores `enc:v1:` ciphertext in YAML. The encryption key is derived
  from the server's `host` and `username`; this is casual-disclosure protection,
  not equivalent to a keyring.
- `auto` (default for writes): prefer keyring, then AES with a non-secret
  warning. It is a write-time preference only and is not persisted; reads
  always use the backend recorded for that server. A keyring-backed entry
  whose secret cannot be read fails instead of falling back to AES.

Do not copy, print, commit, or transmit config files, passwords, OTP secrets,
tokens, cookies, or keyring material. Never place a credential on a command
line.

The Go CLI reads both v2 and legacy v1 files. A v2 keyring config cannot be
read by the archived Python v0.2.0 CLI; migration is not a freely reversible
downgrade.

## Authentication and MFA

`jms` performs JumpServer dual authentication and connection-token setup
internally. Agent-relevant behavior:

- With an OTP secret configured, TOTP is generated automatically.
- Without an OTP secret, a server requiring MFA prompts on the terminal.
  A valid Web authentication cache can satisfy later logins without an MFA
  prompt; see [Authentication cache](#authentication-cache).
  `jms ssh-pipe` never prompts. It needs a non-interactive auth path: a
  configured OTP secret or a valid Web authentication cache (for
  `ssh-pipe --via tunnel`, an already-created compatible owner whose session
  is valid or can renew automatically also works).
- A `401`/expired session is an authentication failure. For a tunnel owner,
  the owner first renews automatically with its in-memory refresh credentials
  and retries the original REST request once. If renewal fails, it keeps a
  recoverable pending-refresh diagnostic internally (never shown in
  `tunnel status`, which has no `auth` field), reports an authentication error
  on that operation, and keeps the SSH link, existing streams and forward
  mappings. Open-based commands (`exec`/`login`/`sftp`/`ssh-pipe --via tunnel`)
  run a normal Login after the pre-start Open fails (interactive commands may
  prompt MFA on a TTY; `ssh-pipe` never reads stdin), hand the fresh session
  to the same owner via `RenewSession`, and retry only the pre-start Open once.
  `forward up`/`tunnel up` do not call Open: they check the owner's internal
  pending-refresh diagnostic on reuse and, if present, refresh in place before
  continuing. The CLI verifies the fresh Login session with one lightweight
  authenticated `ListAssets(limit=1)` GET before `RenewSession`. Do not
  recreate the owner just for this authentication failure. Removed
  account/protocol
  permissions are reported as an identity change, not as an expired login.
- Never try to bypass MFA or feed stdin to an interactive prompt. If an agent
  environment cannot answer a prompt, hand the command to the user or use the
  non-interactive path where one exists.

## Authentication cache

`jms` can reuse JumpServer Web authentication (API Bearer token and Django
session cookie) across commands. A cache hit can avoid repeating an
interactive MFA prompt. The cache is stored separately from `config.yaml`; it
does not store passwords, OTP secrets, connection tokens, or asset sessions.

```bash
jms cache status [server]   # local metadata; no cookie/Bearer values
jms cache clear [server]    # clear cached auth for all servers or one alias
```

- `cache status` shows aliases, URLs, usernames, and which authentication
  states exist. It never shows cookie, Bearer, CSRF, or password values.
- `cache clear` deletes local authentication snapshots only. It does not
  change config, keyring entries, running tunnels, or existing remote
  sessions; later commands may need to authenticate and prompt for MFA again.
- Use an unfiltered clear when entries remain for a renamed alias or rotated
  credentials.
- A tunnel owner's reused operations use the owner's in-memory API session and
  do not touch the disk cache; automatic renewal also uses only in-memory
  credentials. Creating a new owner (or the CLI fallback Login after automatic
  renewal fails) can use the Web cache, so clear it before measuring
  tunnel-only platform logins. Automatic renewal or fallback re-login adds a
  platform login to audit records.
- Only clear the cache when the user asks or when diagnosing stale
  authentication; do not clear it as a reflex or to hide an authentication
  error.

## Assets and targets

```bash
jms ls [server] [-q|--search KEYWORD] [-n|--limit N]   # N default 50
```

- The optional `server` may be written as `prod` or `@prod`; omitting it uses
  the default server.
- `ls` lists authorized assets with `Name / Address / Platform / Type` and a
  total. `-q/--search` searches all pages and ignores `--limit`.
- Target syntax for `exec`, `login`, `sftp`, and `ssh-pipe` is
  `<asset>[@<server>]`. The **last** `@` splits asset and server alias; omitting
  the server uses the configured default.
- For remote SFTP paths, use `<asset>[@<server>]:<path>`; a colon separates the
  target from the remote path.
- Use `--account ALIAS` to override the account and `--protocol PROTO` where
  supported when the default choice is wrong. `jms`/JumpServer resolve the
  default account and protocol from the asset's permitted options; do not
  infer them from the asset name.

Discovery examples:

```bash
jms config list
jms ls @prod -q web
jms ls @prod -n 100
jms ls @prod -q 'web-01'
```

If a target is not listed, say so and ask whether the alias/name or
permissions are correct; do not try unrelated assets to find one that works.
