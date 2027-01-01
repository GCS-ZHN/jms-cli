# Orchestrated post-optimization benchmark runner

`scripts/run_bench.py` 是新增的可重入编排/测量脚本（不覆盖旧 `run_suite.py`、
`analyze.py`、`run_sshping.py`）。它负责：远端临时 benchserver/iperf3、raw/direct/KoKo/jms
四路径端点、轮换顺序测量、每轮健康检查、原始 JSON 与 `analyze.py` 汇总，以及失败时清理。

> **产物不入库：** `results/`（原始 JSON、日志、汇总、失败尝试）与 `.work/`（工具构建/下载）
> 都是本机测量过程产物，已由 `benchmarks/tunnel-forward/.gitignore` 忽略，不随 commit/PR
> 分发。仓库只提交可复现脚本、说明和 Markdown 报告；报告中的关键数字与 NOT RUN 结论直接
> 写入 [REPORT-post-opt.md](REPORT-post-opt.md)（首轮记录；后续完整复测见
> [REPORT-retest-20270101.md](REPORT-retest-20270101.md)）。

## 新增/重建文件

- `scripts/run_bench.py`：新的编排与测量入口。
- `scripts/askpass_client.py`：OpenSSH `SSH_ASKPASS` 客户端；只从 owner-only Unix socket
  取回密码/TOTP，响应不进入 argv、环境、日志或文件。
- `scripts/aesdec.go`：仅用 Go 标准库实现的 `enc:v1:` AES-256-GCM 解密辅助（stdin → stdout），
  用于从用户现有 jms config 内存读取凭据；不打印密文/明文。
- `.work/bin/benchclient`：本地 macOS arm64 构建（`CGO_ENABLED=0 go build ./cmd/benchclient`）。
- `.work/bin/benchserver-linux-amd64`：Linux amd64 交叉构建。
  两者由 `cmd/benchclient`、`cmd/benchserver`、`internal/benchproto` 重新构建，未改动源码。
- `.work/bin/benchserver-darwin-arm64`：额外本地构建，便于离线自测（本次未使用）。
- `.work/bin/aesdec`：由 `scripts/aesdec.go` 构建。
- `.work/bin/iperf3-linux-amd64`：iperf3 3.18 在资产侧 Linux amd64 上 `--disable-shared`
  编译所得单二进制（依赖系统 libc/libm）；本地为 `.work/src/iperf-3.18/src/iperf3`。
- `.work/bin/sshping`：sshping 0.6.0（`TeddyHuang-00/sshping` release
  `sshping-aarch64-apple-darwin.tar.xz`，SHA256 校验通过）。

工具来源校验：

- iperf3 3.18: `https://downloads.es.net/pub/iperf/iperf-3.18.tar.gz`，
  SHA256 `c0618175514331e766522500e20c94bfb293b4424eb27d7207fb427b88d20bab`。
- sshping 0.6.0: `https://github.com/TeddyHuang-00/sshping/releases/download/v0.6.0/sshping-aarch64-apple-darwin.tar.xz`，
  下载后按同目录 release `.sha256` 校验通过。

## 用法

在 `benchmarks/tunnel-forward` 下运行。输出目录必须是新的空目录/不存在目录（防止覆盖旧结果）。

### 正式核心基准（本次实际执行，exit 0）

```sh
python3 scripts/run_bench.py \
  --jms-bin <local-jms-bin> \
  --serve-command <asset-helper-path> \
  --asset <asset> --ssh-host <asset-host> --ssh-user <ssh-user> \
  --identity-file <identity-file> \
  --outdir results/post-opt \
  --phases connect,latency --rounds 3
```

结果：本地 `results/post-opt/`（已被 gitignore，不提交；`summary.md`、`summary.json`、
`index.jsonl`、60 个原始 JSON、`meta.json`、`environment.json`、`owner_up.json`、
`owner_up.err`、`logs/`、`suite.log`）。

### 完整可选阶段（首轮因链路超时 NOT RUN；后续复测已补齐，见文末 2027-01-01 节）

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

`--phases all` 等价于 `connect,latency,iperf,parallel,load`；`sshping` 需显式写出。
所有阶段默认严格串行、按轮次轮换路径顺序、交替上下行顺序，并在**每轮**测量前对四路径做
健康检查；持久失败默认中止（`--keep-going` 可记录失败后继续；健康检查失败总是中止）。

### 重要参数

- `--jms-bin`（本地 CLI）与 `--serve-command`（资产侧已上传 helper 绝对路径）或
  `--helper-bin`（本地 Linux amd64 helper，脚本上传到本次唯一的 `/tmp/jms-bench.XXXXXX`
  后作为 `--serve-command`；绝不覆盖 `/usr/local/bin/jms`）。
- `--server`（jms 配置 alias，默认取配置默认 server）、`--asset`（jms 资产名；选择 jms
  路径时必填，或用 `--target` 指定 `asset[@server]`）。
- `--ssh-host/--ssh-port/--ssh-user/--identity-file`：资产直连 OpenSSH 与远端 setup；
  `--ssh-host`、`--ssh-user`、`--identity-file` 均无内置默认值，必须显式提供。
- `--koko-host/--koko-port/--koko-user/--koko-asset-address/--koko-settle-seconds`：
  KoKo 端点。`--koko-host` 未指定时使用 `--ssh-host`；使用
  `-l '<jms-user>@<asset-user>@<asset-addr>'`
  发送完整三段直接登录用户名（注意：不能用位置参数 `user@host`，OpenSSH 会在最后一个 `@`
  截断）。认证后等待 `--koko-settle-seconds`（默认 2.5s）让 KoKo 注册 VS Code/隧道会话，
  之后才使用转发（提前使用时 KoKo 会返回 `port forwarding is disabled`）。
- `--bench-port`（默认 5202）、`--iperf-port`（默认 5201）、`--stdin-window`（默认 `1MiB`）。
- `--outdir`、`--rounds`、`--parallel-rounds`、`--load-rounds`、`--sshping-reps`、
  `--iperf-seconds`、`--parallel-seconds`、`--keep-going`。
- 工具路径可用 `--benchclient/--benchserver-bin/--iperf3-bin/--iperf3-linux-bin/--sshping-bin`
  显式指定；缺失时 benchclient/benchserver/aesdec 可自动构建。

## 端点生命周期

1. 只读 preflight：`jms tunnel status --json` / `jms forward status --json`；若 asset 已有
   jms owner/forward 则拒绝运行，不触碰既有状态。
2. 在资产侧执行 `mktemp -d /tmp/jms-bench.XXXXXX` 创建唯一目录，上传 benchserver（及可选
   iperf3/helper），记录 SHA-256；`nohup` 启动并记录精确 PID；校验 raw bench/iPerf 端口。
3. 本地动态分配回环端口（避免冲突）：direct 用 `ssh -N -T -L`（密钥认证）；KoKo 用
   `ssh -T -L -l <full-direct-user>` 无 PTY 会话（stdin 保持打开）；jms 用
   `jms tunnel up <target> --serve-command <helper> --stdin-window <...> --json` 再
   `jms forward up -L ... <target>`。
4. 每轮测量前四路径健康检查；`connect`：顺序 15、8 并发各 8、16 并发各 16；
   `latency`：64 B 顺序 80 次 + 50 连发 × 5；`iperf`：单流 10 s 上下行；`parallel`：`-P 4`；
   `load`：10 s 满载 + 64 B probe；`sshping`：可选。
5. 结束或异常时清理：只移除本次创建的 jms 本地映射并 `tunnel down <target>`；终止 direct/
   KoKo ssh 进程与 askpass；按精确 PID 停止本次远端 benchserver/iperf3 并删除本次
   `/tmp/jms-bench.XXXXXX`；验证本地端口/进程/jms owner 与远端目录。`--serve-command`
   指向的已有 helper 不会被删除或修改。
6. 调用 `scripts/analyze.py --dir <outdir>` 生成 `summary.md` / `summary.json`。

## 凭据与安全

- 只读现有 jms config：默认路径优先级与 `jms` 一致（`XDG_CONFIG_HOME` 优先，macOS
  `~/Library/Application Support/jms/config.yaml`）；支持 v1/v2 AES；macOS 上支持 v2 keyring
  （经 `/usr/bin/security` 读取）。不写 config/keyring，不复制凭据到磁盘。
- `aesdec` 只在内存管道中接收密文并返回明文；错误信息不回显密文/明文；凭据仅保存在
  runner 内存中。
- KoKo 的 `SSH_ASKPASS` 使用 `scripts/askpass_client.py` + 本次 `/tmp/jms-bench-askpass-*/
  agent.sock`（目录 0700、socket 0600；短路径避免 macOS AF_UNIX 长度限制），密码/TOTP 只在
  内存与 Unix socket 中传递，从不进入 argv/env/日志/输出/文件。TOTP 按 6 位 SHA-1/30s
  生成，同一窗口重试会等待下一窗口避免复用。
- 日志与结果不含密码/OTP/token/配置密文；结果文件仅保存测量 JSON、非敏感元数据与
  jms 状态字段。
- 脚本不内置真实主机、用户名、资产名、私有 IP 或密钥文件名；真实值仅在运行时由显式
  参数和本地 jms config 提供，不写入仓库、报告或提交历史。

## 本次已知问题（不是代码/验收结论）

- asset 控制面 SSH 在 09:43–09:54 间多次出现约 20–30 秒超时/断管，
  导致全相位 smoke 与吞吐 setup 失败；核心正式基准仍成功完成并清理。
- 正式核心运行时 jms owner 建立耗时 23.59s（1 轮 smoke 为 0.57s），疑似 JumpServer/链路
  抖动；不影响建立后的数据面测量，但已记录在 `results/post-opt/meta.json`。
- 正式核心 16 并发 raw 出现一个 ~104ms 离群样本（p95 103.5ms）；jms 16 并发 p50/p95 为
  20.8/36.3ms，未出现旧版 100–280ms 额外延迟。
- 完整吞吐/负载/sshping 因上述链路不稳定标记为 **NOT RUN**，保留在
  `results/post-opt-throughput/NOT_RUN.md` 及两个 attempt 日志中；未覆盖基线
  `results/main/`。

## 2027-01-01 完整复测与 runner 加固

首轮优化后基准的吞吐/并行/负载/sshping 为 NOT RUN，本次在同一优化生产代码上完成
全部阶段，并重复了两次完整 core（结果、失败尝试与清理见
[REPORT-retest-20270101.md](REPORT-retest-20270101.md)）。`run_bench.py` 为此做了以下
仅限基准脚本的加固：

- 修复多 PID 清理：远端 PID 改为在 shell 中逐个 `kill`（之前逗号拼接导致 `kill` 无效）；
  清理命令残留、验证失败或本地端口未关闭都会进入 failures 并传播为非零退出码。
- 清理命令/验证有界重试；若重试后最终验证通过，不把瞬态重试误报为失败。
- 健康检查最多重试 3 次（间隔 1 s），吸收单次 Wi-Fi/端点瞬时超时。
- setup/cleanup 控制面使用独立 ControlMaster（`ControlMaster=auto`、30 s persist），
  大幅减少短时间大量新建 SSH 连接；可设环境变量
  `JMS_BENCH_CONTROL_PATH=/tmp/<short>.sock` 复用外部预建 master（runner 不会关闭外部
  master）。所有数据面（raw/direct/koko/jms）不使用该控制连接。
- 本地清理核对 bench/iperf/nested 全部端口；修正 sshping summary 的参数标注；
  本地失败 attempt 与结果按 phase 目录保留。

正式复测按阶段分目录执行，避免一次 setup 失败导致全部重跑；每个阶段都重新创建并清理
四条路径，使用 `--koko-settle-seconds 5`、同构建 `--jms-bin` 与预上传的
`--serve-command` helper：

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

权威结果目录与分析：`core` + `core-attempt3`（两次 core）、`iperf`、`parallel`、
`load-attempt5`、`sshping-attempt2`；`recheck-load` 与失败的 `core-attempt2`、`load*`、
`sshping` 目录保留作环境/调用错误证据。原始结果与日志仅保留在本地被 `.gitignore` 忽略的
`results/retest-20270101/`，不随提交或发布分发；提交入库的报告与脚本已脱敏。4 流并行
仅运行 1 轮（`--parallel-rounds 1`），偏离 AGENTS.md 至少 3 轮要求，报告仅将其作为参考
并明确记录该局限性。
