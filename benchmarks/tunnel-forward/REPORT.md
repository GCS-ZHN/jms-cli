# jms tunnel / forward benchmark report

> **This document is the pre-optimization `jms 1.2.2` baseline report.** The
> "revalidate before each operation / revalidate permissions for each new
> connection" descriptions refer to v1.2.2 behavior and were fixed by the later
> data-plane optimization: a healthy link no longer validates per operation or
> per connection, only when the link is established or rebuilt. See
> [REPORT-post-opt.md](REPORT-post-opt.md) for the post-optimization benchmark.
>
> The raw measurement files and logs (`results/`) referenced in this report are
> local benchmark artifacts ignored by git and not committed; the tables and
> conclusions remain in this report. See the README for reproduction.
>
> Real host names, private IPs, SSH usernames, asset accounts and key paths in
> this report are redacted with placeholders such as `<asset>`,
> `<asset-host>`, `<ssh-user>`, `<asset-account>` and `<identity-file>`.

Test time: 2026-12-31 23:35 – 2027-01-01 00:30 (Asia/Shanghai)<br>
Subject: locally installed `jms 1.2.2` (revision `65e7b056f84070c43e793f81e91358b3f93d6b70`, tag `v1.2.2`)<br>
Asset / bastion: JumpServer CE 4.10.18 (KoKo v4.10.18) on `<asset>` (hostname/IP redacted); the asset itself is also `<asset>`

## 1. Summary of conclusions

1. **Steady-state latency of an established connection is almost identical.** 64 B request-response ping-pong aggregated over 240 samples: raw TCP p50 4.1 ms, direct SSH p50 5.2 ms, official KoKo SSH p50 6.1 ms, jms forward p50 6.3 ms. jms adds only about 1.1 ms over direct (p95 about 1.8 ms more); `sshping 0.6.0` gives the same conclusion (echo median 5.71 ms for SSH nested inside the jms forward, 5.52 ms direct forward, 6.14 ms KoKo).
2. **The main perceptible cost of jms forward is "new connection" setup, not the long-lived data plane.** First byte from a new TCP connection to the peer: sequential p50 jms **102.7 ms** vs direct 10.0 ms / official KoKo 6.6 ms / raw 9.6 ms; 8 concurrent **179.7 ms** vs 13–21 ms; 16 concurrent **276.5 ms** vs 19–24 ms. In the source, every new connection repeats a serial asset-search + asset-detail pair of HTTP GETs (live permission revalidation), then the direct-tcpip and helper RPC handshake; this makes "new connection per request/resource" or frequently reconnecting web apps feel noticeably sluggish.
3. **Steady-state throughput: download is on par with direct/raw; the default 1 MiB upload window is conservative and occasionally stalls.** iperf3 single-stream download over 3 rounds: jms median 21.6 MiB/s (21.2–22.0), raw 21.4, direct 21.5, KoKo 19.2. Single-stream upload over 5 rounds: raw median 22.7, KoKo 20.2, jms 18.0, direct 14.2 MiB/s; jms had one iperf3 round with 3 consecutive 1-second bins at 0, and another round where the 10 s test took 11.4 s; direct also had two anomalously slow rounds of 4.4/5.6 MiB/s, so single-stream throughput itself is unstable under Wi-Fi jitter. With 4 concurrent streams all four are at 15–22 MiB/s; there is no jms-specific scaling cliff.
4. **Latency under load is dominated by the network/shared SSH transport, not by jms.** During a 10 s full-speed download, raw probe p50 is 31 ms while direct/KoKo/jms forward are all 88–94 ms (p95 119–130 ms); jms is essentially the same as standard SSH forwarding. During a full-speed upload, the default jms 1 MiB window throttles traffic and the probe p50 is lower (47 ms), but one 3.46 s continuous stall occurred; **official KoKo forwarding also showed a 4.27 s probe stall / 6.96 s throughput gap during another download round**, so multi-second stalls more likely come from the KoKo link or Wi-Fi interference and cannot be attributed solely to the jms helper.
5. **`--stdin-window 4MiB` mitigates upload stalls and improves upload throughput, but increases queuing latency under load.** A 4 MiB owner took 1.169 s to establish (default 1.229 s, no significant difference). With 4 MiB, iperf3 upload was 21.2/19.4 MiB/s (median 20.3, at the same-round raw median 20.7); neither of the 2 10 s full-load upload rounds had zero-throughput bins, and the max gap dropped from the default 3.46 s to 76 ms; however, under upload load the probe p50/p95 rose from the default 47/73 ms to 92/196 ms, indicating that 4 MiB fills the uplink more fully and queues more. Since 4 MiB already reached the raw limit, no larger windows were tested.
6. **DSH Web sluggishness cannot be judged from the jms data plane alone.** If DSH Web uses long-lived connections (WebSocket/SSE/keep-alive), jms adds only about 1–2 ms in steady state and should not feel noticeably slow; if it frequently opens new TCP connections while loading pages/resources, sending requests or reconnecting, the extra ~70–250 ms per connection (more under high concurrency) is enough to cause visible sluggishness. In addition, the current Wi-Fi itself is very jittery (ICMP 3.6–154 ms), and the asset-side 3080 of the old mapping has no listening service, so **this run could not attribute the behavior of the real DSH Web service itself**; the next step should isolate and test DSH first, as described in Section 5.

## 2. Three comparison dimensions and test environment

### 2.1 Path definitions

| Name | Path | Description |
|---|---|---|
| raw | local → `<asset-host>`:5201/5202 | direct TCP, no SSH; network/target upper-bound reference |
| direct | OpenSSH 10.6p1 → asset:22 | `ssh -N -L` standard local forwarding, key authentication, default ciphers, `Compression no`, independent long-lived SSH connection |
| koko | OpenSSH 10.6p1 → KoKo:2222 | official JumpServer SSH gateway; official direct-login username format `<jms-user>@<asset-account>@<asset-address>`, password + TOTP login, `-L` local forwarding; a **no-PTY session channel** is kept open (see 2.2) |
| jms | `jms tunnel` owner → KoKo → asset helper → target | installed `jms 1.2.2`; `jms tunnel up <asset>` (default `--stdin-window 1MiB`) + `jms forward up`; each new connection goes through the helper RPC `tcp` operation |

All forwarding paths reuse **one established SSH transport**, matching normal long-running use; every iperf3/probe connection is a complete new connection from the local side to the target service.

### 2.2 About "official default SSH"

- The KoKo environment of this JumpServer: `ENABLE_LOCAL_PORT_FORWARD=true`, `ENABLE_VSCODE_SUPPORT=true`, `ENABLE_REVERSE_PORT_FORWARD` not set.
- Measured: **plain `ssh -N -L` and `ssh -tt -L` (with PTY) are both rejected by KoKo**: `channel ... open failed: administratively prohibited: port forwarding is disabled`. KoKo v4.10.18 source (`pkg/handler/server_ssh.go`, `pkg/handler/server_ssh_forward.go`) shows: local `direct-tcpip` forwarding is only allowed after the session is marked as a VS Code/tunnel session (`vscodeClients`); a normal no-PTY direct login enters `proxyDirectRequest → proxyTokenInfo` and then establishes that session, while a PTY interactive session does not.
- Therefore the "official KoKo SSH" dimension uses **stock OpenSSH + official direct-login format + no-PTY session** (the equivalent usage of KoKo's VS Code Remote-SSH compatible path), not `ssh -N -L`. Transport, encryption and forwarding are still entirely handled by stock OpenSSH without jms-cli; however, the result represents the forwarding path KoKo supports, not that every `ssh -L` command succeeds.
- Passwords and OTP are passed only via `SSH_ASKPASS` over a Unix socket, avoiding argv/env/disk; the report and results contain no credentials.

### 2.3 Hosts, versions and network

- Local: macOS Darwin 27.3.0 arm64 (Apple Silicon), Wi-Fi; OpenSSH_10.6p1 / LibreSSL 3.3.6; Go 1.27.5 (network interfaces/addresses redacted).
- Remote: Linux 5.15.0-173-generic x86_64, 16 vCPU, about 15.7 GiB memory, Wi-Fi (hostname/interface/address redacted).
- JumpServer: CE 4.10.18; KoKo v4.10.18 (commit `e8234800ffaa46fec7e1e0350ec1a0f6345057da`); asset account `<asset-account>`.
- jms and helper are both `1.2.2`, revision `65e7b056...`, protocol owner=2 / helper RPC=3, `compatible: true`.
- **The network baseline was very unstable**: 30 ICMP pings (0.2 s interval) 30/30 received, min/avg/max/stddev = **3.656 / 54.485 / 154.443 / 43.874 ms**; throughout the test there were multiple ~4 ms low-latency windows and 100+ ms spikes. ICMP 0% loss does not mean TCP is retransmission-free; in the iperf3 download direction the server recorded about 27–100 retransmissions per 10 s (0 for raw). See `results/main/environment.json`.

### 2.4 Tools and method

- **iperf3 3.18**: official source `https://downloads.es.net/pub/iperf/iperf-3.18.tar.gz` (SHA256 verified), built locally for macOS arm64 and on the remote Linux amd64; `-t 10`, `-P 1` or `-P 4`, download direction adds `-R`. Used for throughput and time stability.
- **sshping 0.6.0**: upstream release binary `sshping-aarch64-apple-darwin.tar.xz`, SHA256 verified; `-A false -c 200 -s 2MiB -u 512KiB -o json`. Used for the accepted interactive SSH character echo latency and transfer throughput.
- **Custom benchserver / benchclient** (this directory's `cmd/`, stdlib only): for fine-grained metrics iperf3 does not provide: 64 B ping-pong RTT distribution, 50-burst, new-connection first-byte latency, and probe RTT of an independent connection under 10 s sustained load. Protocol: 8-byte greeting; Echo/Upload/Download frames with 32 KiB data blocks; `results/main/summary.md` gives all percentiles.
- **Fairness controls**:
  - All paths established simultaneously, same machine and target; **strictly serial** throughout, no other network operations during measurement.
  - Each round rotates the order `raw → direct → koko → jms`; upload/download directions alternate which is measured first; avoids fixed-order bias.
  - Main throughput test 3 rounds × 10 s; 2 extra upload rounds (5 upload samples total); download 3 rounds; P=4 separately 1 round; load test 3 rounds × 10 s; idle RTT 240/path; connect test 15 sequential + 8/16 concurrent × 3 rounds each; sshping 3/target.
  - All statistics report raw per-round values or p50/p95/p99; network noise is large, so conclusions rely on repeated rounds and order-of-magnitude differences, without overclaiming significance.

## 3. Source-level background (v1.2.2)

Line numbers are from tag `v1.2.2`:

- **Per-connection reauthorization**: in `internal/tunnel/runtime/forward.go:447-478`, `serveForwardConn` first calls `d.revalidate`, then `ensureLink` and `OpenForward`. `RevalidateAsset` in `internal/jumpserver/assets.go:96-164` performs at least a serial asset-search GET (`search=<asset>`, possibly multiple pages) and an asset-detail GET. This runs independently for every new forward connection, with no short-TTL cache.
- **Per-connection helper setup**: `internal/tunnel/runtime/ssh_opener.go:524-563` creates a new `direct-tcpip` + one-off RPC client for each connection; `internal/tunnel/rpc/server_tcp.go:22-49` has the helper dial the target after receiving HELLO and only then ACK. The official KoKo SSH comparison only needs an OpenSSH channel open + target dial; jms additionally pays 2 HTTP RTTs/queueing, the RPC HELLO/ACK and the helper dial.
- **Upload window**: `internal/tunnel/rpc/frame.go:44-56` has a fixed 32 KiB chunk; the default stdin credit window is 1 MiB (the default of `--stdin-window` in `internal/cli/tunnel.go`, advertised by the helper in ACK); `internal/tunnel/rpc/server_tcp.go:89-120` returns credit only after each block is written. The coarse upper bound under high RTT is `W/RTT`: 1 MiB at 50–100 ms RTT gives about 10–20 MiB/s, close to the jms single-stream upload observed here; 4 MiB raises the window bound far above link capacity.
- **Download**: there is no RPC credit window; it is limited mainly by the SSH channel window, the shared TCP connection and local consumption speed, which is why jms download approaches raw/direct.
- **Head-of-line blocking on the shared link**: all forward connections share the same SSH TCP transport and the owner's helper shell channel; each connection's RPC `FrameWriter`/`io.Pipe` adds another user-space copy and mutex. Standard `ssh -L` also shares SSH/TCP, but jms additionally chains KoKo, helper and RPC frames, so latency increases are also observed under sustained full load.
- These design decisions explain the three groups of observations: **connection setup cost is significantly higher than standard SSH; steady-state small-packet RTT is only about 1–2 ms higher; download throughput is good while upload is affected by window/RTT and may stall under full load**.

## 4. Benchmark results

### 4.1 iperf3 single-stream TCP throughput (10 s)

**Upload (local → asset target, 5 rounds: 3 main + 2 extra)**

| Path | Per-round MiB/s | Median MiB/s | Min–Max | Notes |
|---|---|---:|---:|---|
| raw | 23.9, 23.9, 21.1, 22.7, 19.1 | 22.7 | 19.1–23.9 | stable control group |
| direct | 4.4, 5.6, 18.3, 20.9, 14.2 | 14.2 | 4.4–20.9 | first two rounds anomalously slow; same-round raw normal, not a global network outage |
| koko | 15.2, 24.1, 18.8, 20.2, 20.4 | 20.2 | 15.2–24.1 | official SSH forwarding |
| jms | 12.2, 21.7, 19.4, 18.0, 10.1 | 18.0 | 10.1–21.7 | one round with 3 consecutive 1 s bins=0; one 10 s test took 11.4 s |

**Download (target → local, `iperf3 -R`, 3 rounds)**

| Path | Per-round MiB/s | Median MiB/s | Min–Max |
|---|---|---:|---:|
| raw | 21.4, 21.8, 20.7 | 21.4 | 20.7–21.8 |
| direct | 21.5, 22.6, 18.1 | 21.5 | 18.1–22.6 |
| koko | 19.2, 21.5, 18.5 | 19.2 | 18.5–21.5 |
| jms | 22.0, 21.2, 21.6 | 21.6 | 21.2–22.0 |

Interpretation:
- jms **download is on par with raw/direct and more stable** (zero slow 1s bins); the default 1 MiB window does not constrain download.
- jms **upload median 18.0 MiB/s**, about 21% below same-batch raw and about 11% below official KoKo; but direct had major slow rounds of 4.4/5.6 MiB/s, showing that OpenSSH single-stream upload over this Wi-Fi can also degrade severely (possibly related to its single-stream window/loss recovery), so this cannot be used to claim jms upload is better than direct. Both are affected by the network and single-stream window; jms is especially sensitive to RTT spikes and shows 1–3 s gaps.
- Raw 1 s bins are in `results/main/iperf_r0_jms_upload.json`, `results/extra_upload/iperf_r1_jms_upload.json` and `summary.md`.

### 4.2 iperf3 parallel streams (`-P 4`, 10 s, 1 round)

| Path | Upload MiB/s | Download MiB/s |
|---|---:|---:|
| raw | 19.7 | 21.4 |
| direct | 19.0 | 17.2 |
| koko | 15.1 | 18.0 |
| jms | 17.5 | 21.3 |

With 4 streams, direct single-stream upload recovered to 19.0 MiB/s; jms upload 17.5 and download 21.3 are both near link capacity, with no jms-specific concurrency scaling cliff. This suggests the single-stream upload issue is more about single-stream window/queueing and RTT jitter than a per-owner total throughput cap.

### 4.3 Idle long-connection RTT and burst small packets

**64 B sequential echo (1 in flight; 3 rounds × 80 = 240 samples per path)**

| Path | mean ms | p50 ms | p95 ms | p99 ms | max ms | >150 ms |
|---|---:|---:|---:|---:|---:|---:|
| raw | 5.0 | 4.1 | 8.6 | 15.3 | 18.1 | 0 |
| direct | 6.0 | 5.2 | 9.5 | 13.7 | 20.1 | 0 |
| koko | 7.2 | 6.1 | 12.3 | 19.5 | 30.8 | 0 |
| jms | 7.1 | 6.3 | 11.3 | 21.1 | 28.6 | 0 |

This phase happened to be in a low-RTT Wi-Fi window (80 pings per round at 10 ms intervals took only about 1.4–1.8 s); the absolute values are more optimistic than high-RTT periods, but path comparisons within the same time window are valid. jms is about 2.2 ms p50 above raw and about 1.1 ms p50 above direct; it essentially overlaps official KoKo.

**50-burst × 5 rounds (64 B × 50); 15 bursts per path**

| Path | Median burst total ms (range) | Per-response p50 / p95 / p99 ms |
|---|---:|---:|
| raw | 8.0 (4.5–19.4) | 7.3 / 12.9 / 19.4 |
| direct | 11.4 (8.2–25.1) | 9.5 / 19.9 / 25.1 |
| koko | 8.6 (4.5–19.0) | 8.4 / 19.0 / 19.0 |
| jms | 8.6 (6.0–23.0) | 8.5 / 22.8 / 23.0 |

jms consecutive small-packet bursts show no anomaly; they are the same order as raw/KoKo (direct was slightly slower in this test; sample noise/implementation differences are insufficient for a conclusion).

### 4.4 New-connection setup latency (local connect to peer first byte)

Measurement: from local `connect()` to reading the 8 B greeting sent immediately after the target server accepts; not local TCP handshake time (the jms owner starts revalidate only after accept, so measuring only local connect would badly underestimate). 3 rounds per path.

| Scenario | raw p50 ms | direct p50 ms | koko p50 ms | jms p50 ms | jms p95 / max ms |
|---|---:|---:|---:|---:|---:|
| Sequential 15 connections | 9.6 | 10.0 | 6.6 | **102.7** | 132.3 / 246.0 |
| 8 concurrent × 8 connections | 20.5 | 13.3 | 20.8 | **179.7** | 226.0 / 233.9 |
| 16 concurrent × 16 connections | 19.3 | 24.4 | 19.7 | **276.5** | 350.0 / 365.3 |

- Samples per scenario per path: sequential 45, 8 concurrent 24, 16 concurrent 48; **all 0 errors**. The raw 8-concurrent p95 111 ms is a Wi-Fi batching outlier; other paths/batches are normal.
- In the same phase direct/koko are 6–25 ms, so jms's 100–280 ms cannot be attributed to Wi-Fi.
- jms increases with concurrency (~103 → 180 → 277 ms, mean 108 → 182 → 281 ms), consistent with "2 serial HTTP GETs per new connection + helper RPC connection setup"; see Section 3 for the source audit. Higher concurrency makes JumpServer API, HTTP connection pool and local owner goroutine contention more visible.
- Owner cold start (existing Web auth cache): default 1 MiB took **1.229 s**; 4 MiB took **1.169 s** (including re-login/resolve/revalidate/token/SSH/helper ready, so 1.2 s is already a relatively fast local-cache path).

### 4.5 Independent-connection probe latency under 10 s full load

Method: first establish and warm up an independent echo connection; another connection continuously uploads/downloads for 10 s through the same forwarding path; from 1 s to 9.5 s, sequential 64 B echoes are sent on the probe connection (about every 10 ms). Thus probe and load share the same SSH/owner transport, simulating "a large background transfer while browsing/typing".

| Path | Load direction | probe n | p50 ms | p95 ms | p99 ms | max ms | >200 / >500 / >1000 ms | Load per-round MiB/s | min 250ms bin | max gap ms |
|---|---|---:|---:|---:|---:|---:|---|---:|---:|---:|
| raw | upload | 220 | 112.4 | 156.1 | 209.4 | 238.2 | 3 / 0 / 0 | 24.0, 23.5, 23.3 | 15.4 | 137.5 |
| raw | download | 588 | 31.3 | 58.2 | 74.8 | 92.9 | 0 / 0 / 0 | 21.5, 22.0, 22.0 | 11.9 | 43.6 |
| direct | upload | 233 | 88.7 | 144.5 | 333.4 | 369.1 | 10 / 0 / 0 | 18.6, 18.1, 21.5 | 0.0 | 441.7 |
| direct | download | 253 | 89.7 | 125.4 | 167.6 | 175.7 | 0 / 0 / 0 | 21.3, 21.9, 16.2 | 1.8 | 70.1 |
| koko | upload | 277 | 76.0 | 144.7 | 204.0 | 338.5 | 4 / 0 / 0 | 20.3, 14.3, 22.1 | 0.0 | 294.6 |
| koko | download | 185 | 93.9 | 129.9 | 154.2 | 4272.8 | 1 / 1 / 1 | 19.4, **5.2**, 20.2 | 0.0 | **6956.9** |
| jms | upload | 422 | 47.3 | 73.0 | 100.7 | **3511.8** | 1 / 1 / 1 | 21.5, 16.1, 20.4 | 0.0 | **3460.0** |
| jms | download | 256 | 88.3 | 119.4 | 138.3 | 151.3 | 0 / 0 / 0 | 21.9, 21.2, 21.9 | 14.0 | 89.6 |

Interpretation:
- **Download under full load**: raw probe is still only p50 31 ms (it has the network to itself), while all SSH forwarding paths are 88–94 ms: direct SSH/KoKo are the same. This shows shared SSH transport + network queue adds about 60 ms of load latency, and jms is no worse than standard SSH (jms p95 119.4 is even slightly lower than direct 125.4/KoKo 129.9). jms download had no stalls throughout; min 250 ms bin 14.0 MiB/s.
- **Upload under full load**: raw saturates the Wi-Fi uplink, so its probe p50 reaches 112 ms; direct/KoKo about 76–89 ms; the default jms 1 MiB window caps upload at about 16–21.5 MiB/s, with probe p50 only 47 ms and p95 73 ms, but r1 had a **3.46 s throughput gap** (that run took 12.94 s total, 13 zero bins). The other two jms upload rounds had probe max only 132 ms. See 4.6 for 4 MiB tuning.
- **Multi-second stalls are not unique to jms**: official KoKo download load in r1 had a 4.27 s probe stall and a 6.96 s throughput gap (load only 5.2 MiB/s); jms upload r1 had a 3.46 s gap. Both traverse KoKo; same-batch raw had no gap >140 ms, direct upload max 442 ms (no multi-second gap). This looks more like the KoKo/bastion link or contemporaneous Wi-Fi interference than the jms RPC alone; fully separating them requires capturing KoKo and Wi-Fi state on a stable network.

### 4.6 `--stdin-window 4MiB` tuning

First `jms tunnel down <asset>`, then rebuild the owner with `jms tunnel up <asset> --stdin-window 4MiB` (1.169 s), and re-add the same forward mappings. The comparison test had 2 rounds, so values are directional only:

| Metric (jms) | Default 1 MiB | 4 MiB |
|---|---:|---:|
| iperf3 single-stream upload per round | 12.2, 21.7, 19.4, 18.0, 10.1 (median 18.0; the 12.2 round included 3 zero bins) | **21.2, 19.4** (median 20.3, 0 slow bins) |
| Same-round raw upload reference | main-test median 22.7 | 23.1, 18.3 (median 20.7) |
| 10 s full-load upload, load per-round MiB/s | 21.5, 16.1, 20.4 | 21.5, 18.2 |
| Upload full-load `min 250ms bin` / `max gap` | 0.0 / 3460 ms | 5.6 / 75.7 ms |
| Upload full-load probe p50 / p95 / max | 47.3 / 73.0 / 3511.8 ms | 92.3 / 196.3 / 462.9 ms |
| Upload full-load >200 ms probes | 1 / 422 | 7 / 146 |
| Download load probe p50 / p95 / max | 88.3 / 119.4 / 151.3 ms | 95.8 / 126.7 / 175.2 ms |

Note: the "default" per-round values in the first row follow the 5 rounds in Section 4.1 (12.2, 21.7, 19.4, 18.0, 10.1); the 4 MiB round ran only 2 rounds (21.2, 19.4). Network conditions were not fully comparable between the two groups; the raw reference also shows larger network fluctuation during the 4 MiB test (raw download 14.6/20.2 MiB/s).

Conclusion: 4 MiB is enough for jms upload to reach the raw limit of that round and eliminates the observed multi-second zero throughput (not seen again in 2 rounds); the cost is clearly higher probe p50/p95 under saturated upload (more queueing) and more probes over 200 ms. If the goal is "avoid freezing while uploading large files/logs", 4 MiB deserves further validation on a stable network and a real DSH scenario; if the goal is "keep interactive latency low during upload load", the default 1 MiB active throttling is actually beneficial, but occasional long stalls must be accepted. 8 MiB was not tested: 4 MiB already reached the raw limit, and further increases mainly add queueing and helper memory.

### 4.7 `sshping 0.6.0` interactive SSH benchmark

`sshping` needs direct authentication to the SSH server; for KoKo it can only pass the password via command-line `-p` (which would expose the JumpServer password, rejected), so the official KoKo vs jms comparison runs **another SSH inside the forward to the same asset sshd** (all four targets use the same asset key; the test uses `echo` of 200 characters + 2 MiB upload/download); `native_direct` connects directly to the asset SSH as the native reference. 3 runs per target, all successful.

| Target | echo median (range) ms | echo p95 median (range) ms | Upload median MB/s | Download median MB/s | SSH connect median ms |
|---|---:|---:|---:|---:|---:|
| native_direct | 4.93 (4.83–5.10) | 8.62 (8.26–9.30) | 15.5 | 11.2 | 164.4 |
| direct_forward_nested | 5.52 (5.37–6.05) | 8.52 (8.46–9.63) | 16.0 | 10.8 | 69.0 |
| koko_forward_nested | 6.14 (5.90–6.30) | 9.26 (9.10–9.56) | 17.3 | 13.5 | 69.5 |
| jms_forward_nested | 5.71 (5.59–5.93) | 9.46 (8.88–11.29) | 14.9 | 14.2 | **146.1** |

- Interactive echo latency: jms 5.71 ms is in the same range as direct 5.52 and koko 6.14; no "jms extra stutter".
- Transfer speed: jms upload 14.9 MB/s is slightly below direct 16.0/koko 17.3; download 14.2 MB/s is the highest of the four (2 MiB small file, difference within noise).
- SSH connect (inner new SSH handshake): jms 146 ms is about twice direct/koko 69–70 ms; the extra ~76 ms is consistent with new-connection revalidation cost.
- Note: nested mode includes two SSH layers; absolute connect values do not represent native direct SSH; comparisons should only be made within the same nested method.

## 5. Recommendations for attributing DSH Web sluggishness

**What can be confirmed:**

- The jms steady-state data plane (established forwarded connections) has no obvious extra latency or download throughput loss: idle RTT is only ~1 ms above direct, download throughput matches raw, and `sshping` interactive echo is consistent.
- jms **new connections** are about 70–250 ms slower than standard SSH (depending on concurrency); this is the direct result of two revalidate HTTP GETs per connection in the source, enough to explain the "little hitch" on Web page initial loads, refreshes, concurrent resource requests or WebSocket reconnects.
- Multi-second stalls also occur on the official KoKo path, and Wi-Fi itself has 3.6–154 ms jitter; therefore "feels slow" is likely a mix of network, KoKo link, DSH itself and jms connection setup cost, and cannot be attributed to a jms forward data-plane problem from subjective experience alone.

**What could not be confirmed:**

- The real DSH Web service itself: at test start the old tunnel mapping `127.0.0.1:3080 → 127.0.0.1:3080` was degraded/link down, and `curl http://127.0.0.1:3080/` from the asset returned connection refused (no 3080 listener on the asset); that mapping was stale and was removed. Therefore DSH page/backend processing time was not measured.
- DSH connection usage patterns: number of WebSocket/SSE connections, keep-alive, reconnect frequency, whether large blocks are transferred in message streams — none were observed.

**Shortest next steps:**

1. **Test DSH separately first**: access DSH on `<asset>` itself with `curl`/a browser, compared with fresh `ssh -L` direct forwarding and jms forward; in browser DevTools check whether DSH reuses one HTTP/WS connection or opens a new TCP per request/poll. If connections are long-lived and local is fast, the sluggishness is more likely from Wi-Fi/KoKo jitter or DSH message handling.
2. If DSH images/scripts/APIs open a new connection each time: prioritize enabling connection reuse on the DSH/client side (keep-alive/HTTP2, fewer reconnects); also evaluate whether jms forward can reduce per-connection revalidate cost without sacrificing live permission checks (e.g. shared/batched asset validation, larger idle HTTP connection pools, merging concurrent validation on the owner side — requires separate security review).
3. If sluggishness happens while transferring large logs/files/streamed output: compare `--stdin-window 4MiB` against the default 1 MiB and observe RTT and whether 3 s-class stalls recur in a real DSH scenario; note that 4 MiB increases upload-load queueing latency.
4. Investigate `<asset>` Wi-Fi: its ICMP RTT is often 40–150 ms, with long TCP retransmissions; switch to wired if possible, or check wireless power saving/signal strength. Comparing raw/direct/KoKo/jms at the same moment quickly shows whether it is a network event.

## 6. Limitations and anomaly log

- **Very high network noise**: single-round throughput and RTT varied noticeably during the test; direct single-stream upload had 2 of 5 rounds at 4.4/5.6 MiB/s, showing even raw/standard SSH cannot provide a fully stable comparison baseline. Conclusions rely on large-sample quantiles, repeated rounds and rotated order; no statistical significance tests were performed.
- **2 extra iperf3 single-stream upload rounds aborted at r2**: the KoKo helper disconnected due to `Read from remote host: Operation timed out / Broken pipe`, and the raw 5202 probe timed out at the same time; the runner stopped safely. 5 upload / 3 download rounds already existed, so the remaining 3 rounds were not run.
- **The first 4 MiB load round aborted because of a jms first-byte timeout**: 2 rounds were then rerun separately successfully; results are in `results/window4m_load`. This was Wi-Fi/link jitter, not runner misjudgment (raw/jms iperf in the same phase already succeeded).
- **Pre-existing test state**: at start there was a stale 1.2.2 owner (pid 52750, state=degraded, link=down, mapping 3080→3080) with no service on the target; it was stopped and replaced with a clean owner, and all were stopped after the test. The old degraded mapping was not functional, so cleanup did not lose usable functionality.
- **Official KoKo representativeness**: to use KoKo local forwarding legitimately, the official dimension must use a no-PTY session; plain `ssh -L` / PTY sessions are rejected by KoKo itself. The result represents KoKo's supported VS Code-style forwarding path and cannot be generalized to "this bastion supports arbitrary standard ssh -L".
- **Nested sshping**: KoKo/jms sshping nests SSH inside an established forward, so it has one more SSH layer than `native_direct`; use it to compare additive differences among the three forwarding paths, not absolute values against native_direct.
- **No real DSH service validation**: see Section 5. This round only measured the forwarding implementation and the network/bastion path.

## 7. Artifacts, reproduction and cleanup

- Report: this file.
- Raw results and summaries: `results/main/` (main benchmark, 3 rounds throughput/parallel/idle/connect/load; `summary.md`, `summary.json`, `index.jsonl`, per-measurement JSON), `results/extra_upload/` (2 extra upload rounds), `results/window4m/` (4 MiB throughput), `results/window4m_load/` (4 MiB load), `results/sshping/` (3/target + `summary.json`).
- Environment metadata: `results/main/environment.json` (versions, topology, ICMP baseline).
- Scripts and source: `cmd/benchserver`, `cmd/benchclient`, `internal/benchproto`, `scripts/run_suite.py`, `scripts/analyze.py`, `scripts/run_sshping.py`; usage in `README.md`.
- Reproduction tools (iperf3 3.18, sshping 0.6.0, Go builds) were placed in temporary `.work/` and deleted after verification; prepare them again per `README.md`.
- Credentials: results and reports contain no JumpServer/SSH passwords, OTP, Bearer/cookie/token; the `cookie` field in raw iperf3 JSON is only the iperf3 test protocol session identifier, not an authentication credential. Official KoKo tests passed password and TOTP via in-memory/Unix-socket askpass.
- Cleanup: stopped and verified no residual jms owner/forward, direct and KoKo OpenSSH forwarding; remote benchserver/iperf3 stopped, remote temporary directory `<asset-home>/.cache/jms-perf.HsqDsE` deleted; local `.work` and fetch/build temporary files cleaned. The previously failed 3080 mapping was not restored.

Reproduction outline:

1. Follow `README.md` to build `benchserver`/`benchclient`, compile iperf3, obtain sshping;
2. Start temporary `benchserver` (5202) and `iperf3 -s` (5201) on the asset, running only during the test;
3. Establish the four local paths (raw/direct/koko/jms) per Section 2, recording local ports 222xx/232xx/242xx;
4. Run `scripts/run_suite.py`, `scripts/run_sshping.py`, `scripts/analyze.py` sequentially;
5. Stop all listeners and delete temporary directories when done.
