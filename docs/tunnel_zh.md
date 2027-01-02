# Tunnel、serve、forward 与 stat 设计

> 主语言：英文；中文翻译见本文，英文原文为 [tunnel.md](tunnel.md)。
> 本文是 `jms tunnel`、资产侧 `jms serve`、`jms forward` 与 `jms stat` 在 **v1.2.3** 的设计、协议与验收
> 范围参考（面向维护者与高级用户）。完整命令、flag、退出码、状态字段表与用户可见限制见
> [usage_zh.md](usage_zh.md)；架构与凭据模型见 [DEVELOP_zh.md](../DEVELOP_zh.md)；真实验收见
> [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md) 与
> [FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md)；基准见
> [REPORT-post-opt.md](../benchmarks/tunnel-forward/REPORT-post-opt.md) 与
> [REPORT-retest-20270101.md](../benchmarks/tunnel-forward/REPORT-retest-20270101.md)。

`tunnel`、`serve`、`forward` 与 `stat` 均为 **CLI-only**，不新增公开 Go 库 API；`tunnel`/`forward` 位于
`internal/`，`stat` 只增加 CLI 与内部可选接口。

## 1. 范围与边界

覆盖 `jms tunnel up|status|down`、资产侧 `jms serve`、`exec`/`login`/`sftp`/`ssh-pipe` 的
`--via tunnel`、`jms forward up|status|down` 与 `jms stat`。KoKo 必须启用 `ENABLE_VSCODE_SUPPORT` 与
`ENABLE_LOCAL_PORT_FORWARD`。owner 复用一条已认证的 KoKo SSH 连接（一个一次性 token），在该连接的无 PTY
登录 shell 中运行 helper，并为每次操作向 helper 的资产 loopback 监听打开一条 `direct-tcpip` 通道。`jms`
不修改服务端配置、不上传 helper、不在服务端创建文件，也不实现管理 API；本地 owner 与 helper 是客户端发起、
用完即退的组件，不是 JumpServer 服务。`jms forward` 只做本机到资产的 TCP 转发（`-L`）。未实现：`-R`、
SOCKS（`-D`）、Unix socket 转发、自动端口发现、多路复用、重启恢复，以及无 helper 的 owner。

## 2. 参与者与构建身份

| 参与者 | 职责 |
|---|---|
| 本地 CLI | 执行 `tunnel`/`forward`/`stat` 或 `--via tunnel` 命令；创建 owner 时在前台解析目标并登录 |
| 本地 owner（隐藏 daemon） | 以隐藏参数 `__tunnel-daemon` 重新执行 CLI 自身二进制；持有 SSH/helper 链路、session slot、idle 计时器、forward listener 与状态 |
| 资产 helper | 资产登录 shell 中的 `jms serve`；在资产 loopback 上为 `exec`、`pty`、`stdio`、`sftp`、`tcp` 提供 RPC 端点 |

兼容性按**工具构建身份**判断：`Version` 与源码 `Revision` 必须都相等且有效。
`internal/buildinfo.Validate` 拒绝空 version 以及只有 `dev`、无 revision 的构建；`Equal` 比较两个字段。
不同版本/revision、RPC 协议、缺少所需能力以及旧 Python 实现都不互通；同一 commit 为不同 OS/架构构建的
二进制只要 `Version` + `Revision` 相同即可配套。

隐藏 daemon 校验的是**自身编译构建**（`runtime.RunDaemon(buildVersion())`），而不是父进程提供的身份。
它在读取并校验启动配置后、恢复会话/建立资产链路/绑定本地端点之前，要求自身构建等于请求的 owner 构建与
期望的 helper 构建，且请求的 helper RPC 协议等于 `rpc.ProtocolVersion`（3）。不匹配时以 incompatible
readiness 失败，不访问 JumpServer API 或本地 socket；被替换的 daemon 二进制不能冒充请求的构建。

## 3. 协议版本

各协议版本号彼此独立，也与工具构建身份无关。

| 层 | 当前版本 | 作用 |
|---|---|---|
| 本地 CLI ↔ owner（owner-only 本地端点） | `protocol_version = 2` | `open`、`status`、`down`、forward 管理、一次性前台附着，以及新增的 `RenewSession` 热替换（仅同构建 owner）。JSON 为 `protocol_version`；人类 daemon 行 `protocol=2` |
| helper 启动（helper stdout/stdin） | `startup_protocol = 1` | 先宣告身份与能力，再请求 token，最后报告 ready |
| 资产 RPC（`direct-tcpip` 到 helper） | `helper_protocol_version = 3` | `HELLO`/`ACK` 及每操作帧；协议 3 增加 helper 侧 `tcp` 与 `FrameStdoutEOF`。JSON 为 `helper_protocol_version`；人类 helper 行 `protocol=3` |

helper 宣布 `exec`、`pty`、`stdio`、`sftp`、`tcp`。`tunnel up` 与 `forward up` 要求全部能力；
`exec --via tunnel` 要求 `exec`，`login --via tunnel` 要求 `pty`，`sftp --via tunnel` 要求 `sftp`，
`ssh-pipe --via tunnel` 要求 `stdio`。RPC 版本在 announcement 与 `HELLO`/`ACK` 中检查，不同版本严格拒绝。
不同本地线协议无法查询 owner；同一本地线协议、不同构建的 owner 可在 `status` 中显示并用匹配构建停止，但
绝不用于操作或续期。

## 4. 生命周期与认证

### 4.1 创建 owner 与 stdin 交接

`findOrStartTunnel` 先在本地扫描存活的兼容 owner，不访问 API。没有匹配项时执行正常前台 `Login`
（可交互 MFA；`ssh-pipe --via tunnel` 为非交互例外），解析资产并启动 owner。Web 缓存暖状态时可能省去
平台登录，但创建 owner 始终新增一条资产 shell 会话。owner 从私有继承 stdin 管道读取一份有界 JSON
`StartupConfig`（上限 1 MiB，读到 EOF）。其中 `SessionState` 携带 Bearer token、cookie、CSRF token，以及
当前服务器可选的内存**续期凭据**（username、password、OTP secret）。owner 恢复会话后立即丢弃交接副本；
交接及其使用只存在内存中，不写入磁盘、argv、环境变量、status 或日志。owner 不读取 config/钥匙串，也不读写
Web 认证缓存；唯一使用凭据的地方是 §4.4 的有界 API 续期。readiness 在 Linux/macOS 走 fd 3；Windows 由父进程
创建命名 readiness 管道，只经环境变量传非秘密名称，配置/会话仍走 stdin，并校验父子 PID。

### 4.2 建链/重建时的实时权限校验与健康链路复用

owner 只在**建立或重建** SSH/helper 链路时通过具体 session 的 `RevalidateAsset` 校验绑定资产；该调用只做
已认证 GET（资产搜索与详情）。绑定账号必须仍在当前 `permed_accounts`（按 alias 或 username 匹配），协议
必须在 `permed_protocols`（大小写不敏感）；空白列表保留 `@INPUT`/`ssh` 回退。`ResolveAsset` 会把非空
override 原样回填，不能证明权限仍存在。权限撤销返回 `ErrAssetPermission` 并映射为 `ErrIdentityChanged`，
不当作认证过期；服务器 URL、资产 ID、账号或协议变化也按身份变更拒绝。同一次建链会创建新的一次性 token。
链路健康后，每次 `--via tunnel` 的 Open（`exec`/`login`/`sftp`/`ssh-pipe`）以及每条被接受的 forward
TCP 连接都是**纯数据面流量**：不调用 `RevalidateAsset`、不访问 JumpServer API、不创建新 token。权限变化与
会话过期只在下一次链路重建时被观察到，这与 SSH/KoKo 会话级授权语义一致；不得把权限校验重新加回逐操作或
逐连接路径。

### 4.3 single-flight 重建

链路 down 时，并发操作与 forward 连接共享同一个 in-flight 建链/重建 attempt（`ensureLink`）及其结果
（包括失败）。等待者自身取消只退出该等待；leader 取消会取消共享 attempt，等待者观察到失败。失败绝不开始
操作；除传输层用新一次性 token 做连接建立重试外不做额外重试，后续操作可再次尝试。已开始的操作绝不重试。

### 4.4 自动续期与待 CLI 刷新诊断

建链/重建时，若 `RevalidateAsset` 或 `CreateConnectionToken` 收到 401 或明确认证 403，owner 使用内存
续期凭据做一次有界 API 登录（配置了 OTP secret 时自动 TOTP；不重做表单登录/cookie），并重试该 REST
请求一次。owner 及其 forward 映射绝不被丢弃；失败的只是本次链路重建。若自动续期失败（需要交互 MFA 但无
OTP、密码已改、没有凭据），owner 在内部记录“待 CLI 刷新”诊断，并把认证错误返回给本次操作。该诊断
（`Status.Auth`）**不是** tunnel 状态，不出现在 `tunnel status`/JSON 或人类输出中。它不使 owner、
listener/映射或已开始数据流失效；link 保持 `degraded`，直到下一次带新会话的链路重建成功。续期、revalidation、
建链或 CLI `RenewSession` 成功后会清除该诊断。

### 4.5 CLI 刷新与 `RenewSession` 热替换

恢复有两条路径；两者都不重建 owner、不丢 forward 映射、不重放已开始命令。

- **Open 型命令**（`exec`/`login`/`sftp`、`ssh-pipe` 的 `--via tunnel`）：需要重建链路时，`Open` 可在
  确认任何操作前返回认证错误。CLI 执行正常 `Login`（`exec`/`login`/`sftp` 可提示 MFA；`ssh-pipe` 只用
  非交互 OTP/cache，绝不读 stdin），经 `RenewSession` 发送新状态，再仅重试操作开始前的重建/Open 一次。并发
  `Open` 的续期被串行化；等待了他人已完成续期的调用者会先重试自己的 Open。
- **`forward up`/`tunnel up`** 不调用 Open。它们检查 owner 内部待刷新诊断；若存在，先执行正常
  `Login` → `RenewSession` 再添加映射或返回状态；否则直接继续、不登录（无 Open 重试）。同一主动检查也在
  `findOrStartTunnel` 中对所有复用 owner 的命令执行，因此 Open 型命令也可能在 Open 前刷新；只有 Open
  阶段才暴露的拒绝走上述路径。

`tunnelRenewState` 执行 `Login` 后先做一次轻量已认证 GET（`ListAssets`，`limit=1`），使暖缓存中已被服务端
拒绝的 Bearer 在交接前触发正常有界恢复（交互命令会提示 MFA）。`RenewSession` 是本地协议 2 下新增的请求，
仅对同构建 owner 提供。owner 先校验替换状态的服务器 URL 与绑定目标一致，**不执行任何登录**就恢复会话，再用
替换 session 做一次实时资产校验（身份、账号/协议权限），通过后才原子替换 session slot；失败则保留原
session 与诊断。这次恢复校验不是逐操作检查；helper RPC 仍为 3。`tunnel status`/`down`、
`forward status`/`down` 与 owner 发现不登录、不触发续期、不打开资产会话，也不重置 idle。

如果 owner 启动本身返回 `ErrAuthExpired`，`findOrStartTunnel` 会执行同样的 `tunnelRenewState` 刷新，
并只重试 owner 启动请求一次；已开始操作绝不重试。

### 4.6 本地控制、idle、停止与 helper 启动

控制面绝不监听 TCP。Linux/macOS 只使用当前用户所有、owner-only 权限的 Unix socket，位于
`$XDG_RUNTIME_DIR/jms-tunnel`（无该变量时 `<temp>/jms-tunnel-<uid>`），并校验对端 uid；每个目标有独立锁与
端点名，清理陈旧 socket 前校验 owner 与 inode。Windows 使用 `\\.\pipe\jms-tunnel-*` 命名管道及
`%LOCALAPPDATA%\jms\tunnel` 下的 owner-only 描述文件，受保护 DACL、拒绝重解析点、对端 SID 校验与
`LockFileEx` 锁。

- **idle：** 默认 30 分钟无业务操作后退出。进行中的操作保持存活；status/list 探测、失败的 open 与
  `tunnel status` 不算业务操作，也不重置 idle。已接受、仍在 setup 的操作以 pending open 阻止 idle 提前关闭，
  但不计入 `active_operations`；setup 失败不重置 idle。存在 forward listener 时，即使认证等待 CLI 刷新也继续
  持有 owner；`--idle-timeout 0` 禁用过期。
- **停止/不匹配：** `tunnel down` 中断活跃操作且不重放；`--all` 只停止本 runtime 管理的 Go owner（绝不触碰
  Python owner）；多 owner 匹配同一目标时需 `--account`/`--protocol` 消歧。不匹配的存活 owner 报告为
  incompatible，绝不自动接管；需用支持同一本地线协议的构建停止，或等其 idle 退出。
- **helper 启动：** 默认 `--serve-command` 为 `jms`。裸命令名使用 [usage_zh.md](usage_zh.md) 记录的显式
  常见 PATH 前缀加资产 shell 现有 `PATH`；含 `/` 的路径按原样执行（不展开 `~`）。owner 传入
  `--listen 127.0.0.1:0 --protocol 3 --max-connections 64 --stdin-window <bytes>`，配置了 `--sftp-server`
  时一并传入；这些只在创建 owner 时生效。`--via tunnel` 命令没有 `--serve-command`：自动启动要求匹配
  helper 以 `jms` 安装在上述位置之一，否则先用 `tunnel up --serve-command PATH` 预创建 owner。helper 参数
  由 owner 生成。

### 4.7 不重放

传输连接建立可用新的一次性 token 重试一次。操作一旦开始，取消、超时、helper 死亡或显式 `down` 都会终止/
关闭相应进程组与通道并返回错误，绝不重试或重放命令、PTY、传输或 rsync 流。链路失败后的新操作可以在开始前
重新建链一次，但已开始的工作绝不恢复。

## 5. `jms serve` 启动握手

`jms serve` 是 `jms` 二进制中的资产侧 helper，由 owner 在已注册的 shell 中启动，不是通用网络服务。flag：
`--listen`（仅 loopback；默认 `127.0.0.1:0`）、`--protocol` 3、`--max-connections` 16（owner 传 64）、
可选绝对 `--sftp-server`、`--stdin-window`（默认 `1MiB`，32 KiB–64 MiB）。仅支持 Linux/macOS。

1. helper 先向 stdout 写一行 JSON **announcement**：构建（version + revision）、`startup_protocol`、
   `rpc_protocol`、`capabilities`、PID；此时尚未读取任何 token。
2. 写 `JMS_SERVE_TOKEN` 提示行。
3. owner 校验构建、RPC 协议与所需能力，全部通过后才生成随机 256-bit token 并写入 helper stdin。
4. helper 校验 token，绑定显式 loopback 监听（`127/8`、`::1` 或 `localhost`，非 loopback 在绑定前拒绝），
   再写一行 JSON **ready**（真实 serve PID、host/port、相同身份与能力）；owner 校验 ready 后才接受。

stdout 专用于该握手，诊断走 stderr。shell banner/prompt 可能混入；owner 跳过非协议行，且绝不在 announcement
校验通过前发送 token。helper 在 `HELLO` 中同样校验构建、协议与 token，并先在内发布 ready 状态、再写 ready
行，写失败则回滚（避免 launcher 与 `Server.Ready()` 的竞态）。token 之后持续监视 stdin：EOF（例如 tunnel
shell 关闭）触发优雅退出，取消活跃 session、清理进程组并关闭 listener；owner 关闭时先关 helper stdin，再强制
关闭 SSH 通道。token 只经 helper shell stdin 与 RPC `HELLO` 传递，绝不出现在 argv、环境、文件、日志、status
或错误中。

## 6. 操作与 `--via tunnel`

`--via` 只接受 `tunnel`（其他值 exit 2）；`exec`/`login` 的 `--via tunnel` 不能与显式 `-b/--backend` 组合
（tunnel 拥有传输）。`ssh-pipe` 的 `--via` 只在第一个位置参数前解析；openrsync 目标与 login 一致（`<asset>`
= 默认 server alias，`<asset>@<server>` 显式指定）。每条 helper RPC 连接只承载一个操作、一条
`direct-tcpip` 通道（无多路复用）。取消、客户端丢失或 helper 关闭会终止整个进程组（先 `SIGTERM`，再
`SIGKILL`）。

| 操作 | 调用方 | 语义 |
|---|---|---|
| `exec` | `exec --via tunnel`、SFTP 校验命令 | `shell -c`（非 login），stdin 为 `/dev/null`，独立 stdout/stderr/退出码。默认 30 s 超时；成功时输出 trimmed stdout，远端 stderr 到 stderr；远端非零退出把捕获流写到 stderr 并透传退出码。超时/取消只结束本次操作。 |
| `pty` | `login --via tunnel` | 真实 PTY 中的 login shell（独立进程组/控制终端），合并输出、stdin 与 resize。CLI 先检查真实终端。`TERM` 缺失/`dumb`/非法时回退 `xterm-256color`；仅转发 `COLORTERM`、`TERM_PROGRAM`、`TERM_PROGRAM_VERSION`、`COLORFGBG`、`NO_COLOR`、`FORCE_COLOR`、`CLICOLOR`、`CLICOLOR_FORCE`（本地 `dumb` 去掉颜色宣告），不转发 `PATH`、`SSH_AUTH_SOCK`、locale 等。输出保持原始字节，resize 同步，`Ctrl+]` 退出 0。 |
| `stdio` | `ssh-pipe --via tunnel` | 全双工 `shell -c`，stdin 半关闭，独立 stderr/退出码；stdout 只承载 rsync 字节。不注入 MFA stdin 提示（已配置 OTP secret 仍自动使用）；在要求交互 MFA 的服务器上创建新 owner 会干净失败，而不是读取协议输入。 |
| `sftp` | `sftp --via tunnel` | 资产侧可信 `sftp-server` 与原始 SFTP 字节；并行/分块/MD5/重试/chroot 规则不变。同资产中继复用一个 owner，跨服务器中继每端一个 owner；校验命令（`md5sum`、`dd`、`cat`、`stat`、`rm`）走 `exec`。`sftp-server` 只来自绝对 `--sftp-server` 或固定候选（`/usr/libexec/sftp-server`、`/usr/libexec/openssh/sftp-server`、`/usr/lib/openssh/sftp-server`、`/usr/lib/ssh/sftp-server`、`/usr/libexec/ssh/sftp-server`）；不查 `PATH`、不经 shell。直接访问资产文件系统，权限/审计可能不同于 KoKo 原生 SFTP。 |
| `tcp` | 仅 `forward` | helper 从资产侧连接目标 TCP 地址；不经 shell（§7）。 |

helper 的 PTY 环境从自身进程环境去掉 `TERM` 与白名单变量，再应用显式 `TERM` 与允许值。

### 6.1 stdin 信用与端到端背压

`exec` 没有 stdin。`stdio`/`pty`/`sftp`/`tcp` 的 client 在 `HELLO` 中设置 `stdin_flow_control: true`；
`ACK` 返回初始 `stdin_window`，helper 在字节成功写入子进程 stdin 后发送 `FrameStdinWindow`（类型 14，
`{"bytes": N}`）归还 credit。client 发送 ≤32 KiB 的 `FrameStdin`，credit 用尽时阻塞 `Write` 且**不持有**
帧写锁，因此 helper 的 `controlLoop` 仍能及时处理 `CANCEL`/`PING`/`RESIZE`。helper stdin 队列按配置窗口
（默认 1 MiB，32 KiB–64 MiB）按字节有界，不按帧槽位计数，所以慢目标产生端到端背压，遵守协议的 client 不会
触发 `stdin_overflow`；legacy/违反信用的 peer 仍受字节上界保护并以 `stdin_overflow` 中止。

若子进程关闭 stdin 但仍在运行/输出，helper 向已协商流控的 client 发送 `FrameStdinClosed`（类型 15）；阻塞的
`Write` 返回 `ErrStdinClosed`，stdout 与 `EXIT` 仍正常完成。写锁串行化 `Write`/`CloseWrite`；
`CloseWrite` 等待在途 `Write` 后再发 EOF，`CloseWrite` 之后的 `Write` 返回 `ErrSessionClosed`，取消会唤醒
等待 credit 的写端。runtime 的 CLI↔owner stdin relay 按字节有界（256 KiB），大量小帧不会阻塞本地控制帧读取。

流控是 RPC 协议 2 引入的可选协商，协议 3 保留该语义并增加 `tcp` 与 `FrameStdoutEOF`。当前构建严格拒绝不同
RPC 版本，并始终要求三方具有相同 `Version` + `Revision`；v1.1.1 之前的构建仍可能在慢目标 tunnel rsync 上传
时报 `stdin_overflow`，请三方一起升级。

## 7. 端口转发设计

`jms forward` 让 owner 持有本地 TCP 监听，连接到**资产侧可达**的服务（VS Code Remote 转发方向）。最常见
目标是资产自身 loopback；它不是反向转发或 SOCKS。

### 7.1 归属与映射生命周期

`forward up` 复用每目标 owner，或经普通前台登录创建 owner（可能先主动刷新会话）。映射只存在于 owner 内存；
CLI 只通过 owner-only 端点发送管理请求，不承载转发字节。监听在 CLI 退出后存活，但不会跨 owner 重启、崩溃、
`tunnel down` 或机器重启恢复；没有组件会恢复它们，重新执行可能需要登录/MFA。

- 一次调用的多个映射原子绑定或整体回滚；省略 bind 为 `127.0.0.1`，非 loopback 必须显式并报告为暴露；本地
  端口 `0` 返回实际端口；与既有显式映射完全重复时幂等。`--foreground` 映射属于本次控制附着，附着结束
  （CLI 退出、被杀或终端断开）即移除。
- 移除立即关闭监听和该映射已接受的连接，但不停止 owner；`tunnel down` 才停止 owner 及其全部映射。
  `forward status`/`down` 不登录、不续期、不打开资产会话；不兼容 owner 绝不接管（选择器语法与有效端点见
  usage_zh.md）。
- 存在映射时 owner 不因 idle 退出，即使会话等待 CLI 刷新。映射不计为业务操作；被接受的转发连接计为 active
  kind `forward`；`forward_count` 统计成功的 `forward up` 请求次数，不按 TCP 连接累加。每个映射执行
  `--max-connections`（默认 64，范围 1–4096），达到后暂停接受；服务端仍可施加更低限制。

### 7.2 数据路径与半关闭

owner 每接受一条本地 TCP 连接，先检查资产链路：健康链路直接复用，不访问 JumpServer API、不做权限复查、
不创建 token；只有链路未建立/断开时才以新 token 重新校验并重建。随后在复用（或刚重建）的 KoKo SSH 连接上
打开 `direct-tcpip` 通道，并让 helper RPC `tcp` 操作从资产侧连接目标：本地应用 → owner 持有的 listener →
复用的 KoKo SSH → `direct-tcpip` → helper RPC `tcp` → 目标 TCP 服务。早期让 owner 直接向目标开
`direct-tcpip` 的设计在真机验收失败：KoKo 在 SSH 通道 EOF 时会拆掉整条通道，客户端写侧半关闭后目标的回包
丢失，目标先半关闭后客户端继续发送的数据也丢失。最终路径由 helper 内的真实 TCP socket 建连，并用 RPC 显式帧
表达双向 EOF；SSH channel EOF 不能代表 TCP 半关闭。

helper 只在目标 TCP 连接建立后才发送 `ACK`。客户端到目标的半关闭使用 `FrameStdioEOF`（helper 对目标
`CloseWrite()`）；目标输出 EOF 使用 `FrameStdoutEOF`（owner 只关闭本地写方向，仍可继续发送）。双方只在两个
方向都结束、重置、取消、移除映射或 owner 关闭时才关闭两端。客户端数据使用有字节 credit 的 `FrameStdin`，
helper 输出使用 `FrameStdout`；队列有界并传播背压。没有默认连接空闲超时。每条本地连接对应一个独立 helper
RPC 连接（单一操作），受 helper `--max-connections` 总量限制（tunnel 传 64，并与其他操作共享）；映射管理请求
在结果不明后不重放。

已建立连接级别**没有**自动重连、断点续传或数据重放：中断的流直接关闭，结果不明的已发送字节不重发，由应用
重新连接。owner 与映射存活期间，新的本地连接会在健康链路上开始新的 helper `tcp` 操作（链路 down 时先重建）；
中断的操作不会恢复。认证暂时失败不等于 owner 退出：映射与 listener 保留，新连接触发重建校验与自动续期，若
仍失败只关闭该新连接。

### 7.3 本地协议与安全边界

本地协议 2 承载 forward 的 `add`/`list`/`remove`、一次性前台附着，以及向后兼容的 `RenewSession`（仅同构建
owner）；写请求校验精确构建与目标 key，关闭附着会释放其映射，普通 status 只读。helper RPC 3 承载 `tcp`、
`HELLO` 的 target host/port 与 `FrameStdoutEOF`，并复用 stdin credit 与半关闭帧。

目标主机由 helper 进程以资产登录账号解析和连接，因此可达性受资产网络与该账号网络权限约束。KoKo 只看到已认证
的 helper 通道，看不到逐目标转发；资产 sshd 的 `AllowTcpForwarding`/`PermitOpen` 不作用于 helper 建立的 TCP
连接，JumpServer 在该路径上也没有逐目标端口级授权或负载审计。不能把 forward 宣传为服务端强制目标策略边界。
健康链路的每条连接都不再做资产/账号/协议复查；只有建链/重建时才校验绑定资产。

控制面仍只有 owner-only 本地端点；本地 TCP 只用于 `forward up` 创建的监听。loopback TCP 没有应用层认证
（同机其他用户也可连接）；显式非 loopback 绑定是网络可达的未认证入口，`status` 必须持续显示暴露状态。日志与
状态不记录负载、token 或 cookie。`forward` 为 CLI-only，公开根包 API 不变。

## 8. 状态投影与认证过期归一化

`tunnel up --json` 与 `tunnel status [target] --json` 输出同一结构；无目标 `tunnel status --json` 返回
全部 Go owner 数组。`tunnelStatusView` 只暴露**隧道自身状态**；完整字段表见 [usage_zh.md](usage_zh.md)。
关键不变量：

- `state` 仅 `ready`/`degraded`/`shutting_down`；`link` 为 `up`/`down`。JSON **不含 `auth` 字段**，人类输出
  无 `auth=...`；续期失败只是内部诊断与操作错误，不是 tunnel 状态。旧 protocol-2 owner 上报的遗留内部
  `state=auth_expired` 在展示层归一化为 `state=degraded`（TUN-16 真机验证）。
- `protocol_version` 仍为 2（daemon 行 `protocol=2`），`helper_protocol_version` 仍为 3（helper 行
  `protocol=3`）；`serve_pid`/`port` 是资产侧值；`uptime`/`uptime_seconds` 为单调时钟；`idle_*` 与
  `capabilities` 描述 idle 策略与 helper 能力。
- `pty_count`/`exec_count`/`sftp_count`/`stdio_count` 统计已开始的高层操作（`login`、`exec`、`sftp`、
  `ssh-pipe`）；一次 `sftp` 传输只计一次，内部校验 `exec` 不计数，失败/取消不回滚，owner 重启后归零。
  `forward_count` 统计成功的 `forward up` 请求数。
- 状态绝不暴露 token、cookie、密码或续期凭据。`tunnel status`/`down`、`forward status`/`down` 不登录、
  不续期、不打开资产会话、不重置 idle。同一本地线协议、不同构建的 owner 以 `compatible: false` 显示以便停止；
  不同本地线协议无法查询。

### 8.1 实时负载与延时统计

`telemetry` 是 owner 在内存中维护的可选快照，本地控制协议仍为 2、helper RPC 仍为 3。旧 owner 缺少该字段，
CLI 显示不可用而不是把它当作零延时/零流量。`status` 只读内存：不登录、不续期、不发送探测、不重置 idle，
也不改变峰值或累计计数。

- `load.active_by_kind`/`peak_by_kind` 与 `peak_active` 表示当前与生命周期峰值。owner 的 `forward` 操作在
  远端流就绪后计入；映射自身的 `active`/`peak_active` 统计本地已接纳的 TCP 连接，包含仍在建立或最终失败的
  连接。
- `traffic.out` 是本地到资产、`traffic.in` 是资产到本地；只计已成功交给下一端的用户载荷，不含
  RPC/SSH/TCP 帧、重传、控制消息和 helper 探测。每个 owner 唯一的采样循环每秒读取一次连接内原子字节计数，
  最多保留 6 个采样点（约 5 秒）。`rate_window_seconds` 是实际覆盖区间，`sample_age_seconds` 是快照年龄；
  启动后的最初几秒窗口较短。累计字节不因查询或流量归零而清空，owner 重启归零。
- `latency.open` 记录成功完成的 tunnel 操作与 forward 连接建立，从 owner 接纳到远端就绪；包含等待链路重建、
  权限校验、helper/远端启动和目标 TCP 连接，不含 CLI 本地握手、应用建立与首字节时间。`link_setup` 只记录
  实际建立或重建链路的尝试，不重复统计等待同一共享 attempt 的调用者。两者都只保留最近 60 秒、最多 128 个
  成功样本；失败与取消不产生延时样本。分位数采用最邻近秩并附带样本数；窗口内无样本即字段缺席。
- `probe` 在链路已 Up 时每 10 秒最多发一个在途 PING，超时 3 秒。它复用现有 RPC `ping`，经已建立的
  SSH/direct-tcpip 路径新开短 helper 连接，因此包含建通道时间，既不是纯网络 RTT，也不是转发目标的应用响应
  时间。探测不创建 token、不登录、不调用 JumpServer API 或 `ensureLink`，不改变 state、认证、idle、日志或
  重连行为；失败只更新自己的失败状态、连续失败次数与上次成功年龄。旧 owner 或首次探测前字段缺席。
- helper 在鉴权 HELLO 之后单独接纳 `ping`，在 `--max-connections` 业务连接限额之外预留一个名额，并最多允许
  一个并发 probe。因此业务满载不会占用探测名额，探测排队或失败也绝不改写 tunnel 状态。

`forward status` 在同一 list 快照中为每个映射附带可选 `telemetry`：`peak_active`、`accepted_total`、近期
`open` 与该映射的 `traffic`。`forward up` 输出及映射身份/配置字段不变。`rate_window_seconds` 小于 5 表示
owner 或映射刚创建、窗口尚在填充；速率是近期平均值，不是瞬时值。

## 9. `jms stat` 审计快照

`jms stat [server]` 只读当前已认证用户自己的记录：资产会话来自 `/api/v1/terminal/my-sessions/`
（`date_start`），平台登录来自 `/api/v1/audits/my-login-logs/`（`datetime`）；它不解析资产、不创建 token、
不打开资产会话、不建立 SSH。认证与其他命令相同（可能提示 MFA）；上界在认证前捕获，因此 `stat` 自己的登录不在
窗口内。窗口为半开 `[since, until)`，要求 `since < until <= 捕获时间`；格式、默认值与退出码见
[usage_zh.md](usage_zh.md)，校验在读取配置/联网前完成。

分页**要么完整成立，要么报错**：各端点最新优先，页间重叠 `min(50, pageSize/2)`，按 `id` 去重，过滤窗口后按
时间与 `id` 最旧在前。每页校验结构、`id`、时间与顺序；历史 `count` 漂移不得超过重叠；相邻页必须保有重叠；
`next` 必须可用；`--max-pages` 为页预算。任何无法证明完整的页链都报错，**绝不报告为 0**；空窗口只有在完整页链
（`queries[].boundary_complete`，完成原因 `crossed_since`/`exhausted`）下才合法。

脱敏只保留固定 23 字段记录白名单（`id`、user/username、asset/asset_id、account、protocol、type、login_from、
remote_addr、duration、is_success、is_finished、date_start/date_end、ip、backend、status、datetime、user_agent、
reason/reason_display、terminal），只保留标量与带 `value`/`label` 的枚举对象；未知字段丢弃，密码/token/cookie
绝不进入结果或错误。`--json` 输出 `schema_version: 1` 快照（`server`、`snapshot_at`、`since`、`until`、
`scope: "current_user"`、`queries`、`sessions`、`logins`、`summary`）；未知状态保留，不强行算作失败。人类摘要
把服务端提供的标签中的控制字符替换为 `U+FFFD`，并以 **“Audit sessions are not counts of underlying SSH
authentications.”** 结尾。

审计语义：创建 owner 始终新增一条资产 shell 会话；只有 `Login` 实际认证时才新增平台登录（Web 缓存暖状态时
创建 owner 也可能新增 0 条），因此零平台登录本身不能证明 SSH 复用。未发生过期/恢复时，复用操作两者都不新增；
自动续期或重新登录 + `RenewSession` 会新增一条平台登录，但绝不重建 owner、不新增资产会话。要隔离 tunnel 行为，
先清理 Web 缓存，把固定窗口放在 owner setup 之后并包围复用操作，核对 `queries`；TUN-16 观察到 7 条 login 记录
但未做精确归因，单次结果只证明其窗口。

## 10. 代码与测试位置

| 路径 | 职责 |
|---|---|
| `internal/buildinfo/`、`internal/jumpserver/{handoff,audit,assets,errors}.go` | 构建身份；会话/续期凭据交接、审计分页、`ResolveAsset`/`RevalidateAsset`、`ErrAssetPermission` |
| `internal/tunnel/rpc/`、`internal/tunnel/helper/` | 帧编解码与 exec/pty/stdio/sftp/tcp 会话、stdin credit、清理、PTY 环境白名单；资产侧启动、loopback helper、并发上限与关闭 |
| `internal/tunnel/runtime/` | owner 生命周期、自身构建校验、owner-only 控制、锁、idle/pending open、链路 single-flight、建链/重建 revalidation、续期、`RenewSession` 热替换、SSH/helper 链路、forward listener、helper TCP RPC |
| `internal/stat/`、`internal/cli/{tunnel,tunnel_ops,tunnel_sftp,forward,serve,stat}.go` | 审计快照校验/分页/脱敏；Cobra 命令、flag、投影、输出与适配 |
| `internal/cli/sshpipe.go`、`internal/bridge/`、`internal/transfer/`、`e2e/` | `--via tunnel` 解析与进程/SFTP 连接缝；黑盒 harness（**没有** tunnel/stat live e2e 测试） |

包级测试是离线**协议/生命周期回归，不是验收证据**：

- `internal/tunnel/rpc`（帧、握手、exec/pty/stdio/sftp/tcp 含真实本地 PTY、TCP 半关闭、清理；
  `stdin_*_test.go` 覆盖 credit、有界队列与 EOF 顺序）与 `internal/tunnel/helper`（启动顺序、版本/能力/token
  拒绝、loopback、并发、关闭；ready 修复后 stress/race 通过）。
- `internal/tunnel/runtime`：真实子进程 daemon + Unix socket/Windows 命名管道 + 注入 opener；
  `daemon_identity_test.go` 在 API/socket 前拒绝构建/协议不匹配；`runtime_unit_test.go` 把权限撤销映射为
  `ErrIdentityChanged`；`auth_recovery_test.go` 覆盖续期、待刷新诊断、`RenewSession`、非交互 `ssh-pipe`、
  不重放与 `status`/`down` 不触发刷新；健康链路测试覆盖 `exec`/`pty`/`sftp`/`stdio` 与顺序/并发 forward 连接
  零资产 API/token、权限变化只在重建时观察、并发重建失败共享一次 attempt；`forward_test.go` 覆盖映射生命周期
  与独立 TCP 半关闭；`ssh_e2e_test.go` 用 `127.0.0.1:2222` 上的 fake KoKo 验证 helper TCP RPC。
- `internal/jumpserver/{handoff,revalidate}_test.go` 覆盖交接/续期/脱敏/不使用 Web 缓存，以及权限通过/撤销/
  空列表回退（override 不是证明）；`internal/stat` 与 `internal/cli` 覆盖 stat 输出及 CLI `--via`/ssh-pipe
  解析、PTY 环境、状态投影、forward 解析、退出码与续期接入。

这些测试不访问真实 JumpServer、真实钥匙串或真实网络。真实证据见
[TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)、
[FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md)；`e2e/README.md` 只列出现有 harness 测试。

## 11. 验收范围与 NOT RUN

真实验收必须使用开启 tunnel 前置条件的已授权 JumpServer/KoKo、真实本地终端/PTY、rsync/文件与资产侧匹配构建的
helper；fake/内存测试只作回归，SKIP 记为 NOT RUN。

- **真机证据：** TUN-1..TUN-11（`27f72d4`：预创建/自动启动 helper、复用 `exec`、固定窗口 `stat`、PTY login、
  rsync/SFTP、同资产中继、不匹配拒绝、干净 down、凭据隔离）；TUN-12（`fb69299`：完整流程与当时仍有效的逐操作
  实时权限校验；v1.2.3 后只在重建时校验，属历史证据）；TUN-13/14（`2f03fb3`/`818e1a6`：计数、host-only
  `ssh-pipe` alias）；TUN-15（v1.1.1 stdin 背压 + `--stdin-window`，本地
  ext4 上真实慢消费者 rsync；NFS NOT RUN）；TUN-16（PASS，`1.2.0-dev-authfix` + `242fef8`：真实 401 后 owner
  自动续期、CLI `Login` + `RenewSession` 热替换、PID 不变、forward 映射保留、status 无 `auth`、旧协议归一化）；
  TUN-17（PASS，`1.2.2-dev-pathfix` + `a96f47e`：裸命令名 helper 查找）。`93a46dc` ready 修复只经 stress/race
  测试。`stat` 真机证据为 TUN-3/TUN-12 两个固定窗口：页链完整、窗口内 0 记录、各命令自己的登录在
  `snapshot_at` 之后。
- **v1.2.3：** 未新增 TUN 真机功能行。健康链路复用与 single-flight 重建由离线回归及真实环境基准
  [REPORT-post-opt.md](../benchmarks/tunnel-forward/REPORT-post-opt.md) /
  [REPORT-retest-20270101.md](../benchmarks/tunnel-forward/REPORT-retest-20270101.md) 覆盖；基准在 clean
  `1.2.3-dev` 构建 `9d6bcf2`/`e2deedf` 上测得（生产代码与 `2537f69` 相同）。真机覆盖仅为 `forward` TCP 数据面：
  首字节 p50 顺序/8/16 并发为 12.2/22.2/27.2 ms（v1.2.2 为 102.7/179.7/276.5 ms），0 错误；64 B echo p50
  6.58 ms。4 流并行仅单轮；最终产物与 Windows 未另做验收。
- **forward：** [FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md) 为 **PARTIAL — 7 PASS，
  2 PARTIAL，1 NOT RUN**（`1.2.0-dev2` + `94cf0bd`）；FWD-5 前台（仅验证 SIGTERM）与 FWD-8 暴露（LAN 连接
  超时）为 PARTIAL，FWD-9 为 NOT RUN。
  Windows 第二轮 `0f906b48` 的九个 WIN-FWD 行通过（排除 LAN/跨主机可达性与 ACL/SID 对抗性探测，已源码审阅）；
  KoKo 会拆掉 EOF 的 SSH 通道，因此采用 helper TCP RPC。
- **NOT RUN / 未真机验证（不得当作已验收）：** TUN-16 子项（自然 24 h TTL；无 OTP 的交互 MFA；`ssh-pipe`
  真实 401；`forward up`/`tunnel up` 主动刷新；forward 数据面 401/FWD-9；活跃流跨过期；精确单条登录归因）；
  创建 owner 后真实撤销权限/撤销后重建；真实替换 daemon 的拒绝；自然 30 分钟 idle；与存活 Python owner 并存的
  `down --all`；`ssh-pipe` 在要求交互 MFA 时创建新 owner；自定义 helper 路径自动启动；跨服务器
  `sftp --via tunnel` 中继；Linux 本地 CLI/桌面终端；真实 NFS/68 GiB 全树；逐命令真机基准；`stat` 多页/真实
  不完整分页/未知状态；Windows v1.2.3 验收。Windows 资产/arm64/helper 仍不支持。

## 12. 架构与认证恢复

> 图示为当前 v1.2.3 语义，不含真实主机名或凭据值。SSH tunnel 路径与 Web/API 认证路径相互独立；Web 会话过期
> 不等同 tunnel 过期。`state` 仅 `ready`/`degraded`/`shutting_down`，status 不含 `auth` 字段；续期失败是
> owner 内部诊断与操作错误，保留 owner/listener/映射，link 保持 `degraded` 直到下一次重建成功。本地
> `protocol_version` 仍为 2，helper RPC 仍为 3。凭据只经创建 owner 的 stdin 交接与 owner-only 端点的
> `RenewSession` 传递；owner 不读写 config/钥匙串/Web 缓存，不重建自身或丢映射，不重放已开始工作。

### 12.1 组件与信任边界

```mermaid
flowchart LR
  subgraph WS["工作站（当前 OS 用户）"]
    CMD["CLI 命令<br/>exec / login / sftp / ssh-pipe<br/>forward / tunnel"]
    CTRL["owner-only 本地控制端点<br/>Unix socket / Windows 命名管道"]
    subgraph OWNER["本地 tunnel owner（隐藏 __tunnel-daemon）"]
      SLOT[("内存 session slot<br/>Bearer / cookie / CSRF<br/>+ 仅内存续期凭据")]
      CHECK["链路分发<br/>健康：直接复用，无 API<br/>断开：RevalidateAsset + CreateConnectionToken<br/>+ 有界 API 续期并重试一次"]
      FWD["forward manager 与显式本地 TCP listener<br/>仅 forward up 创建，默认 loopback"]
      LINK["一条复用的 KoKo SSH transport<br/>端口 2222，一次性 token"]
      CTRL --> CHECK
      CTRL --> FWD
      CTRL --> SLOT
      FWD --> CHECK
      CHECK -->|"up（数据面）"| LINK
      SLOT --> CHECK
      CHECK -->|"续期后的 Bearer / session"| SLOT
    end
  end
  subgraph ASSET["资产侧"]
    HELPER["jms serve helper<br/>资产 loopback + helper RPC 3<br/>exec / pty / stdio / sftp / tcp"]
    TARGET["资产侧目标服务"]
  end
  API["JumpServer REST API<br/>auth / assets / connection-token"]
  CMD -->|"Login + stdin 交接：SessionState<br/>+ 仅内存续期凭据"| SLOT
  CMD -->|"本地控制 open / status / down / forward / renew"| CTRL
  CMD -->|"HTTPS（CLI Login；config/keyring/Web cache）"| API
  CHECK -->|"HTTPS（仅内存凭据刷新 bearer）"| API
  CMD -->|"仅经 owner-only 端点：<br/>新 SessionState + 续期凭据"| CTRL
  LINK -->|"SSH 2222 / direct-tcpip"| HELPER
  HELPER -->|"操作 / 目标连接"| TARGET
  FWD -->|"helper RPC tcp（无 CLI 在场）"| HELPER
```

### 12.2 创建 owner、自动续期与 `RenewSession` 热替换

```mermaid
sequenceDiagram
    autonumber
    actor User as 用户
    participant CLI as CLI 命令
    participant API as JumpServer REST API
    participant Owner as 本地 tunnel owner
    participant Ctrl as owner-only 本地端点
    participant SSH as 复用的 KoKo SSH 2222
    participant Helper as 资产侧 jms serve（RPC 3）

    Note over CLI,Helper: A. 创建 owner：前台 Login（config/keyring/Web cache，按需 MFA）+ stdin 交接
    User->>CLI: tunnel up 或首条 --via tunnel 命令
    CLI->>API: Login
    API-->>CLI: Bearer + cookie / CSRF
    CLI->>Owner: 启动 daemon；经继承 stdin 管道发送 SessionState<br/>Bearer / cookie / CSRF + 仅内存续期凭据
    Owner->>Owner: 校验自身编译构建；写入 session；丢弃交接副本
    Owner->>API: RevalidateAsset + CreateConnectionToken（仅建链）
    Owner->>SSH: 以一次性 token 建立一条复用 SSH transport
    SSH->>Helper: 在无 PTY 登录 shell 启动 jms serve；校验 announcement 后发 token
    Helper-->>Owner: ready（build、RPC 3、能力）

    Note over CLI,Owner: C1. 重建需要认证：Open 在操作开始前失败；CLI 刷新会话并仅重试操作开始前的重建/Open 一次
    CLI->>Owner: 链路 down 时 open（owner-only 端点）
    Owner->>API: RevalidateAsset + CreateConnectionToken（仅重建）
    API-->>Owner: 401/认证 403；有界续期失败（需要交互 MFA 但无 OTP，或密码已改）
    Note over Owner: owner 内部待刷新诊断（不进入 tunnel status）<br/>owner、listener 与映射保留；link 保持 degraded 直到新会话重建成功
    Owner-->>Ctrl: ErrAuthExpired（本次 Open 未开始任何操作）
    Note over CLI: 交互命令（exec/login/sftp）可提示 MFA；ssh-pipe 只用 OTP/cache，绝不读 stdin
    CLI->>API: tunnelRenewState：Login + 轻量已认证 GET ListAssets(limit=1)
    API-->>CLI: 验证通过（暖缓存中被服务端拒绝的 Bearer 在此恢复）
    CLI->>Ctrl: RenewSession（新 SessionState + 续期凭据）
    Ctrl->>Owner: 校验同构建后转发
    Owner->>API: 不登录恢复；用替换会话执行一次 RevalidateAsset
    API-->>Owner: 校验通过
    Owner->>Owner: 原子替换 session slot；清除待刷新诊断
    CLI->>Owner: 仅重试操作开始前的链路重建/Open 一次（owner-only 端点）
    Owner->>API: 重建 RevalidateAsset + token（成功）
    Owner->>SSH: 建立重建后的链路
    Owner-->>CLI: Open 通过，开始本次新操作

    Note over CLI,Owner: C2. forward up / tunnel up（不调用 Open）：若存在内部待刷新诊断，先 Login + RenewSession（同 C1），否则直接继续；无 Open 重试
    CLI->>Ctrl: 复用 owner，检查诊断；继续 forward up（添加映射）或 tunnel up（读取状态）
    Ctrl-->>CLI: 映射已添加或状态已返回
```
