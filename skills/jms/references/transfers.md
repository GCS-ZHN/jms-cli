# Transfers: sftp and ssh-pipe

Read this for uploads, downloads, relays, and rsync through JumpServer. Tunnel
prerequisites are in [tunnels](tunnel.md); the transport decision is in
`SKILL.md`. Prefer `--via tunnel` for `sftp` and `ssh-pipe` when supported.

## `jms sftp`

`jms sftp [flags] <src> <dst>`: remote sides use `<asset>[@<server>]:<path>`
and omitting `@<server>` uses the
configured default alias. Direction is detected automatically: local → remote
is upload, remote → local is download, and remote → remote is a streamed
SFTP-to-SFTP relay that does not write the file to local disk. Destination
paths follow `cp`-style semantics.

Run `jms sftp --help`; main flags: `-j/--parallel N` (default 4, positive),
`-p/--policy full|files_only` (default `full`), `--split-policy
seek|split-files` (default `seek`), `--chroot PATH` (default `./`; `/` disables;
others prefix), `--no-verify`, `-R/--recursive`, `--skip-hidden`, `--account`,
and `--via tunnel`.

- Multiple files run concurrently; one SSH connection and token are shared per
  endpoint. A remote-to-remote relay authenticates both endpoints independently
  (even when they name the same asset/server). `--account` applies to both
  sides; `-R` and `--skip-hidden` apply to relayed trees.
- Files larger than **256 MiB** are chunked when `full` is active and there is
  more than one worker (minimum chunk 16 MiB). Remote destinations use
  seek-writes by default or per-chunk part files merged with remote `cat`;
  downloads always use seek.
- After transfer, MD5 is verified against the remote file; failed chunks are
  retransmitted for up to three rounds, then verified again. Only skip this with
  `--no-verify` when the user explicitly accepts the reduced guarantee.
- Progress/verification go to stderr; success writes one summary line to stdout
  and exits 0; runtime failures exit 1; invalid flags/specs exit 2 before
  network. For a failed/interrupted transfer, inspect stderr and the summary;
  do not silently start over if files may already exist; an interrupted overall
  transfer is not replayed.

**Tunnel route (`--via tunnel`)**

- Each remote endpoint uses its own owner (a same-asset relay reuses one);
  creating an owner may prompt for login/MFA; `--via` accepts only `tunnel`.
- An auth error on an existing owner before the transfer starts gets a fresh
  login and one pre-start retry; never replay an interrupted transfer. Do not
  recreate the owner just for an auth error.
- SFTP data uses the asset's trusted system `sftp-server` (fixed absolute
  candidates) or the absolute `--sftp-server` configured at owner creation;
  there is no `PATH` lookup. Filesystem permissions and audit records can
  differ from native KoKo SFTP; `--chroot` rules are unchanged. MD5
  verification uses tunnel `exec` channels.
- Cross-server relay is **untested** through tunnels and has not been
  live-tested against two real JumpServers (direct or tunnel); same-asset tunnel
  relay, upload, and download passed live acceptance.

## `jms ssh-pipe`

Stdio bridge used as rsync's `-e` transport. rsync invokes it in one of two
forms:

- **classic rsync:** `jms ssh-pipe -l <asset> <server> <remote command...>`
- **openrsync:** `jms ssh-pipe <asset>[@<server>] <remote command...>`

A bare `<asset>` uses the configured default alias; the classic `-l` form keeps
its separate `<server>` argument.

- jms options parse only before the first positional token; everything from the
  target onward passes to the remote command verbatim, including its own flags
  and `--`. `--via tunnel` (or `--via=tunnel`) must appear before the target,
  e.g. `rsync -avz -e 'jms ssh-pipe --via tunnel' ...`; `--` before the target
  ends option parsing; unknown jms options before the target exit 2.
- After `ssh-pipe`, `-l <asset>` is rsync's asset flag, **not** the global
  log-level shorthand. Put `jms -l LEVEL` before `ssh-pipe`, or
  `--log-level LEVEL` after `ssh-pipe` before the target; `--config PATH` after
  `ssh-pipe` must also precede the target.
- stdout carries only the remote command's stdout bytes (the rsync protocol).
  Never print, wrap, parse, or inject anything into this stream. Diagnostics
  and remote stderr go to stderr.
- stdin is forwarded as protocol input. `ssh-pipe` **never shows an MFA
  prompt** on either route, including owner creation or fallback after tunnel
  setup failure; it needs OTP, a usable Web cache, or a pre-created compatible
  owner. If the server demands interactive MFA, it fails cleanly instead of
  consuming protocol bytes.
- A remote command exit status is propagated unchanged; bridge/setup failures
  print one `jms ssh-pipe: fatal: ...` line to stderr and exit 1. If tunnel
  setup fails before rsync starts, direct fallback is allowed only with
  non-interactive auth. Never replay an interrupted rsync stream; report the
  failure and let the caller decide.
- **Known limitation:** rsync **downloads** can hang for files larger than
  about 4 KB because of a KoKo half-close issue; only uploads are
  supported/verified. Use `jms sftp` for downloads, including through a tunnel.
- **Windows:** never use Windows rsync (`rsync.exe`, including cwRsync/Cygwin)
  as `jms ssh-pipe`'s local `-e` transport, even with `--via tunnel`; it may
  pass invalid Win32 handles to native `jms.exe`. Use `jms sftp` instead.
- **Slow destinations (tunnel upload):** current builds use byte-credit stdin
  backpressure, so a slow destination backpressures rsync instead of aborting
  with `stdin_overflow`. Tune at owner creation with `jms tunnel up
  --stdin-window 4MiB <target>` (default `1MiB`, range `32KiB`..`64MiB`);
  down/re-up to change it. Builds v1.1.0 and earlier needed
  `rsync --no-inc-recursive`; do not require it on fixed builds.

Examples (tunnel first when prerequisites are met, then direct):

```bash
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

`jms ssh-pipe` is not for arbitrary interactive commands or file inspection;
use `exec`, `login`, or `sftp`. Its stdout must remain dedicated to rsync.
