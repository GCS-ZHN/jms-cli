# jms tunnel / forward 性能基准报告

> **本文件是优化前 `jms 1.2.2` 基线报告。** 文中“每次操作前 revalidate / 每次新连接
> 重新校验权限”描述的是 v1.2.2 行为，已在后续数据面优化中修复：健康链路不再逐操作/
> 逐连接校验，只有链路建立/重建时校验。优化后基准见
> [REPORT-post-opt.md](REPORT-post-opt.md)。
>
> 本报告中的原始测量文件/日志（`results/`）是本地基准过程产物，已被 gitignore，
> 不随仓库提交；下文表格与结论保留在报告中，复现方式见 README。
>
> 报告中真实主机名、私有 IP、SSH 用户名、资产账号与密钥路径已脱敏，统一用
> `<asset>`、`<asset-host>`、`<ssh-user>`、`<asset-account>`、`<identity-file>` 等占位符表示。

测试时间：2026-12-31 23:35 – 2027-01-01 00:30（Asia/Shanghai）<br>
被测对象：本机安装的 `jms 1.2.2`（revision `65e7b056f84070c43e793f81e91358b3f93d6b70`，tag `v1.2.2`）<br>
资产/堡垒机：`<asset>`（主机名/IP 已脱敏）上的 JumpServer CE 4.10.18（KoKo v4.10.18），资产本身也是 `<asset>`

## 1. 结论摘要

1. **已建立连接的稳态延迟几乎一样。** 64 B 请求-响应 ping-pong 聚合 240 次：raw TCP p50 4.1 ms、直连 SSH p50 5.2 ms、官方 KoKo SSH p50 6.1 ms、jms forward p50 6.3 ms。jms 相对直连只多约 1.1 ms（p95 多约 1.8 ms）；`sshping 0.6.0` 也给出相同结论（jms 转发内嵌 SSH 的 echo 中位数 5.71 ms，直连转发 5.52 ms、KoKo 6.14 ms）。
2. **jms forward 的主要可感知代价在“新建连接”，而不是长连接数据面。** 新 TCP 连接到对端首字节：顺序连接 p50 为 jms **102.7 ms** vs 直连 10.0 ms / 官方 KoKo 6.6 ms / raw 9.6 ms；8 并发为 **179.7 ms** vs 13–21 ms；16 并发为 **276.5 ms** vs 19–24 ms。源码上每个新连接都要重新做一次资产搜索 + 详情两次串行 HTTP GET（实时权限 revalidation），再做 direct-tcpip 与 helper RPC 握手；这会让“每个请求/资源新建连接”或频繁重连的 Web 应用明显感到卡顿。
3. **稳态吞吐：下行与直连/raw 同级；默认 1 MiB 上行窗口偏保守，偶发停顿。** iperf3 单流下载 3 轮：jms 中位数 21.6 MiB/s（21.2–22.0），raw 21.4、直连 21.5、KoKo 19.2。单流上传 5 轮：raw 中位数 22.7、KoKo 20.2、jms 18.0、直连 14.2 MiB/s；jms 有一轮 iperf3 出现连续 3 个 1 秒 bin 为 0，另一轮 10 s 测试实际耗时 11.4 s；直连也有两轮仅 4.4/5.6 MiB/s 的异常慢轮，Wi‑Fi 抖动下单流吞吐本身不稳定。4 并发流时四者都在 15–22 MiB/s，没有 jms 独有的扩展性悬崖。
4. **负载下延迟由网络/共享 SSH 传输主导，不是 jms 独有。** 10 s 满速下载期间，raw 的探针 p50 为 31 ms，而直连/ KoKo / jms 转发均为 88–94 ms（p95 119–130 ms）；jms 与标准 SSH 转发基本一致。满速上传期间，jms 默认 1 MiB 窗口限制流量，probe p50 反而较低（47 ms），但出现一次 3.46 s 连续停顿；**官方 KoKo 转发在另一轮下载中也出现 4.27 s probe 停顿 / 6.96 s 无吞吐间隙**，因此多秒级停顿更可能来自 KoKo 链路或 Wi‑Fi 干扰，不能单独归因于 jms helper。
5. **`--stdin-window 4MiB` 可缓解上行停顿并提升上行吞吐，但增加满载时排队延迟。** 4 MiB owner 建立耗时 1.169 s（默认 1.229 s，无明显差异）。4 MiB 下 iperf3 上行 21.2/19.4 MiB/s（中位 20.3，已达同轮 raw 中位 20.7）；2 轮 10 s 满载上传均无零吞吐 bin，最大间隙从默认 3.46 s 降到 76 ms；但 upload 负载下 probe p50/p95 从默认的 47/73 ms 升到 92/196 ms，说明 4 MiB 更充分占满上行、排队更明显。由于 4 MiB 已到 raw 上限，没有继续测更大窗口。
6. **DSH Web 卡顿不能只凭 jms 数据面判断。** 如果 DSH Web 使用长连接（WebSocket/SSE/keep-alive），jms 稳态只额外增加约 1–2 ms，不应有明显“延迟感”；如果它在加载页面/资源、发送请求或重连时频繁新建 TCP 连接，jms 每连接多出的约 70–250 ms（高并发时更多）足以造成可见卡顿。此外当前 Wi‑Fi 本身抖动很大（ICMP 3.6–154 ms），且旧映射的资产端 3080 没有服务在监听，**本次无法对真实 DSH Web 服务本身做归因**；下一步应按第 5 节先隔离测试 DSH。

## 2. 三个对比维度与测试环境

### 2.1 路径定义

| 名称 | 路径 | 说明 |
|---|---|---|
| raw | 本机 → `<asset-host>`:5201/5202 | 直接 TCP，无 SSH，网络/目标上界对照 |
| direct | OpenSSH 10.6p1 → asset:22 | `ssh -N -L` 标准本地转发，密钥认证，默认加密算法，`Compression no`，独立持久 SSH 连接 |
| koko | OpenSSH 10.6p1 → KoKo:2222 | 官方 JumpServer SSH 网关；使用官方直接登录用户名格式 `<jms-user>@<asset-account>@<asset-address>`，密码 + TOTP 登录，`-L` 本地转发；**无 PTY 的会话通道**保持打开（见 2.2） |
| jms | `jms tunnel` owner → KoKo → asset helper → 目标 | 安装版 `jms 1.2.2`；`jms tunnel up <asset>`（默认 `--stdin-window 1MiB`）+ `jms forward up`；每个新连接经 helper RPC `tcp` 操作 |

所有转发路径都复用**一条已建立的 SSH 传输**，和正常长期使用方式一致；每次 iperf3/探针连接都是从本地端到目标服务的完整新连接。

### 2.2 关于“官方默认 SSH”

- 该 JumpServer 的 KoKo 环境：`ENABLE_LOCAL_PORT_FORWARD=true`、`ENABLE_VSCODE_SUPPORT=true`，未设置 `ENABLE_REVERSE_PORT_FORWARD`。
- 实测 **普通 `ssh -N -L` 和带 PTY 的 `ssh -tt -L` 都会被 KoKo 拒绝**：`channel ... open failed: administratively prohibited: port forwarding is disabled`。KoKo v4.10.18 源码（`pkg/handler/server_ssh.go`、`pkg/handler/server_ssh_forward.go`）显示：本地 `direct-tcpip` 转发只有在会话被标记为 VS Code/隧道会话（`vscodeClients`）后才允许；普通无 PTY 直接登录进入 `proxyDirectRequest → proxyTokenInfo` 后会建立该会话，而 PTY 交互会话不会。
- 因此“官方 KoKo SSH”维度使用**标准 OpenSSH + 官方直接登录格式 + 无 PTY 会话**（这也是 KoKo VS Code Remote-SSH 兼容路径的等价用法），而不是 `ssh -N -L`。这仍然完全由 stock OpenSSH 完成传输、加密和转发，没有使用 jms-cli；但结果代表的是该 KoKo 支持的转发路径，而不是每个 `ssh -L` 命令都能成功。
- 密码与 OTP 仅通过 `SSH_ASKPASS` 经 Unix socket 传递，避免出现在 argv/env/磁盘；报告和结果不含任何凭据。

### 2.3 主机、版本与网络

- 本机：macOS Darwin 27.3.0 arm64（Apple Silicon），Wi‑Fi；OpenSSH_10.6p1 / LibreSSL 3.3.6；Go 1.27.5（网络接口/地址已脱敏）。
- 远端：Linux 5.15.0-173-generic x86_64，16 vCPU，约 15.7 GiB 内存，Wi‑Fi（主机名/接口/地址已脱敏）。
- JumpServer：CE 4.10.18；KoKo v4.10.18（commit `e8234800ffaa46fec7e1e0350ec1a0f6345057da`）；资产账号 `<asset-account>`。
- jms 与 helper 均为 `1.2.2`、revision `65e7b056...`、协议 owner=2 / helper RPC=3，`compatible: true`。
- **网络基线非常不稳**：30 次 ICMP（间隔 0.2 s）30/30 收到，min/avg/max/stddev = **3.656 / 54.485 / 154.443 / 43.874 ms**；整个测试期间多次出现 ~4 ms 的低延迟窗口和 100+ ms 的尖峰。ICMP 0% loss 不代表 TCP 无重传；iperf3 下载方向 server 侧记录到每 10 s 约 27–100 次重传（raw 为 0）。详见 `results/main/environment.json`。

### 2.4 工具与方法

- **iperf3 3.18**：官方源码 `https://downloads.es.net/pub/iperf/iperf-3.18.tar.gz`（SHA256 校验通过），本地 macOS arm64 与远端 Linux amd64 各自编译；`-t 10`、`-P 1` 或 `-P 4`、下载方向加 `-R`。用于吞吐与时间稳定性。
- **sshping 0.6.0**：上游发布二进制 `sshping-aarch64-apple-darwin.tar.xz`，SHA256 校验通过；`-A false -c 200 -s 2MiB -u 512KiB -o json`。用于公认的交互式 SSH 字符回显延迟与传输吞吐。
- **自研 benchserver / benchclient**（本目录 `cmd/`，仅 stdlib）：用于 iperf3 不提供的细粒度指标：64 B ping-pong RTT 分布、50 连发突发、新连接首字节延迟、10 s 持续负载下独立连接的 probe RTT。协议：8 字节 greeting；Echo/Upload/Download 帧，32 KiB 数据块；`results/main/summary.md` 给出全部百分位。
- **公平性控制**：
  - 所有路径同时建立、同机同目标；全程**严格串行**，测量期间不并发其他网络操作。
  - 每轮按 `raw → direct → koko → jms` 循环轮换顺序；上传/下载方向交替先测；避免固定顺序偏差。
  - 吞吐主测试 3 轮 × 10 s；额外补测 2 轮上行（共 5 轮上行样本）；下行 3 轮；P=4 单独 1 轮；负载测试 3 轮 × 10 s；空闲 RTT 240 次/路径；建连测试 15 顺序 + 8/16 并发各 3 轮；sshping 3 次/目标。
  - 所有统计给原始轮次值或 p50/p95/p99；网络噪声大，结论以重复轮次和量级差为准，不做显著性过度声明。

## 3. 源码级背景（v1.2.2）

以下行号来自 tag `v1.2.2`：

- **每连接重新鉴权**：`internal/tunnel/runtime/forward.go:447-478` 中 `serveForwardConn` 先调用 `d.revalidate`，再 `ensureLink`、`OpenForward`。`internal/jumpserver/assets.go:96-164` 的 `RevalidateAsset` 至少串行做资产搜索 GET（`search=<asset>`，可能多页）和资产详情 GET。每个新 forward 连接都独立执行，未做 short-TTL 缓存。
- **每连接 helper 建连**：`internal/tunnel/runtime/ssh_opener.go:524-563` 对每条连接新建 `direct-tcpip` + 一次性 RPC client；`internal/tunnel/rpc/server_tcp.go:22-49` helper 收到 HELLO 后先 dial 目标，成功后才回 ACK。官方 KoKo SSH 对照只有 OpenSSH channel open + 目标 dial；jms 要多付 2 次 HTTP RTT/排队、RPC HELLO/ACK 以及 helper dial。
- **上行窗口**：`internal/tunnel/rpc/frame.go:44-56` 固定 32 KiB chunk；默认 stdin 信用窗口 1 MiB（`internal/cli/tunnel.go` 的 `--stdin-window` 默认，helper 在 ACK 中通告）；`internal/tunnel/rpc/server_tcp.go:89-120` 每写完一块才归还信用。高 RTT 下粗略上界 `W/RTT`，1 MiB 在 50–100 ms RTT 时约 10–20 MiB/s，正好接近本次 jms 单流上行观测；4 MiB 可把窗口上界抬高到远超链路容量。
- **下行**：没有 RPC 信用窗口，主要受 SSH channel window、共享 TCP 连接与本地消费速度限制；因此 jms 下行能接近 raw/直连。
- **共享链接的队头阻塞**：所有 forward 连接复用同一条 SSH TCP transport 和 owner 的 helper shell 通道，每连接的 RPC `FrameWriter`/`io.Pipe` 还在用户态多一层拷贝和互斥。标准 `ssh -L` 也共享 SSH/TCP，但 jms 额外串联了 KoKo、helper 和 RPC 帧，故长时间满载时也观察到延迟抬升。
- 这些设计解释了三组现象：**建连成本显著高于标准 SSH；稳态小包 RTT 只多约 1–2 ms；下行吞吐好而上行受窗口/RTT 影响、满载下可能停顿**。

## 4. 基准结果

### 4.1 iperf3 单流 TCP 吞吐（10 s）

**上行（本机 → 资产目标，5 轮：3 轮主测试 + 2 轮补测）**

| 路径 | 各轮 MiB/s | 中位 MiB/s | 最小–最大 | 备注 |
|---|---|---:|---:|---|
| raw | 23.9, 23.9, 21.1, 22.7, 19.1 | 22.7 | 19.1–23.9 | 稳定控制组 |
| direct | 4.4, 5.6, 18.3, 20.9, 14.2 | 14.2 | 4.4–20.9 | 前两轮异常慢；同轮 raw 正常，非全局断网 |
| koko | 15.2, 24.1, 18.8, 20.2, 20.4 | 20.2 | 15.2–24.1 | 官方 SSH 转发 |
| jms | 12.2, 21.7, 19.4, 18.0, 10.1 | 18.0 | 10.1–21.7 | 一轮连续 3 个 1 s bin=0；一轮 10 s 测试耗时 11.4 s |

**下行（目标 → 本机，`iperf3 -R`，3 轮）**

| 路径 | 各轮 MiB/s | 中位 MiB/s | 最小–最大 |
|---|---|---:|---:|
| raw | 21.4, 21.8, 20.7 | 21.4 | 20.7–21.8 |
| direct | 21.5, 22.6, 18.1 | 21.5 | 18.1–22.6 |
| koko | 19.2, 21.5, 18.5 | 19.2 | 18.5–21.5 |
| jms | 22.0, 21.2, 21.6 | 21.6 | 21.2–22.0 |

解读：
- jms **下行与 raw/直连同级且更稳定**（零 slow 1s bin）；默认 1 MiB 窗口不约束下行。
- jms **上行中位 18.0 MiB/s**，比同批 raw 低约 21%、比官方 KoKo 低约 11%；但直连出现 4.4/5.6 MiB/s 的重大慢轮，说明该 Wi‑Fi 上 OpenSSH 单流上行也可能严重退化（可能与其单流窗口/丢包恢复有关），不能据此宣称 jms 上行优于直连。两者都受网络和单流窗口影响；jms 尤其对 RTT 尖峰敏感，会出现 1–3 s 级空窗。
- 原始 1 s bin 见 `results/main/iperf_r0_jms_upload.json`、`results/extra_upload/iperf_r1_jms_upload.json` 和 `summary.md`。

### 4.2 iperf3 并行流（`-P 4`，10 s，1 轮）

| 路径 | 上行 MiB/s | 下行 MiB/s |
|---|---:|---:|
| raw | 19.7 | 21.4 |
| direct | 19.0 | 17.2 |
| koko | 15.1 | 18.0 |
| jms | 17.5 | 21.3 |

4 条流下直连单流上行恢复至 19.0 MiB/s；jms 上行 17.5、下行 21.3，均在链路容量附近，没有出现 jms 独有的并发扩展悬崖。说明单流上行的问题更像单流窗口/排队与 RTT 抖动，而不是每 owner 总吞吐上限。

### 4.3 空闲长连接 RTT 与突发小包

**64 B 顺序 echo（1 个在途；每路径 3 轮 × 80 = 240 样本）**

| 路径 | mean ms | p50 ms | p95 ms | p99 ms | max ms | >150 ms |
|---|---:|---:|---:|---:|---:|---:|
| raw | 5.0 | 4.1 | 8.6 | 15.3 | 18.1 | 0 |
| direct | 6.0 | 5.2 | 9.5 | 13.7 | 20.1 | 0 |
| koko | 7.2 | 6.1 | 12.3 | 19.5 | 30.8 | 0 |
| jms | 7.1 | 6.3 | 11.3 | 21.1 | 28.6 | 0 |

该阶段恰好处于 Wi‑Fi 低 RTT 窗口（每轮 80 次含 10 ms 间隔仅耗时约 1.4–1.8 s）；绝对值比高 RTT 时段乐观，但同一时间窗口内的路径比较有效。jms 相对 raw 多约 2.2 ms p50，相对直连多约 1.1 ms p50；与官方 KoKo 基本重合。

**50 连发 × 5 轮（64 B × 50）；每路径 15 个 burst**

| 路径 | Burst 总耗时中位（范围）ms | 单响应 p50 / p95 / p99 ms |
|---|---:|---:|
| raw | 8.0 (4.5–19.4) | 7.3 / 12.9 / 19.4 |
| direct | 11.4 (8.2–25.1) | 9.5 / 19.9 / 25.1 |
| koko | 8.6 (4.5–19.0) | 8.4 / 19.0 / 19.0 |
| jms | 8.6 (6.0–23.0) | 8.5 / 22.8 / 23.0 |

jms 连续小包突发没有异常；与 raw/KoKo 同量级（直连在该测试中略慢，样本噪声/实现差异不足以做结论）。

### 4.4 新连接建立延迟（本地连接到对端首字节）

测量方式：本地 `connect()` 发起到读完目标服务器 accept 后立即发送的 8 B greeting；不是本地 TCP 握手时间（jms owner 会在 accept 后才开始 revalidate，若只测本地 connect 会严重低估）。每路径 3 轮。

| 场景 | raw p50 ms | direct p50 ms | koko p50 ms | jms p50 ms | jms p95 / max ms |
|---|---:|---:|---:|---:|---:|
| 顺序 15 连接 | 9.6 | 10.0 | 6.6 | **102.7** | 132.3 / 246.0 |
| 8 并发各 8 连接 | 20.5 | 13.3 | 20.8 | **179.7** | 226.0 / 233.9 |
| 16 并发各 16 连接 | 19.3 | 24.4 | 19.7 | **276.5** | 350.0 / 365.3 |

- 每场景每路径样本：顺序 45，8 并发 24，16 并发 48；**全部 0 错误**。raw 8 并发 p95 111 ms 是一次 Wi‑Fi 批处理离群值，其余路径/批次正常。
- 同阶段 direct/koko 为 6–25 ms，因此 jms 的 100–280 ms 不能归因于 Wi‑Fi。
- jms 随并发上升（约 103 → 180 → 277 ms，mean 108 → 182 → 281 ms）与“每个新连接独立执行 2 次串行 HTTP GET + helper RPC 建连”一致；源码审计见第 3 节。并发越高，JumpServer API、HTTP 连接池和本地 owner goroutine 竞争越明显。
- owner 冷启动（已有 Web auth cache）：默认 1 MiB 用时 **1.229 s**；4 MiB 用时 **1.169 s**（含重新登录/解析/revalidate/token/SSH/helper ready，所以 1.2 s 已是较快的本地缓存路径）。

### 4.5 10 s 满载下的独立连接 probe 延迟

做法：先建立并预热一条独立的 echo 连接；另一条连接通过同一转发路径持续上传/下载 10 s；从第 1 s 到第 9.5 s 在 probe 连接上顺序发 64 B echo（约每 10 ms 一次）。因此 probe 与 load 共享同一条 SSH/owner 传输，模拟“浏览/输入时后台还有大传输”。

| 路径 | Load 方向 | probe n | p50 ms | p95 ms | p99 ms | max ms | >200 / >500 / >1000 ms | load 各轮 MiB/s | min 250ms bin | max gap ms |
|---|---|---:|---:|---:|---:|---:|---|---:|---:|---:|
| raw | upload | 220 | 112.4 | 156.1 | 209.4 | 238.2 | 3 / 0 / 0 | 24.0, 23.5, 23.3 | 15.4 | 137.5 |
| raw | download | 588 | 31.3 | 58.2 | 74.8 | 92.9 | 0 / 0 / 0 | 21.5, 22.0, 22.0 | 11.9 | 43.6 |
| direct | upload | 233 | 88.7 | 144.5 | 333.4 | 369.1 | 10 / 0 / 0 | 18.6, 18.1, 21.5 | 0.0 | 441.7 |
| direct | download | 253 | 89.7 | 125.4 | 167.6 | 175.7 | 0 / 0 / 0 | 21.3, 21.9, 16.2 | 1.8 | 70.1 |
| koko | upload | 277 | 76.0 | 144.7 | 204.0 | 338.5 | 4 / 0 / 0 | 20.3, 14.3, 22.1 | 0.0 | 294.6 |
| koko | download | 185 | 93.9 | 129.9 | 154.2 | 4272.8 | 1 / 1 / 1 | 19.4, **5.2**, 20.2 | 0.0 | **6956.9** |
| jms | upload | 422 | 47.3 | 73.0 | 100.7 | **3511.8** | 1 / 1 / 1 | 21.5, 16.1, 20.4 | 0.0 | **3460.0** |
| jms | download | 256 | 88.3 | 119.4 | 138.3 | 151.3 | 0 / 0 / 0 | 21.9, 21.2, 21.9 | 14.0 | 89.6 |

解读：
- **下载满载时**，raw 的 probe 仍只有 p50 31 ms（单独占用网络），而所有 SSH 转发路径都在 88–94 ms：直连 SSH/ KoKo 也一样。说明共享 SSH 传输 + 网络队列会带来约 60 ms 的负载延迟，jms 没有比标准 SSH 更差（jms p95 119.4 甚至略低于直连 125.4/KoKo 129.9）。jms 下载全程零停顿，min 250 ms bin 14.0 MiB/s。
- **上传满载时**，raw 因占满 Wi‑Fi 上行，probe p50 达 112 ms；直连/KoKo 约 76–89 ms；jms 默认 1 MiB 窗口把上行压到约 16–21.5 MiB/s，probe p50 只有 47 ms、p95 73 ms，但 r1 出现 **3.46 s 无吞吐间隙**（该 run 总耗时 12.94 s，13 个零 bin）。其余两轮 jms 上传 probe max 仅 132 ms。4 MiB 调优结果见 4.6。
- **多秒级停顿并非 jms 独有**：官方 KoKo 的下载满载在 r1 出现 4.27 s probe 停顿、6.96 s 无吞吐间隙（load 仅 5.2 MiB/s）；jms 上传 r1 出现 3.46 s 间隙。两者都经过 KoKo；同批 raw 没有 >140 ms gap，直连 upload 最大 442 ms（无多秒级）。这更像 KoKo/堡垒机链路或当时 Wi‑Fi 干扰，而非 jms RPC 单独造成；要完全区分需在稳定网络下抓 KoKo 与 Wi‑Fi 状态。

### 4.6 `--stdin-window 4MiB` 调优

先 `jms tunnel down <asset>`，再以 `jms tunnel up <asset> --stdin-window 4MiB` 重建 owner（1.169 s），重新添加相同 forward 映射。对比测试 2 轮，故数值仅作方向性验证：

| 指标（jms） | 默认 1 MiB | 4 MiB |
|---|---:|---:|
| iperf3 单流上行各轮 | 12.2, 21.7, 19.4, 18.0, 10.1（中位 18.0；12.2 那轮含 3 个零 bin） | **21.2, 19.4**（中位 20.3，0 slow bin） |
| 同轮 raw 上行对照 | 主测试中位 22.7 | 23.1, 18.3（中位 20.7） |
| 10 s 满载上传，load 各轮 MiB/s | 21.5, 16.1, 20.4 | 21.5, 18.2 |
| 上传满载 `min 250ms bin` / `max gap` | 0.0 / 3460 ms | 5.6 / 75.7 ms |
| 上传满载 probe p50 / p95 / max | 47.3 / 73.0 / 3511.8 ms | 92.3 / 196.3 / 462.9 ms |
| 上传满载 >200 ms probes | 1 / 422 | 7 / 146 |
| 下载负载 probe p50 / p95 / max | 88.3 / 119.4 / 151.3 ms | 95.8 / 126.7 / 175.2 ms |

注：上图第一行的“默认”各轮以上文第 4.1 节 5 轮为准（12.2, 21.7, 19.4, 18.0, 10.1）；本轮 4 MiB 只跑 2 轮（21.2, 19.4）。两组的网络状态并非完全可比，raw 对照也显示 4 MiB 测试期间网络波动更大（raw 下行 14.6/20.2 MiB/s）。

结论：4 MiB 已足以让 jms 上行达到当轮 raw 上限，并消除观察到的多秒级零吞吐（2 轮中未再出现）；代价是上行充分饱和时 probe p50/p95 明显升高（排队增加），且超过 200 ms 的 probe 增多。若目标是“上传大文件/日志时避免卡死”，4 MiB 值得进一步在稳定网络和真实 DSH 场景验证；若目标是“上传满载时保持交互低延迟”，默认 1 MiB 的主动限速反而有利，但需接受偶发长停顿风险。没有测 8 MiB：4 MiB 已达 raw 上限，继续增大主要增加排队与 helper 内存。

### 4.7 `sshping 0.6.0` 交互式 SSH 基准

`sshping` 需要直接认证到 SSH 服务端；对 KoKo 场景它只能通过命令行 `-p` 传密码（会暴露 JumpServer 密码，已拒绝），因此官方 KoKo 与 jms 比较采用**转发内再跑一次 SSH 到同一资产 sshd**（四种目标均使用同一把资产密钥，测试 `echo` 200 字符 + 2 MiB 上传/下载）；`native_direct` 直接连资产 SSH 作为原生参考。每目标 3 次，全部成功。

| 目标 | echo 中位中位（范围）ms | echo p95 中位（范围）ms | 上传中位 MB/s | 下载中位 MB/s | SSH connect 中位 ms |
|---|---:|---:|---:|---:|---:|
| native_direct | 4.93 (4.83–5.10) | 8.62 (8.26–9.30) | 15.5 | 11.2 | 164.4 |
| direct_forward_nested | 5.52 (5.37–6.05) | 8.52 (8.46–9.63) | 16.0 | 10.8 | 69.0 |
| koko_forward_nested | 6.14 (5.90–6.30) | 9.26 (9.10–9.56) | 17.3 | 13.5 | 69.5 |
| jms_forward_nested | 5.71 (5.59–5.93) | 9.46 (8.88–11.29) | 14.9 | 14.2 | **146.1** |

- 交互回显延迟：jms 5.71 ms 与 direct 5.52、koko 6.14 同量级；无“jms 额外卡顿”。
- 传输速度：jms 上传 14.9 MB/s 略低于 direct 16.0/koko 17.3；下载 14.2 MB/s 为四者最高（2 MiB 小文件，差异在噪声范围内）。
- SSH connect（内层新建 SSH 握手）：jms 146 ms 约为 direct/koko 69–70 ms 的两倍，多出的约 76 ms 与新建连接 revalidation 成本吻合。
- 说明：nested 模式含两层 SSH，connect 绝对值不代表原生 SSH 直连；比较只应在同一 nested 方法内部进行。

## 5. 对 DSH Web 卡顿的归因建议

**能确认的：**

- jms 稳态数据面（已建立的转发连接）没有明显额外延迟或下载吞吐损失：空闲 RTT 只比直连多约 1 ms，下载吞吐与 raw 持平，`sshping` 交互 echo 也一致。
- jms **新建连接**比标准 SSH 慢约 70–250 ms（取决于并发）；这是源码中每连接 revalidate 两次 HTTP GET 的直接结果，足以解释 Web 页面初次加载、刷新、资源并发请求或 WebSocket 重连时的“卡一下”。
- 多秒级停顿在官方 KoKo 路径同样出现，且 Wi‑Fi 本身有 3.6–154 ms 的抖动；因此“感觉卡”很可能混合了网络、KoKo 链路、DSH 自身和 jms 建连开销，不能仅凭体感认定是 jms forward 数据面问题。

**未能确认的：**

- 真实 DSH Web 服务本身：测试开始时旧 tunnel mapping `127.0.0.1:3080 → 127.0.0.1:3080` 处于 degraded/link down，且从资产执行 `curl http://127.0.0.1:3080/` 返回 connection refused（资产没有 3080 监听），该映射已失效并被清理。因此本次没有测 DSH 页面/后端处理耗时。
- DSH 的连接使用模式：WebSocket/SSE 数量、是否 keep-alive、是否频繁重连、是否在消息流中传输大块数据，都未观测。

**下一步最短路径：**

1. **先单独测 DSH**：在 `<asset>` 本机 `curl`/浏览器访问 DSH，与通过 fresh `ssh -L` 直连转发、jms forward 对比；在浏览器 DevTools 看 DSH 是复用一条 HTTP/WS 连接，还是每次请求/轮询新建 TCP。若是长连接且本机快，则卡顿更可能来自 Wi‑Fi/KoKo 抖动或 DSH 消息处理。
2. 若 DSH 图片/脚本/API 每次新建连接：优先在 DSH/客户端侧启用连接复用（keep-alive/HTTP2、减少重连）；同时评估 jms forward 是否可以在不牺牲实时权限校验的前提下降低每连接 revalidate 成本（如共享/批量化资产校验、增加空闲 HTTP 连接池、在 owner 侧合并并发校验等，需单独安全评审）。
3. 若卡顿发生在传大日志/文件/流式输出时：同时对比 `--stdin-window 4MiB` 与默认 1 MiB，观察真实 DSH 场景下的 RTT 与是否再有 3 s 级停顿；注意 4 MiB 会增加上传满载排队延迟。
4. 排查 `<asset>` Wi‑Fi：其 ICMP RTT 经常 40–150 ms，且有长时间 TCP 重传；如有条件改用有线网络，或检查无线节能/信号强度。对比同一时刻 raw/直连/ KoKo / jms，可快速判断是否网络事件。

## 6. 局限与异常记录

- **网络噪声极大**：单轮吞吐和 RTT 在测试期间变化明显；直连单流上行在 5 轮中有 2 轮 4.4/5.6 MiB/s，说明即便是 raw/标准 SSH 也无法提供完全稳定的比较基线。结论以大样本分位数、重复轮次和轮换顺序为准；未做统计显著性检验。
- **iperf3 单流上行额外 2 轮在 r2 中止**：KoKo helper 因 `Read from remote host: Operation timed out / Broken pipe` 断开，同时 raw 5202 探测超时；runner 安全停止。已有 5 轮上行/3 轮下行数据足够，未补跑剩余 3 轮。
- **4 MiB 首轮 load 阶段因 jms 首字节超时中止**：随后单独重跑 2 轮成功；结果记录在 `results/window4m_load`。这是 Wi‑Fi/链路抖动，不是 runner 误判（同一阶段 raw/jms iperf 已成功）。
- **旧测试状态**：开始时存在 1.2.2 旧 owner（pid 52750，state=degraded，link=down，mapping 3080→3080）且目标无服务；已停止并替换为干净 owner，测试结束后全部停止。原 degraded 映射未能工作，因此清理不损失可用功能。
- **官方 KoKo 代表性**：为了合法使用 KoKo 的本地转发，官方维度必须使用无 PTY 会话；普通 `ssh -L` / PTY 会话会被 KoKo 自身拒绝。该结果代表 KoKo 支持的 VS Code 风格转发路径，不能推广为“该堡垒机支持任意标准 ssh -L”。
- **nested sshping**：KoKo/jms 的 sshping 通过已建立转发再嵌套 SSH，因此比 `native_direct` 多一层 SSH；用其比较三条转发路径的加性差异，而非与 native_direct 的绝对值作绝对比较。
- **无真实 DSH 服务验证**：见第 5 节。本轮只测量转发实现与网络/堡垒机路径。

## 7. 产物、复现与清理

- 报告：本文件。
- 原始结果与汇总：`results/main/`（主基准，3 轮吞吐/并行/空闲/建连/负载；`summary.md`、`summary.json`、`index.jsonl`、每个测量 JSON）、`results/extra_upload/`（追加 2 轮上行）、`results/window4m/`（4 MiB 吞吐）、`results/window4m_load/`（4 MiB 负载）、`results/sshping/`（3 次/目标 + `summary.json`）。
- 环境元数据：`results/main/environment.json`（版本、拓扑、ICMP 基线）。
- 脚本与源码：`cmd/benchserver`、`cmd/benchclient`、`internal/benchproto`、`scripts/run_suite.py`、`scripts/analyze.py`、`scripts/run_sshping.py`；使用说明见 `README.md`。
- 复现所需工具（iperf3 3.18、sshping 0.6.0、Go 编译产物）放在临时 `.work/` 中，验证后已删除；脚本按 `README.md` 重新准备即可。
- 凭据：结果与报告不含任何 JumpServer/SSH 密码、OTP、Bearer/cookie/token；iperf3 原始 JSON 中的 `cookie` 字段只是 iperf3 测试协议会话标识，不是认证凭据。官方 KoKo 测试通过内存/Unix socket askpass 传递密码与 TOTP。
- 清理：已停止并验证无残留的 jms owner/forward、直连与 KoKo OpenSSH 转发；远端 benchserver/iperf3 已停止，远端临时目录 `<asset-home>/.cache/jms-perf.HsqDsE` 已删除；本地 `.work` 及抓取/构建临时文件已清理。原失效的 3080 映射未恢复。

复现步骤概要：

1. 按 `README.md` 构建 `benchserver`/`benchclient`、编译 iperf3、获取 sshping；
2. 在资产侧启动临时 `benchserver`（5202）与 `iperf3 -s`（5201），仅测试期间运行；
3. 按第 2 节建立四条本地路径（raw/direct/koko/jms），记录本地端口 222xx/232xx/242xx；
4. 顺序执行 `scripts/run_suite.py`、`scripts/run_sshping.py`、`scripts/analyze.py`；
5. 结束后停止所有监听并删除临时目录。
