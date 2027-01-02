# Orchestrated post-optimization benchmark runner

`scripts/run_bench.py` is the new re-entrant orchestration/measurement script (it does not
overwrite the old `run_suite.py`, `analyze.py` or `run_sshping.py`). It handles: remote temporary
benchserver/iperf3, raw/direct/KoKo/jms four-path endpoints, rotated-order measurements, per-round
health checks, raw JSON and `analyze.py` summaries, and cleanup on failure.

> **Artifacts not committed:** `results/` (raw JSON, logs, summaries, failed attempts) and `.work/` (tool builds/downloads)
> are local measurement artifacts, ignored by `benchmarks/tunnel-forward/.gitignore` and not distributed
> with commits/PRs. The repository commits only reproducible scripts, documentation and Markdown reports;
> the key numbers and NOT RUN conclusions in the reports are written directly into
> [REPORT-post-opt.md](REPORT-post-opt.md) (first-round record; see
> [REPORT-retest-20270101.md](REPORT-retest-20270101.md) for the later full retest).

## Added/rebuilt files

- `scripts/run_bench.py`: the new orchestration and measurement entry point.
- `scripts/askpass_client.py`: OpenSSH `SSH_ASKPASS` client; it retrieves the password/TOTP only from an
  owner-only Unix socket; responses never enter argv, environment, logs or files.
- `scripts/aesdec.go`: `enc:v1:` AES-256-GCM decryption helper implemented with the Go standard library only
  (stdin → stdout), used to read credentials in memory from the user's existing jms config; it does not print
  ciphertext/plaintext.
- `.work/bin/benchclient`: local macOS arm64 build (`CGO_ENABLED=0 go build ./cmd/benchclient`).
- `.work/bin/benchserver-linux-amd64`: Linux amd64 cross-build.
  Both are rebuilt from `cmd/benchclient`, `cmd/benchserver` and `internal/benchproto`; source is unchanged.
- `.work/bin/benchserver-darwin-arm64`: extra local build for offline self-tests (not used this run).
- `.work/bin/aesdec`: built from `scripts/aesdec.go`.
- `.work/bin/iperf3-linux-amd64`: single binary produced by building iperf3 3.18 on the asset Linux amd64 with
  `--disable-shared` (depends on system libc/libm); locally `.work/src/iperf-3.18/src/iperf3`.
- `.work/bin/sshping`: sshping 0.6.0 (`TeddyHuang-00/sshping` release
  `sshping-aarch64-apple-darwin.tar.xz`, SHA256 verified).

Tool source verification:

- iperf3 3.18: `https://downloads.es.net/pub/iperf/iperf-3.18.tar.gz`,
  SHA256 `c0618175514331e766522500e20c94bfb293b4424eb27d7207fb427b88d20bab`.
- sshping 0.6.0: `https://github.com/TeddyHuang-00/sshping/releases/download/v0.6.0/sshping-aarch64-apple-darwin.tar.xz`,
  verified after download against the release `.sha256` in the same directory.

## Usage

Run under `benchmarks/tunnel-forward`. The output directory must be a new empty or nonexistent directory (to prevent overwriting old results).

### Formal core benchmark (actually executed this run, exit 0)

```sh
python3 scripts/run_bench.py \
  --jms-bin <local-jms-bin> \
  --serve-command <asset-helper-path> \
  --asset <asset> --ssh-host <asset-host> --ssh-user <ssh-user> \
  --identity-file <identity-file> \
  --outdir results/post-opt \
  --phases connect,latency --rounds 3
```

Result: local `results/post-opt/` (gitignored, not committed; `summary.md`, `summary.json`,
`index.jsonl`, 60 raw JSONs, `meta.json`, `environment.json`, `owner_up.json`,
`owner_up.err`, `logs/`, `suite.log`).

### Full optional phases (first run NOT RUN due to link timeouts; completed by the later retest, see the 2027-01-01 section at the end)

```sh
python3 scripts/run_bench.py \
  --jms-bin <local-jms-bin> \
  --serve-command <asset-helper-path> \
  --asset <asset> --ssh-host <asset-host> --ssh-user <ssh-user> \
  --identity-file <identity-file> \
  --outdir results/<fresh-dir> \
  --phases connect,latency,iperf,parallel,load,sshping \
  --rounds 3 --parallel-rounds 1 --load-rounds 3 --sshping-reps 3 \
  --iperf-seconds 10 --parallel-seconds 10
```

`--phases all` is equivalent to `connect,latency,iperf,parallel,load`; `sshping` must be written explicitly.
All phases are strictly serial by default, rotate path order per round, alternate upload/download order, and health-check all four paths
before **each round**; persistent failures abort by default (`--keep-going` records failures and continues; health-check failures always abort).

### Important parameters

- `--jms-bin` (local CLI) and `--serve-command` (absolute path of the uploaded asset-side helper) or
  `--helper-bin` (local Linux amd64 helper; the script uploads it to this run's unique `/tmp/jms-bench.XXXXXX`
  and uses it as `--serve-command`; it never overwrites `/usr/local/bin/jms`).
- `--server` (jms config alias, defaults to the default server in the config), `--asset` (jms asset name; required
  when selecting the jms path, or use `--target` to specify `asset[@server]`).
- `--ssh-host/--ssh-port/--ssh-user/--identity-file`: asset direct OpenSSH and remote setup;
  `--ssh-host`, `--ssh-user` and `--identity-file` have no built-in defaults and must be provided explicitly.
- `--koko-host/--koko-port/--koko-user/--koko-asset-address/--koko-settle-seconds`:
  KoKo endpoint. `--koko-host` defaults to `--ssh-host` when unspecified; use
  `-l '<jms-user>@<asset-user>@<asset-addr>'`
  to send the full three-part direct-login username (note: positional `user@host` cannot be used; OpenSSH truncates at the last `@`).
  After authentication, wait `--koko-settle-seconds` (default 2.5s) for KoKo to register the VS Code/tunnel session,
  and only then use forwarding (using it earlier makes KoKo return `port forwarding is disabled`).
- `--bench-port` (default 5202), `--iperf-port` (default 5201), `--stdin-window` (default `1MiB`).
- `--outdir`, `--rounds`, `--parallel-rounds`, `--load-rounds`, `--sshping-reps`,
  `--iperf-seconds`, `--parallel-seconds`, `--keep-going`.
- Tool paths can be specified explicitly with `--benchclient/--benchserver-bin/--iperf3-bin/--iperf3-linux-bin/--sshping-bin`;
  when missing, benchclient/benchserver/aesdec can be built automatically.

## Endpoint lifecycle

1. Read-only preflight: `jms tunnel status --json` / `jms forward status --json`; if the asset already has a
   jms owner/forward, refuse to run without touching existing state.
2. On the asset, run `mktemp -d /tmp/jms-bench.XXXXXX` to create a unique directory, upload benchserver (and optional
   iperf3/helper), record SHA-256; start with `nohup` and record exact PIDs; verify raw bench/iPerf ports.
3. Dynamically allocate local loopback ports (avoid conflicts): direct uses `ssh -N -T -L` (key authentication); KoKo uses
   `ssh -T -L -l <full-direct-user>` no-PTY session (stdin kept open); jms uses
   `jms tunnel up <target> --serve-command <helper> --stdin-window <...> --json` then
   `jms forward up -L ... <target>`.
4. Health-check all four paths before each round; `connect`: 15 sequential, 8 concurrent × 8, 16 concurrent × 16;
   `latency`: 64 B sequential 80 + 50-burst × 5; `iperf`: single-stream 10 s up/down; `parallel`: `-P 4`;
   `load`: 10 s full load + 64 B probe; `sshping`: optional.
5. Cleanup on completion or exception: remove only this run's local jms mappings and `tunnel down <target>`; terminate direct/
   KoKo ssh processes and askpass; stop this run's remote benchserver/iperf3 by exact PID and delete this run's
   `/tmp/jms-bench.XXXXXX`; verify local ports/processes/jms owner and remote directory. An existing helper pointed to by
   `--serve-command` is not deleted or modified.
6. Call `scripts/analyze.py --dir <outdir>` to generate `summary.md` / `summary.json`.

## Credentials and security

- Read-only access to the existing jms config: default path priority matches `jms` (`XDG_CONFIG_HOME` first, macOS
  `~/Library/Application Support/jms/config.yaml`); supports v1/v2 AES; on macOS supports v2 keyring
  (read via `/usr/bin/security`). Does not write config/keyring and does not copy credentials to disk.
- `aesdec` receives ciphertext only through an in-memory pipe and returns plaintext; error messages do not echo
  ciphertext/plaintext; credentials are kept only in runner memory.
- KoKo's `SSH_ASKPASS` uses `scripts/askpass_client.py` + this run's `/tmp/jms-bench-askpass-*/`
  `agent.sock` (directory 0700, socket 0600; the short path avoids the macOS AF_UNIX length limit); password/TOTP are passed only
  in memory and over the Unix socket, never entering argv/env/logs/output/files. TOTP is generated as 6-digit SHA-1/30s;
  a retry in the same window waits for the next window to avoid reuse.
- Logs and results contain no passwords/OTP/tokens/config ciphertext; result files store only measurement JSON, non-sensitive metadata and
  jms status fields.
- The script embeds no real host, username, asset name, private IP or key file name; real values are supplied at runtime only through explicit
  parameters and the local jms config, and are not written to the repository, reports or commit history.

## Known issues this run (not code/acceptance conclusions)

- Asset control-plane SSH repeatedly had about 20–30 s timeouts/dropped connections between 09:43–09:54,
  causing the full-phase smoke and throughput setup to fail; the formal core benchmark still completed and cleaned up.
- During the formal core run, jms owner setup took 23.59s (0.57s for a 1-round smoke), suspected JumpServer/link
  jitter; it does not affect data-plane measurement after establishment, but was recorded in `results/post-opt/meta.json`.
- Formal core 16-concurrent raw had one ~104ms outlier sample (p95 103.5ms); jms 16-concurrent p50/p95 was
  20.8/36.3ms, without the old 100–280ms extra latency.
- Full throughput/load/sshping is marked **NOT RUN** due to the above link instability, retained in
  `results/post-opt-throughput/NOT_RUN.md` and the two attempt logs; baseline `results/main/` was not overwritten.

## 2027-01-01 full retest and runner hardening

The first post-optimization benchmark had throughput/parallel/load/sshping as NOT RUN; this run completed all phases
on the same optimized production code and repeated the full core twice (results, failed attempts and cleanup in
[REPORT-retest-20270101.md](REPORT-retest-20270101.md)). `run_bench.py` received the following
benchmark-script-only hardening for this:

- Fixed multi-PID cleanup: remote PIDs are now `kill`ed one by one in the shell (previously comma concatenation made `kill` ineffective);
  leftover cleanup commands, verification failures or unclosed local ports enter failures and propagate as a non-zero exit code.
- Bounded retries for cleanup commands/verification; if final verification passes after retries, transient retries are not misreported as failures.
- Health checks retry up to 3 times (1 s interval), absorbing single Wi-Fi/endpoint transient timeouts.
- setup/cleanup control plane uses a separate ControlMaster (`ControlMaster=auto`, 30 s persist),
  greatly reducing many new SSH connections in a short time; environment variable
  `JMS_BENCH_CONTROL_PATH=/tmp/<short>.sock` can reuse an externally pre-created master (the runner does not close external
  masters). No data plane (raw/direct/koko/jms) uses this control connection.
- Local cleanup verifies all bench/iperf/nested ports; fixed parameter labeling in the sshping summary;
  local failed attempts and results are kept per phase directory.

Formal retest ran per phase directory to avoid one setup failure forcing a full rerun; each phase recreated and cleaned
all four paths, using `--koko-settle-seconds 5`, the same-build `--jms-bin` and the pre-uploaded
`--serve-command` helper:

```sh
COMMON=(--jms-bin <local-jms-1.2.3-dev> --serve-command <asset-helper-same-revision>
  --ssh-host <asset-host> --ssh-user <ssh-user> --identity-file <identity-file>
  --asset <asset> --koko-settle-seconds 5)
python3 scripts/run_bench.py "${COMMON[@]}" --outdir results/retest-20270101/core \
  --phases connect,latency --rounds 3
python3 scripts/run_bench.py "${COMMON[@]}" --outdir results/retest-20270101/iperf \
  --phases iperf --rounds 3 --iperf-seconds 10
python3 scripts/run_bench.py "${COMMON[@]}" --outdir results/retest-20270101/parallel \
  --phases parallel --parallel-rounds 1 --parallel-seconds 10
python3 scripts/run_bench.py "${COMMON[@]}" --outdir results/retest-20270101/load-attempt5 \
  --phases load --rounds 3 --load-rounds 3
python3 scripts/run_bench.py "${COMMON[@]}" --outdir results/retest-20270101/sshping-attempt2 \
  --phases sshping --sshping-reps 3
```

Authoritative result directories and analysis: `core` + `core-attempt3` (two cores), `iperf`, `parallel`,
`load-attempt5`, `sshping-attempt2`; `recheck-load` and the failed `core-attempt2`, `load*`,
`sshping` directories are retained as environment/invocation-error evidence. Raw results and logs remain only locally under the `.gitignore`-ignored
`results/retest-20270101/` and are not distributed with commits or releases; the committed reports and scripts are redacted. 4-stream parallel
ran only 1 round (`--parallel-rounds 1`), recorded as a reference-only supplement under the exception in CONTRIBUTING.md §3
(formal phases require at least 3 rounds); the report treats it only as a reference and records this limitation explicitly.

## Live-telemetry overhead gate - measured 2027-01-02

Live telemetry adds one per-connection atomic byte increment per payload write
and a helper PING every 10 seconds. The real comparison is recorded in
[REPORT-telemetry-20270102.md](REPORT-telemetry-20270102.md): raw, direct and
jms paths on a clean pre-change build and the candidate worktree build showed no reproducible
performance regression, including two candidate load runs with both status
commands polled about once per second (403 successful paired queries). The
official KoKo reference path was NOT RUN because its direct-login
authentication was rejected with the configured credentials; CPU profiling and
live 64-slot probe-slot saturation were also NOT RUN. That report is therefore
a partial pass of the full gate, not evidence for the unmeasured paths.

To repeat or extend the comparison:

1. Build clean pre-change and post-change revisions, each with its matching
   helper. Use the same target and time window, at least three rounds with
   rotated order. Older reports do not replace the new baseline.
2. Keep default sampling and the default 10-second probe enabled. Use
   `--phases connect,latency` for new-connection first-byte latency and steady
   echo, and `--phases iperf,parallel,load,sshping` for throughput, parallel
   streams, loaded probing and sshping. Write raw output to fresh local
   directories under the ignored `results/` tree.
3. Also run the candidate while periodically querying `tunnel status --json`
   and `forward status --json` during traffic (local queries; discard output).
   Record query exit codes and frequency and keep this group separate so query
   CPU cost is not attributed to the data path. Record owner/helper versions,
   whether sampling and probes are enabled, commands, placeholder environment
   names, p50/p95/max, errors and NOT RUN items.
4. Add a redacted Markdown report here and record the actual results in
   `TUNNEL_CHECKLIST.md` TUN-19 and `FORWARD_CHECKLIST.md` FWD-12. If a
   repeatable regression appears, tune sampling/probe frequency or counting and
   measure again; if it still fails, remove the degrading metric rather than
   keeping it for real-time display.
