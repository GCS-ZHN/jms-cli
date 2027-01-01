# jms tunnel / forward 数据面优化后基准报告

测试时间：2027-01-01 09:49 – 09:54（Asia/Shanghai）<br>
被测构建：`jms 1.2.3-dev`，revision `9d6bcf2486d83850fb7b629a9cc994ffa64d2c6a`
（commit `9d6bcf2`，工作树干净，`vcs.modified=false`）<br>
本机 CLI 与资产侧 helper 使用同一源码 revision 的干净构建；本地协议 2，helper RPC 3。<br>
测试对象：已授权的基准资产 `<asset>`（真实主机名/IP/账号已脱敏）上的 JumpServer CE 4.10.18 / KoKo，
资产本身也是该基准资产。<br>
基线：优化前 `jms 1.2.2` 报告见 [REPORT.md](REPORT.md)（下称“旧基线”）。

> **2027-01-01 后续完整复测：** 本报告中标为 NOT RUN 的吞吐/并行/满载/sshping 已在同一
> 优化生产代码（revision `e2deedf`，与 `9d6bcf2` 生产代码相同）上补齐（其中 4 流并行仅为
> 单轮参考），并重复验证了
> core；见 [REPORT-retest-20270101.md](REPORT-retest-20270101.md) 与
> 本地被忽略的 `results/retest-20270101/`（不随仓库分发）。本报告保留为当时首轮记录。

> **仓库产物范围：** 本文件是提交入库的 Markdown 报告；`results/` 与 `.work/` 是本机
> 基准过程产物（原始 JSON、日志、临时工具），已被 `benchmarks/tunnel-forward/.gitignore`
> 忽略，不随 commit/PR 分发。下文引用 `results/...` 的路径均指本地运行生成位置，可用
> [BENCH_RUNNER.md](BENCH_RUNNER.md) 的脚本重新生成；报告已内嵌全部关键数据与结论。

## 1. 结论

1. **本次优化消除了新建连接上的权限校验瓶颈。** 健康链路下，`exec`/`login`/`sftp`/
   `ssh-pipe --via tunnel` 的每次操作，以及 `jms forward` 的每条新 TCP 连接，都直接复用
   已建立的 SSH/helper 链路，不再调用 `RevalidateAsset`、不再访问 JumpServer API、不再创建
   连接 token。只有资产链路未建立或已断开需要重建时，才重新校验绑定资产并创建一次性 token。
   链路 down 时并发请求共享同一个 in-flight 校验/重建 attempt（含失败结果），不会因连接
   突发而逐个重放校验。
2. **jms forward 新建 TCP 连接首字节延迟回到标准 SSH 转发同一量级（实测范围仅 forward，见 5.1）。** 顺序连接 p50：jms **12.4 ms**，
   直连 SSH 11.0 ms、官方 KoKo 6.4 ms、raw 10.6 ms；8 并发：jms **18.3 ms**，
   直连 8.6 ms、KoKo 12.1 ms、raw 14.7 ms；16 并发：jms **20.8 ms**，直连 14.0 ms、
   KoKo 15.9 ms、raw 19.7 ms。相对旧基线（102.7 / 179.7 / 276.5 ms），p50 分别下降约
   **88% / 90% / 92%**，旧的 100–280 ms 额外延迟完全消失，全部样本 0 错误。
3. **jms forward 稳态长连接延迟没有退化。** 64 B echo p50/p95：jms **6.8/16.1 ms**，直连 5.4/11.8 ms、
   KoKo 6.5/13.1 ms、raw 4.7/12.2 ms；jms p50 仅比直连高约 1.4 ms，与 KoKo 基本重合。
   50 连发 burst 全部成功，jms 总耗时中位 7.1 ms（raw 7.1、KoKo 6.8、直连 10.9）。
4. **仍有可测量的毫秒级架构残余，但不再是卡顿级差异。** 8/16 并发下 jms p50 比直连高约
   7–10 ms，来自每条连接固有的 `direct-tcpip` 到 helper + helper RPC `HELLO/ACK` 路径；
   顺序连接仅差 1.4 ms。所有场景总延迟 < 21 ms p50，远低于旧版，且不依赖 JumpServer
   权限 API 的并发响应。
5. **吞吐/负载/sshping 优化后复测为 NOT RUN。** 资产控制面 SSH 在启动阶段多次约 20–30 s
   超时/断管，导致 setup 失败；为避免在抖动链路上制造无效数据，未取得优化后吞吐样本。
   旧基线的吞吐/负载数据见 [REPORT.md](REPORT.md)；本文不把旧数据当作优化后结果。

## 2. 代码改动与离线验证

核心实现位于 `internal/tunnel/runtime/`：

- `daemon.ensureLink` 增加健康链路 fast path：`opener.LinkInfo().Up` 时直接返回已校验链路，
  不访问 JumpServer API、不调用 `Ensure`、不创建 token；仅链路 down 时执行
  `RevalidateAsset` + `Ensure`。并发等待者共享同一 attempt 的结果与错误。
- `handleOpen`（所有 `--via tunnel` 操作）与 `serveForwardConn`（每条 forward TCP 连接）
  都只调用 `ensureLink`，不再在数据面逐次 `revalidate`。
- owner 启动仍执行一次建链校验；`RenewSession` 仍校验替换会话的服务器/资产身份与权限，
  它只用于认证恢复后的热替换，不在正常复用路径触发。
- 回归测试覆盖：健康链路上 `exec`/`pty`/`sftp`/`stdio` 与顺序/并发 forward 连接在权限变化
  后仍成功且零资产 API/token/login；只有链路断开/重建时才重新校验，权限撤销/认证失败在
  重建时被观察到；并发重建失败共享一次校验；认证恢复、映射保留、foreground/persistent
  forward 生命周期保持原语义。

已执行并通过的离线验证（本地 fake 回归，不作为真机验收证据）：

```text
gofmt -l internal cmd                         # 无输出
go vet ./...                                  # 通过
CI=1 go test ./...                            # 全部包 ok
CI=1 go test -race ./...                      # 全部包 ok
make windows-compile-check                    # Windows amd64 vet/build/test-compile 通过
```

## 3. 基准方法

- **四条路径**：raw（本机直接 TCP 到资产 benchserver）、direct（stock OpenSSH
  `-N -T -L` 密钥转发到资产 sshd）、koko（stock OpenSSH 无 PTY 会话 + 官方三段直接登录
  格式 `user@asset-account@asset-address`，等待 KoKo 注册 VS Code/转发会话后使用）、
  jms（`jms tunnel up --serve-command /tmp/jms-opt-9d6bcf2/jms` +
  `jms forward up`，默认 `--stdin-window 1MiB`）。
- **新建连接首字节**：从本地应用 `connect()` 到收到目标 benchserver accept 后发出的首个
  字节，完整包含本地 TCP、转发层和资产侧目标建连；不是仅测本地 TCP 握手。每路径每轮：
  顺序 15 连接、8 并发各 8 连接、16 并发各 16 连接；共 3 轮，36 个 connect 测量 JSON。
- **稳态延迟**：64 B ping-pong 每路径每轮 80 次（3 轮共 240 样本，1 个在途），以及
  5 轮 × 50 连发 burst；共 24 个 latency 测量 JSON。
- **公平性**：所有路径同时建立、同机同目标；严格串行，测量期间不并发其他网络任务；
  每轮按轮换顺序执行，每轮前对四路径做健康检查；共 60 个测量记录，全部成功、0 错误。
- **环境/工具**：macOS arm64 本机（OpenSSH_10.6p1）、Linux x86_64 资产；Go 1.27.5；
  benchclient/benchserver 由本目录源码重新构建；iperf3 3.18 与 sshping 0.6.0 已就绪但本次
  未进入有效测量。完整环境见本地生成的 `results/post-opt/environment.json`（不入库），
  运行规则见 [BENCH_RUNNER.md](BENCH_RUNNER.md)。

## 4. 结果

### 4.1 新建连接首字节延迟（3 轮，ms）

| 场景（样本数） | 路径 | mean | p50 | p95 | p99 | max | errors |
|---|---|---:|---:|---:|---:|---:|---:|
| 顺序 15（45） | raw | 13.0 | 10.6 | 17.4 | 52.1 | 78.3 | 0 |
|  | direct | 13.7 | 11.0 | 26.9 | 44.1 | 56.5 | 0 |
|  | koko | 7.1 | 6.4 | 12.5 | 13.6 | 13.8 | 0 |
|  | **jms** | **13.7** | **12.4** | **19.0** | **20.6** | **21.5** | **0** |
| 8 并发各 8（24） | raw | 14.1 | 14.7 | 16.6 | 17.0 | 17.1 | 0 |
|  | direct | 9.4 | 8.6 | 12.2 | 12.4 | 12.5 | 0 |
|  | koko | 11.5 | 12.1 | 13.5 | 13.6 | 13.6 | 0 |
|  | **jms** | **18.1** | **18.3** | **20.2** | **20.2** | **20.2** | **0** |
| 16 并发各 16（48） | raw | 45.1 | 19.7 | 103.5 | 103.6 | 103.7 | 0 |
|  | direct | 14.5 | 14.0 | 17.3 | 17.5 | 17.5 | 0 |
|  | koko | 18.2 | 15.9 | 27.5 | 27.7 | 27.8 | 0 |
|  | **jms** | **24.6** | **20.8** | **36.3** | **37.1** | **37.1** | **0** |

注：raw 16 并发 p95 受一个约 104 ms 离群样本影响；其余路径没有该离群。jms 16 并发 p95
为 36.3 ms，仍低于旧基线 p50（276.5 ms）。

### 4.2 与优化前 v1.2.2 直接对比

| 场景 | 旧 jms p50 / p95 | 新 jms p50 / p95 | 新 jms vs 同轮 direct p50 |
|---|---:|---:|---:|
| 顺序 15 连接 | 102.7 / 132.3 ms | **12.4 / 19.0 ms** | +1.4 ms（13.7 vs 13.7 mean） |
| 8 并发 | 179.7 / 226.0 ms | **18.3 / 20.2 ms** | +9.8 ms |
| 16 并发 | 276.5 / 350.0 ms | **20.8 / 36.3 ms** | +6.8 ms |

旧基线数字来自本机基线汇总 `results/main/summary.md`（`jms 1.2.2`，同一资产/
同一方法）。旧基线中 jms 每连接多出约 70–250 ms，与每连接两次串行资产 API GET 的源码
路径一致；本次优化后该部分消失，剩余差距与 helper RPC 架构的固定毫秒级开销相符。

### 4.3 稳态 echo RTT（240 样本/路径）

| 路径 | mean ms | p50 ms | p95 ms | p99 ms | max ms | >150 ms |
|---|---:|---:|---:|---:|---:|---:|
| raw | 6.0 | 4.7 | 12.2 | 18.0 | 30.4 | 0 |
| direct | 6.7 | 5.4 | 11.8 | 23.6 | 50.6 | 0 |
| koko | 7.8 | 6.5 | 13.1 | 19.4 | 33.0 | 0 |
| **jms** | **8.3** | **6.8** | **16.1** | **21.3** | **25.4** | **0** |

50 连发 × 5 轮 burst：jms 总耗时中位 7.1 ms（5.4–18.4），单响应 p50/p95 7.0/18.4 ms；
raw 7.1 ms、direct 10.9 ms、KoKo 6.8 ms。全部 burst 请求成功，无超时。

### 4.4 对卡顿的判断

- 旧版最明确的可感知问题——页面加载、资源并发、WebSocket 重连时每条新 TCP 连接多出
  约 100–280 ms——本次已消除。
- 优化后顺序新连接仅比直连多约 1.4 ms；8/16 并发下多 7–10 ms，属于不可与旧版同日而语的
  毫秒级残余，不应造成“卡一下”的体感。若 DSH Web 仍出现明显卡顿，应继续排查 DSH 自身、
  Wi‑Fi/链路抖动、KoKo 或大流量队列延迟，而不是本已移除的每连接权限校验。

## 5. 吞吐 / 负载 / sshping：NOT RUN

优化后尝试执行 `--phases iperf,parallel,load`（另计划可选 sshping），但在测量开始前的
资产侧 setup 阶段失败：

- 09:51 第一次尝试已启动远端 benchserver（pid 924764）与 iperf3（pid 924978），随后校验
  helper 时资产控制面 SSH 报
  `Read from remote host <asset-host>: Operation timed out?` / `Broken pipe`（rc=255）。
  清理时控制链路再次超时；runner 日志记录了当时仍存活的精确 PID，随后已由 SSH `kill -TERM`
  清理并确认 `/tmp/jms-bench.FOcKJm` 不存在。该次没有进入任何测量。
- 收到停止网络操作指令后，setup 被取消（attempt2，pid 928920 已由 runner 清理，目录
  `/tmp/jms-bench.IU4ktY` 已删除）。
- 原始失败日志与元数据保留在本机 `results/post-opt-throughput/NOT_RUN.md`、
  `attempt1-setup-failed/` 与 `attempt2-cancelled/`（均被 gitignore，不提交）。
- 因此本文不报告优化后的吞吐、4 并发、满载 probe 或 sshping 数字，也不把旧基线吞吐数字
  当作优化后结果。核心验收问题（新建连接与稳态延迟）已由 60 个成功测量覆盖。

### 5.1 测试范围与局限性

- **真机性能基准仅直接覆盖 `jms forward` 的 TCP 数据面**：本次实测对象是 `jms tunnel up`
  + `jms forward up` 映射；新建连接首字节、稳态 64 B echo RTT、burst，以及旧基线中的
  iperf3、并行流、满载 probe 和嵌套 sshping，测的都是经 `forward` 的 TCP 路径。
- **其他 `--via tunnel` 命令未做真机性能基准**：`exec`、`login`（PTY）、`sftp`、
  `ssh-pipe --via tunnel` 与 `forward` 共享 `ensureLink` / `handleOpen` 的健康链路 fast path，
  并有离线 runtime 回归覆盖（健康链路零资产 API、零 token、零登录，权限变化仅在重建时
  被观察到；覆盖 `exec`/`pty`/`sftp`/`stdio`），但这些回归只能证明代码行为和调用次数，
  不能替代真机性能测量。本报告因此**不宣称**这些命令与直连 SSH / 官方 KoKo 的性能对等；
  `sftp` 大文件吞吐、`ssh-pipe` rsync、`login` 交互回显、`exec` 启动延迟等仍需另行实测。
- **优化后吞吐/负载/sshping 为 NOT RUN**：资产控制面 SSH 在 setup 阶段反复超时，没有取得
  优化后吞吐、4 并发、满载 probe 或 sshping 数据；旧基线吞吐数字只能作为优化前参考，
  不能当作优化后结果。
- **结论边界**：本报告能够支持的是“jms forward 的新建连接额外权限校验延迟已消除，且顺序
  与并发新建连接、稳态 echo 与直连 SSH/KoKo 处于同一量级”；不能推广为所有 tunnel 命令
  在所有工作负载下都已通过真机性能验收。

## 6. 复现、产物与清理

- 新编排脚本：[scripts/run_bench.py](scripts/run_bench.py)；内存 askpass 客户端
  [scripts/askpass_client.py](scripts/askpass_client.py)；只读 AES 解密辅助
  [scripts/aesdec.go](scripts/aesdec.go)。脚本负责远端临时服务、四路径端点、轮换测量、
  健康检查、原始 JSON、汇总和异常清理；只读用户现有 jms config，不写凭据到磁盘/argv/env/
  日志，不修改资产 `/usr/local/bin/jms`。
- 核心原始结果（本地生成，不提交）：`results/post-opt/`（60 个测量 JSON、
  `index.jsonl`、`summary.md`/`summary.json`、`meta.json`、`environment.json`、
  `owner_up.json`、`logs/`、`suite.log`）。
- 失败尝试记录（本地生成，不提交）：`results/post-opt-throughput/`（`NOT_RUN.md` 及两个
  attempt 目录）。
- 复现核心阶段：

  ```sh
  cd benchmarks/tunnel-forward
  python3 scripts/run_bench.py \
    --jms-bin /tmp/jms-opt-9d6bcf2/jms-darwin-arm64 \
    --serve-command /tmp/jms-opt-9d6bcf2/jms \
    --outdir results/post-opt-rerun --phases connect,latency --rounds 3
  ```

  完整阶段用法与参数见 [BENCH_RUNNER.md](BENCH_RUNNER.md)。
- 清理：正式核心运行结束时本地 jms owner/forward、direct/KoKo SSH、askpass 与本地端口均已
  验证清理；`jms tunnel status --json`、`jms forward status --json` 为空。远端 benchserver/
  iperf3 进程与临时目录均已清理（含 lead 对第一轮残留 PID 的精确终止）。测试助手路径
  `/tmp/jms-opt-9d6bcf2` 为临时基准构建，验证后已清理；基线 `results/main/` 未修改。
- 凭据：结果文件、日志与报告不含密码、OTP、Bearer/cookie、连接 token 或配置密文；
  用户 config mtime 未被修改。
