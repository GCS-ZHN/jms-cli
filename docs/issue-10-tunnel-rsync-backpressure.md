# Issue #10：tunnel ssh-pipe rsync 慢目标上传的 stdin_overflow 与背压方案

> 关联 issue：[GCS-ZHN/jms-cli#10](https://github.com/GCS-ZHN/jms-cli/issues/10)
> （含 2026-12-29 的 follow-up 评论）。相关实现说明见 [go-tunnel.md](go-tunnel.md)，
> 真机验收记录见 [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)。
>
> **发布状态**：该修复已随 **v1.1.1** 发布（annotated tag `v1.1.1` → main commit
> `93e5b1d`，Release workflow `52544212870`，2026-12-29）。
>
> **基线**：`v1.1.0`（commit `9c1f83db2207cb221cf648faea12952e0e8fd19b`）。本文写作
> 开始时的干净基线提交为 `9fa1da1`，其中 `internal/tunnel`、`internal/bridge`、
> `internal/cli` 与 `v1.1.0` 相同。**本文引用的行号均以该基线为准**；修复提交落地后
> 行号会移动，请配合符号名查找（写作过程中修复实现已在同一工作树中进行，§3.1 末尾记录
> 了当前离线复跑结果）。
>
> **证据边界**：§3.1 的离线 baseline 复现已在本环境实际运行；修复实现落地后，当前离线
> 工作树复跑复现测试均通过。随后在 2026-12-29 使用本机已配置的真实 JumpServer
> （server `home` / 资产 `home_server`，KoKo tunnel 可用）完成真机复现与修复验证，
> 记录见 [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md) 的 **TUN-15**：
> 基线 `9fa1da1` 在真实 KoKo tunnel + 真实 rsync 的慢消费者场景下复现
> `stdin_overflow`（exit 10，0 文件落地）；修复构建 `b3e4d79` 在同一场景、默认增量递归
> 大树和 `--stdin-window 4MiB` 下均 exit 0 且哈希一致。资产只有本地 ext4，**没有 NFS**，
> 因此真实 NFS v3、68GB/152k 文件完整树与吞吐/内存基准仍为 **NOT RUN**；离线包级测试仍
> 只是回归，不替代 NFS/全规模验收。

## 1. 摘要

`jms ssh-pipe --via tunnel` 承载 `rsync` 上传时，如果远端目标较慢（issue 中是 NFS v3），
helper 会在 stdin 队列满时直接发送 `rpc: helper error (stdin_overflow): stdin queue is full`
并取消整个操作，`rsync` 随即以 broken pipe 失败。问题不在 rsync 参数，也不在本地
CLI↔owner 的 256 KiB credit 层，而在 **owner↔helper 的 RPC stdio 路径没有字节级背压**：
helper 的 `controlLoop` 收到 `FrameStdin` 后只做非阻塞入队；32 帧 × 32 KiB ≈ 1 MiB 的队列
一满，正常的生产者快于消费者就被当成协议错误。

修复方向：保持 `controlLoop` 永不阻塞，给 helper RPC 的 stdin 增加**可选的、按字节计量的
credit 流控**。client 在 `HELLO` 中声明 `stdin_flow_control`，helper 在 `ACK` 中返回
`stdin_window`，并在把字节真正写入子进程 stdin 后以 `FrameStdinWindow` 归还 credit；
client 在 credit 耗尽时等待（而不是继续灌入帧）。helper 的 stdin 缓冲改为按字节有界的
队列（EOF 不占字节），继续作为 legacy/违规 peer 的溢出保护；远端主动关闭 stdin 时用
`FrameStdinClosed` 唤醒阻塞写端。`ProtocolVersion` 保持 2，新增字段与帧仅在双方协商后
使用。`v1.1.0` 已发布，
在修复构建与匹配 helper 部署前，`rsync --no-inc-recursive` 仍是有效的客户端临时规避手段，
但不是根修复；`--bwlimit` 不是修复。

## 2. 背景与问题现象

### 2.1 报告环境与失败命令

| 项目 | Issue #10 中报告的值 |
|---|---|
| `jms` 本地 CLI 与资产 helper | `1.1.0`，revision `9c1f83db2207cb221cf648faea12952e0e8fd19b`，`compatible=true` |
| JumpServer | v4（issue 中服务器 alias 为 `xyz`） |
| 本地 | Linux，`rsync 3.1.3` |
| 远端资产 | Linux，`rsync 3.2.7` |
| 远端目标 | NFS v3（`hard`、`local_lock=all`、`rsize/wsize=1048576`） |
| 数据 | DVC cache 树 `files/md5/<256 prefix dirs>/…`，约 68 GB、十几万个小文件（follow-up 给出 152,235 个文件） |

失败与成功对照（issue 原命令）：

```bash
# 失败（tunnel）
rsync -avz --progress -e 'jms ssh-pipe --via tunnel' \
  ./src/ asset@server:/data/.../dst/

# 成功（direct，同源同目标）
rsync -avz --progress -e 'jms ssh-pipe' \
  ./src/ asset@server:/data/.../dst/
```

报告的失败输出（exit 10）：

```text
jms ssh-pipe: fatal: bridge: read remote stdout: tunnel runtime: asset helper failed:
tunnel runtime: asset helper failed: rpc: helper error (stdin_overflow): stdin queue is full
rsync: [sender] write error: Broken pipe (32)
rsync error: error in socket IO (code 10) at io.c(836) [sender=3.1.3]
```

### 2.2 Issue 中报告的证据

| # | 传输 | 目标 | 负载 | 报告结果 |
|---|---|---|---|---|
| A | `--via tunnel` | NFS `/data` | 40 文件 / 17 MB | 约 4.2 s 后致命 `stdin_overflow`，0 个文件落地 |
| B | `--via tunnel --whole-file` | NFS `/data` | 200 文件 / 92 MB | 13.0 s 时 broken pipe，22 个文件落地 |
| C | 直连 `jms ssh-pipe` | NFS `/data` | 40 文件 / 17 MB | 成功，40/40 文件，39.7 s |
| D | `--via tunnel --bwlimit=200` | NFS `/data` | 40 文件 / 17 MB | 更早失败，2 个文件落地 |
| E1 | `--via tunnel` | NFS `/data` | 1 文件 / 30 MB | 成功，18.9 s |
| F | `--via tunnel` | tmpfs `/dev/shm` | 200 文件 / 92 MB | 成功，200/200 文件，17.6 s |
| G | `--via tunnel` | NFS `/data` | 完整树（约 68 GB） | 约 22 个文件后失败，只有 3 个文件落地 |

issue 还指出 G 中 sender 已完成 `xfr#22` 时目标侧只有 3 个文件，说明**写入侧可以任意落后
于发送侧**；目标 `/data` 并非完全不响应（同一隧道上测过 100 × 0.5 MB 小文件、200 MB
顺序 `dd` 与 `sync`），只是无法承受发送侧的突发。

### 2.3 Follow-up：增量递归是主要触发因素

issue 的 follow-up 评论进一步缩小了触发条件：把目标换成资产本地 ext4 `/var/tmp` 后，
默认 `rsync`（incremental recursion 开启）的完整树上传仍在约 595 个文件后以
`stdin_overflow` 失败。默认增量递归会**交错生成文件列表与传输数据**；远端
`rsync --server` 在写文件（NFS 上还有额外的 open/rename/metadata 延迟）时暂停读取 stdin，
发送侧仍继续把文件列表和数据帧灌入 helper 的 1 MiB 队列，于是队列溢出。慢目标放大这种
落后，但不是唯一条件。

follow-up 中保持 tunnel 模式的对照：

| 传输 | `--no-inc-recursive` | 目标 | 负载 | 报告结果 |
|---|---|---|---|---|
| tunnel | off（默认） | 本地 ext4 `/var/tmp` | 完整树 | 约 595 个文件后致命失败 |
| tunnel | **on** | 本地 ext4 `/var/tmp` | 1217 文件 / 522 MB | **exit 0，0 failures** |
| tunnel | off | NFS `/data` | 200 文件 / 92 MB | 致命失败（见 §2.2） |
| tunnel | off | NFS `/data` | 40 文件 / 17 MB | 致命失败（见 §2.2） |
| tunnel | off | tmpfs `/dev/shm` | 200 文件 / 92 MB | 成功 |

**结论与边界**：

- `--no-inc-recursive` 让 sender 先建完整文件列表、再流式发送数据，在该 1217 文件 / 522 MB
  树上去掉了突发并成功；它是当前 `v1.1.0` 可用的**客户端临时规避**，不是根修复。
- 它不改变“队列满即中止”的机制：issue 明确提醒，单个慢文件仍可能在传输中途卡住 sender
  并把队列灌满；默认增量递归对超大树（本 issue 为 152,235 文件、约 68 GB）本身也更合适，
  不应作为长期要求。
- `--bwlimit` 不是修复。它限制的是平均速率，不改变发送侧的突发/排队行为，也不能让 helper
  在队列满时等待；issue 观察到它反而更早失败。`--whole-file` 同样没有解决问题（证据 B）。
- 后续修复和真机验收应使用**默认的增量递归**（不传 `--no-inc-recursive`），否则等于在
  规避问题本身。

## 3. 复现

### 3.1 本地离线确定性复现（helper RPC 慢消费者）

复现文件：`internal/tunnel/rpc/stdin_backpressure_test.go`（本任务配套的离线回归测试）。
它直接使用 RPC 包内的 `newRPCPair` 测试 harness，经真实本地子进程（`/bin/sh -c`）、真实
pipe 和 `Handler.Serve` 运行，不依赖 JumpServer、网络、钥匙串或真实凭据。

测试场景：

1. `TestStdioSlowConsumerBackpressure`：启动在读取 stdin 前先 `sleep 1` 的远程命令
   （`sleep 1; cat >/dev/null; printf done`），并发读取 stdout/stderr；向 `StdioSession`
   写入 3 MiB（远大于 helper 的 1 MiB 队列窗口）后 `CloseWrite` 并带超时 `Wait`。在未修复
   基线上，`Write` 只返回 `1179648` 字节（约 1.125 MiB）并报 `rpc: session closed`，
   `Wait` 返回 helper 的 `stdin_overflow`。
2. `TestStdioCancelWhileStdinBlocked`：远程 shell 记录自己和子进程的 PID 后 `sleep 10`，
   期间不读 stdin；同样写入 3 MiB 让写方在背压处阻塞，然后取消 `Wait(ctx)`。期望取消后
   `Wait` 及时返回 `context.Canceled`、`Write` 被唤醒并失败、进程组中的 shell 与子进程都
   被清理、`Write` 在取消前**没有**完成（证明背压确实存在）。未修复基线上写方因
   `stdin_overflow` 提前返回，测试在“Write finished before cancellation”处失败。
3. `TestStdioManySmallWritesSlowConsumer`：以 4096 次 1 字节 `Write` 触发同一慢消费者，
   验证实现按字节信用/字节队列工作，而不是旧实现的 32 帧计数（旧队列约 34 字节即溢出）。

**基线命令与预期失败（本环境实测）**（2026-12-29，当前工作树，未修复）：

```bash
CI=1 go test ./internal/tunnel/rpc -run '^TestStdioSlowConsumerBackpressure$' -count=1 -v
```

```text
=== RUN   TestStdioSlowConsumerBackpressure
    stdin_backpressure_test.go:62: Write(3145728 bytes) = (1179648, rpc: session closed), want (3145728, nil)
    stdin_backpressure_test.go:68: Wait: rpc: helper error (stdin_overflow): stdin queue is full
    stdin_backpressure_test.go:71: stdin backpressure failed: status={Code:0 Signal:0} stdout="" stderr=""
--- FAIL: TestStdioSlowConsumerBackpressure (0.01s)
FAIL
```

基线取消测试同样失败：

```bash
CI=1 go test ./internal/tunnel/rpc -run '^TestStdioCancelWhileStdinBlocked$' -count=1 -v
```

```text
stdin_backpressure_test.go:160: stdin Write finished before cancellation (no backpressure):
wrote 1179648 bytes, err=rpc: session closed;
Wait=({Code:0 Signal:0}, rpc: helper error (stdin_overflow): stdin queue is full)
--- FAIL: TestStdioCancelWhileStdinBlocked (0.02s)
```

基线错误码与消息来自 helper 的 `stdin_overflow` 路径；预期且需精确匹配的稳定错误文本是
`rpc: helper error (stdin_overflow): stdin queue is full`。离线复现证明“慢消费者 + 超过
1 MiB 的 stdin”即可触发问题，无需真实 JumpServer/NFS。

**修复后的预期结果**（以下列出必须满足的行为；离线树已复跑，见本节末尾）：

- `TestStdioSlowConsumerBackpressure`：在子进程开始读取前，3 MiB `Write` 可能短暂等待
  credit；子进程开始消费后全部 3 MiB 写入完成（`n == len(payload)`、错误为 nil），
  `CloseWrite` 成功，远端 exit 0，stdout 精确为 `done`，stderr 为空，`Serve` 返回 nil；
  整个过程中不出现 `stdin_overflow`。
- `TestStdioCancelWhileStdinBlocked`：`Write` 在取消前保持阻塞（说明背压已生效而不是提前
  溢出）；`Wait(ctx)` 取消后及时返回 `context.Canceled`，状态非零（进程被取消），
  `Write` 解锁并返回错误，记录的 shell 与子进程 PID 退出，`Serve` 以干净取消/关闭错误
  返回。取消时 helper 的 `controlLoop` 必须仍能读取 `FrameCancel`。
- 同一命令在修复后的树与 `-race`、多次重复下应稳定通过；这些仍只是离线回归证据。

修复实现落地后的当前离线树复跑（2026-12-29）：`TestStdioSlowConsumerBackpressure` PASS
（约 1.03 s）、`TestStdioCancelWhileStdinBlocked` PASS（约 1.02 s），
`ok github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc 2.152s`。该结果来自离线包测试，**不是**
§6.2 的真机验收证据；修复提交若继续修改测试/实现，应在最终提交上重跑。

### 3.2 真实 JumpServer 复现（2026-12-29，TUN-15）

本机配置的真实 JumpServer（server `home`，资产 `home_server`，通过 KoKo tunnel）已用于
真机复现与验证；详细脱敏记录见 `testdata/acceptance/TUNNEL_CHECKLIST.md` 的 TUN-15。

- 基线 `9fa1da1`（本地 CLI 与资产临时 helper 同 revision）快速本地 ext4 场景
  1280 文件/160MiB 默认增量递归成功（约 7s），说明快速盘本身不必然触发旧队列溢出。
- 真实的慢消费者场景：在真实 tunnel 上运行真实 `rsync`，用资产侧临时 `--rsync-path`
  包装器把远端 stdin 消费限速到约 320KiB/s，负载 128 文件/4MiB。基线约 1s 后 exit 10，
  输出与 issue 一致的 `rpc: helper error (stdin_overflow): stdin queue is full` 和 rsync
  broken pipe，远端 0 文件落地。
- 修复构建 `b3e4d79` 在默认 1MiB 窗口下同一慢消费者场景约 13s 完成，exit 0，128 文件
  全部落地且排序 sha256 聚合与本地一致；同一 owner 的快速 1280 文件/160MiB 默认增量递归
  约 8s 完成且哈希一致。用 `--stdin-window 4MiB` 新建 owner 后，资产 helper 命令行确认
  收到 `--stdin-window 4194304`，慢消费者场景再次 exit 0 且哈希一致；非法
  `--stdin-window 65MiB` 在创建前以 exit 2 拒绝。
- **未执行**：真实 NFS v3 目标、68GB/152,235 文件完整树、吞吐/RSS 基准（资产仅有本地
  ext4），不能把本地 ext4 + 限速包装器的结果当作 NFS/全规模验收。

## 4. 根因链路

### 4.1 数据路径总览

`rsync` 通过 `-e 'jms ssh-pipe --via tunnel'` 上传时的完整链路：

```text
本地 rsync sender
  │  stdin/stdout 管道（rsync 协议字节）
  ▼
jms ssh-pipe CLI
  │  bridge.RelayWith: pumpInput 读 stdin（32 KiB 缓冲）→ runtime.Operation.Stdin().Write
  │  runtime credit：CLI 只能先花 256 KiB 初始 credit，用完等 daemon 的 window 帧
  ▼
owner daemon（relayOperation）
  │  本地 Unix socket 帧；stdinCh 有界队列；stdin writer 调用资产侧 stdio 会话的 Write
  │  每成功 Write 一段就归还 runtime credit；这条 credit 只管到“交给下一跳”为止
  ▼
RPC Client（session.Write / sessionBase.writeStdin）
  │  无 credit 等待：把输入切为 ≤32 KiB 的 FrameStdin，写满后继续写下一帧
  ▼
SSH direct-tcpip 通道（KoKo → helper loopback）
  │  通道/内核缓冲 + helper controlLoop 持续读帧
  ▼
helper controlLoop（server_stream.go）
  │  非阻塞 enqueueStdin → stdinCh（基线 32 帧 ≈ 1 MiB）
  ▼
helper stdinWriter → 子进程 stdin pipe（shell → rsync --server）
  │  writeFull 在子进程/NFS 慢时阻塞
  ▼
资产 rsync --server → NFS 目标
```

### 4.2 逐层职责与基线代码证据

以下行号均为 v1.1.0 / `9fa1da1` 基线。

1. **`jms ssh-pipe` 本地桥**：`internal/cli/tunnel_ops.go:237-248` 把一次 tunnel
   `OpStdio` 操作包装为 `bridge.RelayWith` 的 `RemoteProcess`；`internal/bridge/bridge.go:362-391`
   的 `pumpInput` 以 32 KiB 缓冲读取本地 stdin（`copyBufferSize`，`:30-34`），通过
   `writeAll` 写入远端 stdin，读到 EOF 后调用 `closeInput` 半关闭。这个 goroutine 被
   下游阻塞时，本地 rsync 的写管道自然阻塞——这是期望的背压入口。直连路径
   `internal/cli/sshpipe.go:388` 使用同一个 `bridge.Relay`（SSH 版），但中间没有 helper。
2. **CLI↔owner 的 runtime credit（已工作、但只是本跳）**：
   `internal/tunnel/runtime/frame.go:92-101` 定义 `stdinWindowBytes = 256 KiB` 与
   `stdinQueueChunks = 32`；owner 在打开操作时通过 `frameOpenOK` 下发初始
   `StdinWindow`（`internal/tunnel/runtime/server.go:772-781`）。CLI 的
   `operationStdin.Write`（`internal/tunnel/runtime/client.go:619-658`）只按 credit
   最多发 32 KiB 的 `frameStdin`，credit 为零时等待 `frameStdinWindow`、关闭或结束。
   owner 的本地帧读取循环（`server.go:905-987`）在 `:931-949` 强制窗口；stdin writer
   （`:865-903`）调用 `op.Stdin().Write` 成功后归还 credit（`:892-899`）。这样即使
   helper 很慢，owner 的本地帧阅读器也不会被 stdin 堵住，Cancel/Resize 仍可处理。
   **关键限制**：这里“成功 Write”只表示数据交给了下一跳（资产侧 RPC 会话），并不表示
   helper 已写入子进程 stdin；因此 256 KiB credit 会在 RPC 写成功后不断归还，无法阻止
   helper 队列被灌满。
3. **RPC stdio 写侧（缺失的背压）**：`internal/tunnel/runtime/ssh_opener.go:446-519` 为每次
   操作建立一条 `rpc.Client` 连接并调用 `OpenStdio`；`internal/tunnel/rpc/session_stdio.go:124-126`
   的 `Write` 直接进入 `internal/tunnel/rpc/session.go:92-114` 的 `writeStdin`。基线
   `writeStdin` 将数据切成 `ChunkSize = 32 KiB`（`internal/tunnel/rpc/frame.go:47-50`）的
   `FrameStdin`，只要 `FrameWriter.WriteFrame` 还能把帧写进流，就继续发送，**没有等待
   helper 消费的 credit**。输出的方向则不同：`StdioSession` 的 stdout/stderr 由
   `io.Pipe` 提供有界背压（`session_stdio.go:10-17`、`:68-107`）；缺失的正是输入方向。
4. **helper 接收与中止**：`internal/tunnel/rpc/server_stream.go` 的 `controlLoop`
   （`:210-274`）是唯一读取控制帧的循环。收到 `FrameStdin`（`:227-237`）后调用
   `enqueueStdin`（`:131-144`）；队列 `stdinCh` 容量为 `stdinQueueFrames = 32`（`:21-26`、
   `:70-86`）。`enqueueStdin` 使用 `select { case stdinCh <- ...: default: }` 非阻塞入队：
   队列满时不等待，立刻 `sendError(ErrorCodeStdinOverflow, "stdin queue is full")`、`cancel`
   并退出 `controlLoop`。`FrameStdioEOF` 走 `enqueueStdinEOF`（`:146-158`），队列满时同样
   报 `stdin_overflow`。错误码定义在 `internal/tunnel/rpc/protocol.go:62`，错误文本格式化在
   `:119-133`。
5. **helper 慢消费与进程组清理**：`stdinWriter`（`server_stream.go:160-184`）逐块
   `writeFull` 到子进程 stdin pipe；子进程/NFS 慢时它阻塞在 `writeFull`，队列随即填满。
   `runStream` 的 abort 路径（`:355-363`）在 `errStdinOverflow` 后终止整个进程组、关闭
   pipe，并发送 EXIT；`outcome`（`:291-305`）把 `stdin_overflow` 映射为协议错误。客户端
   `pump` 收到 ERROR 帧（`session_stdio.go:95-97`）后以 `ServerError` 结束会话，runtime
   经 `normalizeRPCError` 包装为 helper 失败，`ssh-pipe` 输出 fatal 行；远端 rsync 退出后
   本地 rsync 写管道得到 EPIPE/broken pipe。

### 4.3 为什么直连成功、tunnel 失败

- 直连 `jms ssh-pipe` 的 stdin 经 `bridge.Relay` 直接写入 x/crypto/ssh 的 exec 通道；
  SSH 通道窗口流控在远端不读时阻塞 `channel.Write`，背压一路传回 `pumpInput` 和 rsync。
  没有“接收队列满 → 协议错误”的中间层。
- tunnel 路径在 owner 与 helper 之间多了一层 RPC。helper 的 `controlLoop` 必须持续读取
  控制帧（CANCEL、PING、RESIZE、stdin EOF），所以基线选择非阻塞入队；但它把“输入队列满”
  从普通的暂时背压升级成致命的 `stdin_overflow`，并清理整个操作。runtime 的 256 KiB
  credit 位于本地 hop，无法替代缺失的 helper RPC credit。
- 因此同一个慢 NFS 目标在直连时表现为“变慢但继续”，在 tunnel 时表现为“1 MiB 突发后
  中止”。

### 4.4 为什么快目标/单大文件成功，慢目标/多小文件失败

- tmpfs 或本地快盘上，helper 的 `stdinWriter` 能及时排空队列，发送侧的突发被迅速消化，
  32 帧队列很少被填满（证据 F）。
- 大量小文件会放大每个文件的 open/rename/metadata 开销与 rsync 文件列表消息量；NFS 的
  元数据与写入延迟（issue 中 `wsize=1MiB`）可能让子进程间歇停止读取 stdin。发送侧在
  本地磁盘上继续按自己的速度产出，1 MiB 的用户态队列很容易在目标停顿期间被灌满。
- 单文件（证据 E1）没有重复的按文件元数据停顿，同一文件持续打开并流式写入，消费更连续，
  所以 30 MB 单文件可以成功；这不证明队列机制安全。
- 默认增量递归进一步放大了这种错位：它把“生成文件列表”和“传输文件数据”交错在同一
  stdin 流中；当远端 rsync 在写操作上停顿时，sender 仍会继续生成列表/数据帧。关闭增量
  递归后（`--no-inc-recursive`）先完成列表阶段再进入数据阶段，本次 1217 文件树不再触发
  队列溢出，但慢文件仍可能在中途造成同样的堆积。

### 4.5 为什么增大队列/阻塞 enqueue 都不是完整的根因修复

- **仅增大静态队列**（issue 建议的 16–64 MiB 或可调队列）：只是把“何时溢出”推迟到更大
  的落后量；每活动操作都要占用更多 helper 内存，突发仍可能超出，且队列满仍然中断长传输。
  它不能把慢消费者变成背压。
- **在 `enqueueStdin` 里阻塞等待队列空位**（issue 第一版建议）：虽然能让现有 client 等待，
  但会阻塞 `controlLoop` 本身；此时 CANCEL、PING、RESIZE 都排在队列空间之后，若子进程在
  NFS 上长时间卡住，客户端取消可能一直得不到处理。它把“数据背压”错误地施加到了控制
  平面。控制循环必须保持非阻塞。
- **`--bwlimit`**：只改变平均发送速率，不改变队列满即中止；issue 中甚至更早失败。
- **`--no-inc-recursive`**：成功的临时规避（见 §2.3），但要求用户改变 rsync 行为，且单个
  慢文件仍可触发；默认增量递归对超大文件树仍是更好的选择。修复发布前继续作为已知可用
  的 workaround 记录。

## 5. 优化方案

### 5.1 目标与约束

1. 对遵守协议的 client，慢消费者只产生背压/等待，**不再**因为暂时无队列空间而中止 stream。
2. helper 的 `controlLoop` 永远不因 stdin 满而阻塞：CANCEL、PING、RESIZE 保持响应。
3. helper 与 daemon 的每活动操作内存有明确上界，不引入无界缓冲，不随传输总量增长。
4. 默认行为对 legacy client/helper 保持兼容；不破坏 `ProtocolVersion = 2` 和现有构建身份规则。
5. 取消/关闭时所有等待者及时唤醒，进程组清理语义不变。
6. 只做必要的最小修复；窗口调优作为后续吞吐优化，不作为正确性前提。

### 5.2 主方案：helper RPC 的按字节 credit 背压（可选协商）

核心思想：数据帧的发送权由 helper **实际写入子进程 stdin 的字节数**决定。client 不再按
“我能写进 SSH 流”持续发送，而是按 helper 授予的字节 credit 发送；credit 用尽时阻塞
`Write`。helper 的 `controlLoop` 继续非阻塞读取帧，只把数据放进有界队列；由于遵守协议的
client 的未完成字节数被 credit 限制，队列不会被正常生产者填满。

#### 5.2.1 协商与线协议

| 方向 | 内容 | 语义 |
|---|---|---|
| client → helper `HELLO` | 可选 JSON 字段 `stdin_flow_control: true`（`omitempty`） | 仅对接受 stdin 的操作（`stdio`、`pty`、`sftp`）请求流控；`exec` 不请求 |
| helper → client `ACK` | 可选 JSON 字段 `stdin_window: <N>`（字节，`omitempty`） | 仅在 client 请求且 helper 支持该操作时非零；表示初始 credit。缺省/0 表示未协商，退回 legacy 无 credit 行为 |
| helper → client 新帧 | `FrameStdinWindow`（帧类型 14，JSON 载荷 `{"bytes": N}`） | 在 helper 成功把 N 字节写入子进程 stdin 后归还 credit；仅协商成功后发送 |
| helper → client 新帧 | `FrameStdinClosed`（帧类型 15，空载荷） | 远端进程关闭了 stdin（helper 写子进程 stdin 失败）时通知 client；仅协商成功后发送，用于立即唤醒被 credit 阻塞的 `Write`（错误 `ErrStdinClosed`），不终止仍可输出/退出的进程 |

基线帧类型到 13（`FrameStdioEOF`）；新帧为 14/15，需同步扩展 `validFrameType` 与
`frameTypeName`。`ProtocolVersion` **保持 2**，不新增启动能力项，也不新增启动协议字段。

为什么不需要 version bump：

- 新增字段都是 JSON 可选字段；旧 Go 实现的 `encoding/json` 会忽略未知字段，新 client 对
  没有 `stdin_window` 的 ACK 退回 legacy，不把 0 当成“零窗口”死锁。新 helper 只在 client
  请求时返回窗口并发送新帧，旧 client 不会请求，也不会收到未知帧。
- 真实 tunnel 的三方本就要求 `Version`+`Revision` 严格相等（helper announcement 与本地
  owner/CLI 构建校验），混版本在建立隧道前就会被拒绝；这里的可选协商是为协议层的健壮/
  可测试兼容，而不是提供跨版本 tunnel 支持。若未来需要改变既有字段语义，则应提升协议版本。
- client 必须校验 ACK 的窗口值非负且不超过实现的合理上限；helper 的 `STDIN_WINDOW` 帧
  更新也必须为正数，且累计未消费 credit 不得超过协商窗口（防止错误/恶意 peer 造成
  credit 溢出或 client 无界发送）。当前实现设置有校验上限（见 §5.3）。

兼容矩阵（混版本的行在真实 tunnel 中会被构建身份校验提前拒绝，但 RPC 层保持优雅退化）：

| client | helper | 结果 |
|---|---|---|
| 新（请求流控） | 新 | ACK 返回窗口；credit 背压生效；慢消费者可继续 |
| 新（请求流控） | 旧 | 旧 helper 忽略 `stdin_flow_control`，ACK 无 `stdin_window`；新 client 退回 legacy，仍可能 `stdin_overflow` |
| 旧（不请求） | 新 | 无流控请求；新 helper 不发送窗口帧，沿用非阻塞队列 + 溢出保护，旧 client 仍可能溢出 |
| 旧 | 旧 | 当前 v1.1.0 行为 |

#### 5.2.2 Helper 侧

- 保留 `enqueueStdin` 与有界 stdin 队列的非阻塞设计，`controlLoop` 不等待 stdin 空间；
  `CANCEL`、`PING`、`RESIZE` 仍由同一循环及时处理。
- helper 的入队缓冲改为**按字节有界**的 stdin 队列（上限 `stdinWindowBytes`，当前
  1 MiB），不再按帧数计：遵守 credit 的 client 可以发送大量小帧（例如交互按键或 rsync
  的小块协议写入），按帧数限制会在它用完 1 MiB 字节窗口前就溢出。half-close 标记不占用
  缓冲区空间（用独立标记记录并唤醒 writer），因此 client 即使先用满 1 MiB 窗口再
  `CloseWrite`，EOF 也能入队，不会被误报 `stdin_overflow`。legacy/不遵守 credit 的 peer
  同样受 1 MiB 字节上限保护，超限时继续发送 `stdin_overflow` 并取消；即使发送最大
  1 MiB 的帧也不能突破该上界（基线按 32 帧计，手工大帧理论上可堆到 32 MiB）。队列内部
  是惰性增长的环形缓冲，跨帧复用并在需要时增长到不超过 1 MiB，避免大规模传输中每
  32 KiB 帧都产生一次堆分配；runtime daemon 的 256 KiB relay 队列采用同样结构。
- 在 `stdinWriter` 中，只有 `writeFull` 把出队字节成功写入**子进程 stdin 的 pipe** 后，
  才通过 `FrameStdinWindow` 归还该块字节数的 credit；不能在出队时归还，也不能在帧入队/
  写入 SSH 流时归还。这样真正的消费进度（子进程/pipe 的接收能力）才传回 client。
- 写子进程 stdin 失败（远端关闭 stdin 但进程仍存活/仍在输出）时，协商会话发送
  `FrameStdinClosed` 并停止 stdin writer；此后迟到的 stdin 字节被丢弃（不无限入队），
  进程仍可继续输出并正常发送 EXIT。未协商的 legacy 会话不发送该帧，维持旧行为。
- `runStream` 在正常退出与 abort 路径都会先停止 stdin writer 并**有界等待**其结束，再发送
  `EXIT`；`grantStdin` 也检查 stdin stop 状态，避免在 `EXIT` 之后发出 credit 帧。等待有
  `defaultDrainGrace` 上界，不会让 EXIT 无限推迟。
- 初始窗口由 helper 在 `ACK` 前确定；协商失败/未请求时不发送任何窗口帧。helper 发送
  credit 的消息必须来自 `stdinWriter`（或至少不在 `controlLoop` 中同步等待网络写），避免
  `controlLoop` 被写阻塞。当前 `FrameWriter` 串行化所有帧写；`stdinWriter` 写 credit 帧
  时不能阻塞控制帧的读取（读取与写入是不同 goroutine，读路径保持独立）。
- 不改变输出方向：stdout/stderr 仍由 `pumpOutput` 阻塞写帧，客户端并发读 stdout/stderr
  产生端到端背压。

#### 5.2.3 Client 侧

- 会话基类（`sessionBase`）保存协商窗口、当前 credit、唤醒信号与停止信号；`HELLO` 在
  `OpenStdio`/`OpenPTY`/`OpenSFTP` 中携带 `stdin_flow_control: true`，`handshake` 的 ACK
  把 `stdin_window` 传入会话构造。窗口为 0（旧 helper）时保持原有 legacy 路径。
- `writeStdin` 在每个 ≤32 KiB 的 `FrameStdin` 之前等待/扣减 credit；credit 不足时在唤醒
  信号上等待，**等待期间不持有 `FrameWriter` 的锁**，以便 pump 能处理
  `FrameStdinWindow`、PING/EXIT，其他 goroutine 也能发送 CANCEL/RESIZE。
- `sessionBase` 用 `stdinWriteMu` 串行化 `Write` 与 `CloseWrite`：`CloseWrite` 等待在途
  `Write` 完成后再发送 `FrameStdioEOF`（避免 EOF 越过未发送数据），`Write` 在
  `CloseWrite` 之后返回 `ErrSessionClosed`。`Close`/会话结束不等待该锁，通过
  `stdinStop`/`done` 唤醒被 credit 阻塞的写端。helper 侧收到 `FrameStdioEOF` 后的
  `FrameStdin` 按协议违规处理。
- 各会话的 pump（stdio/pty/sftp）识别 `FrameStdinWindow` 并把字节数加回 credit；遇到
  legacy 会话收到窗口帧、负/零 credit、超过协商窗口的 credit、或 JSON 畸形时按
  `ErrProtocol` 结束会话。`FrameStdinClosed` 标记 stdin 写错误并立即唤醒等待者（返回
  `ErrStdinClosed`），但会话继续等待输出与 EXIT。
- 会话结束/关闭时（完成、EXIT/ERROR、`Close`、带 ctx 的 `Wait` 取消后宽限结束）必须唤醒
  所有等待 credit 的 `Write`：`markClosed`/`done` 关闭或 signal 唤醒并让 `Write` 返回
  `ErrSessionClosed`/相应取消错误。不能出现“pump 已结束、`Write` 永远等 credit”的泄漏。
- `CloseWrite`/EOF 必须排在已接受的所有 stdin 数据帧之后。`jms ssh-pipe` 路径中
  `bridge.pumpInput` 是唯一写 stdin 的 goroutine，写完才 `closeInput`（EOF），
  `operationStdin.Close` 也通过写锁串行化 EOF（runtime/client.go:660-678）；RPC 会话层
  现在用 `stdinWriteMu` 同样串行化 `Write`/`CloseWrite`。`Close`/取消路径不获取该写锁，
  而是通过 stop 信号唤醒等待者，避免取消与 credit 等待互相卡住。
- 取消流程沿用现有协议：`Wait(ctx)` 取消时发送 `FrameCancel`，最多等
  `ClientConfig.CancelGrace`（默认 2 s，`client.go:14-17`、`:84-89`）接收 EXIT，超时则
  关闭流；因为 helper 的 `controlLoop` 没被 stdin 阻塞，它能在队列满/credit 耗尽时及时
  读到 CANCEL 并清理进程组。credit 等待被关闭/结束唤醒后，`Write` 返回错误但不影响已
  在进行的取消结果。

#### 5.2.4 端到端背压（与 runtime 256 KiB 窗口的关系）

新链路中，各层协同如下：

```text
helper credit 耗尽
  → rpc.StdioSession.Write 等待 FrameStdinWindow
  → owner daemon 的 stdin writer 阻塞（不再归还 runtime credit）
  → runtime client 的 256 KiB credit 耗尽，operationStdin.Write 等待
  → jms ssh-pipe 的 pumpInput 停止读取本地 stdin
  → rsync 写管道阻塞
```

恢复方向相反：helper 的子进程消费 stdin → helper `writeFull` 成功并发送 credit → RPC
`Write` 继续 → daemon 归还 runtime credit → CLI 继续读取 rsync。runtime 的 256 KiB
窗口**保持现状**：它只负责本地 CLI↔owner hop，边界是本地 Unix socket（低延迟），不是
慢 NFS 的瓶颈；它保证 owner 不被 stdin 堵住本地帧阅读器，取消/resize 仍可处理。两层
credit 都保留，正确性由 helper RPC credit 补全，而不是靠增大 runtime 窗口。

### 5.3 窗口与内存权衡

- **默认 helper 窗口 1 MiB（32 × 32 KiB 块）**：与基线在 32 KiB 分块下的 1 MiB 队列预算相同；
  修复前的问题是“满了就中止”，修复后同样是约 1 MiB 的未完成数据上限，但超限时 client
  等待而不是失败。对遵守 credit 的 client，helper 侧未写入子进程的 stdin 数据有约 1 MiB
  的明确上界（加切片/写入缓冲开销）；每个活跃的 stdin 操作独立占用，不随总传输量增长。
- **不采用 16–64 MiB 静态大队列**：issue 的 16–64 MiB 建议能降低触发概率，却增加每个
  活动操作的 helper 内存、仍会在更大的停顿下溢出并中止；它没有把“消费进度”反馈给
  sender。真正的背压让高延迟链路只需足够的在途字节（吞吐 ≈ 窗口 / RTT），而不需要
  预先吸收整个传输。若后续基准表明 1 MiB 限制了高 BDP 链路上的吞吐，可在保持背压前提下
  调大窗口（helper 的 `stdin_window`，以及客户端允许上限）；默认值先保守。
- **校验上限**：client 侧对 ACK/`STDIN_WINDOW` 的窗口值做上限校验；当前实现
  `MaxStdinWindow` 等于 helper 的 1 MiB 窗口（`stdinWindowBytes`），它只是协议校验
  上界，不是额外的默认缓冲，防止畸形/恶意 helper 令 credit 无限累积。后续若调大窗口，
  需同步调整两端共享的常量/上限与内存说明（tunnel 三方本就同构建）。
- **legacy 队列上界**：不协商 credit 的 peer 仍受同一个 1 MiB 字节队列限制（不按帧数
  放大）；队列是 `[]byte` 缓冲，另有每轮最多 32 KiB 的写入临时缓冲与切片开销。相对基线
  “32 帧、每帧最大 1 MiB（极端理论上 32 MiB）”，该上界反而收紧了。
- **已保留的调优参数**：`jms tunnel up --stdin-window SIZE` 与
  `jms serve --stdin-window SIZE`（默认 `1MiB`，可选 `32KiB`..`64MiB`，支持
  `512KiB`/`4MiB` 等二进制后缀；值非法为用法错误）。它只调整 helper RPC 字节信用窗口
  与 helper 队列上限，创建 owner 时生效，已存在 owner 需先 `down` 再用新参数 `up`；
  runtime 本地 CLI↔owner 的 256KiB 窗口仍是独立量，不新增第二个混淆开关。窗口调大只
  影响每活动操作的 helper 内存/突发容忍度，不改变正确性；默认值保持 1MiB，后续仍可基于
  真机高延迟/慢 NFS 基准决定是否调整默认值。客户端 ACK 接受上限 `MaxStdinWindow=64MiB`
  与默认值拆分，调大窗口不会被旧 1MiB 校验拒绝。

### 5.4 诊断与错误处理

- 对协商成功且遵守 credit 的 client，暂态“队列满”由 client 等待 credit 消除，不再产生
  `stdin_overflow`；helper 只有在 peer 没协商流控或违反 credit 导致队列溢出/协议错误时
  才中止。
- 保留稳定错误码 `stdin_overflow` 与现有文本 `stdin queue is full`（`protocol.go:62`、
  `server_stream.go:234`），避免破坏已有诊断契约；可选地在错误消息/运行日志中说明
  “未协商 stdin flow control”以帮助定位旧版本，但消息不得包含 stdin 内容、命令输出或
  token，且不默认刷屏日志。
- 畸形 `STDIN_WINDOW`/超出协商窗口的 credit 按 `ErrProtocol` 处理（不是 `stdin_overflow`），
  让测试能区分“队列保护触发”与“对端协议错误”。
- 远端关闭 stdin 通过 `FrameStdinClosed`/`ErrStdinClosed` 表达；它只影响 stdin 写端，
  不把进程后续 stdout/EXIT 丢掉。legacy 会话没有该通知，旧行为不变。
- 不新增 `tunnel status --json` 字段：状态 schema 已稳定；本次仅在内部测试/日志观察窗口，
  若未来要暴露窗口/credit 指标需单独评估兼容性。

### 5.5 为什么不选择阻塞 `enqueueStdin`

issue 的首版建议是让 `enqueueStdin` 在 `select` 中等待 `cancelCh`。这会解决旧 client
的等待问题，但会让 `controlLoop` 在队列满时停止读取所有后续帧：

- `FrameCancel` 无法及时读取；helper 只有在自身 ctx 取消或进程退出时才可能清理，客户端
  依赖 `CancelGrace` 超时关闭。若子进程卡在 NFS I/O 上，可能一直无法取消。
- `FrameResize`、PING/PONG 同样被阻塞，PTY 交互会出现卡顿。
- 数据背压被施加到控制平面，与“控制帧可越过数据流控”的既有本地协议设计（runtime
  `frame.go:92-101`）不一致。

因此保留 `controlLoop` 的非阻塞读取，用 client 侧 credit 等待替代 helper 侧阻塞入队；
队列满仅作为 legacy/违规 peer 的保护。若未来在 helper 端增加“超出 credit 的显式拒绝”
（提前于队列满）也只是协议违规防护，不应让正常 client 走进该分支。

### 5.6 兼容、发布与 workaround

- **不能只改一侧**：tunnel 要求本地 CLI、owner（由 CLI 自身二进制以隐藏 daemon 启动）与
  资产 helper 的 `Version`+`Revision` 完全一致（`internal/buildinfo`）。修复必须用同一
  干净 revision 重建本地 CLI/owner 和资产 helper；只更新本地或只更新 asset 都会在
  helper announcement / owner daemon 校验处不兼容。owner 是 CLI 重新执行的进程，升级
  本地二进制后旧 owner 需按正常 `tunnel down`/idle 退出后再启动新 owner（新构建只要
  本地线协议仍为 1，也可显式 down 旧 owner）；`jms` 不会自动上传 helper，资产侧安装是
  运维步骤。本地 CLI 与 owner 之间是同一可执行文件，天然匹配。
- 升级前（包括当前已发布的 `v1.1.0`）用户仍可用：

  ```bash
  rsync -avz --no-inc-recursive -e 'jms ssh-pipe --via tunnel' ./src/ asset:/dest/
  ```

  这是临时 workaround，不是本修复的替代品；issue 已确认 1217 文件 / 522 MB exit 0，
  但单个慢文件或中途停顿仍可能触发 1 MiB 队列溢出，且默认增量递归被关闭。
- 发布说明应明确：修复需要同时部署匹配的本地 CLI/owner/资产 helper；旧版本组合仍可能
  出现 `stdin_overflow`，`--no-inc-recursive` 只是过渡手段；不要建议把静态大队列或
  `--bwlimit` 当作修复。
- 协议兼容策略见 §5.2.1；`ProtocolVersion` 仍为 2，状态字段与现有 CLI 参数不变。新
  stream 帧只在协商后发送，旧 peer 不请求时不会看到。

### 5.7 预计修改位置

| 文件 | 变更（符号/主题） |
|---|---|
| `internal/tunnel/rpc/frame.go` | 新增 `FrameStdinWindow`（14）、`FrameStdinClosed`（15）、类型校验与名称 |
| `internal/tunnel/rpc/protocol.go`、`stdin_window.go` | `helloMetadata.StdinFlowControl`、`ackMetadata.StdinWindow`、窗口帧 payload、`ErrStdinClosed`、默认/最小/最大窗口常量、`ParseByteSize`/`ParseStdinWindow`/`ValidateStdinWindow` |
| `internal/tunnel/rpc/client.go` | `OpenStdio`/`OpenPTY`/`OpenSFTP` 请求流控并把 ACK 窗口传给会话；校验 ACK 窗口 |
| `internal/tunnel/rpc/server.go`、`server_ops.go` | `ServerConfig.StdinWindow`（默认 1MiB，校验范围）；按操作和协商结果在 ACK 中返回初始窗口；传递是否启用流控 |
| `internal/tunnel/rpc/server_stream.go` | 1 MiB 窗口与字节有界 `stdinQueue`、`stdinWriter` 写成功后的 credit 归还、`FrameStdinClosed`、EXIT 前停止/等待 stdin writer；保持非阻塞 `controlLoop` |
| `internal/tunnel/rpc/session.go` | `sessionBase` credit 记账、等待/唤醒、关闭唤醒、`stdinWriteMu` 写序、窗口/关闭帧解析与校验 |
| `internal/tunnel/rpc/session_stdio.go`、`session_pty.go`、`session_sftp.go` | 构造时接收窗口；pump 处理 `FrameStdinWindow`/`FrameStdinClosed`；`CloseWrite` 通过 sessionBase 串行化；finish 先标记关闭再通知 done |
| `internal/tunnel/runtime/server.go`、`frame.go` | daemon 的 stdin relay 也改为按字节有界队列（256 KiB 上限），避免小帧占满槽位阻塞本地控制帧读取；按实际写入字节归还 runtime credit，处理 partial write |
| `internal/tunnel/helper/helper.go`、`internal/cli/serve.go`、`internal/cli/tunnel.go` | helper `Config.StdinWindow` / `--stdin-window`；`tunnel up --stdin-window` 解析并传给 helper；`--stdin-window` 不改变 status schema |
| `internal/tunnel/rpc/stdin_backpressure_test.go` | 慢消费者（3 MiB / 4096 次 1 字节写）与取消回归（见 §3.1） |
| `internal/tunnel/rpc/stdin_flow_test.go` | 写序、远端关闭 stdin、legacy 协商/退回、非法 ACK 窗口等协议边界测试 |

`internal/tunnel/runtime` 的 256 KiB credit 常量/协议保持现状，但 daemon 内部 stdin relay
从 32 帧槽位改为等上限的字节队列（正确性修复，非窗口调优）；是否增加窗口调优属于后续
基准验证。`internal/bridge` 与 CLI 的 ssh-pipe 行为、退出码、stdout 协议纯净性保持不变。

## 6. 回归测试与验证计划

### 6.1 自动化回归（离线，不是验收证据）

1. **本 issue 的确定性复现测试**（`internal/tunnel/rpc/stdin_backpressure_test.go`，task-1）：
   - `TestStdioSlowConsumerBackpressure`：基线失败，修复后 3 MiB stdin 在子进程停顿 1 s
     后完整送达、exit 0、stdout 精确 `done`。
   - `TestStdioCancelWhileStdinBlocked`：取消时 `Write` 仍阻塞、`Wait(ctx)` 及时取消、
     `Write` 被唤醒、shell 与子 shell PID 被清理；验证控制循环不被背压卡住。
   - `TestStdioManySmallWritesSlowConsumer`：4096 次 1 字节 `Write` 针对同一停顿消费者，
     验证队列按字节而非帧槽位计数（旧 32 帧队列会在约 34 字节处溢出）。
   - 基线命令与结果见 §3.1。修复后重跑：

     ```bash
     CI=1 go test ./internal/tunnel/rpc \
       -run '^(TestStdioSlowConsumerBackpressure|TestStdioCancelWhileStdinBlocked|TestStdioManySmallWritesSlowConsumer)$' \
       -count=1 -v
     ```

2. **协议/会话单元测试**（已实现于 `internal/tunnel/rpc/stdin_flow_test.go` 与既有测试）：
   - 写序与半关闭：`TestStdioWriteAfterCloseWriteRejected` 验证 `CloseWrite` 幂等、
     `CloseWrite` 后 `Write` 返回 `ErrSessionClosed`；`TestStdioCloseWriteWaitsForBlockedWrite`
     验证 `CloseWrite` 等待 credit 阻塞中的在途 `Write`，EOF 不越过数据。
   - 远端关闭 stdin：`TestStdioRemoteClosesStdinWakesWrite`（`exec 0<&-; sleep 1; printf done`）
     验证阻塞 `Write` 以 `ErrStdinClosed` 返回，同时 stdout/EXIT 仍正常完成。
   - legacy 兼容：`TestServerLegacyClientNoStdinWindow`（raw HELLO 不请求流控）验证 ACK
     `stdin_window=0` 且线路上不出现 14/15 帧；`TestClientLegacyFallbackWithoutAckWindow`
     验证新 client 遇到无 `stdin_window` 的 ACK 退回无 credit 写路径。
   - ACK 校验：`TestClientRejectsInvalidStdinWindow` 覆盖负值、超过 `MaxStdinWindow`、
     以及无 stdin 的 `exec` 携带窗口等 `ErrProtocol`。
   - pump/会话边界：`FrameStdinWindow`/`FrameStdinClosed` 的 legacy/非法窗口/超协商窗口
     校验由 `sessionBase` 处理；既有 `stdio_test.go`/`sftp_test.go` 的 echo、half-close、
     大流量 full-duplex、取消清理等测试继续通过。
   - `TestStdinQueueByteBoundedAndWraps` 覆盖 helper 字节环形队列的回绕、字节上限与
     half-close 标记。
   - `TestParseByteSizeAndStdinWindow`、`TestServerStdinWindowNegotiation` 与
     `TestHelperConfigPassesStdinWindow` 覆盖 `--stdin-window` 解析/边界、ACK 自定义窗口
     与 helper 参数传递；全量离线测试通过。
   - 已用 `-race -count=5` 重跑上述 10 个新增/握手测试，全部通过（见 §6.1.4）。

3. **runtime / bridge / helper 既有回归**：
   - `internal/tunnel/runtime/daemon_test.go:1125` 的
     `TestLargeStreamsBackpressureAndFlowControl` 已覆盖经 daemon 的 1.25 MiB stdin
     echo 与 credit 双向背压；新增 helper credit 后仍通过。
   - 新增 `internal/tunnel/runtime/stdin_relay_test.go`：
     `TestStdinRelayQueueByteBounded` 验证 daemon relay 队列按字节限额且 EOF 不占空间；
     `TestStdioSmallWritesCancelResponsive` 验证大量 1 字节帧 + 阻塞 helper stdin 时
     `Cancel` 仍能及时被 daemon 处理（旧 32 槽位队列会卡住本地控制帧读取）；两者
     `-race -count=5` 通过。
   - `internal/tunnel/runtime/ssh_e2e_test.go`（本地 fake KoKo；不是真实验收）、
     `internal/tunnel/helper` 的启动/关闭测试、`internal/bridge` 与 `internal/cli` 的
     ssh-pipe 参数/退出语义测试全部保持通过。CLI 契约、退出码、stdout 只含协议字节不变。

4. **本环境实际执行的检查与结果**（2026-12-29，离线；不是真机验收）：

   ```bash
   gofmt -l .
   go vet ./...
   CI=1 go test ./...
   CI=1 go test -race ./internal/tunnel/...
   ```

   实际结果：
   - `gofmt -l .` 无输出；`go vet ./...` 通过。
   - 最终 `CI=1 go test ./... -count=1` **全部包通过**（含 PTY 用例）。早期受限沙箱环境
     曾因禁止 `/dev/ptmx` 只能跳过 PTY 用例（基线主线同样报 `open /dev/ptmx: operation not
     permitted`，与本次改动无关）；在允许真实本地 PTY 的环境下完整套件已通过。
   - 最终 `CI=1 go test -race ./internal/tunnel/... -count=1` 通过（helper/rpc/runtime
     三包，含 PTY）。
   - 新增/握手 10 个 RPC 测试 `-race -count=5`：通过（28.8 s，无竞态/无 flake）；
     runtime 的 2 个新增 relay 测试 `-race -count=5`：通过（2.2 s）。
   - 本环境 `GOCACHE` 因沙箱限制指向临时目录（如 `/tmp/jms-go-cache-repro`），不影响代码
     仓库；CI 上按正常 GOCACHE 运行即可。
   - 注意：离线测试覆盖的是 helper RPC/runtime 的确定性慢消费者与取消路径，**不**覆盖
     真实 NFS 元数据/刷写、KoKo/SSH 缓冲、152,235 文件级树或真实 JumpServer 审计行为；
     真实 KoKo + 慢消费者 rsync 验证见 TUN-15，其余 NFS/全规模项仍 NOT RUN（§6.2）。
     离线通过不能被引用为 NFS/全规模真机验收。

### 6.2 真机验收清单（TUN-15 部分执行）

2026-12-29 已使用授权配置的真实 JumpServer/KoKo/资产执行 TUN-15（本地 CLI、owner 与
临时资产 helper 匹配构建）；结果已记入
[TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)。资产只有本地 ext4、
没有 NFS，因此 NFS/68GB 全树/内存基准仍为 NOT RUN，不能把本地 ext4 + 限速包装器的
PASS 当作 NFS 或全规模验收。

| 编号 | 检查项 | 步骤摘要（实际命令按授权环境调整） | 通过标准 | 当前状态 |
|---|---|---|---|---|
| L1 | 匹配构建与链路就绪 | 用同一干净修复 revision 构建本地 `jms` 与资产 helper；核对 `--version`、版本/revision；启动或复用 tunnel 后 `jms tunnel status --json` | CLI/owner/helper 的 version+revision 相同；`compatible: true`；`protocol_version: 1`、`helper_protocol_version: 2`；无 token/cookie 泄漏 | **PASS（TUN-15；基线 `9fa1da1` 与修复 `b3e4d79` 均验证）** |
| L2 | 慢 NFS + 多小文件、默认增量递归 | 在 issue 等价 NFS 或同等慢目标上，`rsync -avz -e 'jms ssh-pipe --via tunnel' ./src/ asset:/unique/path/`，**不传** `--no-inc-recursive`、不传 `--bwlimit`；先 40 文件/17 MB，再 200 文件/92 MB（或授权规模） | rsync exit 0；无 `stdin_overflow`、无 broken pipe；远端文件数与字节/校验和一致；stdout 仅 rsync 协议字节 | **NOT RUN（NFS 不可用）**；等价的真实 tunnel 慢消费者场景基线 FAIL、修复 PASS（TUN-15） |
| L3 | 大文件树（默认增量递归） | 使用约 68 GB / 152,235 文件（或经授权的代表性子集/完整 DVC cache 树）重复 L2；可先记录阶段耗时 | 完整完成、远端文件数与字节匹配、无中断；不得以 `--no-inc-recursive` 替代 | **NOT RUN（资产仅有本地 ext4，未跑 68GB/152k 规模）** |
| L4 | 本地 ext4 对照回归 | 对本地快盘 `/var/tmp` 的完整树执行默认增量递归上传（issue follow-up 中约 595 文件即失败的场景） | 不再出现 `stdin_overflow`；exit 0；文件数/字节一致 | **PASS（TUN-15：修复构建 1280 文件/160MiB 默认增量递归 exit 0，哈希一致；慢消费者包装器场景基线 FAIL 修复 PASS）** |
| L5 | 取消/中断清理 | 在 L2/L3 传输中途 Ctrl-C/信号中断 `rsync`（勿影响既有无关进程）；检查资产侧无遗留 `rsync --server`/子进程组，owner 仍可用 | 本次操作及时结束；进程组清理；`tunnel status --json` 的 `active_operations` 回到 0；后续新上传成功 | **NOT RUN（未在真机传输中途中断；离线取消测试通过）** |
| L6 | 操作计数与审计 | 记录 L2/L3 前后的 `tunnel status --json`；如验证复用，按 TUN-12/TUN-13 方法在操作窗口前后检查 `stdio_count` 与 `sessions`/`logins`；必要时先 `jms cache clear` | 每次 `ssh-pipe` 只增加一次 `stdio_count`（与 TUN-13 语义一致）；复用操作不增加资产会话/平台登录（窗口与分页证据完整）；无额外 owner 登录；仅作诊断/计数核对 | **NOT RUN（未做固定窗口审计；仅观察到 stdio_count 增长）** |
| L7 | 内存与观测 | 大文件树传输期间采样本地 CLI、owner、资产 helper 的 RSS；检查日志/错误输出；对比传输前后 | helper 内存有界且不随传输文件数/总量线性增长；无 `stdin_overflow`；日志无 payload/token；CLI/owner 无异常增长 | **NOT RUN（未采集 RSS/吞吐基准）** |
| L8 | 发布过渡 workaround（可选对照） | 在旧构建或未升级环境执行 `rsync --no-inc-recursive` 已知用例；修复构建上确认不传该参数也成功 | 旧环境记录仍为 workaround；新构建默认增量递归成功；不把旧构建的 workaround 当作修复验证 | **PASS（修复构建不传 `--no-inc-recursive` 的 L4 场景成功；旧构建 workaround 未在本轮重跑，沿用 issue 报告证据）** |

真实执行结果以 TUN-15 为准；L2/L3/L5/L6/L7 仍是 NOT RUN，不得用本地 ext4/限速包装器
替代 NFS 与全规模结论。

### 6.3 记录与证据要求

- 离线测试结果只记在开发/CI 记录和本文的离线段落；真机结果按 AGENTS.md 记入
  `TUNNEL_CHECKLIST.md`（英文、注明 revision/环境/脱敏证据），不在本文伪造或替代。
- 真实运行只清理本次生成的**精确唯一**远端路径；不得触碰既有 NFS/DVC 数据或用户配置。
- 凭据只经环境变量/授权配置进入；任何命令输出、日志、文档都不能包含 token、cookie、
  密码或 OTP secret。issue 中的 host/alias 信息在本仓库语境下保持脱敏/泛化。
- SKIP 或缺失凭据记 BLOCKED/NOT RUN，不记 PASS；真实失败保留脱敏后的错误并记 FAIL。

## 7. 风险、权衡与未决问题

| 风险/权衡 | 说明与缓解 |
|---|---|
| 每活动操作的内存 | 协商窗口默认 1 MiB；helper 队列按字节同为 1 MiB（不是按帧数）；加 Go 切片/写入缓冲开销。运行时保留 256 KiB credit，但 daemon 内部 stdin relay 已改为等上限的字节队列（不再是 32 帧槽位）。内存随并发 stdin 操作数线性增加，但有明确上界；legacy peer 也受 1 MiB 字节队列限制（基线极端理论上可达 32 MiB）。不得通过“无限队列”解决。 |
| legacy client/helper 仍可能溢出 | 不协商流控的组合保留旧行为；旧 client 收到 `stdin_overflow` 仍会失败。通过发布说明、`--no-inc-recursive` 过渡和严格构建匹配升级来管理；RPC 层优雅退化，真 tunnel 混构建会提前拒绝。 |
| 吞吐与 BDP | 吞吐受窗口/RTT 与 credit 返回节奏影响；1 MiB 是保守默认，未做真实吞吐基准。高 RTT 链路可能需要更大窗口；需先测真实 NFS/长链路，再决定 `--stdin-window`/env 之类的可选旋钮（只影响吞吐，不影响正确性）。runtime 的 256 KiB 窗口延续现状，也可能在基准后独立评估。 |
| 控制帧顺序/锁 | credit 等待期间绝不能持有 `FrameWriter` 锁；`FrameStdinWindow` 由 pump 读取、由 `stdinWriter` 发送。CANCEL/RESIZE/PING 不消耗 credit，不能被 stdin 等待阻塞。新增测试需覆盖队列满时取消/resize。 |
| 取消宽限与对端响应 | `Wait(ctx)` 取消用 `FrameCancel` + `CancelGrace`（默认 2 s，RPC）和 runtime/bridge 的取消宽限；对端不响应时关闭流兜底。因为 `controlLoop` 不阻塞，正常路径应更快；测试要断言“取消前 Write 确实阻塞、取消后及时返回并清理 PID”。 |
| EOF/半关闭顺序 | EOF 标记不占用字节队列空间，因此用完窗口后仍可 `CloseWrite`；RPC 会话层用 `stdinWriteMu` 串行化 `Write`/`CloseWrite`，`CloseWrite` 等待在途信用等待中的 `Write`，`Write` 在 `CloseWrite` 后返回 `ErrSessionClosed`，helper 对 EOF 后的 `FrameStdin` 按协议违规处理。`Close`/取消路径不等待写锁，通过 stop 信号唤醒写端。bridge 自身的单一输入 goroutine + 先写后 EOF 语义保持不变。 |
| 远端关闭 stdin | 协商会话在 helper 写子进程 stdin 失败时收到 `FrameStdinClosed`，阻塞 `Write` 以 `ErrStdinClosed` 返回，而进程 stdout/EXIT 仍完成；helper 丢弃此后迟到的 stdin 数据并保持内存有界。legacy 会话不发送此帧，旧行为不变。 |
| credit 校验与恶意 peer | client 校验 ACK/窗口帧的符号、零值、上限（`MaxStdinWindow` = helper 的 1 MiB 窗口）和累计 credit 不超过协商窗口，异常按 `ErrProtocol` 处理；用 `max-credit` 形式做检查避免整数溢出。helper 端队列本身按字节封顶 1 MiB，legacy/违规 peer 超限仍走 `stdin_overflow`；未来可增加更早的显式 credit 越界拒绝，但非本次正确性必需。 |
| 错误/退出语义变化 | 慢消费者对遵守协议的 client 不再产生错误，这是预期行为；legacy 的 `stdin_overflow` 错误码与文本保留。要确保 runtime 不会把“暂时等待 credit”误判成 helper 失败或 session closed；`ignoreEndedSession` 等既有语义需回归。 |
| 状态/schema 与 CLI 契约 | 不增加 status JSON 字段，不改 CLI flag/退出码、stdout 协议纯净性；只新增内部可选协议字段/帧。若后续要暴露窗口调优，需单独评估文档、默认值、上限和兼容性。 |
| 构建身份与发布 | 修复必须同 revision 构建本地 CLI/owner/helper 并一起部署；旧 owner 要退出/重启，资产 helper 需手动更新。过渡期旧 v1.1.0 + `--no-inc-recursive` 仍可用。发布说明必须写明。 |
| 真机证据缺口 | 已在真实 KoKo tunnel + 真实 rsync 的慢消费者场景复现基线 `stdin_overflow` 并验证修复/调优 flag（TUN-15）；但资产无 NFS，68GB/152k 文件完整树、吞吐/RSS 基准仍未跑。离线 `sleep; cat` 测试也不能覆盖 NFS 元数据/刷写；不得把本地 ext4 + 限速包装器当作 NFS/全规模生产结论。 |
| 其他 stdin 操作受影响 | helper credit 覆盖 `stdio`/`pty`/`sftp` 的 stdin；SFTP 上传与交互 PTY 也受益于背压，但其输出/交互时序与取消路径需回归（尤其 PTY resize 与控制帧）；应跑既有 rpc/runtime 测试并加协议边界测试。 |

未决问题（需要基准/真实 NFS 后决定）：

1. 1 MiB 默认窗口在目标网络/NFS 环境下的吞吐是否足够？`--stdin-window`（`tunnel up`
   与 `serve`，默认 1 MiB，32 KiB..64 MiB）已提供用于调优；真实 NFS 上的最佳默认值与
   吞吐/RSS 基准仍待测量。
2. 是否需要在 helper 端显式统计并拒绝“未协商却超过窗口”的 client，以把诊断从“队列满”
   提前为协议错误？合规 client 不应触发；队列保护已覆盖有界内存。
3. runtime 本地 256 KiB 窗口是否需要独立调优？当前保留；高吞吐场景先做基准。
4. 真实 NFS 上 `--no-inc-recursive` 与默认增量递归在修复后的行为是否完全一致？以及
   1 MiB 默认窗口在慢 NFS/高 BDP 下的吞吐是否足够？需在真实 NFS 环境补齐 TUN-15 的
   L2/L3/L5/L6/L7 项目。

## 8. 结论

根因不是 rsync 的某个参数，也不是本地 CLI/owner 的 credit 层，而是 helper RPC stdin 的
“1 MiB 有界队列满即视为致命协议错误”。用**可选协商的字节 credit**让 helper 在把数据
真正写入子进程 stdin 后归还发送配额，client 在 credit 不足时等待，可在保持控制循环
非阻塞、取消/resize 响应、内存有界和 legacy 退化的前提下，把慢目标从“突发即中止”变成
端到端背压。`v1.1.0` 用户在此之前可继续用 `rsync --no-inc-recursive` 规避；修复构建需要
CLI、owner、helper 同 revision 一起部署。离线回归与真实 KoKo + 慢消费者 rsync 验证
（TUN-15）已完成；发布前仍需在真实 NFS 环境完成 TUN-15 中标注 NOT RUN 的全规模/基准
项目，并如实记录。
