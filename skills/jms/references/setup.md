# Setup, credentials, and assets

Read this for configuration, authentication, MFA, server selection, or asset
discovery. `jms` is a JumpServer v4 client; it cannot manage users, permissions,
or assets.

## Configuration and credentials

```bash
jms config add <alias> [--set-default] [--credential-backend auto|keyring|aes]
jms config update <alias>
jms config list
jms config remove <alias> [-y|--yes]
jms config set-default <alias>
jms config migrate [alias] [--credential-backend auto|keyring|aes]
```

- `config add` creates or replaces an alias and is interactive: host, username,
  hidden password (twice), optional hidden OTP secret; validates the full login
  (including MFA) before writing. The first server becomes the default; failure
  saves nothing. Do not run it or answer its prompts; ask the user to run it in
  their own terminal.
- `config update <alias>` edits an existing alias in place and is interactive
  only, with no flags; it requires v1.3.0 or newer. It shows the current
  host/username as defaults; empty
  host, username, password, or OTP secret keeps the current value. A non-empty
  password asks for confirmation; a mismatch aborts without writing. Entering
  `-` for the OTP secret removes the stored secret (later logins fall back to
  manual MFA codes unless a new secret is set). It validates the full login
  (including MFA) before writing and writes nothing on failure. It keeps the
  alias, default-server selection, and recorded credential backend (`keyring`
  stays keyring, `aes` stays aes; a legacy v1 entry is upgraded to v2 using
  AES); use `config migrate` to change the backend and `config set-default` to
  change the default. Do not run it or answer its prompts; ask the user to run
  it in their own terminal. A missing or malformed config or unknown alias
  fails before prompting; an unknown alias error lists the available aliases.
- `config list` prints alias, host, username, and default marker from metadata
  only; it never resolves/decrypts secrets or touches the OS keyring, so it is
  safe for agents.
- `config remove` removes one alias and asks for confirmation unless `-y/--yes`;
  `config migrate` migrates one alias, or every server when omitted. Do not run
  either unless the user asks; confirm broad migration or removal.
- Config is one YAML file: hidden `--config PATH` (config-reading commands; global options
  go before the command, or before the target for `exec`/`ssh-pipe`), else
  `$XDG_CONFIG_HOME/jms/config.yaml` when set (Linux/macOS), else macOS
  `~/Library/Application Support/jms/config.yaml`, Linux
  `~/.config/jms/config.yaml`, or Windows `%APPDATA%\jms\config.yaml` (Windows
  ignores `XDG_CONFIG_HOME` and fails without `APPDATA`). No `./config.yaml` or
  `.env` discovery.
- Backends: `keyring` (macOS Keychain, Linux Secret Service, Windows Credential
  Manager; YAML metadata only), `aes` (`enc:v1:` ciphertext; casual-disclosure
  protection, not keyring-equivalent), and `auto` (default for writes; prefers
  keyring, falls back to AES with a non-secret warning; write-time only, not
  persisted). Reads use the backend recorded for that server; an unreadable
  keyring entry fails instead of falling back to AES.
- Never copy, print, commit, or transmit config files, passwords, OTP secrets,
  tokens, cookies, or keyring material; never put a credential on a command
  line. The Go CLI reads v2 and legacy v1 files; `config add`/`config
  update`/`config migrate` upgrade v1 to v2 (not a freely reversible downgrade
  for the archived Python CLI).

## Authentication, MFA, and cache

- With an OTP secret, TOTP is automatic; without one, MFA prompts on the
  terminal. A valid Web authentication cache can satisfy later logins.
  `ssh-pipe` never prompts: it needs OTP or a usable cache (for `--via tunnel`,
  an existing compatible owner may also serve the operation).
- `jms cache status [server]` lists aliases, URLs, usernames, and auth states
  without cookie/Bearer/CSRF/password values; `jms cache clear [server]` deletes
  local snapshots only. **Both take a server alias, not `@server`**: use
  `jms cache status prod` and `jms cache clear prod`; omitting the server covers
  all. Clearing may force later MFA; only clear when the user asks or you are
  diagnosing stale authentication, and confirm before an unfiltered clear.
- Never bypass MFA or feed stdin to an interactive prompt. If an agent cannot
  answer a prompt, hand the command to the user or use the non-interactive path.
- An auth failure is not a reason to change servers, accounts, or transports. A
  tunnel owner's auth failure does not remove the owner, listeners, or forward
  mappings; do not recreate it just for that error. Later commands may
  authenticate again; interactive commands may prompt MFA on a TTY, while
  `ssh-pipe` stays non-interactive. `tunnel status`/`down` and
  `forward status`/`down` never log in or trigger renewal. Removed
  account/protocol permissions are an identity change, not an expired login;
  tell the user to review permissions.

## Assets and targets

- `jms ls [server] [-q KEYWORD] [-n N]` lists authorized assets; server may be
  `alias` or `@alias`, and `-q` searches all pages and ignores `-n` (default 50).
- Target syntax for `exec`, `login`, `sftp`, and `ssh-pipe`: `<asset>[@<server>]`;
  the **last** `@` splits asset and server alias, and omitted server uses the
  default. Remote SFTP paths: `<asset>[@<server>]:<path>` (colon separates path).
- Use `--account ALIAS`/`--protocol PROTO` where supported when the default is
  wrong; defaults come from the asset's permitted options, not the asset name.
- If a target is not listed, say so and ask whether the alias/name or
  permissions are correct; do not try unrelated assets to find one that works.
