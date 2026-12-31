# Transfers: sftp and ssh-pipe

Read this for file uploads, downloads, remote relays, and rsync through the
JumpServer. Tunnel prerequisites and owner lifecycle are in
[tunnels](tunnel.md). When tunnel support is available, prefer `--via tunnel`
for `sftp` and `ssh-pipe`; otherwise use the direct forms below.

## `jms sftp`

```bash
jms sftp [flags] <src> <dst>
```

Remote sides use `<asset>[@<server>]:<path>`. Omitting `@<server>` uses the
configured default alias. Direction is detected automatically:

- local -> remote: **upload**
- remote -> local: **download**
- remote -> remote: **relay**, streamed SFTP-to-SFTP without writing the file
  to local disk

Destination paths follow `cp`-style semantics: an existing directory receives
the source; otherwise the destination is the target path.

| Flag | Default | Meaning |
|---|---|---|
| `-j, --parallel N` | `4` | Number of parallel workers; must be positive |
| `-p, --policy full\|files_only` | `full` | `full` allows large-file chunking; `files_only` sends each file whole |
| `--split-policy seek\|split-files` | `seek` | How chunks are written to a remote destination; downloads always use `seek` |
| `--chroot PATH` | `./` | SFTP chroot in SSH-exec terms: `./` = HOME, `/` disables translation, other values prefix paths |
| `--no-verify` | off | Skip post-transfer MD5 verification and chunk retry |
| `-R, --recursive` | off | Recurse into directories |
| `--skip-hidden` | off | Skip files/directories whose names start with `.` |
| `--account ALIAS` | — | Account override, applied to both relay sides |
| `--via tunnel` | — | Route each remote endpoint through a persistent tunnel |

Transfer behavior:

- Multiple files run concurrently; one SSH connection and connection token
  are shared per endpoint. A remote-to-remote relay authenticates both
  endpoints independently (even when they name the same asset/server).
- Files larger than **256 MiB** are chunked when `full` is active (minimum
  chunk 16 MiB). Remote destinations use seek-writes by default or per-chunk
  part files merged with remote `cat`; downloads always use seek.
- After transfer, MD5 is verified against the remote file; failed chunks are
  re-transmitted for up to three rounds by default, then verified again. Only
  skip this with `--no-verify` when the user explicitly accepts the reduced
  guarantee.
- Progress and verification status go to stderr; success writes one summary
  line to stdout and exits 0. Runtime failures exit 1. Invalid flags or
  transfer specs are usage errors (exit 2) before network access.
- `--account` applies to both relay sides. `-R` and `--skip-hidden` apply to
  relayed trees.

**Tunnel route (`--via tunnel`)**

- Prefer this when the JumpServer supports VS Code tunnels/local port
  forwarding and a compatible helper exists; otherwise fall back to direct
  `sftp` if tunnel setup failed before the transfer started.
- Each remote endpoint uses its own owner (same-asset relay reuses one owner).
  Creation may prompt for login/MFA on the first non-ssh-pipe tunnel command.
  If an existing owner's automatic renewal fails, the pre-start Open for
  `sftp --via tunnel` returns an authentication error; the CLI runs a normal
  Login (interactive MFA allowed for `sftp`), verifies it with one lightweight
  authenticated `ListAssets(limit=1)` GET, hands the fresh session to the same
  owner via `RenewSession`, and retries Open once. The owner and its forward
  mappings are preserved.
- SFTP data uses the asset's trusted system `sftp-server` (fixed absolute
  candidates) or the absolute `--sftp-server` configured when the owner was
  created. There is no `PATH` lookup. Filesystem permissions and audit records
  can differ from native KoKo SFTP; `--chroot` rules are unchanged.
- MD5/verification helper commands use tunnel `exec` channels. Parallelism,
  chunking, MD5 verification/retry, and chroot rules stay the same.
- Cross-server relay through tunnels is **untested**; same-asset relay,
  upload, and download passed live acceptance. Do not claim cross-server
  tunnel relay is verified.
- `--via` accepts only `tunnel`; any other value is a usage error.

Examples:

```bash
# Tunnel-first when prerequisites are satisfied
jms sftp --via tunnel ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp --via tunnel web-01@prod:/tmp/data.tar.gz ./data.tar.gz

# Cross-server relay via tunnel is untested:
jms sftp --via tunnel src@one:/data/out.bin dst@two:/backup/out.bin

# Direct mode
jms sftp ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp web-01@prod:/tmp/data.tar.gz ./data.tar.gz
jms sftp -R --skip-hidden ./project/ web-01@prod:/tmp/project/
jms sftp -R -j 8 ./big/ web-01@prod:/data/
jms sftp src@one:/data/out.bin dst@two:/backup/out.bin
```

For a failed or interrupted transfer, inspect stderr and the reported summary;
do not silently start over if files may already exist. The engine handles
failed-chunk retry after MD5 mismatch; an interrupted overall transfer is not
silently replayed. Cross-server relay has not been live-tested against two
real JumpServers (direct or tunnel).

## `jms ssh-pipe`

```bash
jms ssh-pipe [--via tunnel] [--config PATH] [-l <asset>] <args...>
```

Stdio bridge used as rsync's `-e` transport. rsync invokes it in one of two
forms:

- **classic rsync:** `jms ssh-pipe -l <asset> <server> <remote command...>`
- **openrsync:** `jms ssh-pipe <asset>[@<server>] <remote command...>`

In the openrsync form, a bare `<asset>` uses the configured default JumpServer
alias, exactly like `jms login`. Use `@<server>` only to select another
configured alias. An address accepted by JumpServer asset resolution also
works as the host-only target under the default alias. The classic `-l` form
keeps its separate `<server>` argument.

**Option parsing**

- jms options are parsed only before the first positional token. Everything
  from the target onward is passed to the remote command verbatim, including
  its own flags and `--`.
- `--via tunnel` (or `--via=tunnel`) must appear before the target. Use:
  `rsync -avz -e 'jms ssh-pipe --via tunnel' ...`
- `--` before the target ends jms option parsing. Unknown jms options before
  the target are usage errors (exit 2).
- After `ssh-pipe`, `-l <asset>` is rsync's asset flag, **not** the global
  log-level shorthand. Put `jms -l LEVEL` before `ssh-pipe`, or use
  `--log-level LEVEL` after `ssh-pipe` before the target.
- `--config PATH` after `ssh-pipe` must also precede the target.

**I/O, MFA, and exit behavior**

- stdout carries only the remote command's stdout bytes (the rsync protocol).
  Never print, wrap, parse, or inject anything into this stream.
  Diagnostics and remote stderr go to stderr.
- stdin is forwarded as protocol input. `ssh-pipe` **never shows an MFA
  prompt** on either direct or tunnel routes. A configured OTP secret is used
  automatically; if the server demands interactive MFA, it fails cleanly
  instead of consuming protocol bytes. A tunnel owner creation from
  `ssh-pipe --via tunnel`, and any CLI fallback session refresh after
  automatic renewal fails, is non-interactive for the same reason (OTP or a
  usable cache; never stdin), so pre-create the owner or configure OTP if
  needed.
- A remote command exit status is propagated unchanged. Bridge/setup failures
  print one `jms ssh-pipe: fatal: ...` line to stderr and exit 1.
- `--via tunnel` reuses a persistent tunnel's full-duplex `stdio` operation.
  If tunnel setup fails before the rsync operation starts, direct fallback is
  allowed only if it can authenticate without a prompt (OTP configured or
  usable Web authentication cache).
  Never replay an interrupted rsync stream; report the failure and let the
  caller decide how to resume.

**Known limitation:** rsync **downloads** through the bridge can hang for
files larger than about 4 KB because of a KoKo half-close issue (stdin EOF
tears down the channel). Only rsync uploads are supported/verified. Use
`jms sftp` for downloads, including through a tunnel.

**Windows client:** do **not** use Windows rsync (`rsync.exe`, including
cwRsync/Cygwin) as `jms ssh-pipe`'s local `-e` transport. It may pass invalid
Win32 handles to native `jms.exe`; jms reports the limitation but cannot
recover the pipes. Use `jms sftp` or `--via tunnel` for transfers instead.

**Slow destinations (tunnel upload):** current builds negotiate byte-credit
stdin backpressure between owner and helper, so a slow destination (NFS, many
small files, default incremental recursion) backpressures rsync instead of
aborting with `stdin_overflow`. Tune the helper RPC window at owner creation:
`jms tunnel up --stdin-window 4MiB <target>` (default `1MiB`, range
`32KiB`..`64MiB`); down/re-up an existing owner to change it. On older builds
(v1.1.0 and earlier) `rsync --no-inc-recursive` is only an interim workaround.

Examples:

```bash
# Tunnel-first when supported (default server alias)
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01:/data/

# Tunnel-first with an explicit server alias
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/

# Direct upload
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

`jms ssh-pipe` is not for arbitrary interactive commands or file inspection;
use `exec`, `login`, or `sftp` for those. Its stdout must remain dedicated to
the rsync protocol.
