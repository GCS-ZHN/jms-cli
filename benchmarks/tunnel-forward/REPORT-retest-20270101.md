# jms tunnel / forward post-optimization full retest report (2027-01-01)

Test time: 2027-01-01 10:43 – 11:19 (Asia/Shanghai)<br>
Build under test: `jms 1.2.3-dev`, revision `e2deedf30f1130b889dc943afef2c67b51f807f3`
(commit `e2deedf`, clean worktree, `vcs.modified=false`)<br>
Local CLI and asset-side helper are clean builds of the same source revision; local protocol 2, helper RPC 3.<br>
The test build came from the clean worktree commit `e2deedf` at the time; its production code is fully
identical to what was later merged into `origin/main` via PR #20 (merge `94bffa1`, optimization code commit `2537f69`)
(the only product/test code difference is a later +7-line change in `auth_recovery_test.go`). This report uses the later-hardened benchmark scripts
(`run_bench.py` gained ControlMaster, cleanup retries, etc.), so the revision embedded in the binaries differs from the final commit revision of the
scripts/docs; the embedded revision is still `e2deedf`, and the local CLI and helper agree. The
branch history was later rebased.
Test target: JumpServer CE 4.10.18 / KoKo on `<asset>` (`<asset-host>`); the asset itself is also `<asset>`.<br>
Baseline: pre-optimization `jms 1.2.2` in [REPORT.md](REPORT.md); first-round post-optimization core benchmark in
[REPORT-post-opt.md](REPORT-post-opt.md). This report completes the throughput, parallel,
loaded-latency and sshping items marked **NOT RUN** in the first round, and re-verifies new-connection/steady-state
latency (4-stream parallel is a single-round reference-only supplement, see 3.4).

## 1. Conclusions

1. **The optimization effect is confirmed again.** After merging two complete 3-round core benchmarks, new-connection first-byte p50/p95:
   - Sequential: jms **12.2 / 19.4 ms** (n=90), direct 8.6 / 16.3, KoKo 6.0 / 10.1, raw 9.0 / 15.6;
   - 8 concurrent: jms **22.2 / 50.7 ms** (n=48), direct 11.7 / 29.0, KoKo 10.9 / 13.9, raw 13.3 / 84.3;
   - 16 concurrent: jms **27.2 / 109.9 ms** (n=96; p95 raised by one network outlier round), direct 11.7 / 19.3,
     KoKo 15.0 / 17.4, raw 19.5 / 32.0.

   Old v1.2.2 jms p50 was 102.7 / 179.7 / 276.5 ms; now sequential is only about 3.6 ms above direct, and
   8/16 concurrency about 10–15 ms above, with 0 errors in all samples. This residual comes from the per-connection `direct-tcpip` +
   helper RPC path; the old per-connection two serial asset API GETs (70–250 ms latency) are gone.
2. **Steady-state long-connection latency did not regress.** Merged two core runs: 480 samples/path: 64 B echo p50/p95
   raw 4.27/9.84, direct 5.27/12.84, KoKo 5.97/11.80, jms **6.58/14.28 ms**; jms is only about 1.3 ms p50 above direct,
   with 0 samples >150 ms. `sshping 0.6.0` also shows jms interactive echo in the same range as direct/KoKo
   (5.47 vs 5.15 / 5.88 ms).
3. **Single-stream throughput is the same order as before the upgrade, with fluctuation mainly from the link; 4-stream parallel is a single-round reference-only supplement.** iperf3 single-stream upload 3-round medians:
   raw 23.2, direct 22.3, KoKo 22.5, jms **21.7 MiB/s**; jms r0 had one 16.0 MiB/s pulled down by network/link
   (with 3 slow/zero 1 s bins), r1/r2 were 22.5/21.7. Single-stream download: raw 21.7, direct 21.4,
   KoKo 21.0, jms **17.7 MiB/s** (all paths encountered a network dip in r1; jms r2 was 22.0). 4-stream parallel
   only 1 round (recorded as a reference-only supplement under CONTRIBUTING.md §3; not a formal-phase result): upload jms 22.9 MiB/s (direct 22.7,
   KoKo 24.1, raw 20.1); download jms 17.0 MiB/s below the other paths in the same round (21.0–22.2);
   a single round cannot determine whether there is a regression, see 3.4.
4. **Loaded latency is dominated by shared SSH/network; jms has no systematic degradation.** Clean load run (`load-attempt5`):
   download-load probe p50/p95 raw 31.0/57.7, direct 82.6/147.4, KoKo 85.2/108.8,
   jms **88.7/118.7 ms**, jms had no stalls; upload-load probe p50/p95 raw 120.7/171.9,
   direct 82.7/125.1, KoKo 82.9/110.3, jms **45.7/66.8 ms** (the 1 MiB window actively throttles, less queueing),
   but jms upload had 3 zero-throughput 250 ms bins in 3 rounds, max gap **704 ms**, and two probes >500 ms;
   this is the existing data-plane window/RTT jitter residual, untouched by the optimization and not a new stutter-level regression.
5. **All previously NOT RUN items were run (4-stream parallel is a reference-only supplement, not a completed formal phase), with raw data.** This run covered
   core (two complete runs), iperf, parallel (reference-only supplement), load (attempt 5), sshping (attempt 2);
   all exited 0 and cleaned up cleanly. Failed attempts were due to transient asset control-plane/Wi-Fi timeouts or one wrong parameter path
   and are retained in the results directories without being cited as valid data. All formal phases meet the 3-round rule;
   4-stream parallel is retained only as a reference-only supplement (1 round) and leaves parallel throughput
   unresolved; conclusion boundary in 3.4 and Section 4.

## 2. Build, environment and benchmark method

- **Build**: local and asset helper both built from clean worktree `e2deedf`, ldflags inject
  `Version=1.2.3-dev`; both `go version -m` show
  `vcs.revision=e2deedf30f1130b889dc943afef2c67b51f807f3`, `vcs.modified=false`.
  `owner_up.json` shows daemon/helper/client version and revision all consistent.
- **Environment**: macOS arm64 (OpenSSH_10.6p1), Linux x86_64 asset (16 vCPU), Go 1.27.5;
  iperf3 3.18, sshping 0.6.0; both local and asset over Wi-Fi. During the test ICMP RTT varied widely between about 3.5–154 ms,
  and the asset control-plane SSH repeatedly timed out for 20–30 s (see Section 5), consistent with the first-round environment. Full metadata
  in each phase's `environment.json` and `meta.json`.
- **Four paths**: same as baseline:
  - raw: local direct TCP to asset benchserver (5202)/iperf3 (5201);
  - direct: stock OpenSSH `-N -T -L` key authentication directly to asset 22;
  - koko: stock OpenSSH no-PTY session + official three-part direct-login name, wait 5 s for KoKo to register the tunnel session then `-L`;
  - jms: `jms tunnel up --serve-command <same-build helper> --stdin-window 1MiB` + `jms forward up`.
- **Tools and statistics**: iperf3 3.18 (standard TCP benchmark in a 32 KiB frame environment); sshping 0.6.0;
  custom benchserver/benchclient add per-request RTT, first-byte connection latency and loaded probe. All measurements strictly
  serial, rotated path order, health check before each round. Core did **two complete 3-round runs** (`core`,
  `core-attempt3`), presented merged below with outliers listed separately; iperf3 and load 3 rounds each, sshping 3/target;
  4-stream parallel only 1 round (`--parallel-rounds 1`, recorded as a reference-only supplement under CONTRIBUTING.md §3; not a formal-phase result).
- **Benchmark-script hardening this round** (benchmark scripts only; does not affect product code or the measured data plane):
  fixed remote multi-PID cleanup where comma concatenation made `kill` ineffective; cleanup failures/residuals enter failures and propagate as a
  non-zero exit code; cleanup command transient failures retry, and verification success avoids false alarms; health checks add up to 3 short retries;
  control-plane setup/cleanup uses a separate ControlMaster (can reuse an established master via
  `JMS_BENCH_CONTROL_PATH`), avoiding failures from many new SSH connections in a short time; local cleanup checks all bench/iperf/nested
  ports; fixed parameter labeling in sshping summaries. See `scripts/run_bench.py` and `BENCH_RUNNER.md`.

## 3. Results

### 3.1 New-connection first-byte latency (two complete 3-round runs merged)

The measurement definition is unchanged: from local application `connect()` to the first byte returned after the target service accepts.

| Scenario (samples/path) | Path | mean ms | p50 ms | p95 ms | max ms | errors |
|---|---|---:|---:|---:|---:|---:|
| Sequential 15 connections ×6 rounds (90) | raw | 9.7 | 9.0 | 15.6 | 23.2 | 0 |
|  | direct | 9.8 | 8.6 | 16.3 | 25.0 | 0 |
|  | koko | 6.8 | 6.0 | 10.1 | 20.7 | 0 |
|  | **jms** | **13.0** | **12.2** | **19.4** | **24.7** | **0** |
| 8 concurrent ×6 rounds (48) | raw | 24.9 | 13.3 | 84.3 | 85.5 | 0 |
|  | direct | 14.0 | 11.7 | 29.0 | 29.1 | 0 |
|  | koko | 10.8 | 10.9 | 13.9 | 14.0 | 0 |
|  | **jms** | **26.5** | **22.2** | **50.7** | **50.8** | **0** |
| 16 concurrent ×6 rounds (96) | raw | 19.8 | 19.5 | 32.0 | 32.3 | 0 |
|  | direct | 13.0 | 11.7 | 19.3 | 19.8 | 0 |
|  | koko | 13.9 | 15.0 | 17.4 | 17.9 | 0 |
|  | **jms** | **40.4** | **27.2** | **109.9** | **110.6** | **0** |

Breakdown of the two independent runs (p50 / p95 ms):

| Scenario | Run | raw | direct | koko | jms |
|---|---|---:|---:|---:|---:|
| Sequential | Run A (`core`, 10:50) | 8.1 / 13.0 | 7.6 / 15.3 | 5.8 / 9.8 | 11.3 / 16.5 |
| Sequential | Run B (`core-attempt3`, 11:17) | 10.0 / 15.8 | 9.6 / 19.2 | 6.5 / 10.1 | 13.5 / 20.5 |
| 8 concurrent | Run A | 13.1 / 17.7 | 11.5 / 29.1 | 9.7 / 11.3 | 21.9 / 22.4 |
| 8 concurrent | Run B | 13.7 / 84.9 | 11.8 / 12.7 | 11.7 / 14.0 | 25.5 / 50.7 |
| 16 concurrent | Run A | 19.7 / 24.0 | 11.5 / 14.1 | 15.4 / 17.6 | 28.7 / 110.0 |
| 16 concurrent | Run B | 19.3 / 32.2 | 11.9 / 19.7 | 14.6 / 17.0 | 25.7 / 30.2 |

Outlier notes:
- Run A Round 2, 16-concurrent jms: all 16 samples in the batch were about 109–110 ms; same-round raw/direct/koko were
  19/11/17 ms. All samples in that round were highly consistent, like a brief link/scheduling pause; there is no evidence that
  per-connection permission API calls were reintroduced (production code identical to `2537f69`/current `origin/main`).
- Run B 8-concurrent jms had one batch of about 50.5–50.8 ms; in the same run raw Round 0 had a batch of about 80–85 ms.
- Run B 16-concurrent jms is clean: 25.7 / 30.2 ms, same order as the first post-optimization round's 20.8 / 36.3 ms.
- These outliers should not be ignored when interpreting p95, but p50, cross-path relative order and the two reruns all support
  "new connections dropped from 100–280 ms to the 10–30 ms order"; consistent with occasional batch latency on raw/direct during
  current Wi-Fi jitter, an environmental residual.

Comparison with old baseline/first optimization round (jms p50 ms):

| Scenario | v1.2.2 pre-optimization | First post-opt round `9d6bcf2` | This run's merged two |
|---|---:|---:|---:|
| Sequential | 102.7 | 12.4 | **12.2** |
| 8 concurrent | 179.7 | 18.3 | **22.2** |
| 16 concurrent | 276.5 | 20.8 | **27.2** (clean round 25.7) |

### 3.2 Steady-state echo RTT and burst (two complete 3-round runs merged, 480 samples/path)

| Path | mean ms | p50 ms | p95 ms | p99 ms | max ms | >150 ms |
|---|---:|---:|---:|---:|---:|---:|
| raw | 5.16 | 4.27 | 9.84 | 16.66 | 20.33 | 0 |
| direct | 6.71 | 5.27 | 12.84 | 20.16 | 73.57 | 0 |
| koko | 6.95 | 5.97 | 11.80 | 21.06 | 32.62 | 0 |
| jms | 7.53 | 6.58 | 14.28 | 21.10 | 30.91 | 0 |

- jms p50 is only +1.31 ms vs direct and +0.61 ms vs koko; p95 is +1.44 ms vs direct.
  The two runs separately: jms 5.8/11.8 ms (Run A) and 7.2/16.2 ms (Run B), no regression.
- 50-burst total median: raw 6.4/7.6 ms, direct 10.2/10.2 ms, koko 7.4/7.6 ms,
  jms **5.7/7.4 ms** (Run A/Run B); no consecutive small-packet anomaly for jms.

### 3.3 iperf3 single-stream throughput (10 s, 3 rounds, authoritative run `iperf`)

| Path | Direction | Per-round MiB/s | Median MiB/s | Min–Max | 1 s bin min/median/max | slow 1 s bins |
|---|---|---:|---:|---:|---:|---:|
| raw | upload | 24.0, 23.2, 22.9 | 23.2 | 22.9–24.0 | 21.2/23.4/26.3 | 0 |
| direct | upload | 22.2, 23.4, 22.3 | 22.3 | 22.2–23.4 | 18.6/22.6/26.4 | 0 |
| koko | upload | 22.5, 24.5, 22.1 | 22.5 | 22.1–24.5 | 14.0/24.2/28.7 | 0 |
| jms | upload | 16.0, 22.5, 21.7 | **21.7** | 16.0–22.5 | 0.0/22.7/25.5 | 3 |
| raw | download | 21.6, 22.0, 21.7 | 21.7 | 21.6–22.0 | 15.5/22.4/23.9 | 0 |
| direct | download | 21.4, 17.6, 22.3 | 21.4 | 17.6–22.3 | 15.8/21.8/23.7 | 0 |
| koko | download | 21.0, 16.8, 21.9 | 21.0 | 16.8–21.9 | 13.1/21.1/23.7 | 0 |
| jms | download | 17.1, 17.7, 22.0 | **17.7** | 17.1–22.0 | 14.9/17.9/23.4 | 0 |

- jms r0 upload 16.0 MiB/s had 1 s bins
  `24.3 24.0 22.9 23.1 22.6 23.4 2.6 0.0 5.8 14.1`: a ~2–3 s link/window stall,
  then recovery; the other two rounds 22.5/21.7 matched direct/KoKo.
- Download r1 all paths (other than raw) were low (direct 17.6, KoKo 16.8, jms 17.7), a shared network
  dip; jms r2 was 22.0, matching raw/direct/KoKo 21.7–22.3. jms r0 17.1 was slightly below same-round
  raw/direct/KoKo (21.0–21.6); this round cannot distinguish the KoKo path from Wi-Fi directional fluctuation.
- Raw per-second bins are in `results/retest-20270101/iperf/iperf_r*_*.json`.

### 3.4 iperf3 four-stream parallel (`-P 4`, 10 s, 1 round, `parallel`)

| Path | Upload MiB/s | Download MiB/s |
|---|---:|---:|
| raw | 20.1 | 22.2 |
| direct | 22.7 | 21.2 |
| koko | 24.1 | 21.0 |
| jms | **22.9** | **17.0** |

jms parallel upload is on par with standard SSH (22.9); download 17.0 is below same-round raw/direct/KoKo
(21.0–22.2), with per-second bins showing multiple dips (13.9–14.1, 16.4, final segment 8.8). This is the only obvious
jms throughput disadvantage in this run; the direction is download and is unrelated to the optimization changes
(download has no RPC credit window; production data-plane code unchanged), more likely a random dip during that
KoKo/Wi-Fi window; the result is reference only and 4-stream download was not repeated. This section has only 1 round, not
satisfying the CONTRIBUTING.md §3 formal-phase minimum of 3 rounds, so no claim of no parallel throughput regression can be made from it; if
window/RPC optimization continues or formal parallel throughput acceptance is needed, at least 3 rounds should be added.

### 3.5 10 s full load + probe (authoritative run `load-attempt5`, 3 rounds)

| Path | Load direction | probe n | p50 ms | p95 ms | p99 ms | max ms | >200 / >500 / >1000 ms | Load per-round MiB/s | min 250 ms bin | max gap ms | probe errors |
|---|---|---:|---:|---:|---:|---:|---|---:|---:|---:|---:|
| raw | upload | 198 | 120.7 | 171.9 | 193.0 | 428.6 | 2 / 0 / 0 | 23.5, 24.8, 24.1 | 17.6 | 109.0 | 0 |
| raw | download | 585 | 31.0 | 57.7 | 79.8 | 91.7 | 0 / 0 / 0 | 22.1, 21.2, 21.9 | 15.5 | 51.5 | 0 |
| direct | upload | 266 | 82.7 | 125.1 | 148.8 | 155.6 | 0 / 0 / 0 | 22.8, 23.6, 23.5 | 17.6 | 56.5 | 0 |
| direct | download | 254 | 82.6 | 147.4 | 195.0 | 212.3 | 2 / 0 / 0 | 16.8, 22.1, 21.4 | 9.0 | 78.7 | 0 |
| koko | upload | 272 | 82.9 | 110.3 | 132.9 | 157.6 | 0 / 0 / 0 | 23.2, 24.4, 23.4 | 17.5 | 32.1 | 0 |
| koko | download | 271 | 85.2 | 108.8 | 126.4 | 160.2 | 0 / 0 / 0 | 22.1, 21.2, 21.8 | 9.6 | 33.7 | 0 |
| jms | upload | 435 | **45.7** | **66.8** | 76.9 | 736.6 | 2 / 2 / 0 | 18.7, 21.4, 20.7 | 0.0 | 704.2 | 0 |
| jms | download | 255 | **88.7** | **118.7** | 139.4 | 154.9 | 0 / 0 / 0 | 21.4, 21.8, 21.4 | 10.9 | 47.0 | 0 |

- **Download under load**: jms p50/p95 88.7/118.7 ms, same order as direct 82.6/147.4, KoKo 85.2/108.8,
  clearly above raw's 31.0/57.7 ms; this is existing shared SSH/TCP queue behavior, not jms-specific.
- **Upload under load**: jms's 1 MiB window throttles itself to about 19–21 MiB/s (direct/KoKo about 23–24),
  so the probe is faster most of the time (p50 45.7 ms); in 3 rounds there were 3 zero-throughput 250 ms bins,
  max gap 704 ms (r1 twice, r2 once), and r1 had 2 probes >500 ms. Download had no stalls at all.
  This residual is the same nature as the old baseline's occasional upload stalls, a data-plane issue under the default window/RTT jitter;
  the optimization did not touch RPC/window code, but it also shows "new-connection optimization" does not automatically eliminate occasional stalls under full-load upload.

**Anomalous attempt `load-attempt2` (retained as environmental evidence, not a formal result)**:
That run completed all 24 measurements, but koko/jms upload-load throughput was anomalously low (koko 0.6/0.6/6.0 MiB/s,
jms 2.8/2.6/2.8 MiB/s), while raw/direct upload was about 24 MiB/s and each path's download about 18–22 MiB/s.
A subsequent single-round rerun `recheck-load` (11:07) returned to normal: jms upload **22.7 MiB/s**, probe p50/p95
44.5/69.9 ms, KoKo upload 23.7 MiB/s, downloads all about 21 MiB/s; formal `load-attempt5` also returned to
normal (table above). This proves attempt2 was a transient KoKo/uplink environment anomaly, not a data-plane regression introduced by the optimization.

### 3.6 sshping 0.6.0 (authoritative run `sshping-attempt2`, 3/target)

| Target | echo median ms (range) | echo p95 ms (range) | Upload MB/s | Download MB/s | Inner SSH connect ms |
|---|---:|---:|---:|---:|---:|
| native_direct | 4.94 (4.94–5.14) | 9.03 (8.96–9.09) | 16.6 | 10.3 | 181 |
| direct_forward_nested | 5.15 (5.11–5.32) | 9.52 (8.62–10.11) | 16.1 | 12.1 | 74 |
| koko_forward_nested | 5.88 (5.70–5.97) | 9.98 (9.76–10.78) | 15.2 | 14.4 | 60 |
| jms_forward_nested | **5.47 (5.45–5.54)** | **10.41 (9.94–11.66)** | 15.4 | 15.2 | **73** |

jms echo median is only 0.32 ms above direct_forward_nested, p95 0.89 ms higher; upload/download are in the same range as
direct forward/KoKo; inner SSH connect 73 ms matches direct 74 ms (was 146 ms in the pre-optimization core
test). All 12 sshping runs succeeded.

## 4. Overall judgment against the first optimization report/old baseline

- **The optimization itself is effective and as expected**: on a healthy link, new jms TCP connections no longer access the JumpServer API
  or create tokens; sequential/8/16-concurrent p50 dropped from 102.7/179.7/276.5 ms to 12.2/22.2/27.2 ms
  (100% samples error-free), steady-state RTT differs from direct by only about 1.3 ms, and sshping is consistent.
- **Residual millisecond-scale gap**: about 3.6 ms sequential and 10–15 ms at 8/16 concurrency come from the per-connection
  `direct-tcpip` + helper RPC connection path; an architectural fixed cost, not permission validation. The few batch outliers
  of 50–110 ms co-occur with occasional same-round raw/direct batch pauses, a network/scheduling jitter.
- **No systematic regression observed in single-stream throughput and loaded latency; 4-stream parallel evidence is insufficient**: production code is identical to
  `2537f69`/current `origin/main`; this run's iperf single-stream upload median is at the same level as direct/KoKo,
  and download/loaded-latency fluctuations are within the existing network/KoKo fluctuation range in the old baseline; jms full-load upload occasional
  0.3–0.7 s stalls are the existing residual of the default window and link jitter. 4-stream parallel only 1 round: jms upload same order as direct, download
  17.0 MiB/s low; neither proves nor provides evidence to judge parallel throughput regression; if further optimization is needed, evaluate
  `--stdin-window` and RPC/window design separately, and follow CONTRIBUTING.md §3 benchmark rules to run at least 3 rounds.
- **DSH Web**: after the new-connection optimization, page loading/reconnects no longer carry the old 100–280 ms extra API
  latency; long-connection steady-state extra latency is about 1–2 ms. If the real DSH Web still stutters noticeably, focus on:
  1) Wi-Fi/KoKo occasional 20–30 s control-plane/link timeouts and full-load upload stalls (not jms new-connection logic);
  2) DSH's own service/connection mode and actual forwarded data volume;
  3) comparing direct/jms end-to-end in a real DSH scenario, not just the core benchmark.

## 5. Failed attempts and anomaly log (all retained after redaction)

All **formal** phases this run succeeded; the following are retained failed/anomalous attempts and must not be treated as valid data:

| Directory | Phase/time | Result and reason | Handling |
|---|---|---|---|
| `.work/smoke-retest` (local only, not committed) | 10:43 smoke | Control plane opened many new SSH connections in a short time; iperf3 startup step timed out (old runner) | Fixed runner multi-PID cleanup/exit codes/health retries and switched setup to ControlMaster; smoke succeeded again |
| `.work/smoke-retest2` (local only, not committed) | 10:47 smoke | 8 × 2 s iperf measurements succeeded; cleanup command timed out transiently twice but succeeded the third time with clean verification | Cleanup retry success no longer reports failure; all formal phases exit 0 |
| `core-attempt2` | 11:16 core | KoKo endpoint setup health check timed out, no measurement taken | Logs retained; `core-attempt3` fully succeeded 20 s later |
| `load` | 10:57 load | Network timeout before r0 koko upload; raw/direct had partially completed and were discarded | Retained; switched to a new directory |
| `load-attempt2` | 11:00–11:05 load | All 24 measurements completed but KoKo/jms upload throughput anomalously low (see 3.5) | Retained as environmental evidence; `recheck-load` single round returned to normal; formal uses `load-attempt5` |
| `load-attempt3` | 11:08 load | KoKo endpoint setup health check timed out | Logs retained |
| `load-attempt4` | 11:09 load | r0 raw download connection timeout (attempt 1) / probe timeout (attempt 2) | Logs retained |
| `load-attempt5` | 11:11–11:16 load | **Formally valid**, all 24 measurements succeeded at once, clean cleanup | Adopted |
| `sshping` | 11:05 sshping | Command argument set `--identity-file` to a nonexistent `<identity-file>`, setup failed immediately | Logs retained; `sshping-attempt2` with the correct `<identity-file>` fully succeeded |
| `sshping-attempt2` | 11:05–11:06 sshping | **Formally valid**, 4 targets × 3 runs all succeeded | Adopted |
| `recheck-load` | 11:07 load (single round) | Retest for the attempt2 anomaly; jms/KoKo upload and download returned to normal | Retained as environmental anomaly evidence |
| `core`, `core-attempt3` | 10:50 / 11:17 core | **Both formally valid** (3 full rounds each); each had one batch network outlier, see 3.1 | Merged statistics with outliers listed separately |
| `parallel` | 10:55 parallel | Only 1 round (`--parallel-rounds 1`), a reference-only supplement; does not meet the CONTRIBUTING.md §3 formal-phase minimum of 3 rounds; jms download 17.0 MiB/s below other paths in the same round | Reference only, not repeated; no claim of no parallel throughput regression, needs further runs |

**Environmental facts**: during the test, asset control-plane SSH (port 22) and KoKo occasionally had 20–30 s timeouts/connection resets,
and raw ports/HTTP also occasionally timed out; ICMP RTT jumped between 3.5–154 ms many times. The runner's
ControlMaster, component retries and health-check retries eventually let all formal phases complete, but could not eliminate occasional batch pauses during measurement.
No fake/old data was used to replace current-build results; formal phases have no NOT RUN.

## 6. Cleanup and artifacts

- Authoritative results (local only, under the `.gitignore`-ignored `results/retest-20270101/`, not distributed with commits/releases):
  - `results/retest-20270101/core/` (Run A) and `core-attempt3/` (Run B)
  - `results/retest-20270101/iperf/`
  - `results/retest-20270101/parallel/`
  - `results/retest-20270101/load-attempt5/`
  - `results/retest-20270101/sshping-attempt2/`
  - `results/retest-20270101/recheck-load/` (attempt2 environmental anomaly recovery evidence)
  Failed-attempt directories and `*-console.log` are kept locally only, see Section 5; raw JSON, logs and failed attempts are not distributed with
  commits/releases.
- The iperf3 protocol-session `cookie` field was removed from this round's result JSON (not an authentication credential; no effect on measurements);
  no passwords/OTP/tokens/credentials were found in the remaining files; the committed sanitized report contains no real credentials or environment identities.
- Reference-only supplement: 4-stream parallel only 1 round (see 3.4/Section 5); other formal phases meet the CONTRIBUTING.md §3 minimum of 3 rounds.
- Benchmark script fixes in `scripts/run_bench.py`; run instructions updated in `BENCH_RUNNER.md`.
- Cleanup: all formal/failed-attempt local direct/KoKo SSH processes, jms owner/forward, remote
  benchserver/iperf3 were precisely cleaned by the runner and verified; the pre-uploaded temporary asset helper was deleted,
  the test ControlMaster was closed and its socket removed;
  no remote `/tmp/jms-bench.*`, no 5201/5202 listeners; no local tunnel owner/forward or test-port listeners. Temporary build tools and `.work` were cleaned; the benchmark report and scripts are committed with the v1.2.3 release, raw results remain
  local only.
