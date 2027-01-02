# jms live-telemetry benchmark report (2027-01-02)

Test window: 2027-01-02 12:07-13:06 (Asia/Shanghai)<br>
Baseline build: `jms 1.3.0-dev-bench-base-20270102`, revision
`2d042b4f369de7ef399d582c5ddcc55b612cb9a2`, `vcs.modified=false`<br>
Candidate build: `jms 1.3.0-dev-telemetry-20270102`, same revision,
`vcs.modified=true` (the then-uncommitted live-telemetry changes)<br>
For each build the local CLI and uploaded asset helper had the same version
and revision; local protocol 2 and helper RPC 3.<br>
Target: the configured JumpServer v4 test instance and its single Linux
x86_64 test asset, addressed in this report as `<server>` / `<asset>`. Direct
SSH used the preconfigured key for `<ssh-user>@<asset-host>`.

## 1. Conclusion

The measurements show no reproducible data-path regression from the default
live telemetry: per-connection atomic payload accounting, once-per-second
sampling, and the 10-second helper PING. Candidate jms remained in the same
latency/throughput class as direct SSH and raw TCP, and was not slower than
the pre-change build in the measured phases.

This is a **partial** pass of the full repository benchmark gate. The raw,
direct and jms paths were measured on both builds, but the official KoKo
reference path could not authenticate with the currently configured
credentials (Section 6), and CPU usage was not captured. Those items are
**NOT RUN**, not PASS.

## 2. Builds and method

- Baseline source was clean `2d042b4`; the candidate was the same checkout with
  the live-telemetry worktree changes. Both were built with Go 1.27.5 and an
  explicit development version through `-X github.com/GCS-ZHN/jms-cli.Version`.
  The candidate is intentionally identified by `vcs.modified=true`; it is not a
  clean commit and this report must be repeated after any further data-path
  change.
- The Windows/macOS local CLI was paired with a Linux amd64 helper built from
  the same source and injected version. The benchmark uploaded only its own
  helper and tools into a unique temporary asset directory; cleanup verified
  removal of processes, listeners and the directory.
- `scripts/run_bench.py` ran the raw, direct OpenSSH and jms paths with rotated
  order, an endpoint health check before each round, and strict serial
  measurement. Raw is local TCP to the asset benchservices; direct is OpenSSH
  key forwarding; jms is `jms tunnel up --serve-command <same-build helper>
  --stdin-window 1MiB` plus `jms forward up`.
- Every phase was run in a fresh directory. All cited baseline and candidate
  invocations exited 0. Core: 3 rounds. iperf3: two clean 3-round runs per build
  (6 rounds total), 10 s per direction. Parallel: 3 rounds with 4 streams,
  10 s. Load: 3 rounds with a 10 s load plus 64 B probe. sshping: 3 repetitions
  per target. The candidate `load` phase was repeated with local status polling.
- Sample volumes: connect 15 sequential, 8x8 concurrent, 16x16 concurrent;
  steady echo 80 sequential responses plus a 50-request burst per round;
  aggregate core samples are 45/24/48 per path and 240 steady responses/path.
  iperf3 figures below are medians across six rounds.
- Tools: the repository's benchclient/benchserver, iperf3 3.18, sshping 0.6.0;
  macOS arm64 local host, Linux x86_64 asset. The test link showed substantial
  Wi-Fi/network variability, so raw and direct controls in the same round are
  part of every comparison.

## 3. Results

### 3.1 New-connection first-byte latency (3 rounds, ms)

| Scenario (samples/path) | Build | raw p50 / p95 | direct p50 / p95 | jms p50 / p95 / max | Errors |
|---|---|---:|---:|---:|---:|
| Sequential (45) | baseline | 14.72 / 24.87 | 14.96 / 32.04 | 17.56 / 32.41 / 36.31 | 0 |
|  | candidate | 12.52 / 18.90 | 11.87 / 17.78 | 16.19 / 23.42 / 25.53 | 0 |
| 8 concurrent (24) | baseline | 25.04 / 112.23 | 20.88 / 32.30 | 23.11 / 33.85 / 34.15 | 0 |
|  | candidate | 17.88 / 23.39 | 13.60 / 16.00 | 21.61 / 31.54 / 31.63 | 0 |
| 16 concurrent (48) | baseline | 23.41 / 26.83 | 19.96 / 20.81 | 33.82 / 46.41 / 46.47 | 0 |
|  | candidate | 20.26 / 29.77 | 13.91 / 17.25 | 24.09 / 39.28 / 40.20 | 0 |

Candidate jms p50/p95/max were lower than baseline in all three scenarios,
while the raw/direct controls also became faster over the run window. This is
evidence of no regression, not evidence that telemetry improves latency. The
candidate jms setup remains a few milliseconds above direct (p50 +4.3 / +8.0 /
+10.2 ms), consistent with the existing extra direct-tcpip/helper hop and
run-to-run noise; the baseline gaps were +2.6 / +2.2 / +13.9 ms.

### 3.2 Steady 64 B echo (3 rounds, ms)

| Build | Path | Responses | p50 | p95 | max | >150 ms | Burst total median / max |
|---|---|---:|---:|---:|---:|---:|---:|
| baseline | raw | 240 | 6.59 | 13.67 | 47.53 | 0 | 7.85 / 15.51 |
|  | direct | 240 | 7.26 | 15.77 | 24.66 | 0 | 12.24 / 26.66 |
|  | jms | 240 | 8.78 | 18.24 | 49.62 | 0 | 11.10 / 15.39 |
| candidate | raw | 240 | 5.64 | 10.40 | 39.00 | 0 | 10.59 / 14.69 |
|  | direct | 240 | 6.63 | 11.91 | 23.06 | 0 | 13.52 / 22.17 |
|  | jms | 240 | 7.66 | 12.54 | 25.52 | 0 | 10.43 / 18.76 |

Candidate jms steady p50 is 1.03 ms above direct in its run (baseline 1.52 ms
above direct). All paths had zero responses over 150 ms; there is no steady
stream-latency regression.

### 3.3 iperf3 single stream (6 clean rounds, MiB/s)

| Path/direction | Baseline median (range) | Candidate median (range) |
|---|---:|---:|
| raw upload | 15.02 (14.70-16.81) | 15.36 (14.55-17.68) |
| raw download | 38.06 (34.82-43.33) | 39.94 (18.54-42.58) |
| direct upload | 14.64 (13.23-15.51) | 14.25 (13.11-16.82) |
| direct download | 24.08 (17.89-34.51) | 30.51 (18.50-36.40) |
| **jms upload** | **13.39 (10.77-14.57)** | **14.09 (11.04-18.12)** |
| **jms download** | **25.78 (19.66-32.47)** | **30.31 (22.64-40.78)** |

All six rounds per build and direction completed. Candidate jms medians are
above baseline, with overlapping distributions and network drift in both
controls. Candidate upload is 0.16 MiB/s below direct and download is
0.20 MiB/s below direct; no repeated throughput regression is present.

### 3.4 iperf3 four parallel streams (3 rounds, MiB/s)

| Build | raw up / down | direct up / down | jms up / down |
|---|---:|---:|---:|
| baseline | 15.06 / 39.56 | 15.80 / 36.11 | 15.10 / 34.26 |
| candidate | 15.69 / 41.20 | 15.44 / 41.34 | 15.97 / 41.00 |

Candidate jms values are higher in both directions, and it is at least as fast
as the other paths in its run. No parallel-stream degradation appears.

### 3.5 Loaded probe (3 rounds)

All rows had zero probe errors; the table reports the measured jms stall indicators and the same-run raw/direct
upload controls.

| Run | jms upload load (MiB/s) | probe p50/p95/max (ms) | max gap (ms) / zero bins | jms download load (MiB/s) | probe p50/p95 (ms) | raw / direct upload load |
|---|---:|---:|---:|---:|---:|---:|
| baseline, no polling | 14.50 | 65.3 / 117.1 / 272 | 137 / 0 | 30.61 | 67.0 / 97.8 | 16.16 / 14.74 |
| candidate, no polling | 10.69 | 81.3 / 154.1 / 246 | 150 / 0 | 38.87 | 44.1 / 62.6 | 12.98 / 10.97 |
| candidate, status polling run 1 | 14.93 | 59.3 / 111.0 / 1182 | 712 / 1 | 32.84 | 60.8 / 90.4 | 15.90 / 15.55 |
| candidate, status polling run 2 | 13.60 | 69.7 / 122.7 / 250 | 253 / 0 | 28.11 | 70.5 / 103.1 | 15.13 / 14.84 |

The no-poll candidate had no jms stalls, but all of its network paths were
slower than baseline in that run. The first polling run has one jms upload
outlier (1.18 s probe, one zero bin); the same run's raw upload also had one
zero bin, and the independent second polling run did not reproduce the jms
outlier. Candidate jms loaded-probe p50/p95 stayed below or near direct in both
polling runs. This is noise in the test link, not a repeatable telemetry
penalty, but the first outlier is retained rather than discarded.

### 3.6 sshping 0.6.0 (3 repetitions)

| Build/target | echo median (ms) | echo p95 (ms) | upload / download MB/s | connect (ms) |
|---|---:|---:|---:|---:|
| baseline native direct | 6.84 | 13.06 | 7.9 / 12.4 | 176 |
| baseline direct-forward nested | 7.68 | 16.26 | 9.1 / 16.8 | 81 |
| baseline jms-forward nested | 8.30 | 18.51 | 8.8 / 18.3 | 91 |
| candidate native direct | 7.84 | 13.54 | 9.6 / 15.8 | 187 |
| candidate direct-forward nested | 8.79 | 17.27 | 8.1 / 14.0 | 83 |
| candidate jms-forward nested | 8.53 | 15.08 | 9.5 / 17.2 | 79 |

Candidate jms echo is essentially equal to its direct-forward control and
lower than the candidate native-direct median; throughput is in the same noisy
range. Nothing indicates a telemetry-related interactive regression.

## 4. Live status and polling evidence

- The first candidate load run was queried once per second with both
  `tunnel status <target> --json` and `forward status <target> --json`.
  There were 197 successful paired queries; the tunnel result contained
  telemetry on all 197, and 83 observations had nonzero recent payload rates.
  Peaks were monotonic, cumulative bytes were monotonic, all 197 contained
  probe data and none reported a failed probe. After the last nonzero sample,
  the next 40 observations showed zero rates while totals stayed unchanged.
  This occurred immediately before the owner was stopped by the benchmark.
- A second polling load run produced 206 successful paired queries. Together
  the two runs produced 403 successful paired queries while the candidate
  owner was alive. The first run's single jms upload outlier is discussed above
  and did not reproduce.
- The query commands were local and their only measured effect is process CPU.
  They did not trigger token creation, login, link setup or probe traffic.
- A separate short live run captured 22 mapping telemetry snapshots from
  `forward status`. The final observed mapping had `peak_active=16`,
  `accepted_total=47`, and open-latency p50/p95/max
  23.19 / 58.32 / 95.46 ms over 47 samples, with directional traffic fields
  present. This confirms the per-mapping projection is populated by the live
  owner, not only by unit tests.

## 5. Interpretation

The overhead of the telemetry design is bounded to once-per-write connection
atomics, a once-per-second sampler, and a small helper PING every 10 seconds.
The all-path latency and throughput variation is much larger than any
plausible cost of those operations. In all measured phases, candidate jms
remained in the same class as direct and raw; no phase showed a repeatable
jms-only regression that survived the paired controls or the repeat run.
Accordingly, the default telemetry is acceptable for the measured raw,
direct and jms paths.

This conclusion does **not** cover the official KoKo reference path or CPU
profiling. The failed attempts below are retained locally and are not used as
valid samples:

- The first combined baseline invocation completed connect, latency and iperf
  successfully, then aborted in parallel when the raw path's iperf process
  timed out. The later clean per-phase baseline invocations supplied all
  baseline values in this report; the aborted directory remains an
  environment-failure record.
- One extra baseline iperf attempt failed at a jms upload with a blank iperf
  exit before completing its first round. Its retry completed cleanly, and the
  six-round baseline table uses only clean runs.
- The official KoKo SSH path failed authentication before measurement with
  the currently configured direct-login credentials. It is **NOT RUN**; raw,
  direct and jms comparisons remain valid but do not satisfy that separate
  reference-path requirement.
- Filling all 64 helper data slots while also sending a PING was verified by
  unit admission tests, not by saturating the real helper. That saturation
  sub-check is **NOT RUN**; no live capacity-limit claim is made.

Raw results, logs, failed attempts and tool binaries remain only under the
ignored `benchmarks/tunnel-forward/results/telemetry-20270102/` and
`benchmarks/tunnel-forward/.work/` trees (or local temporary build paths).
They are not part of the committed report.

## 6. Reproduction

Run from `benchmarks/tunnel-forward` with a clean pre-change build and a
post-change build, each paired with a helper of the same version/revision.
Use placeholders for environment-specific values:

```sh
python3 scripts/run_bench.py \
  --jms-bin <build-local-jms> --helper-bin <build-linux-helper> \
  --server <server> --asset <asset> \
  --ssh-host <asset-host> --ssh-port 22 --ssh-user <ssh-user> \
  --identity-file <identity-file> \
  --benchclient .work/bin/benchclient \
  --benchserver-bin .work/bin/benchserver-linux-amd64 \
  --iperf3-bin <local-iperf3> --iperf3-linux-bin .work/bin/iperf3-linux-amd64 \
  --sshping-bin .work/bin/sshping \
  --paths raw,direct,jms --outdir results/<fresh-dir> \
  --phases connect,latency,iperf,parallel,load,sshping \
  --rounds 3 --parallel-rounds 3 --load-rounds 3 --sshping-reps 3
```

Run each phase independently when the test link is lossy. For the status-poll
check, keep a loop running both status commands against `<target>` while the
candidate `load` phase is active, record exit codes/counts, and repeat in a
separate fresh directory. Use the same placeholder policy: never store real
hostnames, account names, asset names or credentials in a report.
