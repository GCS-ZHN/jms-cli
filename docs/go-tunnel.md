# Tunnel 与 stat 说明（Go）

> 面向开发与维护者的实现说明，中文；对外用户文档见 [README.md](../README.md)。
> 真实验收记录见 [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)；
> 架构总览见 [DEVELOP.md](../DEVELOP.md)。

本文覆盖当前主线中新增的两块能力：

- `jms tunnel up|status|down`、资产侧 `jms serve` helper，以及
  `exec` / `login` / `sftp` / `ssh-pipe` 的 `--via tunnel`；
- `jms stat` 审计快照。

这两块能力**没有**新增公开 Go 库 API。`stat` 只增加 CLI 与内部可选接口，`tunnel` 全部
位于 `internal/`。

## 1. 前提与边界

`tunnel` 依赖 KoKo 的 VS Code 风格隧道支持（JumpServer/KoKo 侧需要
`ENABLE_VSCODE_SUPPORT` 与 `ENABLE_LOCAL_PORT_FORWARD`）。资产侧必须在已建立的一次性
KoKo SSH 连接上，以无 PTY 登录 shell 运行匹配版本的 helper，并通过 SSH `direct-tcpip`
转发到 helper 的资产侧 loopback 监听端口。`jms` 不会修改服务端配置、不会自动上传 helper，
也不会在服务端创建文件。

参与同一隧道的三个 `jms` 进程必须兼容：

| 参与方 | 说明 |
|---|---|
| 本地 CLI | 执行 `tunnel up`、`tunnel status`、`tunnel down` 或带 `--via tunnel` 的命令 |
| 本地 owner（隐藏 daemon） | 由 CLI 以隐藏参数 `__tunnel-daemon` 重新执行自身二进制启动 |
| 资产 helper | 资产登录 shell 中的 `jms serve` |

“同一构建”按工具构建身份判断：**`Version` 与源码 `Revision` 都相等**，并要求身份可验证。
源码构建的默认版本是 `dev`，必须带可用的 VCS revision；只有 `dev` 而无 revision 的二进制
不能建立 tunnel 身份。不同版本、不同 revision 或混用 Python/旧协议实现不会互通，也不会被
静默复用。同一 commit 构建的 Linux 与 macOS 二进制（本地 CLI 与 Linux helper）只要
`Version` + `Revision` 相同即可配套；真实验收就是 macOS arm64 CLI + Linux x86-64 helper。

两条协议版本号彼此独立，不要混淆：

| 层 | 当前版本 | 作用 |
|---|---|---|
| 本地 CLI ↔ owner（Unix socket） | `protocol_version = 1` | 本地控制协议；`tunnel status --json` 的 `protocol_version` 与人类输出的 daemon 行 `protocol=` |
| helper startup 协议 | `startup_protocol = 1` | helper 在请求 token 前通过 stdout 宣告身份与能力 |
| 资产 RPC 协议 | `helper_protocol_version = 2` | `jms serve` 与 owner 之间的 RPC；`HELLO`/`ACK` 检查；状态的人类输出 helper 行 `protocol=`、JSON 的 `helper_protocol_version` |

当前 helper 宣布的能力固定为 `exec`、`pty`、`stdio`、`sftp`，分别对应
`exec`/`login`、`sftp`、`ssh-pipe` 所需的数据操作。`jms tunnel up` 要求全部能力；
`exec --via tunnel` 只要求 `exec`，`login --via tunnel` 要求 `pty`，
`sftp --via tunnel` 要求 `sftp`，`ssh-pipe --via tunnel` 要求 `stdio`。

## 2. 生命周期与认证

- **只有创建 owner 才可能登录**：`tunnel up` 或第一条 `--via tunnel` 在找不到匹配的存活
  owner 时，由 CLI 在前台按正常流程加载配置、调用 `Login`（含 MFA 提示，`ssh-pipe` 除外）、
  解析资产，并把一次性 API 会话交接给新 owner。`Login` 默认可复用独立的跨进程 Web 认证
  缓存，所以缓存有效时创建 owner 也未必产生新的平台登录或 MFA；它仍会建立一条资产 shell
  会话。已有 owner 的后续操作不调用 `Login`，与该磁盘缓存无关。
- **会话只通过私有管道交接**：owner 二进制从继承的 stdin 读取一份有界的
  `StartupConfig`（含 `SessionState`）；这份交接及其在 owner 中的使用只存在内存中，
  不写入磁盘、argv 或环境变量。owner 用 `RestoreSession` 恢复会话后立即丢弃交接副本，
  不会重新登录，也不读取或写入 Web 认证缓存。前台 `Login` 自己产生的加密缓存是独立机制，
  仍按 `jms cache` 管理。
- **owner 自校验编译构建**：隐藏 daemon 入口由 CLI 以当前编译版本调用
  `runtime.RunDaemon(buildVersion())`；owner 用 `buildinfo.Current` 得到自身编译的
  `Version+Revision` 并先验证。读取并校验启动配置后、恢复会话/建立资产链路/绑定 socket
  之前，要求自身构建与请求的 owner 构建及 helper 期望构建完全相同，且请求的 helper RPC
  协议为 `rpc.ProtocolVersion`（2）；不匹配返回不兼容错误（readiness 失败），不会触碰
  JumpServer API 或本地 socket。父进程传入的构建身份不能单独证明二进制身份，被替换的
  daemon 二进制因此不能冒充旧构建。
- **每次操作前按实时权限重新校验资产**：owner 用自己的已恢复 API 会话调用具体 session 的
  `RevalidateAsset`；它只做已认证 GET（资产搜索与详情），要求绑定的账号仍出现在当前
  `permed_accounts`（按 alias 或 username 匹配）且协议仍出现在 `permed_protocols`
  （大小写不敏感）。空白权限列表保留既有回退（账号 `@INPUT`、协议 `ssh`）。`ResolveAsset`
  会把调用方传入的非空账号/协议原样回填，**不能**证明权限仍存在，因此不再作为操作前校验
  的依据。权限被撤销返回 `ErrAssetPermission`，owner 映射为 `ErrIdentityChanged`（身份
  变更），不会锁存 `auth_expired`；只有真正的 401/认证过期才锁定 `auth_expired` 并拒绝
  后续操作、要求重建 owner。资产不存在/服务器身份或资产 ID/账号/协议变化同样按身份/可用性
  错误处理，不重新登录。
- **复用的操作不登录**：`tunnel up`、`exec`/`login`/`sftp`/`ssh-pipe --via tunnel` 命中
  已有兼容 owner 时直接复用，不调用登录 API；`tunnel status`、`tunnel down`、`Find`
  只读本地状态，不登录、不创建资产会话，也不重置 idle 计时。
- **本地控制**：owner 只监听当前用户的 Unix domain socket（默认
  `$XDG_RUNTIME_DIR/jms-tunnel`，没有该变量时 `<temp>/jms-tunnel-<uid>`；目录与 socket
  均为当前用户所有且仅 owner 可访问，并校验对端 uid）。**不创建本地 TCP 监听**；每个目标
  有独立锁与 socket 名，只清理自己创建且 inode 匹配的陈旧 socket。
- **idle 与停止**：默认 30 分钟无业务操作后自动退出；进行中的操作保持存活；失败的操作
  尝试和只读 status/list 探测不视为业务操作，不重置 idle。已接受、正在 setup（重新校验、
  确保链路、启动进程）的 open 请求以 pending 计数阻止 idle 关闭在 `opStarted` 前抢先发生，
  但不计入 `active_operations`；setup 失败不重置 idle 时钟，也不把 open 算成成功业务操作。
  `--idle-timeout 0` 表示永不过期（`idle_disabled: true`、`idle_timeout: "never"`）。
  `tunnel down` 停止选中的 owner 并中断其活跃操作；`tunnel down --all` 只停止本工具管理的
  Go owner。**不会触碰 Python tunnel owner**，也不会在多个 owner 匹配同一目标时猜测
  （需 `--account`/`--protocol` 消歧）。
- **不接管不匹配的 owner**：发现同目标但构建/协议不匹配的存活 owner 时返回不兼容错误，
  不会自动停止或复用。可用支持同一本地线协议的构建（匹配构建）显式 `tunnel down`，
  或等其 idle 退出。
- **helper 启动**：`tunnel up` 默认在资产登录 `PATH` 中查找名为 `jms` 的可执行文件并运行
  `jms serve ...`；可用 `--serve-command PATH` 指定其他资产侧路径/命令，用
  `--sftp-server ABS_PATH` 指定绝对 sftp-server 路径，用 `--stdin-window SIZE` 调整
  helper RPC stdin 字节信用窗口（默认 `1MiB`，范围 `32KiB`..`64MiB`，支持
  `512KiB`/`4MiB` 等二进制后缀；创建 owner 时生效，已存在 owner 需先 `down` 再以新参数
  `up`）。`exec`/`login`/`sftp`/`ssh-pipe` 的
  `--via tunnel` 没有 `--serve-command`，所以**自动启动**只适用于 helper 已以 `jms` 名称
  安装在资产登录 `PATH` 的情况；否则需先 `tunnel up --serve-command PATH` 预创建 owner。
  helper 参数由 owner 生成，不来自用户输入以外的 RPC 客户端。
- **连接故障与重放**：启动阶段可在连接/认证层有限重试（每次新建一次性 token）；操作一旦
  开始，取消、超时、helper 死亡或显式 down 都会终止/关闭对应进程组和通道，**绝不自动重试
  或重放命令**。link 断开后的新操作可以在开始前重新建立一次连接，但不会重放已经开始的
  操作。

## 3. 资产侧 `jms serve` 与启动握手

`jms serve` 是 `jms` 二进制中的资产侧 helper 命令（`--listen` 默认 `127.0.0.1:0`，
`--protocol` 默认 2，`--max-connections` 默认 16，`tunnel` 启动时传入 64，`--sftp-server`
可选绝对路径，`--stdin-window` 默认 `1MiB`、范围 `32KiB`..`64MiB`）。它不是通用网络服务：

- 只接受显式 loopback 监听地址（`127/8`、`::1` 或 `localhost`），非 loopback 在绑定前
  拒绝；绑定后报告实际 PID/端口。
- 启动协议只走 stdout，其他诊断走 stderr：
  1. helper 先输出一行 JSON announcement，声明 `build`（version + revision）、
     `startup_protocol`、`rpc_protocol`、`capabilities`、`pid`；此时**尚未读取任何 token**。
  2. 输出 `JMS_SERVE_TOKEN` 提示行。
  3. owner 校验 announcement 的构建、RPC 协议和所需能力全部通过后，才生成随机 256-bit
    token 并写入 helper 的 stdin。
  4. helper 校验 token，绑定 loopback listener，再输出一行 JSON ready（含真实 serve PID、
    host/port、相同构建/协议/能力）；owner 再校验 ready 并接受。
- helper 在写 ready JSON 行**之前**先发布进程内 ready 状态（`Server.Ready()` 可立即读到），
  若写 ready 行失败则回滚该状态并返回错误；避免 launcher 读到 ready 行后立刻查询状态时出现
  竞态（`93a46dc`）。
- 壳的 banner/prompt 可能混在行首或行尾，owner 逐行扫描并跳过非协议行，但绝不会在
  announcement 校验通过前发送 token。helper 侧也校验 HELLO 中的构建、协议和 token。
- stdin 在 token 之后持续被监视：EOF（例如 tunnel shell 关闭）触发优雅退出，取消所有活跃
  session、清理进程组并关闭 listener。owner 正常关闭时先关闭 helper stdin，再在宽限后
  强制关闭 SSH 通道。
- token 只通过继承的 shell stdin 与 RPC `HELLO` 传递；不出现在 argv、环境、文件、日志、
  状态或错误消息中。

## 4. 操作与 `--via tunnel`

`--via` 只接受 `tunnel`；其他值是用法错误（exit 2）。
`exec`/`login` 上 `--via tunnel` 不能与显式 `-b/--backend` 组合（tunnel 自己拥有传输），
`ssh-pipe` 的 `--via` 只在第一个位置参数前解析（和其余 jms 选项一样）。
openrsync 目标的 `<asset>@<server>` 或单个 `<asset>` 与 login 一样解析：省略 `@<server>`
时使用配置的默认 JumpServer alias，`<asset>@<server>` 显式选择服务器；classic
`-l <asset> <server>` 仍由独立 server 参数指定。
当前 CLI 帮助已显式说明这些规则：`exec --help`/`login --help` 说明 `--via tunnel` 与
`--backend` 的冲突以及 login 的 PTY 环境来自本次调用；`ssh-pipe --help` 说明
`--via tunnel` 必须放在目标前且该路径不读 MFA 输入。

- **`jms exec --via tunnel <target> <command...>`**：在共享 owner 的 SSH 连接上开一条
  `exec` RPC 通道（`shell -c`，非 login shell），独立 stdout/stderr 与退出码。默认
  `-t 30` 秒整体超时；成功时 stdout 按既有 exec 约定 trimmed + 换行输出到 stdout，远端
  stderr 原样到 stderr；远端非零退出把捕获的 stdout/stderr 写到 stderr 并透传远端退出码；
  超时/取消仅取消本次操作并返回运行错误，不重放。
- **`jms login --via tunnel <target>`**：先在本地检查真实 TTY（非 TTY 退出 1），再开真实
  PTY RPC 通道，复用 `internal/console` 的 raw mode、SIGWINCH、Ctrl+]、终端恢复。每次
  login 的远端环境从本次本地调用捕获：TERM 校验后转发，`dumb`/缺失/非法时回退
  `xterm-256color`；仅转发白名单
  `COLORTERM`、`TERM_PROGRAM`、`TERM_PROGRAM_VERSION`、`COLORFGBG`、`NO_COLOR`、
  `FORCE_COLOR`、`CLICOLOR`、`CLICOLOR_FORCE`，本地 `TERM=dumb` 时不会宣称
  `COLORTERM`/`FORCE_COLOR`/`CLICOLOR_FORCE`；不转发 `PATH`、`SSH_AUTH_SOCK`、locale 等
  任意变量。PTY 输出按原始字节转发（保色、保控制序列），resize 同步到远端 PTY，
  Ctrl+] 正常退出 0。
- **`jms sftp --via tunnel <src> <dst>`**：每个远端端点复用对应 owner 的 SSH 连接，经 RPC
  `sftp` 通道启动资产侧可信 sftp-server 并桥接原始 SFTP 字节；MD5 校验和 `dd`/`cat`/
  `stat`/`rm` 等传输辅助命令经 RPC `exec` 通道执行。并行、分块、md5、重试、`--chroot`
  等规则不变（默认 `./` = HOME，`/` 禁用转换）。同一资产的中继复用同一 owner，跨服务器
  中继会为两端各自建立 owner。helper 的 sftp-server 路径只来自 `tunnel up --sftp-server`
  的显式绝对路径或固定候选
  （`/usr/libexec/sftp-server`、`/usr/libexec/openssh/sftp-server`、
  `/usr/lib/openssh/sftp-server`、`/usr/lib/ssh/sftp-server`、`/usr/libexec/ssh/sftp-server`），
  **不查 PATH、不经 shell**；优先使用系统安装的 sftp-server。它直接访问资产文件系统，
  因此权限模型与审计记录可能不同于 KoKo 原生 SFTP，但 chroot 规则一致。
- **`jms ssh-pipe --via tunnel ...`**：在共享 owner 上运行全双工 `stdio` RPC 通道，stdout
  只承载 rsync 协议字节，stderr 与远端退出码按桥规则保留；`-e 'jms ssh-pipe --via tunnel'`
  可用，`--via tunnel` 必须写在目标参数之前。与直连 `ssh-pipe` 一样不注入 MFA stdin
  提示（配置了 OTP secret 时仍自动计算）；若需要创建新 owner 且服务端要求交互 MFA，
  会干净失败而不是读取协议输入。

### 4.1 stdin 字节信用与端到端背压

`exec` 没有 stdin；`stdio`、`pty`、`sftp` 的 client 在 `HELLO` 中携带可选字段
`stdin_flow_control: true`。helper 在 `ACK` 中返回初始 `stdin_window`（当前 1 MiB，
`stdinWindowBytes`/`MaxStdinWindow`），并在 `stdinWriter` 把字节**成功写入**子进程
stdin 后发送 `FrameStdinWindow`（帧类型 14，JSON `{"bytes": N}`）归还 credit；client
按 credit 发送 ≤32 KiB 的 `FrameStdin`，credit 用尽时阻塞 `Write` 而不持有
`FrameWriter` 锁，因此 helper 的 `controlLoop` 不会被数据背压阻塞，CANCEL/PING/RESIZE
仍可越过数据流控被及时处理。`stdio`/`sftp` 的 `FrameStdioEOF` 半关闭标记不占字节；
helper 的 stdin 缓冲是与窗口等大的按字节有界队列（不是按帧数计数），因此慢目标只会
产生端到端背压，遵守协议的 client 不会触发 `stdin_overflow`；legacy 或违反信用的
peer 仍受该字节上界保护并以 `stdin_overflow` 中止。

若子进程关闭 stdin 但仍在运行/输出，helper 向已协商 client 发送
`FrameStdinClosed`（帧类型 15）；阻塞的 `Write` 以 `ErrStdinClosed` 返回，进程的
stdout 与 EXIT 仍正常完成。会话层用写锁串行化 `Write`/`CloseWrite`，`CloseWrite`
等待在途 `Write` 后再发送 EOF，`CloseWrite` 之后的 `Write` 返回 `ErrSessionClosed`；
`Close`/取消通过停止信号唤醒等待 credit 的写端。runtime daemon 的 CLI↔owner stdin
relay 同样按 256 KiB 字节有界（不再按 32 个帧槽位），避免大量小帧占满槽位而阻塞
本地控制帧读取。

上述扩展是 RPC 协议 2 的可选协商字段/帧：不提升 `ProtocolVersion`、`helper_protocol_version`
（仍为 2）、`startup_protocol` 或 `tunnel status` schema；旧 helper 的 ACK 无
`stdin_window` 时新 client 退回 legacy、旧 client 不请求时 helper 不发送 14/15 帧。
真实 tunnel 仍要求本地 CLI/owner/helper 为同一 `Version`+`Revision` 构建。v1.1.0 及
更早构建对慢目标仍可能报 `stdin_overflow`，过渡期可在旧构建侧使用
`rsync --no-inc-recursive` 规避，直到三方都升级到包含该修复的匹配构建。

## 5. 状态与人类/JSON 输出

`tunnel up --json`、`tunnel status [target] --json` 输出同一结构；无目标 `status` 列出
全部 Go owner（JSON 数组）。

| 字段 | 含义 |
|---|---|
| `asset`、`server`、`account`、`protocol` | 绑定的资产、服务器别名、账号与协议（`ssh`） |
| `state` | `ready` / `degraded` / `auth_expired` / `shutting_down` |
| `link` | `up` / `down`（资产 SSH/helper 链路） |
| `auth` | `valid` / `expired`（已恢复 API 会话状态） |
| `daemon_version`、`daemon_revision` | 本地 owner 构建身份 |
| `helper_version`、`helper_revision` | 经 announcement 校验的 helper 构建身份 |
| `client_version`、`client_revision` | 当前查询 CLI 的构建身份 |
| `protocol_version` | 本地 CLI/daemon 线协议，当前 `1` |
| `helper_protocol_version` | 资产 RPC 协议，当前 `2` |
| `compatible` | 当前客户端与 owner 构建身份及本地线协议是否兼容 |
| `pid` | 本地 owner 进程 PID（不会等于 CLI 自身 PID） |
| `uptime`、`uptime_seconds` | owner 单调时钟 uptime（非墙钟差） |
| `serve_pid`、`port` | **资产侧** helper PID 与资产 loopback 端口；不是本地监听端口 |
| `active_operations` | 当前进行中的业务操作数 |
| `pty_count`、`exec_count`、`sftp_count`、`stdio_count` | 当前 owner 自启动以来已开始的高层 CLI 操作累计数：`login`、`exec`、`sftp`、`ssh-pipe`；与当前活跃数分开，空闲退出/重启后归零 |
| `idle_timeout`、`idle_disabled`、`idle_for` | idle 配置与当前空闲时长；禁用时 `idle_disabled: true`、`idle_timeout: "never"` |
| `capabilities` | helper 实际宣布的 RPC 能力列表 |

状态不包含 token、cookie 或密码。`tunnel status`/`list` 不登录、不打开资产会话、不重置
idle；`tunnel down` 不登录。不同构建的 owner 仍可被状态显示（`compatible: false`），以便
用匹配构建显式停止；不同本地线协议的 owner 无法查询。

人类输出增加 `operations: pty(logins)=N exec=N sftp=N stdio=N`。计数在高层操作成功开始后
增加（失败取消不回滚）。一次 `sftp` 传输打开的多个内部 SFTP 会话共享本地 usage ID，只计
一次；传输引擎内部的 md5/合并/stat 等 exec 命令标记为非 usage，不增加 `exec_count`。
usage 计数仅为本地诊断数据，不替代 JumpServer `stat` 审计。

## 6. `jms stat` 审计快照

`jms stat [server]` 只读当前登录用户自己的两类审计记录，不打开资产会话、不建立 SSH：

| 集合 | 端点 | 时间字段 |
|---|---|---|
| 资产会话 | `/api/v1/terminal/my-sessions/` | `date_start` |
| 平台登录 | `/api/v1/audits/my-login-logs/` | `datetime` |

请求带认证头、`display=1`、`limit`/`offset` 与对应 `order=-<时间字段>`（最新在前）；读取
使用只读审计接口，不经过资产解析或连接 token。`stat` 的认证与其他命令相同，可能提示
MFA；认证发生前先捕获上界，因此该命令自己的登录不在快照窗口内。

**窗口与时间**：窗口为半开区间 `[since, until)`。

- `--since` 默认是 `--timezone`（默认 `Asia/Shanghai`）下“今天”的午夜；`--until` 默认是
  捕获到的当前时间。
- 接受 ISO 日期/时间（含基本格式、周日期、显式偏移）与 JumpServer 显示格式
  `2026/12/27 10:00:00 +0800`；无偏移值按 `--timezone` 解释。微秒精度；内嵌
  `time/tzdata`，静态二进制不依赖系统 zoneinfo。
- 必须满足 `since < until <= 捕获时间`。日期值代表当天午夜。
- **退出码**：非法 `--page-size`/`--max-pages`/`--timezone`、未知参数、参数过多等用法错误
  退出 2；非法时间字符串、反向窗口、未来上界属于逻辑/窗口错误，退出 1；认证/API/分页
  不完整等运行错误退出 1；成功退出 0。窗口/参数校验在读取配置和访问网络前完成。

**分页完整性**：每个端点从最新页向旧页读取，页间保留
`min(50, pageSize/2)` 条重叠；按 `id` 去重，只保留窗口内记录，最终按时间、`id` 升序
（最旧在前）排列。每页校验记录结构、`id`、时间字段与最新在前顺序；服务端历史 `count`
漂移不得超过重叠条数、相邻页必须保有重叠、`next` 必须可用、页数不得超过 `--max-pages`；
任何无法证明完整的页链都返回错误，**绝不把不完整数据报告成 0**。空窗口是合法完整结果，
但必须有完整页链证据（`queries[].boundary_complete` 与完成原因）。

**脱敏**：快照只保留固定字段白名单：

`id`、`user`、`username`、`asset`、`asset_id`、`account`、`protocol`、`type`、
`login_from`、`remote_addr`、`duration`、`is_success`、`is_finished`、`date_start`、
`date_end`、`ip`、`backend`、`status`、`datetime`、`user_agent`、`reason`、
`reason_display`、`terminal`。未知字段丢弃；只保留标量，或带 `value` 的枚举对象
（仅 `value`/`label`）。密码、token、cookie 等不进入结果或错误。

**输出**：`--json` 为两空格缩进、保留非 ASCII、不转义 HTML 的稳定 schema（`schema_version: 1`）：
`server`（alias/host/username）、`snapshot_at`、`since`、`until`、`scope: "current_user"`、
`queries`（每个端点的页证据）、`sessions`、`logins`（均最旧在前）与 `summary`。
`summary` 给出两类记录的总数、按类型/资产/IP 分布、成功/失败/未知状态与未完成数；
缺失或未知 `status` 不会被强行算作失败。人类输出给出账户、窗口、资产会话和平台登录摘要，
对服务端提供的用户名/host/资产标签会先把控制字符替换为 `U+FFFD` 再写到终端（JSON 输出
本身已转义控制字符），并以 **“Audit sessions are not counts of underlying SSH
authentications.”** 结尾提醒审计会话不等同底层 SSH 认证次数。

**与 tunnel 验收的关系**：创建 tunnel owner 始终建立一条资产 shell 会话；只有 `Login`
实际执行平台认证时才会新增平台登录。启用 Web 认证缓存后，暖缓存下创建 owner 的平台登录
也可以为 0，因此“窗口内平台登录为 0”不再是 SSH 复用的独立证据；资产的 shell 会话是否
增加才是两类复用共同保留的判据。验证时仍先让 owner 创建/setup 完成，再以围绕复用操作的
时间窗运行 `stat`，确认 `sessions` 为 0 且 `queries` 完整。要去掉 Web 缓存的影响，应先
`jms cache clear` 再测量。`stat` 单次结果本身不能证明实现一般正确；它只证明给定窗口内的
审计记录，且受服务端审计写入/可见性影响。真实测量结果见 TUNNEL_CHECKLIST。

## 7. 代码与测试位置

| 路径 | 职责 |
|---|---|
| `internal/buildinfo/` | 工具构建身份（version + revision）与严格校验 |
| `internal/jumpserver/handoff.go` | 内存中 API 会话的导出/恢复 |
| `internal/jumpserver/audit.go` | 用户范围只读审计分页接口 |
| `internal/jumpserver/assets.go`、`errors.go` | `ResolveAsset`、只读 GET 的 `RevalidateAsset`（按实时 `permed_accounts`/`permed_protocols` 校验绑定选择）与 `ErrAssetPermission` |
| `internal/tunnel/rpc/` | 帧编解码、版本化 RPC、exec/pty/stdio/sftp 会话与进程组清理 |
| `internal/tunnel/helper/` | 资产侧 announce/token/ready 启动协议、loopback helper、并发上限与关闭 |
| `internal/tunnel/runtime/` | 本地 owner 生命周期、daemon 自身构建校验、Unix socket 客户端、锁、idle/pending open、实时权限 revalidation、SSH/helper 连接 |
| `internal/stat/` | `stat` 窗口校验、分页、脱敏、摘要与 JSON 输出 |
| `internal/cli/tunnel.go`、`tunnel_ops.go`、`tunnel_sftp.go`、`serve.go`、`stat.go` | Cobra 命令、flag、输出与适配 |
| `internal/cli/sshpipe.go`、`internal/bridge/`、`internal/transfer/` | `--via tunnel` 解析与可插拔进程/SFTP 连接缝 |
| `e2e/` | 现有 P0/P1/P2 黑盒 harness；**当前没有 tunnel/stat live e2e 测试** |

本地自动化测试（协议回归，不是验收证据）：

- `internal/tunnel/rpc`：帧边界、握手校验、exec/pty/stdio/sftp（含真实本地 PTY 与进程组
  取消清理）；
- `internal/tunnel/helper`：启动顺序、版本/能力/token 拒绝、loopback 限制、并发与关闭；
  `TestHelperStartupSequenceAndShutdown` 在 ready 顺序修复后以 `-count=20` 压测与 helper
  race `-count=2` 复核通过（详见 `TUNNEL_CHECKLIST.md` TUN-11）；
- `internal/tunnel/runtime`：真实子进程 daemon + Unix socket + 注入 opener 的生命周期、
  idle/revalidation/down/取消/不兼容不接管测试；`daemon_identity_test.go` 覆盖请求构建与
  daemon 自身编译构建不匹配时在任何 API/socket 前被拒绝（readiness 为 incompatible）；
  `runtime_unit_test.go` 覆盖权限撤销映射为 `ErrIdentityChanged` 且不锁存 `auth_expired`；
  `ssh_e2e_test.go` 用本地 fake KoKo（绑定 `127.0.0.1:2222`，端口不可用则 skip）驱动
  生产 SSH/helper 链路；
- `internal/jumpserver/revalidate_test.go`：`RevalidateAsset` 接受实时已授权账号/协议、
  拒绝被撤销的账号/协议（`ErrAssetPermission`）、保留空权限列表回退；同时证明
  `ResolveAsset` 的 override 行为不能被当作权限证明；
- `internal/stat`：窗口、分页/重叠/漂移/预算/不完整错误、脱敏、摘要、JSON、时间解析；
- `internal/cli`：`--via`/ssh-pipe 参数解析、PTY 环境白名单、tunnel 状态投影（含
  `protocol_version=1`、`helper_protocol_version=2`）；`stat` 的参数、退出码、登录前捕获
  快照与窗口、HTTP fake 集成测试。

这些测试不访问真实 JumpServer 或真实钥匙串，也不构成真机验收。真实 tunnel/stat 验收
由负责人在真实环境运行并记录在 [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)；
`e2e/README.md` 只记录实际存在的 harness 测试。

## 8. 尚未验证 / 已知限制

- 跨服务器 SFTP relay 经 `--via tunnel` 未真机验证（授权环境只有一个资产/服务器）；
  同资产 relay 以及经 tunnel 的上传/下载已验证。
- 真实验收在 macOS arm64 本地 CLI + Linux x86-64 资产 helper 上完成；Linux 本地 CLI 与
  桌面终端行为未单独验收（资产侧 Linux helper 的真实 PTY 已通过 tunnel `login` 验证）。
  较早一轮（`27f72d4`）与最终真机复审构建（`fb69299`）的同构建真机结果均记录在
  TUNNEL_CHECKLIST；`fb69299` 复审包含实时权限列表 revalidation（`exec --via tunnel`
  成功），并在 `TUN-12` 记录最新状态/窗口证据。最终审阅树为 `93a46dc`（`fb69299` 加
  helper ready 顺序修复；仅 helper 包改动，以 stress/race 测试复核，未重跑真机，因为
  `fb69299` 的真机流程已经成功）。较早 `27f72d4` 的运行仍是该 revision 的证据。
- 自动启动仅在 helper 以 `jms` 名称临时安装到资产登录 `PATH` 时验证；未验证其他部署方式
  或服务端自动化上传。`--serve-command` 预创建路径已验证。
- 401/会话过期的 `auth_expired` 实时恢复路径、默认 30 分钟 idle 自然过期、`down --all`
  与 Python owner 并存、以及 `ssh-pipe --via tunnel` 首次创建 owner 等场景未逐一真机
  验证；由本地生命周期/单元测试覆盖对应逻辑，真机覆盖范围以 TUNNEL_CHECKLIST 为准。
- 真实服务端撤销账号/协议权限后的拒绝路径未单独真机验收（最终复审成功验证了当前权限列表
  下的 revalidation；拒绝逻辑由 `revalidate_test.go`/`runtime_unit_test.go` 覆盖）；被替换
  的 daemon 二进制拒绝路径由 `daemon_identity_test.go` 覆盖，未做真机换二进制验证。
- `stat` 真机覆盖为一次固定窗口快照（窗口内 0 会话/0 登录、历史页完整）；多页大窗口、
  真实不完整分页报错与未知状态数据未在真机单独验收，由本地测试覆盖。
- `--via tunnel` 仅支持 `tunnel` 一个值；没有公开库的 tunnel 或 stat API。
- KoKo 快速退出输出丢失仍适用（与 tunnel 无关的现有上游限制）；tunnel 操作不改变该行为。
