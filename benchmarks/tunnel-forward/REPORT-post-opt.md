# jms tunnel / forward post-optimization benchmark report

Test time: 2027-01-01 09:49 – 09:54 (Asia/Shanghai)<br>
Build under test: `jms 1.2.3-dev`, revision `9d6bcf2486d83850fb7b629a9cc994ffa64d2c6a`
(commit `9d6bcf2`, clean worktree, `vcs.modified=false`)<br>
Local CLI and asset-side helper are clean builds of the same source revision; local protocol 2, helper RPC 3.<br>
Test target: the authorized benchmark asset `<asset>` (real hostname/IP/account redacted) running JumpServer CE 4.10.18 / KoKo; the asset itself is also this benchmark asset.<br>
Baseline: the pre-optimization `jms 1.2.2` report is [REPORT.md](REPORT.md) (the "old baseline").

> **2027-01-01 follow-up full retest:** The throughput/parallel/loaded/sshping items
> marked NOT RUN in this report were completed on the same optimized production code
> (revision `e2deedf`, production code identical to `9d6bcf2`; 4-stream parallel is a
> single-round reference-only supplement under CONTRIBUTING.md §3), and core was repeated; see
> [REPORT-retest-20270101.md](REPORT-retest-20270101.md) and the locally ignored
> `results/retest-20270101/` (not distributed with the repository). This report
> remains the first-round record from that time.

> **Repository artifact scope:** This file is the committed Markdown report; `results/`
> and `.work/` are local benchmark artifacts (raw JSON, logs, temporary tools) ignored
> by `benchmarks/tunnel-forward/.gitignore` and not distributed with commits/PRs. All
> `results/...` paths below are local run locations and can be regenerated with the
> scripts in [BENCH_RUNNER.md](BENCH_RUNNER.md); the report embeds all key data and
> conclusions.

## 1. Conclusions

1. **This optimization eliminated the permission-validation bottleneck on new connections.** On a healthy link, every `exec`/`login`/`sftp`/`ssh-pipe --via tunnel` operation and every new TCP connection of `jms forward` directly reuses the established SSH/helper link, no longer calling `RevalidateAsset`, accessing the JumpServer API or creating a connection token. Only when the asset link is not established or has disconnected and needs rebuilding are the bound asset revalidated and a one-off token created. When the link is down, concurrent requests share a single in-flight validation/rebuild attempt (including failures), so a connection burst does not replay validation one by one.
2. **jms forward new-TCP-connection first-byte latency is back to the same order as standard SSH forwarding (the measured range covers forward only, see 5.1).** Sequential p50: jms **12.4 ms**, direct SSH 11.0 ms, official KoKo 6.4 ms, raw 10.6 ms; 8 concurrent: jms **18.3 ms**, direct 8.6 ms, KoKo 12.1 ms, raw 14.7 ms; 16 concurrent: jms **20.8 ms**, direct 14.0 ms, KoKo 15.9 ms, raw 19.7 ms. Relative to the old baseline (102.7 / 179.7 / 276.5 ms), p50 dropped by about **88% / 90% / 92%** respectively; the old 100–280 ms extra latency is gone, and all samples had 0 errors.
3. **jms forward steady-state long-connection latency did not regress.** 64 B echo p50/p95: jms **6.8/16.1 ms**, direct 5.4/11.8 ms, KoKo 6.5/13.1 ms, raw 4.7/12.2 ms; jms p50 is only about 1.4 ms above direct, essentially overlapping with KoKo. All 50-bursts succeeded; jms total median 7.1 ms (raw 7.1, KoKo 6.8, direct 10.9).
4. **A measurable millisecond-scale architectural residual remains, but it is no longer a stutter-level difference.** At 8/16 concurrency jms p50 is about 7–10 ms above direct, from the per-connection `direct-tcpip` to helper + helper RPC `HELLO/ACK` path; sequential connections differ by only 1.4 ms. Total latency in all scenarios is < 21 ms p50, far below the old version, and no longer depends on the concurrency response of the JumpServer permission API.
5. **Throughput/load/sshping post-optimization retest is NOT RUN.** The asset control-plane SSH repeatedly timed out / dropped connections for about 20–30 s during setup, causing setup failures; to avoid producing invalid data on a jittery link, no post-optimization throughput samples were collected. Old-baseline throughput/load data is in [REPORT.md](REPORT.md); this report does not treat old data as post-optimization results.

## 2. Code changes and offline validation

The core implementation is in `internal/tunnel/runtime/`:

- `daemon.ensureLink` adds a healthy-link fast path: when `opener.LinkInfo().Up`, it returns the validated link directly without accessing the JumpServer API, calling `Ensure` or creating a token; only when the link is down does it run `RevalidateAsset` + `Ensure`. Concurrent waiters share the result and error of the same attempt.
- `handleOpen` (all `--via tunnel` operations) and `serveForwardConn` (each forward TCP connection) call only `ensureLink` and no longer `revalidate` per data-plane operation.
- Owner startup still performs one link-establishment validation; `RenewSession` still validates the server/asset identity and permissions of the replacement session, and is used only for hot-swap after authentication recovery, not on the normal reuse path.
- Regression tests cover: on a healthy link, `exec`/`pty`/`sftp`/`stdio` and sequential/concurrent forward connections still succeed with zero asset API/token/login even after permission changes; only link disconnect/rebuild revalidates, and permission revocation/authentication failures are observed at rebuild; concurrent rebuild failures share one validation; authentication recovery, mapping retention and foreground/persistent forward lifecycle semantics are unchanged.

Offline validation executed and passed (local fake regression, not live acceptance evidence):

```text
gofmt -l internal cmd                         # no output
go vet ./...                                  # passed
CI=1 go test ./...                            # all packages ok
CI=1 go test -race ./...                      # all packages ok
make windows-compile-check                    # Windows amd64 vet/build/test-compile passed
```

## 3. Benchmark method

- **Four paths**: raw (local direct TCP to the asset benchserver), direct (stock OpenSSH `-N -T -L` key forwarding to the asset sshd), koko (stock OpenSSH no-PTY session + official three-part direct-login format `user@asset-account@asset-address`, waiting for KoKo to register the VS Code/forwarding session before use), jms (`jms tunnel up --serve-command <tmp>/jms-opt-<build>/jms` + `jms forward up`, default `--stdin-window 1MiB`).
- **New-connection first byte**: from local application `connect()` to receiving the first byte sent by the target benchserver after accept, fully including local TCP, the forwarding layers and asset-side target connection; not just the local TCP handshake. Per path per round: 15 sequential connections, 8 concurrent × 8 connections, 16 concurrent × 16 connections; 3 rounds total, 36 connect measurement JSONs.
- **Steady-state latency**: 64 B ping-pong 80 times per path per round (3 rounds, 240 samples, 1 in flight), plus 5 rounds × 50-burst; 24 latency measurement JSONs total.
- **Fairness**: all paths established simultaneously, same machine and target; strictly serial, no other network tasks during measurement; rotated order each round, health check of all four paths before each round; 60 measurement records total, all successful, 0 errors.
- **Environment/tools**: macOS arm64 local (OpenSSH_10.6p1), Linux x86_64 asset; Go 1.27.5; benchclient/benchserver rebuilt from this directory's source; iperf3 3.18 and sshping 0.6.0 were ready but did not enter valid measurement this time. Full environment in the locally generated `results/post-opt/environment.json` (not committed); run rules in [BENCH_RUNNER.md](BENCH_RUNNER.md).

## 4. Results

### 4.1 New-connection first-byte latency (3 rounds, ms)

| Scenario (samples) | Path | mean | p50 | p95 | p99 | max | errors |
|---|---|---:|---:|---:|---:|---:|---:|
| Sequential 15 (45) | raw | 13.0 | 10.6 | 17.4 | 52.1 | 78.3 | 0 |
|  | direct | 13.7 | 11.0 | 26.9 | 44.1 | 56.5 | 0 |
|  | koko | 7.1 | 6.4 | 12.5 | 13.6 | 13.8 | 0 |
|  | **jms** | **13.7** | **12.4** | **19.0** | **20.6** | **21.5** | **0** |
| 8 concurrent × 8 (24) | raw | 14.1 | 14.7 | 16.6 | 17.0 | 17.1 | 0 |
|  | direct | 9.4 | 8.6 | 12.2 | 12.4 | 12.5 | 0 |
|  | koko | 11.5 | 12.1 | 13.5 | 13.6 | 13.6 | 0 |
|  | **jms** | **18.1** | **18.3** | **20.2** | **20.2** | **20.2** | **0** |
| 16 concurrent × 16 (48) | raw | 45.1 | 19.7 | 103.5 | 103.6 | 103.7 | 0 |
|  | direct | 14.5 | 14.0 | 17.3 | 17.5 | 17.5 | 0 |
|  | koko | 18.2 | 15.9 | 27.5 | 27.7 | 27.8 | 0 |
|  | **jms** | **24.6** | **20.8** | **36.3** | **37.1** | **37.1** | **0** |

Note: raw 16-concurrent p95 is affected by one ~104 ms outlier sample; no other path has that outlier. jms 16-concurrent p95 is 36.3 ms, still below the old baseline p50 (276.5 ms).

### 4.2 Direct comparison with pre-optimization v1.2.2

| Scenario | Old jms p50 / p95 | New jms p50 / p95 | New jms vs same-round direct p50 |
|---|---:|---:|---:|
| Sequential 15 connections | 102.7 / 132.3 ms | **12.4 / 19.0 ms** | +1.4 ms (13.7 vs 13.7 mean) |
| 8 concurrent | 179.7 / 226.0 ms | **18.3 / 20.2 ms** | +9.8 ms |
| 16 concurrent | 276.5 / 350.0 ms | **20.8 / 36.3 ms** | +6.8 ms |

Old baseline numbers come from the local baseline summary `results/main/summary.md` (`jms 1.2.2`, same asset/method). In the old baseline jms added about 70–250 ms per connection, consistent with the source path of two serial asset API GETs per connection; after this optimization that part is gone, and the remaining gap matches the fixed millisecond-level overhead of the helper RPC architecture.

### 4.3 Steady-state echo RTT (240 samples/path)

| Path | mean ms | p50 ms | p95 ms | p99 ms | max ms | >150 ms |
|---|---:|---:|---:|---:|---:|---:|
| raw | 6.0 | 4.7 | 12.2 | 18.0 | 30.4 | 0 |
| direct | 6.7 | 5.4 | 11.8 | 23.6 | 50.6 | 0 |
| koko | 7.8 | 6.5 | 13.1 | 19.4 | 33.0 | 0 |
| **jms** | **8.3** | **6.8** | **16.1** | **21.3** | **25.4** | **0** |

50-burst × 5 rounds: jms total median 7.1 ms (5.4–18.4), per-response p50/p95 7.0/18.4 ms; raw 7.1 ms, direct 10.9 ms, KoKo 6.8 ms. All burst requests succeeded, no timeouts.

### 4.4 Assessment of stutter

- The clearest perceptible problem in the old version—about 100–280 ms extra per new TCP connection on page loads, concurrent resources and WebSocket reconnects—is eliminated.
- After optimization, sequential new connections add only about 1.4 ms over direct; at 8/16 concurrency they add 7–10 ms, a millisecond-scale residual not comparable to the old version, and should not cause a "little hitch". If DSH Web still stutters noticeably, investigate DSH itself, Wi-Fi/link jitter, KoKo or large-flow queueing latency, rather than the removed per-connection permission validation.

## 5. Throughput / load / sshping: NOT RUN

After optimization we attempted `--phases iperf,parallel,load` (with optional sshping planned), but setup on the asset failed before measurement began:

- At 09:51 the first attempt started remote benchserver (pid 924764) and iperf3 (pid 924978); while validating the helper, the asset control-plane SSH reported `Read from remote host <asset-host>: Operation timed out?` / `Broken pipe` (rc=255). The control link timed out again during cleanup; the runner log recorded the exact PIDs still alive, which were then cleaned up via SSH `kill -TERM` and `/tmp/jms-bench.<run>` was confirmed absent. No measurement was taken in that attempt.
- After the instruction to stop network operations, setup was cancelled (attempt2, pid 928920 cleaned up by the runner, directory `/tmp/jms-bench.<run>` deleted).
- Raw failure logs and metadata are kept locally in `results/post-opt-throughput/NOT_RUN.md`, `attempt1-setup-failed/` and `attempt2-cancelled/` (all gitignored, not committed).
- Therefore this report does not report post-optimization throughput, 4-concurrency, loaded probe or sshping numbers, nor treat old baseline throughput as post-optimization results. The core acceptance question (new-connection and steady-state latency) is covered by 60 successful measurements.

### 5.1 Test scope and limitations

- **Live performance benchmarks directly cover only the `jms forward` TCP data plane**: the measured objects were `jms tunnel up` + `jms forward up` mappings; new-connection first byte, steady-state 64 B echo RTT and burst, and the old baseline's iperf3, parallel streams, loaded probe and nested sshping all measure TCP paths through `forward`.
- **Other `--via tunnel` commands were not live-benchmarked**: `exec`, `login` (PTY), `sftp`, `ssh-pipe --via tunnel` share the `ensureLink` / `handleOpen` healthy-link fast path with `forward` and are covered by offline runtime regression (healthy link zero asset API, zero token, zero login; permission changes observed only at rebuild; covers `exec`/`pty`/`sftp`/`stdio`), but these regressions only prove code behavior and call counts, not live performance. This report therefore **does not claim** performance parity of these commands with direct SSH / official KoKo; `sftp` large-file throughput, `ssh-pipe` rsync, `login` interactive echo and `exec` startup latency still need separate measurement.
- **Post-optimization throughput/load/sshping is NOT RUN**: the asset control-plane SSH repeatedly timed out during setup, so no post-optimization throughput, 4-concurrency, loaded probe or sshping data was obtained; old baseline throughput numbers are pre-optimization reference only and cannot be treated as post-optimization results.
- **Conclusion boundary**: what this report supports is "the extra permission-validation latency on new jms forward connections is gone, and sequential/concurrent new connections and steady-state echo are in the same order as direct SSH/KoKo"; it cannot be generalized to live performance acceptance of all tunnel commands under all workloads.

## 6. Reproduction, artifacts and cleanup

- New orchestration scripts: [scripts/run_bench.py](scripts/run_bench.py); in-memory askpass client [scripts/askpass_client.py](scripts/askpass_client.py); read-only AES decryption helper [scripts/aesdec.go](scripts/aesdec.go). The scripts handle remote temporary services, four-path endpoints, rotated measurements, health checks, raw JSON, summaries and abnormal cleanup; they only read the user's existing jms config, do not write credentials to disk/argv/env/logs, and do not modify the asset's `/usr/local/bin/jms`.
- Core raw results (locally generated, not committed): `results/post-opt/` (60 measurement JSONs, `index.jsonl`, `summary.md`/`summary.json`, `meta.json`, `environment.json`, `owner_up.json`, `logs/`, `suite.log`).
- Failed-attempt records (locally generated, not committed): `results/post-opt-throughput/` (`NOT_RUN.md` and two attempt directories).
- Reproduce the core phase:

  ```sh
  cd benchmarks/tunnel-forward
  python3 scripts/run_bench.py \
    --jms-bin <tmp>/jms-opt-<build>/jms-darwin-arm64 \
    --serve-command <tmp>/jms-opt-<build>/jms \
    --outdir results/post-opt-rerun --phases connect,latency --rounds 3
  ```

  Full phase usage and parameters are in [BENCH_RUNNER.md](BENCH_RUNNER.md).
- Cleanup: at the end of the formal core run, local jms owner/forward, direct/KoKo SSH, askpass and local ports were verified cleaned; `jms tunnel status --json` and `jms forward status --json` were empty. Remote benchserver/iperf3 processes and temporary directories were cleaned (including the lead's exact termination of residual PIDs from the first attempt). The test helper path `<tmp>/jms-opt-<build>` was a temporary benchmark build, cleaned after verification; baseline `results/main/` was not modified.
- Credentials: result files, logs and report contain no passwords, OTP, Bearer/cookie, connection tokens or config ciphertext; user config mtime was not modified.
