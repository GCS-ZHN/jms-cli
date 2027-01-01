# Tunnel 与 stat 说明（Go）

> 面向开发与维护者的实现说明，中文；对外用户文档见 [README.md](../README.md)。
> 真实验收记录见 [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)；
> 架构总览见 [DEVELOP.md](../DEVELOP.md)。

本文覆盖当前主线中的三块能力：

- `jms tunnel up|status|down`、资产侧 `jms serve` helper，以及
  `exec` / `login` / `sftp` / `ssh-pipe` 的 `--via tunnel`；
- `jms forward up|status|down` 的本地到资产 TCP 端口转发；
- `jms stat` 审计快照。

这些能力**没有**新增公开 Go 库 API。`stat` 只增加 CLI 与内部可选接口，`tunnel`/`forward` 全部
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
| 本地 CLI ↔ owner（Unix socket 或 Windows 命名管道） | `protocol_version = 2` | 本地控制协议；含端口转发管理、一次性附着请求，以及本地协议 2 下向后兼容的 `RenewSession` 会话热替换请求（仅对同构建 owner 使用，不提升协议版本）；`tunnel status --json` 的 `protocol_version` 与人类输出的 daemon 行 `protocol=` |
| helper startup 协议 | `startup_protocol = 1` | helper 在请求 token 前通过 stdout 宣告身份与能力 |
| 资产 RPC 协议 | `helper_protocol_version = 3` | `jms serve` 与 owner 之间的 RPC；`HELLO`/`ACK` 检查；协议 3 增加 helper 侧 TCP 操作与显式输出半关闭帧；状态的人类输出 helper 行 `protocol=`、JSON 的 `helper_protocol_version` |

当前 helper 宣布的能力固定为 `exec`、`pty`、`stdio`、`sftp`、`tcp`，分别对应
`exec`/`login`、`sftp`、`ssh-pipe` 所需的数据操作。`jms tunnel up` 要求全部能力；
`exec --via tunnel` 只要求 `exec`，`login --via tunnel` 要求 `pty`，
`sftp --via tunnel` 要求 `sftp`，`ssh-pipe --via tunnel` 要求 `stdio`。

## 2. 生命周期与认证

- **创建 owner 时前台登录一次；复用操作通常不登录**：`tunnel up` 或第一条 `--via tunnel`
  在找不到匹配的存活 owner 时，由 CLI 在前台按正常流程加载配置、调用 `Login`（含 MFA 提示，
  `ssh-pipe` 除外）、解析资产，并把 API 会话与当前服务器的内存续期凭据交接给新 owner。
  `Login` 默认可复用独立的跨进程 Web 认证缓存，所以缓存有效时创建 owner 也未必产生新的
  平台登录或 MFA；它仍会建立一条资产 shell 会话。已有 owner 的后续操作通常直接复用，
  不调用 `Login`，与该磁盘缓存无关；只有会话被拒绝且自动续期失败时，才由下一次复用操作
  重新 `Login` 并热替换会话（见下文）。
- **会话与续期凭据只通过内存交接**：owner 二进制从继承的 stdin 读取一份有界的
  `StartupConfig`（含 `SessionState`）；`SessionState` 除 Bearer/cookie/CSRF 外，还携带当前
  服务器的内存续期凭据（username/password/OTP secret）。这份交接及其在 owner 中的使用只
  存在内存中，不写入磁盘、argv、环境变量、status 或日志；交接结构的格式化输出必须脱敏。
  owner 用 `RestoreSession` 恢复会话后立即丢弃交接副本，不读取配置/钥匙串，也不读取或写入
  Web 认证缓存；它可持有内存续期凭据用于有界 API 登录刷新 bearer（有 OTP secret 时自动
  TOTP；不重做表单登录/cookie），仍不持久化密码/token。前台 `Login` 自己产生的加密缓存是
  独立机制，仍按 `jms cache` 管理。
- **owner 自校验编译构建**：隐藏 daemon 入口由 CLI 以当前编译版本调用
  `runtime.RunDaemon(buildVersion())`；owner 用 `buildinfo.Current` 得到自身编译的
  `Version+Revision` 并先验证。读取并校验启动配置后、恢复会话/建立资产链路/绑定 socket
  之前，要求自身构建与请求的 owner 构建及 helper 期望构建完全相同，且请求的 helper RPC
  协议为 `rpc.ProtocolVersion`（3）；不匹配返回不兼容错误（readiness 失败），不会触碰
  JumpServer API 或本地 socket。父进程传入的构建身份不能单独证明二进制身份，被替换的
  daemon 二进制因此不能冒充旧构建。
- **仅建链/重建时按实时权限重新校验；健康链路纯转发；认证拒绝自动续期**：owner 只在建立或
  重建资产链路时用内存中的 API 会话调用具体 session 的 `RevalidateAsset`；它只做已认证
  GET（资产搜索与详情），要求绑定的账号仍出现在
  当前 `permed_accounts`（按 alias 或 username 匹配）且协议仍出现在 `permed_protocols`
  （大小写不敏感）。空白权限列表保留既有回退（账号 `@INPUT`、协议 `ssh`）。`ResolveAsset`
  会把调用方传入的非空账号/协议原样回填，**不能**证明权限仍存在，因此不再作为操作前校验
  的依据。权限被撤销返回 `ErrAssetPermission`，owner 映射为 `ErrIdentityChanged`（身份
  变更），不当作认证过期。链路健康后，`exec`/`login`/`sftp`/`ssh-pipe` 的 `--via tunnel`
  操作以及 `forward` 的每个新 TCP 连接都直接复用既有链路，是纯数据面流量：不调用
  `RevalidateAsset`、不访问 JumpServer API、不创建连接 token；权限变化只在下一次链路重建时
  被观察到。链路 down 时并发操作共享同一个 in-flight 建链校验/重建 attempt 及结果（含
  失败），避免连接突发逐个重放校验；leader 取消时 attempt 随之取消，等待者可后续重试。
  `RevalidateAsset` 以及建链/重建 `CreateConnectionToken` 遇 401 或
  明确认证 403 时，owner 复用 `autoRefresh` 用内存凭据做有界 API 登录（有 OTP secret 自动
  TOTP；不重做表单登录/cookie）并重试原 REST 请求一次；成功则继续，不再锁存失败状态。
  owner 及其 forward 映射不会被丢弃；失败的是当前链路重建，已开始操作绝不重放。自动续期失败（例如服务器要求交互
  MFA 而配置无 otp_secret、密码已改、无凭据）时，owner 仅在内部记录“待 CLI 刷新”的可恢复
  诊断并把认证错误返回给本次操作；该诊断**不进入** `tunnel status`/`tunnel up --json`
  或人类输出。它不表示 owner/隧道失效，不移除已有 forward listener/映射；link 保持
  degraded 直到下一次带新会话的重建成功。资产不存在/服务器身份或资产
  ID/账号/协议变化仍按身份/可用性错误处理，不重新登录。
- **自动续期失败后的 CLI 刷新与热替换**：恢复分两条路径。
  - **Open 型命令**（`exec`/`login`/`sftp` 的 `--via tunnel`、`ssh-pipe --via tunnel`）：
    owner 在操作开始前的 Open 返回认证错误后，CLI 执行正常 `Login`
    （`exec`/`login`/`sftp` 可交互 MFA；`ssh-pipe` 仅使用非交互 OTP/cache，绝不读 stdin），
    经 owner-only 本地控制端点发送 `RenewSession` 热替换会话，再仅重试操作开始前的 Open
    校验一次。
  - **`forward up`/`tunnel up`**：两者不调用 Open。复用已有 owner 时，CLI 检查 owner 内部
    “待 CLI 刷新”诊断（不进入 `tunnel status`）；若存在，先执行正常 `Login`（可交互 MFA）
    → `RenewSession` 热替换，再继续添加映射或返回状态；若不存在则直接继续、不登录，也没有
    Open 重试。

  CLI 的 `tunnelRenewState` 在 `Login` 后先做一次轻量已认证 GET（`ListAssets`，`limit=1`）
  验证，确保暖缓存中“尚未本地过期但已被服务端拒绝”的 Bearer 也触发正常有界恢复（交互命令
  此时会提示 MFA），再把新 `SessionState` 交给 owner。`RenewSession` 是本地协议 2 下向后
  兼容的新增请求，仅对同构建 owner 使用；owner 验证后原子替换 session slot。整个过程不重建
  owner、不丢 forward 映射、不重放已开始命令；成功恢复后清除内部待刷新诊断。存在 forward
  listener 时，即使认证暂时失败，owner 仍继续持有监听、不因 idle 退出。`tunnel status`/
  `down`、`forward status`/`down` 仍只读/本地管理，不登录、不触发刷新。复用 owner 时若内部
  待刷新诊断已存在，CLI 也可能在继续前主动执行上述刷新（包括 Open 型命令）；Open 阶段才
  暴露的认证拒绝走上述 Open 失败重试路径。
- **复用操作通常不登录、只读控制不触发刷新**：`tunnel up`、`exec`/`login`/`sftp`/
  `ssh-pipe --via tunnel` 命中已有兼容 owner 时通常直接复用，不调用登录 API；仅当
  owner 内部待刷新或服务端拒绝时按上述路径自动续期或由 CLI 刷新（Open 型命令由 Open 失败
  触发并重试重建/Open 一次；`forward up`/`tunnel up` 主动检查待刷新诊断后刷新并继续）。`tunnel status`、
  `tunnel down`、`forward status`、`forward down`、`Find` 只读本地状态或做本地管理，不登录、
  不触发续期、不创建资产会话，也不重置 idle 计时。
- **本地控制**：**不创建本地 TCP 控制监听**。Linux/macOS 的 owner 只监听当前用户的 Unix
  domain socket（默认 `$XDG_RUNTIME_DIR/jms-tunnel`，没有该变量时
  `<temp>/jms-tunnel-<uid>`；目录与 socket 均为当前用户所有且仅 owner 可访问，并校验
  对端 uid）。每个目标有独立锁与 socket 名，只清理自己创建且 inode 匹配的陈旧 socket。
  Windows 使用 `%LOCALAPPDATA%\jms\tunnel` 下的端点描述文件与
  `\\.\pipe\jms-tunnel-*` 命名管道：管道/描述文件/锁文件使用受保护 DACL（当前用户、
  SYSTEM、Administrators），拒绝重解析点，连接两端按对端 PID 校验进程 SID，目标锁使用
  LockFileEx。daemon readiness 走父进程创建的随机命名管道；环境变量只传非秘密名称，
  配置/session 仍只走 stdin，父子校验 PID。只有显式 `forward up` 才创建本地 TCP 数据监听。
- **idle 与停止**：默认 30 分钟无业务操作后自动退出；进行中的操作保持存活；失败的操作
  尝试和只读 status/list 探测不视为业务操作，不重置 idle。已接受、正在 setup（复用或重建
  链路、启动进程）的 open 请求以 pending 计数阻止 idle 关闭在 `opStarted` 前抢先发生，
  但不计入 `active_operations`；setup 失败不重置 idle 时钟，也不把 open 算成成功业务操作。
  `--idle-timeout 0` 表示永不过期（`idle_disabled: true`、`idle_timeout: "never"`）。
  `tunnel down` 停止选中的 owner 并中断其活跃操作；`tunnel down --all` 只停止本工具管理的
  Go owner。**不会触碰 Python tunnel owner**，也不会在多个 owner 匹配同一目标时猜测
  （需 `--account`/`--protocol` 消歧）。存在 forward listener 时，即使认证暂时失败也继续
  持有 owner、不因 idle 退出。
- **不接管不匹配的 owner**：发现同目标但构建/协议不匹配的存活 owner 时返回不兼容错误，
  不会自动停止或复用。可用支持同一本地线协议的构建（匹配构建）显式 `tunnel down`，
  或等其 idle 退出。
- **helper 启动**：`tunnel up` 默认查找名为 `jms` 的可执行文件并运行 `jms serve ...`。
  裸命令名使用显式常见 `PATH` 前缀（`$HOME/.local/bin`、`$HOME/bin`、`/usr/local/bin`、
  `/opt/homebrew/bin`、`/usr/bin`、`/bin`、`/usr/local/sbin`、`/usr/sbin`、`/sbin`）
  再追加资产 shell 现有 `PATH`，不依赖 login shell profile 是否把用户目录加入 `PATH`；
  可用 `--serve-command PATH` 指定其他资产侧路径/命令（含 `/` 的路径按原样执行，不展开
  `~`），用
  `--sftp-server ABS_PATH` 指定绝对 sftp-server 路径，用 `--stdin-window SIZE` 调整
  helper RPC stdin 字节信用窗口（默认 `1MiB`，范围 `32KiB`..`64MiB`，支持
  `512KiB`/`4MiB` 等二进制后缀；创建 owner 时生效，已存在 owner 需先 `down` 再以新参数
  `up`）。`exec`/`login`/`sftp`/`ssh-pipe` 的
  `--via tunnel` 没有 `--serve-command`，所以**自动启动**只适用于 helper 已以 `jms` 名称
  安装在常见 `PATH` 目录（或资产登录 `PATH`）的情况；否则需先
  `tunnel up --serve-command PATH` 预创建 owner。
  helper 参数由 owner 生成，不来自用户输入以外的 RPC 客户端。
- **连接故障与重放**：启动阶段可在连接/认证层有限重试（每次新建一次性 token）；认证拒绝的
  REST 重试仅限上述自动续期后重试原请求一次。操作一旦开始，取消、超时、helper 死亡或显式
  down 都会终止/关闭对应进程组和通道，**绝不自动重试或重放命令**；SSH 链路或既有流不受
  认证续期/热替换影响。link 断开后的新操作可以在开始前重新建立一次连接，但不会重放已经
  开始的操作。

## 3. 资产侧 `jms serve` 与启动握手

`jms serve` 是 `jms` 二进制中的资产侧 helper 命令（`--listen` 默认 `127.0.0.1:0`，
`--protocol` 默认 3，`--max-connections` 默认 16，`tunnel` 启动时传入 64，`--sftp-server`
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

`exec` 没有 stdin；`stdio`、`pty`、`sftp`、`tcp` 的 client 在 `HELLO` 中携带可选字段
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

上述扩展在 RPC 协议 2 中是可选协商字段/帧（v1.1.1）：旧 helper 的 ACK 无
`stdin_window` 时新 client 退回 legacy、旧 client 不请求时 helper 不发送 14/15 帧。
当前协议 3 在保留这些语义的基础上增加 `tcp` 操作与 `FrameStdoutEOF`；不同 RPC 版本严格
拒绝，`startup_protocol` 仍为 1。真实 tunnel 始终要求本地 CLI/owner/helper 为同一
`Version`+`Revision` 构建。v1.1.0 及更早构建对慢目标仍可能报 `stdin_overflow`，过渡期可在
旧构建侧使用 `rsync --no-inc-recursive` 规避，直到三方都升级到包含该修复的匹配构建。

## 5. 端口转发（`forward`）

`jms forward` 提供 VS Code Remote 式方向的本机端口转发：把本机监听端口接到
**资产侧可达**的 TCP 服务。最常见目标是资产自身的 loopback，例如
`jms forward up -L 15432:127.0.0.1:5432 db-01@prod` 表示本机
`127.0.0.1:15432` 转发到 `db-01` 上的 `127.0.0.1:5432`。目标主机由资产解析和连接，
不是本机地址，也不是反向转发或 SOCKS。

### 5.1 资源归属与命令

`forward up` 复用现有 per-target tunnel owner；没有 owner 时仍按普通流程前台登录一次并
创建，有兼容 owner 时直接添加映射（若其内部存在待刷新诊断，则先正常 `Login` 并通过
`RenewSession` 热替换会话再添加；`forward up` 不调用 Open，不存在 Open 重试）。监听由
owner 绑定和接受，CLI 通过 owner-only Unix
socket 只发送管理请求，不承载转发字节。因此 CLI 退出后使用默认 `up` 的映射继续存在。
映射不保存在磁盘，不随 owner 重启恢复。

- `forward up -L [bind:]local_port:target_host:target_port TARGET`：添加映射。省略 bind
  为 `127.0.0.1`，显式非回环地址才对外监听并在输出中显示警告；本地端口 `0` 由 owner
  选择实际端口并返回。一次调用的多个映射全部绑定成功或全部回滚。
- `forward up --foreground -L ... TARGET`：映射由本次控制连接临时持有；CLI 正常退出、
  被杀或终端断开时由 owner 自动移除，owner 关闭时前台命令也退出。监听仍由 owner 持有，
  没有第二套 CLI 监听实现。
- `forward status [TARGET] [--json]`、`forward down [--local ADDR:PORT] TARGET` 和
  `forward down --all`：本地管理，不登录。移除映射立即关闭监听和该映射已接受的连接；
  它不默认停止 owner，最后一个映射移除后 owner 重新按原有 idle 规则运行。
- `tunnel down` 仍停止整个 owner，并关闭其全部转发映射与连接。不兼容的 owner 不会被
  自动接管；由于本地协议已升到 2，新 CLI 需要匹配协议才能管理旧协议 owner。

映射记入 `ForwardListeners`；存在映射时 owner 不因 idle 退出，即使认证暂时失败（owner
内部标记待 CLI 刷新）也继续持有 listener 与映射，等待下一次操作自动续期或 CLI 通过
`RenewSession` 热替换会话，不重建 owner、不丢映射。映射不计入业务操作累计数；
`forward_count` 按成功的 `forward up` 请求累计一次，不按 TCP 连接累加。每个映射执行
`--max-connections`（默认 64，达到后暂停接受）；真实 SSH/服务端仍可施加更低限制。

### 5.2 数据路径与半关闭

owner 接受本地 TCP 连接后，先检查资产链路：健康链路直接复用，不访问 JumpServer API、
不做权限复查、不创建 token；只有链路未建立或已断开时才重新校验资产/账号/协议、
创建一次性 token 并重建链路。随后在既有（或刚重建的）KoKo SSH 连接上向 helper 开一条
`direct-tcpip` 通道，并通过 RPC `tcp` 操作让 helper 从资产侧连接目标。数据在 owner 的
本地 TCP 与 helper RPC 帧之间双向复制：

```text
本机应用 → owner 持有的本地 TCP 监听 → owner 的 KoKo SSH 连接
         → direct-tcpip 到 helper → helper TCP RPC → 目标 TCP 服务
```

最初尝试由 owner 直接向目标开 `direct-tcpip`，但真机验收发现 KoKo 在 SSH 通道 EOF 时会
拆掉整条通道：客户端写侧半关闭后目标的回包丢失，目标先半关闭后客户端继续发送的数据也
不到达目标。因此最终路径用 helper 的真实 TCP socket 完成连接，并用 RPC 显式帧表达两个
方向的 EOF；不能把 SSH channel EOF 当作 TCP 半关闭。

helper 只有在目标 TCP 连接建立后才发送 ACK。客户端到目标的半关闭使用
`FrameStdioEOF`，helper 对目标 `CloseWrite()`；目标输出 EOF 由 helper 发送
`FrameStdoutEOF`，owner 只关闭本地写方向，仍可继续发送。双方结束、重置、取消、移除映射
或 owner 关闭时才关闭两端。客户端数据走有字节 credit 的 `FrameStdin`，helper 输出走
`FrameStdout`，队列有界并传播背压；没有默认的连接空闲超时。每条本地连接对应一个独立
helper RPC 连接（受 helper `--max-connections` 总量限制，默认 64，并与其他 tunnel 操作
共享），没有多路复用；映射管理请求发出后不自动重放。

没有已建立连接级别的自动重连、断点续传或数据重放：中断的单条流直接关闭，由应用重新
连接；已发送但结果不明的字节不会被客户端重发。只要 owner 和映射仍存活，新的本地连接
会在健康链路上直接建立 helper TCP 连接（纯数据面，无 API/权限校验/token）；链路断开时
先在开始前校验绑定资产并重建资产链路，已经中断的操作不会恢复。认证暂时失败不等同 owner
退出：映射与 listener 保留，新的本地连接会触发重建校验与自动续期，若仍失败则只关闭
该新连接；下一次复用操作可由 CLI 热替换会话后继续使用既有映射。owner 退出、崩溃、被
`tunnel down` 或机器重启后，映射和监听不存在，owner
不会自动重启、重新登录或恢复映射；需要检查状态后重新执行 `forward up`，可能触发
登录/MFA。`--foreground` 在 owner 消失时直接退出，也不重建。

### 5.3 本地协议与安全边界

本地控制协议 2 包含 add/list/remove 请求、携带临时映射的一次性附着连接，以及同协议下
向后兼容的 `RenewSession` 会话热替换请求（仅同构建 owner 使用）。所有写请求都校验精确
构建与目标，附着连接断开时释放该会话拥有的映射；普通状态仍只读。helper RPC 仍为协议 3：
包含 `tcp` 能力/操作、`HELLO` 的 `target_host`/`target_port` 与
`FrameStdoutEOF`，并复用已有的 stdin credit 与半关闭帧。协议版本不同严格拒绝，不复用旧
helper。

目标由 helper 进程以资产登录账号解析和连接，所以 `target_host` 受资产网络与该账号权限
约束；KoKo 只看到 helper 通道，不看到逐目标转发，JumpServer 的资产 sshd
`AllowTcpForwarding`/`PermitOpen` 也不作用于 helper 建立的 TCP 连接。JumpServer 没有
可依赖的端口级授权或内容审计，不能把本功能宣传为服务端目标策略边界。helper 仍受 RPC
token、owner 本地控制端点权限、构建/协议校验及固定操作集保护。健康链路的每次本地连接
不再做资产/账号/协议复查；只有链路未建立或重建时才校验绑定资产。

owner 的控制面仍只有 owner-only 本地控制端点（Unix socket 或 Windows 命名管道）；本地 TCP 是用户显式创建、由 owner 持有的
数据监听。默认只监听回环，但回环 TCP 没有应用层认证，同机其他用户也可连接；显式非回环
绑定更是网络可达的未认证入口，所以 `status` 必须持续显示暴露状态。日志与状态不记录数据
负载、token 或 cookie。

当前不做 `-R`、`-D`/SOCKS、Unix socket、自动端口发现、多路复用、重启恢复或无 helper 的
owner。`forward` 是 CLI-only；根包公开 API 不变。

## 6. 状态与人类/JSON 输出

`tunnel up --json`、`tunnel status [target] --json` 输出同一结构；无目标 `status` 列出
全部 Go owner（JSON 数组）。状态只展示隧道自身信息：**不包含 `auth` 字段**，人类输出也
没有 `auth=...`。认证续期失败只是 owner 内部诊断与操作错误原因，不是隧道状态字段。
兼容说明：旧 protocol-2 owner 可能仍上报遗留内部值 `state=auth_expired`；新 CLI 在展示层
将其归一化为 `state=degraded`，绝不把认证状态显示成 tunnel 状态，`tunnel status --json`
仍无 `auth` 字段；该兼容路径已在 TUN-16 真机验证。

| 字段 | 含义 |
|---|---|
| `asset`、`server`、`account`、`protocol` | 绑定的资产、服务器别名、账号与协议（`ssh`） |
| `state` | 仅 `ready` / `degraded` / `shutting_down` |
| `link` | `up` / `down`（资产 SSH/helper 链路） |
| `daemon_version`、`daemon_revision` | 本地 owner 构建身份 |
| `helper_version`、`helper_revision` | 经 announcement 校验的 helper 构建身份 |
| `client_version`、`client_revision` | 当前查询 CLI 的构建身份 |
| `protocol_version` | 本地 CLI/daemon 线协议，当前 `2` |
| `helper_protocol_version` | 资产 RPC 协议，当前 `3` |
| `compatible` | 当前客户端与 owner 构建身份及本地线协议是否兼容 |
| `pid` | 本地 owner 进程 PID（不会等于 CLI 自身 PID） |
| `uptime`、`uptime_seconds` | owner 单调时钟 uptime（非墙钟差） |
| `serve_pid`、`port` | **资产侧** helper PID 与资产 loopback 端口；不是本地监听端口 |
| `active_operations` | 当前进行中的业务操作数 |
| `pty_count`、`exec_count`、`sftp_count`、`stdio_count` | 当前 owner 自启动以来已开始的高层 CLI 操作累计数：`login`、`exec`、`sftp`、`ssh-pipe`；与当前活跃数分开，空闲退出/重启后归零 |
| `forward_listeners`、`forward_count` | 当前 owner 持有的转发监听数，以及自启动以来成功的 `forward up` 请求数；转发连接计入 `active_operations`（kind `forward`），监听本身不计为业务操作 |
| `idle_timeout`、`idle_disabled`、`idle_for` | idle 配置与当前空闲时长；禁用时 `idle_disabled: true`、`idle_timeout: "never"` |
| `capabilities` | helper 实际宣布的 RPC 能力列表 |

`state` 仅 `ready`/`degraded`/`shutting_down`；状态只展示隧道自身信息，不包含 `auth` 字段。
认证续期失败只是 owner 内部诊断与操作错误原因（可恢复且待下一次 CLI 刷新），**不是**
tunnel 过期：它不移除 owner、已有 forward listener/映射或已开始的数据流，link 保持
degraded 直到下一次重建成功；存在 forward listener 时 owner 仍继续持有监听。
成功续期或 `RenewSession` 热替换后清除内部待刷新诊断。状态不包含 token、cookie、密码或
续期凭据。`tunnel status`/`down`、`forward status`/`down` 只读/本地管理，不登录、不触发
续期、不打开资产会话、不重置 idle。不同构建的 owner 仍可被状态显示（`compatible: false`），
以便用匹配构建显式停止；不同本地线协议的 owner 无法查询。本地 `protocol_version` 仍为
`2`（含向后兼容的 `RenewSession` 请求，仅同构建 owner 使用），helper RPC
`helper_protocol_version` 仍为 `3`。

人类输出增加 `operations: pty(logins)=N exec=N sftp=N stdio=N`。计数在高层操作成功开始后
增加（失败取消不回滚）。一次 `sftp` 传输打开的多个内部 SFTP 会话共享本地 usage ID，只计
一次；传输引擎内部的 md5/合并/stat 等 exec 命令标记为非 usage，不增加 `exec_count`。
usage 计数仅为本地诊断数据，不替代 JumpServer `stat` 审计。

人类输出另有 `forwarding: listeners=N total=N`。守护进程行现在显示 `protocol=2`，
helper 行显示 `protocol=3`；`forward_listeners` 非零并不意味着有新业务操作。

## 7. `jms stat` 审计快照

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
增加才是两类复用共同保留的判据。未发生会话过期/恢复时，复用操作不应新增平台登录；但
自动续期（owner 用内存凭据做 API 登录）或自动续期失败后 CLI 重新 `Login` 经
`RenewSession` 热替换会话，会在审计窗口新增一条平台登录日志——这是文档化行为，不应误判为
新建 owner，也不伴随新增资产会话。验证时仍先让 owner 创建/setup 完成，再以围绕复用操作的
时间窗运行 `stat`，确认 `sessions` 为 0 且 `queries` 完整；验证“过期/恢复新增平台登录”
需单独设计窗口；TUN-16 真机审计窗口观察到 7 条 login logs（含 Web/platform 登录），但未做
精确单条归因，不能声称某次自动续期只产生一条日志。要去掉 Web 缓存的影响，应先
`jms cache clear` 再测量。`stat` 单次结果本身不能证明实现一般正确；它只证明给定窗口内的
审计记录，且受服务端审计写入/可见性影响。真实测量结果见 TUNNEL_CHECKLIST。

## 8. 代码与测试位置

| 路径 | 职责 |
|---|---|
| `internal/buildinfo/` | 工具构建身份（version + revision）与严格校验 |
| `internal/jumpserver/handoff.go` | 内存中 API 会话与内存续期凭据（username/password/OTP secret）的导出/恢复及脱敏 |
| `internal/jumpserver/audit.go` | 用户范围只读审计分页接口 |
| `internal/jumpserver/assets.go`、`errors.go` | `ResolveAsset`、只读 GET 的 `RevalidateAsset`（按实时 `permed_accounts`/`permed_protocols` 校验绑定选择）与 `ErrAssetPermission` |
| `internal/tunnel/rpc/` | 帧编解码、版本化 RPC、exec/pty/stdio/sftp/tcp 会话与进程组清理 |
| `internal/tunnel/helper/` | 资产侧 announce/token/ready 启动协议、loopback helper、并发上限与关闭 |
| `internal/tunnel/runtime/` | 本地 owner 生命周期、daemon 自身构建校验、平台本地控制客户端（Unix socket / Windows 命名管道）、锁、idle/pending open、仅建链/重建时的实时权限 revalidation、自动续期、会话热替换（`RenewSession`）、SSH/helper 连接、端口转发监听与 helper TCP RPC 通道 |
| `internal/stat/` | `stat` 窗口校验、分页、脱敏、摘要与 JSON 输出 |
| `internal/cli/tunnel.go`、`tunnel_ops.go`、`tunnel_sftp.go`、`forward.go`、`serve.go`、`stat.go` | Cobra 命令、flag、输出与适配 |
| `internal/cli/sshpipe.go`、`internal/bridge/`、`internal/transfer/` | `--via tunnel` 解析与可插拔进程/SFTP 连接缝 |
| `e2e/` | 现有 P0/P1/P2 黑盒 harness；**当前没有 tunnel/stat live e2e 测试** |

本地自动化测试（协议回归，不是验收证据）：

- `internal/tunnel/rpc`：帧边界、握手校验、exec/pty/stdio/sftp/tcp（含真实本地 PTY、真实 TCP 半关闭与进程组
  取消清理）；
- `internal/tunnel/helper`：启动顺序、版本/能力/token 拒绝、loopback 限制、并发与关闭；
  `TestHelperStartupSequenceAndShutdown` 在 ready 顺序修复后以 `-count=20` 压测与 helper
  race `-count=2` 复核通过（详见 `TUNNEL_CHECKLIST.md` TUN-11）；
- `internal/tunnel/runtime`：真实子进程 daemon + Unix socket/Windows 命名管道 + 注入 opener 的生命周期、
  idle/revalidation/down/取消/不兼容不接管测试；`daemon_identity_test.go` 覆盖请求构建与
  daemon 自身编译构建不匹配时在任何 API/socket 前被拒绝（readiness 为 incompatible）；
  `runtime_unit_test.go` 覆盖权限撤销映射为 `ErrIdentityChanged` 且不锁存认证过期；
  健康链路复用回归覆盖 `exec`/`pty`/`sftp`/`stdio` 与新 forwarded TCP 连接在权限变化后仍不访问
  资产 API/不创建 token，且仅在链路重建时重新校验；runtime/CLI 回归覆盖 401/明确认证 403
  时用内存凭据自动续期并重试原 REST 一次、续期失败
  返回认证错误并在 owner 内部标记待刷新（不进入 status）且保留 owner/forward 映射、下一次重建
  操作经 `RenewSession` 热替换会话后继续且不重建 owner/不丢 forward 映射、`ssh-pipe`
  不交互、不重放已开始操作、`status`/`down` 不触发刷新；
  `forward_test.go` 覆盖映射绑定/移除/并发上限资源、持久与前台生命周期、独立 TCP 半关闭；
  `ssh_e2e_test.go` 用本地 fake KoKo（绑定 `127.0.0.1:2222`，端口不可用则 skip）驱动
  生产 SSH/helper 链路，并验证转发通过 helper TCP RPC 而不是直接向目标开通道；
- `internal/jumpserver/handoff_test.go`：`SessionState` 携带内存续期凭据、401 时自动续期并
  重试原请求一次、无凭据不续期、交接结构脱敏且不读写 Web 认证缓存；
- `internal/jumpserver/revalidate_test.go`：`RevalidateAsset` 接受实时已授权账号/协议、
  拒绝被撤销的账号/协议（`ErrAssetPermission`）、保留空权限列表回退；同时证明
  `ResolveAsset` 的 override 行为不能被当作权限证明；
- `internal/stat`：窗口、分页/重叠/漂移/预算/不完整错误、脱敏、摘要、JSON、时间解析；
- `internal/cli`：`--via`/ssh-pipe 参数解析、PTY 环境白名单、tunnel 状态投影（含
  `protocol_version=2`、`helper_protocol_version=3`）、转发映射解析；`stat` 的参数、退出码、登录前捕获
  快照与窗口、HTTP fake 集成测试。

这些测试不访问真实 JumpServer 或真实钥匙串，也不构成真机验收。真实 tunnel/stat 验收
由负责人在真实环境运行并记录在 [TUNNEL_CHECKLIST.md](../testdata/acceptance/TUNNEL_CHECKLIST.md)；
`e2e/README.md` 只记录实际存在的 harness 测试。

## 9. 尚未验证 / 已知限制

- 端口转发已有一次真实 JumpServer/KoKo 验收（`1.2.0-dev2` + revision `94cf0bd...`，
  `vcs.modified=true`，helper RPC 3），记录在
  [FORWARD_CHECKLIST.md](../testdata/acceptance/FORWARD_CHECKLIST.md)：7 PASS、2 PARTIAL、
  1 NOT RUN。真实路径已验证后台映射、owner 复用、HTTP/二进制、双向 TCP 半关闭、并发上限、
  前台 SIGTERM 清理、移除/owner 停止和目标失败；未覆盖权限撤销真机、会话过期后 forward
  数据面单连接 401 自动续期（TUN-16 已验证 owner 自动续期/CLI 热替换且既有 mapping 保留，
  但 FWD-9 仍 NOT RUN）、SIGINT/SIGKILL、跨主机访问显式非回环监听、第三方网络主机目标和
  指定 KoKo 版本。真实半关闭测试还证明 KoKo 会拆掉 EOF 的 SSH 通道，因此最终采用 helper
  TCP RPC 而不是直接目标通道。

- 跨服务器 SFTP relay 经 `--via tunnel` 未真机验证（授权环境只有一个资产/服务器）；
  同资产 relay 以及经 tunnel 的上传/下载已验证。
- 真实验收在 macOS arm64 本地 CLI + Linux x86-64 资产 helper 上完成；Linux 本地 CLI 与
  桌面终端行为未单独验收（资产侧 Linux helper 的真实 PTY 已通过 tunnel `login` 验证）。
  较早一轮（`27f72d4`）与最终真机复审构建（`fb69299`）的同构建真机结果均记录在
  TUNNEL_CHECKLIST；`fb69299` 复审包含实时权限列表 revalidation（`exec --via tunnel`
  成功），并在 `TUN-12` 记录最新状态/窗口证据。最终审阅树为 `93a46dc`（`fb69299` 加
  helper ready 顺序修复；仅 helper 包改动，以 stress/race 测试复核，未重跑真机，因为
  `fb69299` 的真机流程已经成功）。较早 `27f72d4` 的运行仍是该 revision 的证据。
- 自动启动仅在 helper 以 `jms` 名称安装在资产常见 `PATH` 目录/登录 `PATH` 时验证；显式常见
  `PATH` 前缀（`$HOME/.local/bin` 等）的查找由本地 shell 回归与真机验收记录覆盖；未验证其他
  部署方式或服务端自动化上传。`--serve-command` 预创建路径已验证。
- 真实 401/会话过期恢复已作为 TUN-16 **PASS** 在 `1.2.0-dev-authfix` + revision
  `242fef808ac412688911e56267226f91cccbab19`（`vcs.modified=true`，未提交工作树）上完成：
  真实 401 后 owner 自动续期、CLI 重新 Login + `RenewSession` 热替换、owner/helper PID
  不变、forward mapping 保留、status 无 `auth` 字段、旧 protocol-2 owner 可见/归一化
  `state=auth_expired`→`degraded` 并经新 CLI `tunnel down` 停止。未真机验证的 TUN-16
  子项仍为 **NOT RUN**：自然 24 小时 TTL 等待、无 OTP secret 的交互 MFA 提示、`ssh-pipe
  --via tunnel` 真机 401/非交互兜底、`forward up`/`tunnel up` 主动刷新路径、forward
  数据面单连接 401 自动续期（FWD-9 仍 NOT RUN）、已有活跃 stream 跨过期继续；审计窗口只
  观察到 7 条 login logs（含 Web/platform 登录），未做精确单条归因。默认 30 分钟 idle
  自然过期、`down --all` 与 Python owner 并存、以及 `ssh-pipe --via tunnel` 首次创建
  owner 等场景未逐一真机验证；由本地生命周期/单元测试覆盖对应逻辑，真机覆盖范围以
  TUNNEL_CHECKLIST 为准。
- 真实服务端撤销账号/协议权限后的拒绝路径未单独真机验收（最终复审成功验证了当前权限列表
  下的 revalidation；拒绝逻辑由 `revalidate_test.go`/`runtime_unit_test.go` 覆盖）；被替换
  的 daemon 二进制拒绝路径由 `daemon_identity_test.go` 覆盖，未做真机换二进制验证。
- `stat` 真机覆盖为一次固定窗口快照（窗口内 0 会话/0 登录、历史页完整）；多页大窗口、
  真实不完整分页报错与未知状态数据未在真机单独验收，由本地测试覆盖。
- `--via tunnel` 仅支持 `tunnel` 一个值；没有公开库的 tunnel 或 stat API。
- KoKo 快速退出输出丢失仍适用（与 tunnel 无关的现有上游限制）；tunnel 操作不改变该行为。

## 10. 架构与认证恢复数据流

> 本节给出当前最终语义的组件/信任边界与认证恢复数据流，图中不包含真实主机名或凭据值。
> SSH tunnel 路径与 Web/API 认证路径相互独立；Web 会话过期不等同于 tunnel 过期。`state` 仅
> `ready`/`degraded`/`shutting_down`；`tunnel status`/`tunnel up --json` 不包含 `auth` 字段，
> 人类输出也没有 `auth=...`。自动续期失败只是 owner 内部“待 CLI 刷新”诊断与操作错误原因，
> **不是** tunnel 过期，不进入 status，不移除 owner/forward listener/映射；link 在失败重建后
> 保持 degraded，直到下一次带新会话的重建成功。
> 本地 `protocol_version` 仍为 `2`（`RenewSession` 是本地协议 2 下向后兼容的新增请求，仅对
> 同构建 owner 使用），helper RPC `helper_protocol_version` 仍为 `3`。
>
> 凭据传输只发生在两处：创建 owner 时由 CLI 经继承 stdin 私有管道执行 stdin handoff；自动
> 续期失败后 CLI 重新 `Login`，新 `SessionState` 与内存续期凭据仅经 owner-only 本地控制端点
> 的 `RenewSession` 热替换给 owner。owner 不读写 config/keyring/Web authcache，不重建、不丢
> forward 映射，已开始的操作绝不重放。
>
> 自动续期失败后的 CLI 兜底分两条路径：Open 型命令（`exec`/`login`/`sftp`/`ssh-pipe
> --via tunnel`）在 Open 开始前认证失败后执行 Login → `RenewSession`，再仅重试 Open 一次；
> `forward up`/`tunnel up` 不调用 Open，复用 owner 时检查其内部待刷新诊断，若存在则主动
> Login → `RenewSession` 后继续添加映射/返回状态，若不存在则直接继续。CLI 的登录都由
> `tunnelRenewState` 先用 `ListAssets(limit=1)` 做一次轻量已认证 GET 验证，再把新
> `SessionState` 交给 owner。

### 10.1 组件与信任边界（flowchart）

```mermaid
flowchart LR
  subgraph WS["工作站本地（当前 OS 用户）"]
    subgraph CLI["CLI 进程"]
      CMD["CLI 命令<br/>exec / login / sftp / ssh-pipe<br/>forward up / status / down<br/>tunnel up / status / down"]
      LOGIN["前台 Login<br/>首次创建 owner 或兜底刷新"]
      CFG[("config.yaml + keyring")]
      AC[("Web authcache<br/>jms/auth（仅 CLI 登录使用）")]
      CMD --> LOGIN
      CFG --> LOGIN
      LOGIN <--> AC
    end
    subgraph CTRL["owner-only 本地控制端点<br/>Unix socket / Windows 命名管道"]
      REQ["open / status / down / forward / renew<br/>RenewSession 会话热替换"]
    end
    subgraph OWNER["本地 tunnel owner daemon"]
      SLOT[("内存 session slot<br/>Bearer / cookie / CSRF<br/>+ 仅内存 username / password / OTP secret")]
      ENTRY["控制入口<br/>校验同构建 / 目标"]
      CHECK["链路分发<br/>健康：直接复用，无 API<br/>断开：校验并重建"]
      REVAL["仅建链/重建时 RevalidateAsset<br/>建链/重建 CreateConnectionToken"]
      RENEW["有界 API 登录续期<br/>重试原 REST 一次"]
      IDLE["idle / pending open / down"]
      FWD["forward manager"]
      LINK["一条复用的 KoKo SSH transport<br/>端口 2222，一次性 token"]
      ENTRY --> CHECK
      ENTRY --> IDLE
      ENTRY --> FWD
      ENTRY --> SLOT
      FWD --> CHECK
      CHECK -->|"up（数据面）"| LINK
      CHECK -->|"down（仅建链）"| REVAL
      SLOT --> REVAL
      REVAL --> RENEW
      RENEW --> SLOT
      REVAL --> LINK
    end
    LISTEN["显式本地 TCP forward 监听<br/>仅 forward up 创建，默认 loopback"]
    NOSRC["owner 不读写<br/>config / keyring / Web authcache"]
  end
  subgraph ASSET["资产侧"]
    HELPER["jms serve helper<br/>资产 loopback + helper RPC 3<br/>exec / pty / stdio / sftp / tcp"]
    TARGET["资产侧目标服务"]
  end
  API["JumpServer REST API<br/>auth / assets / connection-token"]
  CMD -->|"stdin handoff：仅经继承 stdin 私有管道<br/>SessionState + 内存续期凭据"| SLOT
  CMD -->|"本地控制 open / status / down / forward / renew"| REQ
  LOGIN -->|"仅经 owner-only 本地控制端点<br/>新 SessionState + 内存续期凭据"| REQ
  REQ --> ENTRY
  LOGIN -->|"HTTPS（CLI 登录）"| API
  REVAL -->|"HTTPS（仅内存凭据自动刷新 bearer）"| API
  LINK -->|"SSH 2222 / direct-tcpip"| HELPER
  HELPER -->|"目标连接 / 操作"| TARGET
  LISTEN -->|"接受的本地 TCP 连接"| FWD
  FWD -->|"helper RPC tcp（无 CLI 在场）"| HELPER
  ENTRY -.-> NOSRC
  LINK -.->|"已开始命令/传输绝不重放<br/>续期保留 owner/listener/映射"| NOREPLAY["不重放 / owner 保留"]
```

### 10.2 创建 owner、自动续期与 RenewSession 热替换（sequenceDiagram）

```mermaid
sequenceDiagram
    autonumber
    actor User as 用户
    participant CLI as CLI 命令
    participant Local as CLI 本地凭据<br/>config / keyring / Web authcache
    participant API as JumpServer REST API
    participant Owner as 本地 tunnel owner
    participant Ctrl as owner-only 本地控制端点
    participant SSH as 复用的 KoKo SSH 2222
    participant Helper as 资产侧 jms serve（helper RPC 3）
    participant App as 本地应用
    participant Target as 资产侧目标服务

    rect rgb(235, 245, 255)
    Note over CLI,Helper: A. 创建 owner：前台登录一次 + stdin handoff
    User->>CLI: tunnel up 或首条 --via tunnel 命令
    CLI->>Local: 读取配置/凭据并尝试 Web authcache（仅 CLI）
    CLI->>API: Login（可能 MFA/TOTP；暖缓存可省去）
    API-->>CLI: Bearer + cookie / CSRF
    CLI->>Owner: 启动 daemon，经继承 stdin 私有管道发送 SessionState<br/>Bearer / cookie / CSRF + 仅内存续期凭据
    Owner->>Owner: 校验自身编译构建，写入内存 session slot，丢弃交接副本
    Owner->>API: RevalidateAsset 与 CreateConnectionToken
    Owner->>SSH: 建立一条复用 SSH transport，使用一个一次性 token
    SSH->>Helper: 在无 PTY 登录 shell 中启动 jms serve，校验 announce 后发 token
    Helper-->>Owner: ready（build、RPC 3、能力）
    end

    rect rgb(240, 255, 240)
    Note over CLI,Helper: B. 复用一个健康链路上的 exec --via tunnel：纯数据面
    CLI->>Ctrl: open
    Ctrl->>Owner: 校验同构建/目标后转发
    Owner->>Owner: 链路已 up：复用已验证的 SSH/helper 链路<br/>不调用 RevalidateAsset、不访问 API、不创建连接 token
    Owner->>SSH: 复用已有 SSH link（不重建 owner）
    SSH->>Helper: 本次操作的 helper RPC
    Helper-->>Owner: 结果 / 数据
    Owner-->>CLI: 结果 / 退出状态
    Note over CLI,Helper: 已开始的命令、PTY、传输与 rsync 流绝不重放
    end

    rect rgb(255, 245, 235)
    Note over CLI,Owner: C1. 链路重建需要认证：Open 在操作开始前失败，CLI 刷新会话后仅重试重建/Open 一次
    CLI->>Ctrl: 链路 down 时 open
    Ctrl->>Owner: 转发
    Owner->>API: 仅因重建：RevalidateAsset 与 CreateConnectionToken
    API-->>Owner: 401 或明确认证 403
    Owner->>API: 用仅内存凭据做有界续期
    API-->>Owner: 续期失败（如需交互 MFA 且无 OTP、密码已改）
    Note over Owner: owner 内部记录“待 CLI 刷新”诊断（不进入 status）<br/>owner、listener 与 forward 映射保留；link 保持 degraded 直到新会话重建成功
    Owner-->>Ctrl: ErrAuthExpired（本次 Open 未开始任何操作）
    Ctrl-->>CLI: 认证错误
    alt 交互命令（exec / login / sftp）
        CLI->>User: 正常 Login，可在终端提示 MFA
        User-->>CLI: 凭据 / MFA 输入
    else ssh-pipe --via tunnel
        Note over CLI: 仅非交互 Login（OTP 或 cache），绝不读 stdin
    end
    CLI->>API: tunnelRenewState：轻量已认证 GET ListAssets(limit=1) 验证新会话
    API-->>CLI: 验证通过（暖缓存中已被服务端拒绝的 Bearer 在此触发正常有界恢复）
    CLI->>Ctrl: RenewSession（新 SessionState + 仅内存续期凭据）
    Ctrl->>Owner: 校验同构建后转发
    Owner->>Owner: 验证并原子替换内存 session slot
    Owner-->>CLI: 刷新成功，清除内部“待 CLI 刷新”诊断
    Note over Owner,CLI: 不重建 owner、不丢 forward 映射；已开始操作绝不重放
    CLI->>Ctrl: 仅重试操作开始前的链路重建/Open 一次
    Ctrl->>Owner: open
    Owner->>API: 为重建执行 RevalidateAsset 并创建连接 token
    API-->>Owner: 成功
    Owner->>SSH: 建立重建后的链路
    Owner-->>CLI: Open 通过，开始本次新操作
    end

    rect rgb(255, 248, 235)
    Note over CLI,Owner: C2. forward up / tunnel up（不调用 Open）：复用 owner 时检查内部待刷新诊断，若存在则主动刷新后继续
    CLI->>Ctrl: 复用 owner 并检查内部待刷新诊断（不进入对用户展示的 tunnel status）
    Ctrl-->>CLI: 待刷新诊断状态（存在或不存在）
    opt 存在待刷新诊断
        CLI->>User: 正常 Login，可在终端提示 MFA
        User-->>CLI: 凭据 / MFA 输入
        CLI->>API: tunnelRenewState：轻量已认证 GET ListAssets(limit=1) 验证新会话
        API-->>CLI: 验证通过（暖缓存中已被服务端拒绝的 Bearer 在此触发正常有界恢复）
        CLI->>Ctrl: RenewSession（新 SessionState + 仅内存续期凭据）
        Ctrl->>Owner: 校验同构建后转发
        Owner->>Owner: 验证并原子替换内存 session slot
        Owner-->>CLI: 刷新成功，清除内部“待 CLI 刷新”诊断
    end
    Note over CLI: 若不存在待刷新诊断则直接继续，不 Login 也不 RenewSession
    Note over Owner,CLI: 不重建 owner、不丢 forward 映射；listener/映射保留，不调用 Open
    CLI->>Ctrl: 继续 forward up（添加映射）或 tunnel up（读取并返回状态）
    Ctrl-->>CLI: 映射已添加或状态已返回；没有 Open 调用，也没有 Open 重试
    end

    rect rgb(245, 245, 245)
    Note over App,Target: D. forward 数据面（无 CLI 在场）
    App->>Owner: 连接 owner 持有的显式本地 TCP listener
    Owner->>Owner: 健康链路？直接复用（不访问 JumpServer API、不创建 token）<br/>只有链路 down 时才 RevalidateAsset + CreateConnectionToken 并重建
    Owner->>API: 仅链路重建时：RevalidateAsset/token；401/403 先自动续期并重试一次
    Note over Owner: 健康链路此路径零 JumpServer API 调用<br/>若重建失败则仅关闭本次新连接，listener 与映射保留
    Owner->>SSH: 复用已有 SSH transport（或刚重建的链路）
    SSH->>Helper: direct-tcpip 上的 helper RPC tcp
    Helper->>Target: 真实 TCP 连接，显式 EOF 帧表达双向半关闭
    Helper-->>Owner: 数据流
    Owner-->>App: 数据流
    end
```

### 10.3 forward 数据面（flowchart）

```mermaid
flowchart LR
  APP["本地应用"] -->|"TCP 连接"| LISTEN["owner 持有的显式本地 TCP listener<br/>默认 127.0.0.1；仅 forward up 创建"]
  LISTEN --> FWD["owner forward manager<br/>（数据面没有 CLI 参与）"]
  FWD --> CHECK{"资产链路 up？"}
  CHECK -->|"是：健康数据面<br/>无 API、无新 token"| RPC["复用 KoKo SSH 上的 helper RPC tcp"]
  CHECK -->|"否：仅重建<br/>RevalidateAsset + CreateConnectionToken"| REVAL["401 / 明确认证 403 时自动续期并重试一次"]
  REVAL -->|"校验通过且链路重建成功"| RPC
  RPC --> HELPER["资产侧 jms serve helper"]
  HELPER -->|"真实 TCP socket + 显式 EOF 帧"| TARGET["资产侧目标服务"]
  REVAL -.->|"校验或重建失败"| FAIL["仅关闭本次新连接<br/>listener 与 forward 映射保留"]
  FWD -.->|"数据面没有 CLI 参与"| NOCTL["status / down 不触发刷新"]
```
