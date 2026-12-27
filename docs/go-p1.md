# Go 重写 P1 说明：终端补齐与文件传输

> 阶段记录：本文写于 P1 完成时，保留为迁移历史。后续 P2 的 Go 公共库、MCP、
> 发布配置、真机 MCP 验收与 Python 主线清理均已完成，详见 README、DEVELOP.md
> 与 `testdata/acceptance/P2_CHECKLIST.md`。

P1 已实现，并在授权真实 JumpServer 上通过终端、直接传输、同资产中继和 rsync
上传验收。跨服务器中继因当前只有一台已授权服务器，尚未做真机双端验证（两套
独立 SSH/SFTP 测试服务器已覆盖）。

P0 的凭据、认证、SSH exec 和 `config`/`ls`/`exec` 行为保持不变；本文只写
P1 新增或改变的部分。完整结果以
[P1_CHECKLIST.md](../testdata/acceptance/P1_CHECKLIST.md) 和
[e2e/README.md](../e2e/README.md) 为准。

## 已完成的能力

- **后端注册表**：`transport.RegisterBackend` / `OpenBackend`；`ssh` 和
  `ws` 自注册，`auto` 只在连接建立阶段按 SSH→WS 回退，命令发送后绝不重试。
  CLI 用 `internal/cli/backends.go` 链接两个后端，生产路径不再直接调用
  `ssh.Open`。
- **SSH 交互 PTY**：`ssh.Dial` 提供复用的原始连接（供 SFTP/桥使用），终端
  实现 `InteractiveTerminal`；`login` 通过唯一的 PTY 会话执行交互 shell，
  Ctrl+C 原样发给远端，Ctrl+] 退出，SIGWINCH 同步窗口大小，退出/取消/错误
  路径恢复本地终端。
- **KoKo WebSocket 终端**：`/koko/ws/terminal/` 握手（一次性 token、
  `jms_sessionid` cookie、Origin、`JMS-KOKO` 子协议），CONNECT/INIT、
  文本控制帧与二进制输出帧，应用层 JSON PING/PONG 保活。执行使用随机完成
  marker 提取输出和远端退出码；命令已发送后的超时、取消或协议失步会关闭
  终端，防止残余输出污染下一条命令。WS 合并 stdout/stderr，没有独立 stderr
  通道。
- **共享本地控制台**：`internal/console` 统一 raw mode、Ctrl+]、SIGWINCH、
  本地尺寸、输出转发和终端恢复；SSH/WS 各自只适配自己的字节流/控制协议。
- **CLI**：新增 `jms login [flags] <target>`，`exec -b ws` 成为真实后端，
  `auto` 统一走注册表；新增 `jms sftp`（上传、下载、递归、隐藏文件策略、
  分块策略、md5 校验、失败块重试、chroot、split-files 合并）和
  `jms ssh-pipe`（rsync `-e` 调用的二进制协议桥）。
- **SFTP 引擎**：`internal/transfer` 保留 Python 的完整直接传输语义：
  单文件/递归、隐藏文件跳过、共享一个 SSH 连接/token、每 worker 独立 SFTP
  channel、大文件分块与 `FULL`/`FILES_ONLY`、`SEEK`/`SPLIT_FILES` 及远端
  `cat` 合并、三处样本回读、整文件 md5 与坏块级重试、chroot 路径转换、
  有界内存、取消/超时关闭连接并等待 worker。
- **远程到远程中继**：`transfer.Relay` 为每个端点各建立一条连接/token，
  通过有界缓冲区直接 SFTP→SFTP 流式传输，不落本地磁盘；复用与直接传输
  相同的并发、分块、校验、重试和合并逻辑。`jms sftp` 双向远程 spec 已接入。
- **ssh-pipe 桥**：`internal/bridge.Relay` 在一条 SSH exec 通道上双向复制
  stdin/stdout/stderr，stdin EOF 只发送 channel EOF，保留字节透明和远端
  退出码；不重写 rsync 命令、不引入 PTY。stdout 只承载 rsync 协议字节。

## CLI 行为与退出码

```bash
jms login [flags] <asset>[@server]
jms exec  [-b auto|ssh|ws] ... <asset>[@server] <remote command...>
jms sftp  [flags] <src> <dst>
jms ssh-pipe [-l <asset>] [--config PATH] <rsync args...>
```

- `login` 的 `-b` 接受 `auto|ssh|ws`（`websocket` 为 `ws` 别名），无远端
  命令参数；成功/远端 shell 正常关闭/Ctrl+] 退出码均为 0，认证、配置、
  连接、非 TTY 等运行错误为 1，用法错误为 2。交互失败消息在终端恢复后
  输出到 stderr。
- `exec` 在目标前解析自身 flag，目标后的全部 token 原样拼接为远端命令。
  WS 输出可能包含合并后的 stderr，按终端输出处理；SSH 仍分离 stdout/stderr。
  成功/非零退出/用法错误/远端退出码语义与 P0 一致。
- `sftp` flags：隐藏 `--config`、`--account`、`-j/--parallel`（默认 4）、
  `-p/--policy full|files_only`、`--split-policy seek|split-files`
  （默认 seek）、`--chroot`（默认 `./`）、`--no-verify`、`-R/--recursive`、
  `--skip-hidden`。进度和校验状态写 stderr，一行摘要写 stdout；成功 0、
  运行错误 1、用法错误 2。双向远端为真中继，不再返回“未实现”。
- `ssh-pipe` 支持经典 `-l <asset> <server> <remote cmd...>` 与 openrsync
  `<asset>@<server> <remote cmd...>`；只解析第一个位置参数之前的 jms
  flags，之后的全部属性交给远端命令。认证不注入 MFA stdin 回调，避免污染
  rsync 协议流；OTP secret 在配置中时仍自动计算。远端非零退出码原样返回，
  且不额外打印通用 `Error:`；出错只写 stderr，stdout 保持协议纯净。

## 测试原则和当前证据

验收坚持真实资源优先，环境不具备时明确跳过，不把条件跳过当成通过：

- 真实 JumpServer 测试由 `JMS_E2E=1` 和 `JMS_TEST_HOST/USERNAME/PASSWORD/
  OTP/ASSET` 门控；缺失时在联网前跳过。真实 PTY 交互登录测试还使用真实本地
  伪终端。
- 真实钥匙串仍是 P0 的桌面条件测试；P1 没有新增或运行真实钥匙串操作。
- 包内的本地 SSH/SFTP/WebSocket 测试服务器和本地假服务只用于协议细节、
  错误注入和快速回归，不作为验收证据。

2026-12-27 在授权服务器（`home_server`、真实 MFA）上的最终整合真机运行：

- P0 回归：`ls`、MFA、交互式 AES `config add`、SSH exec（含立即/延迟非零
  退出、超时）全部通过。
- 终端：`exec -b ws` 的真实 stdout marker 和立即 `exit 42` 通过；真实 PTY
  下 `login -b ssh` 与 `login -b ws` 的 shell marker、`exit` 正常退出和
  Ctrl+] 退出均在限定时间内以 0 退出。
- 传输：8 KiB 随机文件经默认 md5 的上传/下载逐字节一致；递归
  `-R --skip-hidden` 上传后可见文件和嵌套文件一致、隐藏文件未上传；
  同资产远程→远程中继后下载内容一致；真实本地 rsync 3.4.4 经
  `ssh-pipe` 上传目录，再用 SFTP 下载逐字节核对一致。
- 每次测试只清理本次生成的 `jms-p1-xfer-*` 精确远端路径；未触碰已有数据、
  未触碰钥匙串。运行时间：直接传输约 4.52s、递归约 4.50s、同资产中继约
  8.80s、rsync 上传约 5.63s。

## 已知限制与未覆盖

- **跨服务器中继**：引擎用两套独立真实协议测试服务器验证，当前环境只有一台
  已授权 JumpServer/资产，尚未做真实跨服务器验收。
- **rsync 下载方向**：沿用 P0 记录的 KoKo 半关闭缺陷，未声称修复；P1 验收
  只覆盖 rsync 上传。修复需要单独研究并验证，不能靠本地测试替代。
- **WS 输出合并**：WS 终端没有独立 stderr，所有终端输出是文本流并会被清理
  ANSI/换行；它不等价于 SSH 的字节级 stdout/stderr 分离。快速非零退出仍受
  KoKo 输出丢失竞态影响，退出码可靠（P0-L1）。
- **交互登录**只支持 Linux/macOS 的真实终端；非 TTY 正常报错。Windows 仍
  不在支持范围内。
- **真实跨平台**：本机为 macOS；Linux 的 PTY/颜色键等逻辑已编译覆盖，真实
  Linux 终端和 Linux Secret Service 仍需相应环境验证。
- **P0 遗留项**不作改变：Linux Secret Service、通过 CLI 执行的真实 AES→
  钥匙串迁移、真实 `-l debug` 重跑仍未单独验证，记录在 P0 验收清单。

P2 已随后完成；Python v0.2.0 实现只保留在既有标签中。
