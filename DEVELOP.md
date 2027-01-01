# DEVELOP.md — jms-cli 开发文档（Go）

> 内部开发文档（中文），面向开发者和 coding agent；对外上线文档是英文 [README.md](README.md)。
> 贡献、评审、发布与维护流程见 [CONTRIBUTING.md](CONTRIBUTING.md)。
> P0/P1 迁移记录见 [docs/go-p0.md](docs/go-p0.md)、[docs/go-p1.md](docs/go-p1.md)；
> Tunnel/`serve`/`stat` 设计与协议细节见 [docs/go-tunnel.md](docs/go-tunnel.md)；
> 验收证据与命令见 [e2e/README.md](e2e/README.md) 及
> [testdata/acceptance/](testdata/acceptance/) 下的 `CHECKLIST.md`、`P1_CHECKLIST.md`、`TUNNEL_CHECKLIST.md`。

## 1. 定位与范围

- `jms` 是个人开发的 JumpServer v4 客户端工具：CLI + Go 库。
  它不是 JumpServer 服务端、管理平台或 JumpServer 常驻服务，也不实现资产管理/用户/权限等
  管理 API。Tunnel 功能仅在客户端按目标启动本地 owner 进程，并在资产侧临时启动 `jms serve`
  helper；二者都不是 JumpServer 服务端组件或通用 daemon。
- 目标语法：`<asset>[@<server>]`，最后一个 `@` 分隔资产与服务器别名；省略时用默认服务器。
- 支持平台：**Linux 与 macOS**（已发布 amd64/arm64）；**Windows amd64 客户端**实现已落地
  并通过 CI/交叉编译及初轮真机验收，但仍有未通过/未跑项（见 `WINDOWS_CHECKLIST.md`），
  尚未进入 GoReleaser 发布目标。Windows 资产机、Windows arm64、资产侧 Windows helper 不
  在范围内。交互登录要求真实终端：Unix TTY 或支持 VT 输出的 Windows 控制台；Windows 重定向
  stdin/stdout 会干净报错。
- Go 版本：`go.mod` 声明 **Go 1.27.5**；模块路径 `github.com/GCS-ZHN/jms-cli`。
- 当前代码树是 Go 实现：P0（配置/认证/SSH exec）、P1（WS/交互终端/SFTP/ssh-pipe）、
  P2（Go 公开库/发布与文档）已完成并在授权环境验收。Python v0.2.0 已从主线移除，
  只保留在既有标签中作为历史。Go **v1.1.0** 为当前 Go 正式发布版本（`v1.0.0` 是首个 Go
  正式发布版本）；CI/CD 已切换为 Go 工作流，许可证为位于根目录的 MITNC-1.0。
- **v1.1.0** 发布包含 `jms tunnel up|status|down`、资产侧 `jms serve`、
  `exec`/`login`/`sftp`/`ssh-pipe` 的 `--via tunnel`、`jms stat`、Web 登录状态缓存与
  `jms` 使用 skill，并移除本地 MCP server。真机验收见
  `testdata/acceptance/TUNNEL_CHECKLIST.md` 与 `AUTH_CACHE_CHECKLIST.md`，实现说明见
  [docs/go-tunnel.md](docs/go-tunnel.md)。公开 Go 库契约未因 tunnel/stat 变化。

## 2. 分层架构

```mermaid
graph TD
    CMD["cmd/jms/ — 进程入口，只映射退出码"]
    CLI["internal/cli/ — Cobra 命令、flag、交互提示、输出、退出码"]
    ROOT["根包 jms（jms.go/config.go/auth.go/terminal.go/transfer.go/errors.go）— 公开库门面"]
    CFG["internal/config/ — schema、路径、钥匙串/AES、迁移"]
    JS["internal/jumpserver/ — 双重登录、MFA、资产、连接 token、REST 重试"]
    TR["internal/transport/ — 终端契约与后端注册表"]
    SSH["internal/transport/ssh/ — KoKo SSH"]
    WS["internal/transport/ws/ — KoKo WebSocket"]
    CON["internal/console/ — 本地 PTY raw mode、Ctrl+]、SIGWINCH、恢复"]
    XFER["internal/transfer/ — 并行/分块 SFTP 引擎与中继"]
    BR["internal/bridge/ — ssh-pipe stdio 桥"]
    TUN["internal/tunnel/{rpc,helper,runtime} + internal/buildinfo/ — 本地 owner/资产 helper"]
    STAT["internal/stat/ — 当前用户审计快照"]

    CMD --> CLI
    CLI --> ROOT & CFG & JS & TR & XFER & BR & SSH & TUN & STAT
    ROOT --> CFG & JS & TR & XFER
    SSH & WS --> TR & JS & CON
    XFER --> SSH & JS
    TUN --> JS & SSH
    STAT --> JS
    JS --> CFG
```

> 图中 `SSH & WS --> TR & JS & CON` 表示 ssh/ws 包依赖 transport 契约、jumpserver 与
> console；`CLI --> SSH` 是 `ssh-pipe` 直接调用 `ssh.Dial` 的依赖；`TUN --> JS & SSH`
> 表示 tunnel runtime 复用 jumpserver 会话与只读资产解析、并通过 transportssh 建立连接，
> 并导入 helper/rpc/buildinfo。`internal/cli` 与根包还通过
> 空白 import 同时链接 `internal/transport/ssh` 与 `internal/transport/ws` 以触发后端
> 自注册，图中省略这些注册边。

### 依赖规则

1. **只有根包 `jms` 是公开 API**。外部用户只 import `github.com/GCS-ZHN/jms-cli`；
   `internal/...` 不是契约。`internal/` 不得 import 根包（避免循环）；根包只做门面
   转发，不复制协议逻辑。
2. **适配器不承载协议知识**：`internal/cli` 只做参数解析、提示、输出和退出码映射，
   不直接拼 JumpServer HTTP 请求。协议细节在 `internal/jumpserver`（登录/资产/token/
   审计/会话交接），传输细节在
   `internal/transport` 与 `internal/tunnel/rpc`。`stat` 的分页/脱敏逻辑在
   `internal/stat`，不进入 CLI 命令层。
3. **库层零 CLI 副作用**：公开库调用不读 stdin、不提示、不向 stdout/stderr 打印结果
   或进度、不安装信号处理器、不改 `slog` 配置。交互一律注入回调
   （`LoginOptions.MFA`、`TransferOptions.Progress/Status`），诊断交给标准
   `log/slog` 默认 logger（stderr/调用方 handler）。CLI 是库之外的独立适配器。
4. **`os.Exit` 只出现在 `cmd/jms/main.go`**；`cli.Run` 返回退出码，便于测试。
   库不允许 `log.Fatal`。
5. **最小依赖**：能用标准库就不加依赖；新增第三方依赖必须说明必要性并在 `go.mod`/`go.sum`
   中可控。
6. **Tunnel/stat 不扩大公开契约**：`internal/tunnel/...`、`internal/stat`、会话交接与审计
   读取都只供 CLI 使用；根包 `jms` 不新增 tunnel 或 stat 的导出符号或 flag。

### 模块职责

| 路径 | 职责 |
|---|---|
| `cmd/jms/` | 进程入口，调用 `cli.Run` 并把退出码交给 `os.Exit` |
| 根包 `*.go` | 公开 Go 库门面：配置 `Store`、`Login`/`Session`、`OpenTerminal`、`RunDirect`/`RunRelay`、错误哨兵、`Version` |
| `internal/cli/` | Cobra 命令树、flag 解析、隐藏 `--config`、终端提示、表格/摘要输出、退出码映射；`Deps` 注入便于离线测试 |
| `internal/config/` | 平台路径、YAML v1/v2、`0600` 原子写、AES-256-GCM、系统钥匙串、v1→v2 与凭据迁移 |
| `internal/authcache/` | Web 登录状态缓存：随机本地密钥加密、`0600` 原子写、跨进程锁与清理代次 |
| `internal/jumpserver/` | REST 重试、双重登录、MFA/TOTP、资产搜索/解析、账号与协议选择、连接 token、错误脱敏 |
| `internal/transport/` | `Terminal`/`InteractiveTerminal` 契约、`RegisterBackend`/`OpenBackend`/能力元数据；`auto` 序列 |
| `internal/transport/ssh/` | KoKo SSH：exec、交互 PTY、keepalive、`Dial` 原始连接（供 SFTP/桥复用） |
| `internal/transport/ws/` | KoKo WebSocket：握手、二进制输出帧、marker 执行、合并输出、应用层 PING、交互 |
| `internal/console/` | 共享本地控制台：raw mode、Ctrl+]、resize、尺寸同步、输出转发、终端恢复；Unix 用 poll/SIGWINCH，Windows 用 `ReadConsoleInputW`、VT 处理标志、DECCKM/DECKPAM 跟踪与 Win32 控制台模式恢复（Go 控制台写入负责 Unicode，不改代码页） |
| `internal/terminaltransfer/` | 交互会话内的本地终端文件传输适配：通过 trzsz-go 过滤器识别 `trz`/`tsz`，复用 SSH 或 tunnel PTY 与本机文件选择器 |
| `internal/transfer/` | SFTP 直接传输与远程中继引擎：规划、并行 worker、分块、md5 校验/坏块重试、split-files 合并、chroot、取消收尾 |
| `internal/bridge/` | ssh-pipe 的单通道双向 stdio 中继，字节透明，保留远端退出码 |
| `internal/buildinfo/` | 工具构建身份 `Version`+`Revision`（来自 Go build metadata），严格比较与可验证性检查 |
| `internal/stat/` | `jms stat` 的窗口校验、完整分页证明、字段白名单脱敏、摘要与 JSON 输出 |
| `internal/tunnel/rpc/` | 有界版本化帧协议与 exec/pty/stdio/sftp/tcp 会话；心跳/取消/进程组清理；PTY 终端环境白名单 |
| `internal/tunnel/helper/` | 资产侧 `jms serve`：version-first announce/token/ready 启动协议、loopback 监听、并发上限与关闭 |
| `internal/tunnel/runtime/` | 本地 owner：按目标锁与 owner-only 本地控制端点（Unix socket / Windows 命名管道）、会话内存交接、仅建链/重建时的资产 revalidation、idle/status/down、SSH/helper 连接，以及 owner 持有的本地 TCP 转发监听与 helper TCP RPC 通道 |
| `e2e/` | 黑盒验收 harness：构建并执行真实 CLI 进程；`JMS_E2E=1` 门控 |
| `testdata/acceptance/` | 验收夹具、清单与真实运行记录；不存真实凭据 |

### 后端、注册表与共享控制台

- `ssh` 与 `ws` 包在 `init` 中调用 `transport.RegisterBackend` 自注册；
  `internal/cli/backends.go` 与根包 `terminal.go` 空白 import 两个后端包，保证 CLI 与
  库进程都注册。新增后端只需要新包 + 自注册 + 在适配器处空白 import，不改 `auto`。
- `auto`（默认）只在**连接建立阶段**按 SSH→WS 回退；命令一旦发出，超时、取消、
  协议失步或失败都不会重试或切换后端，远端命令只执行一次。显式未知后端报
  `ErrUnknownBackend`；`auto` 全部失败时聚合各后端错误。
- 能力标志（`CapabilityExec/Interactive/Display`）只是注册表/UI 元数据；可调用契约是
  `Terminal` 与 `InteractiveTerminal` 接口。
- `internal/console` 统一 raw mode、Ctrl+] 退出、SIGWINCH 尺寸同步、输出转发与终端恢复；
  SSH/WS 只适配各自的字节流和控制协议。`login` 成功、远端 shell 关闭、Ctrl+] 退出码为 0；
  认证/配置/连接/非 TTY 等运行错误为 1；用法错误为 2。退出/取消/错误路径都必须恢复
  本地终端，失败消息在恢复后输出到 stderr。
- 交互 SSH 与 tunnel 登录默认插入本地 trzsz 过滤器，识别远端 shell 的 `trz`/`tsz`
  并用本机文件选择器和进度界面完成传输；文件字节只走当前会话，不另建 SFTP/SSH 连接。
  `internal/console` 仍是 raw mode、退出键和恢复的唯一所有者；过滤器活动时
  `ExitByteGuard` 暂停 Ctrl+] 扫描，避免把协议二进制输入 0x1d 当作退出。WS 输入经过
  UTF-8 转换，明确不启用该能力。可通过 `login --no-trzsz` 关闭，`--download-path`
  可跳过下载选择器；Linux 本地选择器依赖 `zenity`，ZMODEM 不在范围内。

### 协议要点（最易踩坑）

1. **双重认证缺一不可**：`POST /api/v1/authentication/auth/` 取 Bearer token；
   `GET`+`POST /core/auth/login/`（CSRF）取 `jms_sessionid` cookie；缺 cookie 即失败。
   登录默认先读取加密缓存，只执行缺失或已过期的部分；API 401 或明确的认证 403 触发一次
   有界恢复，传输失败、超时、普通权限 403 和远端操作开始后的失败不重试。
2. **MFA 判定**同时检查响应 `code == "mfa_required"` 与 `error == "mfa_required"`；
   配置了 OTP secret 时自动 RFC 6238 TOTP，否则调用注入的 `MFAProvider`；challenge 走
   `/api/v1/authentication/mfa/challenge/`，随后重试认证一次。无 secret 且无 provider
   返回 `ErrMFARequired`，绝不读 stdin。
3. **连接 token**：REST 创建，KoKo SSH 端口 **2222**，用户名 `JMS-{token.ID}`、密码
   `token.Value`；SSH 终端/SFTP 用 `protocol="ssh"` + `connect_method="web_cli"`，
   SFTP 用 `connect_method="web_sftp"`；token 一次性使用，每次连接新建，握手失败按现有
   策略重建一次，命令发出后绝不重试。
4. **WebSocket 终端**：`/koko/ws/terminal/`（不是 `/koko/ws/token/`），带 session cookie；
   输出为二进制帧，输入为文本帧 JSON；执行用随机完成 marker 提取输出与远端退出码；
   协议失步/超时/取消后关闭终端，防止残余输出污染下一条命令；WS 输出是合并流，没有独立
   stderr。
5. **keepalive**：WS 用应用层 JSON PING/PONG 文本帧（不用 WS opcode 0x9）；SSH 用 30s
   transport keepalive。
6. **HTTP 重试**：连接失败/超时及 502/503/504 重试，total=3、backoff 0.5s；401 映射为
   `ErrAuth`，其余非 2xx 为 `*APIError`（带 status，匹配 `ErrAPI`）。错误文本必须脱敏，
   不包含密码、OTP、Bearer、cookie、token、`enc:v1:` 密文。
   启用认证缓存时，HTTP 401 或明确的认证 403 会先用缓存身份重新取得 Bearer 并重试原请求
   一次；再次失败才返回原分类的错误。tunnel owner 恢复的会话若携带内存续期凭据，复用同一
   `autoRefresh` 路径（不读配置/钥匙串/Web 缓存，见 Tunnel 章节）。WebSocket 握手仅在明确拒绝会话 cookie 时恢复一次；
   恢复必须完整重做 API 登录/MFA 和表单登录，再换新 token 重试。表单登录本身也可能要求
   MFA，单独重提表单只会拿到未认证的 MFA 页 cookie。普通 403、CSRF 和连接 token 错误不
   触发会话恢复。
7. **KoKo 快速退出竞态**：远端命令立即以非零状态退出时，KoKo 的上游 stdout/stderr 转发
   是尽力而为，可能全部丢失；退出码可靠。需要输出时让远端在退出前短暂延迟（约 0.3s）
   或重定向；CLI 不替用户改写命令。

## 3. 凭据、配置与安全模型

- 配置文件只有一个 `config.yaml`：`$XDG_CONFIG_HOME/jms/config.yaml`（设置时，macOS 也
  优先）否则 macOS `~/Library/Application Support/jms/config.yaml`、Linux
  `~/.config/jms/config.yaml`。**不自动发现 `./config.yaml`，不支持 `.env`**；所有命令接受
  隐藏的 `--config PATH`，未指定时使用平台默认路径。写入必须原子替换且从创建起 `0600`。
- schema：v1（无 `id`、明文或 `enc:v1:`）可读；写入为 v2：
  `version: 2.0`、`default`、`servers.<alias>` 含随机持久 `id`、`host`、`username`、
  `credential_backend: keyring|aes`；keyring 模式 YAML 不含密钥字段，AES 模式写
  `password`/可选 `otp_secret` 的 `enc:v1:` 密文。两种模式绝不双写。
- 后端语义：`auto` 只是写入偏好（优先钥匙串，失败回退 AES 并返回非敏感 warning）；
  `keyring` 强制、失败整次操作失败；`aes` 强制文件加密。读取严格按记录的 backend，
  **不自动降级**；钥匙串条目缺失/不可读必须明确报错。
- `Load` 只读元数据，不访问钥匙串/不解密；只有 `Resolve` 读取凭据。因此
  `config list` 不弹钥匙串请求。
- 钥匙串：`github.com/zalando/go-keyring`；macOS Keychain / Linux Secret Service；
  服务名固定 `jms-cli`；账户固定为 `<id>:password`、`<id>:otp`（`id` 随机、与 alias/host
  无关）。写入/迁移时用新 ID 先写新凭据，原子替换 YAML 成功后才删除旧 ID 条目；
  清理失败以 warning 报告，不回滚已提交配置。
- **删除安全**：只按当前配置记录中的随机 ID 精确删除这两个账户；不使用 `DeleteAll`、
  不按服务枚举、不批量清理、不按 alias/host 匹配。CLI 没有批量删除命令；`config remove`
  一次一个 alias，默认二次确认（`-y/--yes` 跳过）。
- AES 回退沿用 Python 兼容格式：PBKDF2-HMAC-SHA256（200000 次，密钥由 `host` 与
  `username` 派生）+ AES-256-GCM，前缀 `enc:v1:`。由于派生输入是公开元数据，它只防
  随意泄露，**不等同于系统钥匙串**。
- v1→v2 迁移与 `config migrate`：v1 文件读取兼容、可显式迁移；v2 keyring 配置无法被
  Python v0.2.0 读取，不是可随意回退的双向升级。迁移前如需保留旧文件请自行私有备份。
- **真实钥匙串测试/命令的隔离红线**：
  - 绝不把 `HOME` 换成临时目录后再调用真实系统钥匙串（macOS 会触发钥匙串弹窗）。
  - 真实集成测试使用真实 HOME、临时 `--config`、唯一测试服务（`jms-cli-test-<pid>-<nanos>`）
    或唯一随机 alias，只清理自己创建并记录的精确账户。
  - `TestSystemKeyringIntegration` 在桌面默认运行；遇到 CI/CD 标记、Linux 无会话 D-Bus、
    不支持的 OS 或唯一服务预检失败时在接触钥匙串前 `Skip`。
  - `TestLiveConfigAddInteractiveKeyring` 还需要实时 `JMS_TEST_*`，保留真实 HOME，
    只由负责人在桌面按需运行一次，不在日常测试/CI 中运行。
  - 可注入的假钥匙串只用于单测错误分支（回滚、部分失败、降级），**不作为钥匙串验收证据**。
  - 手动检查存在性只用精确 ID、不打印密钥（macOS 不加 `-w`；Linux 丢弃搜索输出）。
- **Tunnel 凭据与会话红线**：创建 owner 时前台 `Login` 可能认证/MFA；交接的 API 会话与当前
  服务器内存续期凭据（username/password/OTP secret）只经继承 stdin 私有管道、仅存内存，
  不写入文件、argv、环境变量、status 或日志；交接结构格式化输出必须脱敏。owner 可持有该
  内存凭据并自动做有界 API 登录刷新 bearer（有 OTP secret 自动 TOTP；不重做表单登录/cookie、
  不持久化密码/token/cookie），但不读取配置/钥匙串，也不读取或写入 Web 认证缓存。前台
  `Login` 自身的跨进程 Web 认证缓存是独立机制，仍按 `jms cache` 管理。自动续期失败后，CLI
  重新 `Login` 得到的新 `SessionState` 与凭据只经 owner-only 本地控制端点的 `RenewSession`
  热替换给 owner；不重建 owner、不丢 forward 映射、不重放已开始命令。helper
  的 256-bit RPC token 由 owner 生成，只经由 helper 继承的 shell stdin 与 RPC `HELLO` 传递；
  状态、错误、日志和命令行均不得包含 token/cookie/密码。本地控制只用 owner-only Unix
  socket，helper 只绑定显式 loopback；helper 不把任意本地环境变量转发到 PTY（只允许固定
  终端白名单），不通过 `PATH`/shell 解析 sftp-server。`tunnel status`/`down` 不登录。
  Daemon 不信任父进程传入的构建身份，而是以自身编译版本核对请求的 owner/helper 构建与
  RPC 协议；仅在建立/重建资产链路时用实时资产详情校验 `permed_accounts`/`permed_protocols`，
  权限撤销按身份变更（`ErrIdentityChanged`）处理，不当作认证过期；健康链路复用与 forward
  数据面不再逐次校验、不访问 JumpServer API、不创建 token；401/明确认证 403 走自动续期/
  CLI 会话刷新路径。`tunnel status`/`down`、`forward status`/`down` 不触发刷新。
- **Tunnel 验收隔离**：真机验收使用用户真实安装的配置与授权服务器，不复制凭据到仓库/记录；
  临时 helper 路径（如 `/tmp/jms-tunnel-e2e-*`、临时安装到资产 PATH 的 `jms`）只是验收
  测试产物，不是产品安装路径，验证后清理；不自动上传 helper、不修改服务端配置。记录时
  redact 主机/用户名/账号等环境信息，并区分真实证据与本地 fake 回归。
- 凭据只从 `JMS_TEST_*` 环境变量或临时配置进入测试进程；不写入 argv、日志、仓库、
  提交记录或 shell 输出。错误消息与工具结果必须经过脱敏。
- **Web 认证缓存**：目录位于用户缓存目录的 `jms/auth`，与 `config.yaml` 分开；随机
  256 位本地密钥加密 Bearer、`jms_sessionid` 和 CSRF，不保存密码、OTP 或连接 token。
  文件仅当前用户可读写，损坏记录视为未命中。同一身份登录跨进程加锁，避免并行命令重复
  MFA；清除会轮换代次，使清理前开始、清理后才结束的登录不能把状态写回。`cache clear`
  不删除配置或钥匙串，也不终止已经打开的会话。
- **认证日志**：CLI 通过 `LoginOptions.AuthObserver` 获得真实认证事件，不在调用登录前
  无条件打印。纯缓存命中没有认证 INFO；实际初始登录打印 `Authenticating to JumpServer`
  并带不会泄露凭据的 `api_login`/`web_login` 字段；401/403 或 WebSocket cookie 拒绝后的
  重新认证打印 `Reauthenticating JumpServer session` 及 `reason`。

## 4. SFTP 引擎与 ssh-pipe

- 直接传输（`transfer.Direct`）：本地↔远端，单文件/递归、隐藏文件跳过、`cp` 风格目标、
  共享一条 SSH 连接与一个 token、每 worker 独立 SFTP channel；默认 4 workers；
  文件 **>256 MiB** 才分块（最小块 16 MiB）；`--policy full|files_only`；
  远端目标可 `seek`（预分配后按 offset 写）或 `split-files`（`<dst>.partNNNN` 后远端
  `cat` 合并）；下载始终用 seek。传输后整文件 MD5 校验、块级坏块重传（默认 3 轮）、
  内联抽检；`--no-verify` 跳过。chroot：`./`=HOME，`/` 禁用转换，其他值加前缀。
- 中继（`transfer.Relay`）：两个端点各自独立会话、token 与 SSH 连接（即使同一资产/服务器），
  SFTP→SFTP 经有界缓冲流式复制，不落本地磁盘；复用相同的并发/分块/校验/重试/合并逻辑。
- 资源上限与取消：内存有界；ctx 取消/超时会关闭连接并等待所有 worker 收尾，返回匹配
  context 的错误。错误用哨兵/类型化错误（`ErrInvalidSpec`、`ErrInvalidOption`、
  `ErrNotFound`、`ErrLocalIO`、`ErrSSH`、`ErrSFTP`、`ErrVerify`、`ErrRemoteCommand` 等），
  调用方用 `errors.Is/As` 判断。
- `ssh-pipe`（`internal/bridge.Relay`）：在一条 SSH exec 通道上双向复制 stdin/stdout/stderr，
  保留字节透明与远端退出码；stdin EOF 只发送 channel EOF；不重写 rsync 命令、不引入 PTY；
  stdout 只承载 rsync 协议字节，诊断与远端 stderr 走 stderr；不注入 MFA stdin 回调
  （OTP secret 已配置时仍自动计算），以免污染协议流。jms 选项只在第一个位置参数前解析，
  之后全部原样交给远端命令。
- **已知缺陷**：rsync 下载方向 >约 4KB 会挂起（KoKo 通道半关闭问题）；验收只覆盖上传。
  修复需单独研究并真机验证，不能以本地测试替代；下载请用 `jms sftp`。

## 5. Tunnel、serve 与 stat

> 完整协议、字段表、分页/脱敏算法与限制见 [docs/go-tunnel.md](docs/go-tunnel.md)；真实验收
> 范围与 NOT RUN 项见 [testdata/acceptance/TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md)。

### Tunnel 与 `serve`

- **参与方与构建身份**：本地 CLI、按目标启动的本地 owner（隐藏命令 `__tunnel-daemon`，
  由 CLI 重新执行自身二进制）和资产侧 `jms serve` helper 必须兼容。`internal/buildinfo`
  用 `Version` + `Revision` 比较身份；`Validate` 要求版本非空且只有 `dev` 而无 revision
  时拒绝。只有 `dev` 的源码构建必须有可验证的 Go VCS revision；发布/源码构建缺失可验证
  身份时不能建立 tunnel。不同版本/revision、旧 Python 实现不互通。隐藏 daemon 入口由 CLI
  调用 `runtime.RunDaemon(buildVersion())`，以自身编译版本计算并验证 `ownBuild`；在读取并
  校验 `StartupConfig` 后、恢复会话/建立资产链路/绑定 socket 之前，要求 `ownBuild` 等于
  请求的 owner `BuildInfo`、helper 期望 `BuildInfo`，且 helper RPC 协议等于
  `rpc.ProtocolVersion`（3）。不匹配直接以 incompatible readiness 失败，不发起 JumpServer
  API；被替换的 daemon 二进制不能冒充父进程请求的旧构建。
- **协议版本分层**：本地 CLI↔owner 为本地控制端点（Unix socket 或 Windows 命名管道）上的
  `protocol_version=2`；helper 启动
  协议为 `startup_protocol=1`；资产 RPC 为 `helper_protocol_version=3`，能力
  `exec`/`pty`/`stdio`/`sftp`/`tcp`。端口转发用本地协议 2 的管理请求和 helper RPC 的
  `tcp` 操作；`RenewSession` 是本地协议 2 下向后兼容的新增请求，仅对同构建 owner 使用，
  不提升本地协议版本。
  `tunnel status --json` 与人类输出分别展示 daemon/helper 的协议版本，不得把两者混写。
  `jms serve --help` 的 `--protocol` 默认值 3 是 RPC 协议。
- **端口转发**：`jms forward up` 让 owner 持有本地 TCP 监听（默认回环，显式非回环写入
  输出）；每接受一条连接，在既有 SSH 连接上向 helper 开 `direct-tcpip`（健康链路直接转发，
  仅链路未建立/重建时才重新校验绑定资产并创建新 token），
  由 helper 的 RPC `tcp` 操作连接目标并以显式帧表达双向半关闭（KoKo 的 channel EOF 会拆
  整条通道，不能代表 TCP 半关闭）。`--foreground` 的映射由控制连接持有并在断开时移除；
  默认映射跨 CLI 退出存活，但仍只存在 owner 内存中。存在监听时阻止 owner idle 退出，
  即使认证暂时失败（owner 内部标记待 CLI 刷新）也保留 listener 与映射；映射不计为业务操作。数据路径
  保留独立方向的 TCP 半关闭，不设连接空闲超时。`forward up` 复用 owner 时若其内部存在待
  刷新诊断，会先正常 `Login` 并 `RenewSession` 热替换会话再添加映射（不调用 Open、无 Open
  重试）；`forward status`/`down` 不触发刷新。
- **前置条件**：KoKo 需启用 `ENABLE_VSCODE_SUPPORT` 与 `ENABLE_LOCAL_PORT_FORWARD`。
  `jms` 不自动上传 helper、不修改服务端配置；相同构建的 helper 需以 `jms` 名称安装到资产
  常见 `PATH` 目录（`$HOME/.local/bin`、`$HOME/bin`、`/usr/local/bin`、`/opt/homebrew/bin`、
  `/usr/bin`、`/bin`、`/usr/local/sbin`、`/usr/sbin`、`/sbin`，再追加登录 shell 现有 `PATH`；
  自动启动），或由 `tunnel up --serve-command PATH [--sftp-server ABS]`
  预创建 owner（含 `/` 的路径按原样执行，不展开 `~`）；`--stdin-window SIZE`（默认
  `1MiB`、范围 `32KiB`..`64MiB`）可调整
  helper RPC stdin credit 窗口，仅创建 owner 时生效。`exec`/`login`/`sftp`/`ssh-pipe` 的
  `--via tunnel` 没有 `--serve-command`；
  自定义 helper 路径必须先用 `tunnel up` 建 owner。
- **创建与复用**：创建 owner 时前台调用 `Login`（可能认证/MFA；`ssh-pipe --via tunnel`
  不弹 MFA 提示，只用已配置 OTP）；默认 Web 认证缓存可在暖状态省去这次认证。CLI 用
  `jumpserver.ExportSession` 导出内存会话及当前服务器的内存续期凭据
  （username/password/OTP secret），通过继承的 stdin 私有管道交给 owner；owner
  `RestoreSession` 后立即清空交接结构，不落盘、不进 argv/env/status/日志，不读配置/钥匙串，
  也不读写 Web 认证缓存。复用路径通常只查本地 owner（`Manager.Find`/`Status`），不调用
  JumpServer API；只有会话被拒绝且自动续期失败时，才由下一次复用操作重新 `Login` 并经
  `RenewSession` 热替换会话（见下）。
- **建链/重建时实时权限 revalidation**：owner 用内存中的 API 会话只在建立或重建资产链路时调用具体 session
  的 `RevalidateAsset`（只做已认证 GET：资产搜索 + 详情），要求绑定的账号仍在当前
  `permed_accounts`（alias 或 username 匹配）且协议仍在 `permed_protocols`（大小写不敏感）；
  空列表保留既有回退（`@INPUT`/`ssh`）。`ResolveAsset` 会把非空 override 原样回填，不能证明
  权限仍存在，不作为校验依据。权限被撤销返回 `ErrAssetPermission`，owner 映射为
  `ErrIdentityChanged`，不当作认证过期；服务器身份/资产 ID/账号/协议变化同样在重建时拒绝。
  链路建立并验证后，所有 `--via tunnel` 命令（`exec`/`login`/`sftp`/`ssh-pipe`）与 `forward`
  的每个新 TCP 连接都直接复用该链路，是纯数据面流量：不调用 `RevalidateAsset`、不访问
  JumpServer API、不创建连接 token，也不因权限后续变化阻断已建立链路上的新操作/新连接；
  这与直连 SSH / KoKo 的会话级授权语义一致。权限撤销/会话过期只会在下一次链路重建时被观察到。
  链路 down 时并发操作共享同一个 in-flight 建链校验/重建 attempt 及结果（含失败），避免
  连接突发逐个重放校验；等待者各自取消时只退出等待，leader 取消时该 attempt 一并取消，
  等待者随之失败并在后续操作重试。
  `RevalidateAsset` 与建链/重建 `CreateConnectionToken` 遇 401 或明确认证 403 时，owner 复用
  `autoRefresh` 用内存凭据做有界 API 登录（自动 TOTP；不重做表单登录/cookie）并重试原
  REST 请求一次；成功则继续，不再锁存失败状态。owner 与 forward 映射保留；失败的是当前
  链路重建，已开始操作绝不重放。自动续期
  失败时 owner 只在内部记录“待 CLI 刷新”的可恢复诊断并把认证错误返回给本次操作；该诊断
  不进入 `tunnel status`/`tunnel up --json` 或人类输出，不表示 owner 失效，不移除已有
  forward listener/映射；link 保持 degraded 直到下一次带新会话的重建成功，续期本身不拆除
  已开始的数据流。
- **CLI 刷新与热替换**：自动续期失败后恢复分两条路径。Open 型命令（`exec`/`login`/`sftp`
  的 `--via tunnel`、`ssh-pipe --via tunnel`）在 Open 开始前返回认证失败后执行正常 `Login`
  （`exec`/`login`/`sftp` 可交互 MFA；`ssh-pipe` 只用非交互 OTP/cache，绝不读 stdin），经
  owner-only 本地控制端点调用 `RenewSession`（仅同构建 owner，本地协议仍为 2）把新
  `SessionState` 与续期凭据热替换给 owner，owner 验证后原子替换 session slot，CLI 仅重试
  操作开始前的 Open 校验一次。`forward up`/`tunnel up` 不调用 Open：复用 owner 时检查其内部
  待刷新诊断，若存在则先执行正常 `Login`（可交互 MFA）→ `RenewSession` 热替换，再继续添加
  映射/返回状态，若不存在直接继续。CLI 的 `tunnelRenewState` 在 `Login` 后先做一次轻量
  已认证 GET（`ListAssets`，`limit=1`）验证，确保暖缓存中“尚未本地过期但已被服务端拒绝”的
  Bearer 触发正常有界恢复（交互命令会提示 MFA），再把新 `SessionState` 交给 owner。两条
  路径都不重建 owner、不丢 forward 映射、不重放已开始操作；复用 owner 时若待刷新诊断已存在，
  CLI 也可能在 Open 前主动刷新，Open 阶段才暴露的拒绝走 Open 失败重试路径。成功恢复后清除
  内部待刷新诊断。
  连接建立阶段可在传输层有限重试
  （每次新一次性 token）；操作一旦开始，取消/超时/helper 死亡/down 都只清理并返回错误，
  **绝不重试或重放命令**。
- **本地控制面**：只使用当前用户所有、owner-only 权限的本地控制端点（默认
  `$XDG_RUNTIME_DIR/jms-tunnel` 或 `<temp>/jms-tunnel-<uid>`）；控制面不创建本地 TCP，
  只有用户显式 `forward up` 的映射才由 owner 绑定本地 TCP 数据监听。Windows 使用
  `%LOCALAPPDATA%\jms\tunnel` 命名管道/端点描述文件，受保护 DACL + 对端进程 SID 校验，
  readiness 经父进程创建的随机命名管道（环境只传非秘密名称，配置仍走 stdin）。按目标锁与
  socket 名，清理陈旧 socket 前校验 owner 与 inode；连接校验对端 uid。默认 idle 30 分钟，
  活跃操作保持存活；status/list/find、失败 open 不重置 idle。已接受、正在 setup
  （link reuse or rebuild/process start）的 open 以 `pendingOpens` 阻止 idle 在 `opStarted`
  前关闭 owner，但不计入 `active_operations`；setup 失败不重置 idle。`--idle-timeout 0`
  用 `DisableIdle` 表示永不过期；`tunnel down` 中断活跃操作且不重放，`down --all` 只处理
  本 runtime 管理的 Go owner，不触碰 Python owner。发现不匹配的存活 owner 只报告
  `ErrIncompatible`，绝不自动接管；可用支持同一本地线协议的构建显式 down（匹配构建）
  或等其 idle。存在 forward listener 时，即使认证暂时失败也继续持有 owner、不因 idle
  退出；`status`/`down` 不触发续期。
- **资产链路与握手**：默认 opener 用 `transportssh.Dial` 建立一条 KoKo SSH（一个一次性
  token），在无 PTY 登录 shell 通道内启动 helper（无额外 exec 通道/资产会话）。owner 逐行
  扫描 stdout（跳过 shell banner/prompt），要求 helper **先**输出 build/protocol/能力
  announcement，校验构建、startup 协议、RPC 协议（须等于配置的 3）和所需能力全部通过后，
  才生成随机 256-bit token 写入 helper stdin；helper 校验 token、绑定 loopback listener，
  输出含真实 serve PID/port 的 ready 行（先在内存发布 ready 状态、再写 ready 行，写失败
  回滚，避免 launcher 读到行后立即查 `Server.Ready()` 的竞态），owner 再校验后才接受。
  stdin EOF（tunnel shell 关闭）触发 helper 优雅退出并清理进程组；owner 关闭先关 helper
  stdin，再宽限后强制关闭通道。
- **操作语义**：`exec`（`shell -c`，独立 stdout/stderr/退出码，默认 30s 整体超时）、
  `pty`（真实 PTY，独立进程组/控制终端，合并输出，resize，取消清理）、`stdio`
  （`ssh-pipe` 全双工、stdin 半关闭、独立 stderr）、`sftp`（可信固定绝对路径候选或
  `--sftp-server` 覆盖，不经 `PATH`/shell，原始 SFTP 字节桥接，stderr 单独排空）。每连接
  单操作，帧有界；取消/客户端丢失/helper 关闭会终止整个进程组（SIGTERM 后宽限再 SIGKILL）。
- **stdin 背压与流控**：`stdio`/`pty`/`sftp` 在 `HELLO` 可选协商
  `stdin_flow_control`，helper 在 `ACK` 返回 `stdin_window`（当前 1 MiB），并在把字节
  写入子进程 stdin 后以 `FrameStdinWindow` 归还 credit；client credit 用尽时阻塞
  `Write`（不持有帧写锁），helper `controlLoop` 始终非阻塞，CANCEL/PING/RESIZE 可越过
  数据流控。helper stdin 队列与 runtime daemon relay 都按字节有界（分别 1 MiB / 256 KiB），
  不按帧槽位计数，半关闭 EOF 不占缓冲；子进程关闭 stdin 时协商会话以
  `FrameStdinClosed`/`ErrStdinClosed` 唤醒写端并保留输出/EXIT。`Write`/`CloseWrite`
  串行化，`CloseWrite` 后禁止再 `Write`。未协商 peer 保留 legacy 无 credit 与
  `stdin_overflow` 行为；协议版本仍为 2，不新增 status 字段或 CLI 参数。慢目标 rsync
  上传因此由 `stdin_overflow` 中止改为端到端背压（离线回归见
  `internal/tunnel/rpc/stdin_backpressure_test.go`、`stdin_flow_test.go` 与
  `internal/tunnel/runtime/stdin_relay_test.go`；真机 NFS 验收仍待单独执行）。
  调优参数：`tunnel up --stdin-window SIZE` / `serve --stdin-window SIZE` 设置 helper
  RPC 字节信用窗口（默认 `1MiB`，`32KiB`..`64MiB`，支持 `KiB`/`MiB` 后缀）；队列上限与
  该窗口一致，客户端接受 ACK 窗口直到硬上限。runtime 本地 CLI↔owner 窗口仍为 `256KiB`。
- **CLI `--via`**：仅接受 `tunnel`；`exec`/`login` 不允许与显式 `-b/--backend` 组合（exit 2）；
  `ssh-pipe` 的 `--via` 只在第一个位置参数前解析，且不注入 MFA stdin 提示。`exec --via tunnel`
  保持独立流/退出码与不重放；`login --via tunnel` 捕获本次真实 PTY 的 `TERM`（缺失/`dumb`/
  非法回退 `xterm-256color`）与终端环境白名单（`COLORTERM`、`TERM_PROGRAM`、
  `TERM_PROGRAM_VERSION`、`COLORFGBG`、`NO_COLOR`、`FORCE_COLOR`、`CLICOLOR`、
  `CLICOLOR_FORCE`；本地 `dumb` 去掉颜色宣告；不转发 `PATH`/`SSH_AUTH_SOCK`/locale 等），
  原始字节保色、resize 同步、Ctrl+] 退出 0；`sftp --via tunnel` 保持并行/分块/md5/重试/
  chroot 规则，同资产中继复用 owner，跨服务器中继两端各一 owner。tunnel SFTP 直接运行资产
  sftp-server，权限/审计可能不同于 KoKo 原生 SFTP。当前 `exec --help`/`login --help` 已
  明示 `--via tunnel` 与 `--backend` 的冲突（以及 login 的环境来自本次调用），
  `ssh-pipe --help` 已说明 `--via tunnel` 须在目标前且该路径不读 MFA 提示；openrsync 的
  单目标 `<asset>` 与 login 一致使用默认 server alias，`<asset>@<server>` 才显式选择。
- **状态**：`tunnelStatusView` 是稳定投影，只含隧道自身信息：`state`/`link`、三方版本+revision、
  `protocol_version`、`helper_protocol_version`、`compatible`、本地 `pid`、单调 `uptime` 与
  `uptime_seconds`、资产侧 `serve_pid`/`port`、`active_operations`、`idle_*`、`capabilities`；
  `pty_count`/`exec_count`/`sftp_count`/`stdio_count` 是当前 owner 生命周期内已开始的高层
  CLI 操作累计数（人类行 `operations: pty(logins)=… exec=… sftp=… stdio=…`）。sftp 一次传输
  的多个内部 SFTP 通道共享 usage ID 只计一次，内部 md5/合并 exec 不计入 exec；失败取消后
  已开始次数不回滚。
  `state` 仅 `ready`/`degraded`/`shutting_down`；状态**不含 `auth` 字段**，人类输出也没有
  `auth=...`。认证续期失败只是 owner 内部“待 CLI 刷新”诊断与操作错误原因，可恢复、不是
  tunnel 过期，不移除 owner/forward listener/映射；link 保持 degraded 直到下一次重建成功，
  成功恢复后清除该诊断。旧 protocol-2 owner 上报的
  遗留内部 `state=auth_expired` 在 CLI 展示层归一化为 `state=degraded`，不把认证状态显示成
  tunnel 状态。状态无 token/cookie/密码/续期凭据；`tunnel status`/`down` 不登录、不触发
  续期、不建资产会话、不重置 idle。
- **代码与测试**：`internal/tunnel/rpc`、`helper`、`runtime`、`internal/buildinfo`、
  `internal/jumpserver/{handoff.go,assets.go,errors.go}` 与
  `internal/cli/{tunnel.go,tunnel_ops.go,tunnel_sftp.go,serve.go}`
  （以及 `internal/bridge`、`internal/transfer` 的可插拔过程/SFTP 连接缝）。包级测试包括
  `internal/jumpserver/revalidate_test.go`（实时权限通过/撤销/空列表回退，及 ResolveAsset
  override 不是证明）、`internal/jumpserver/handoff_test.go`（内存续期凭据交接、401 自动
  续期/重试一次、无凭据不续期、脱敏、不使用 Web 缓存）、
  `internal/tunnel/runtime/daemon_identity_test.go`（daemon 自身构建与请求不符时在任何
  API/socket 前拒绝）与 `runtime_unit_test.go`（权限撤销映射 `ErrIdentityChanged` 且不锁存
  auth expiry）、健康链路复用回归（`exec`/`pty`/`sftp`/`stdio` 与新 forward 连接零资产 API、
  零 token，权限变化在健康链路上被忽略，仅重建时重新校验、并发重建失败共享一次校验）、
  runtime/CLI 续期与热替换回归（401/明确认证 403 自动续期成功、续期失败
  返回认证错误并记录内部待刷新诊断（不进入 status）且保留 owner/forward 映射、下一次重建经
  `RenewSession` 热替换后继续且不重建 owner/不丢 forward 映射、`ssh-pipe` 不交互、不重放
  已开始操作、`status`/`down` 不触发刷新）；其余用真实本地 PTY/子进程/Unix socket 与
  本地 fake KoKo（绑定 `127.0.0.1:2222`，端口不可用则 skip）。这些测试**不访问真实
  JumpServer/钥匙串，不是验收证据**。当前 `e2e` harness 没有 tunnel/stat live 测试；真实
  结果记录在 `TUNNEL_CHECKLIST.md`。

### `stat`

- **范围与端点**：只读当前登录用户自己的 `/api/v1/terminal/my-sessions/`（`date_start`）与
  `/api/v1/audits/my-login-logs/`（`datetime`），带认证、`display=1`、最新在前排序；可选
  `AuditReader` 内部接口，不改变 `Session` 契约；不解析资产、不建连接 token、不打开资产会
  话。`stat` 自己的认证在捕获上界之后，所以其登录不在快照窗口内。
- **窗口**：半开 `[since, until)`；`--since` 默认 `--timezone`（默认 `Asia/Shanghai`）当天
  午夜，`--until` 默认捕获到的当前时间；要求 `since < until <= 捕获时间`。接受 ISO（含偏移/
  基本/周日期）与 JumpServer 显示格式，无偏移按 `--timezone` 解释；内嵌 `time/tzdata`。
  窗口/时间校验、分页参数/时区校验都在读配置与联网之前完成。
- **退出码**：非法 `--page-size`/`--max-pages`/`--timezone`、未知 flag/参数过多是用法错误
  exit 2；非法时间/反向窗口/未来上界、认证/API/不完整分页是运行错误 exit 1；成功 exit 0。
- **完整分页**：每端点最新优先，页间重叠 `min(50, pageSize/2)`，按 `id` 去重，窗口过滤后
  按时间+`id` 最旧在前。校验记录结构与时间字段、页内最新在前、历史 `count` 漂移不超过
  重叠、相邻页保有重叠、`next` 可用、页预算 `--max-pages`；任何不完整/矛盾均返回
  `internal/stat` 错误，绝不报告为 0。空窗口只有在完整页链证明下才合法。
- **脱敏与输出**：固定字段白名单（`id`、`user`、`username`、`asset`、`asset_id`、
  `account`、`protocol`、`type`、`login_from`、`remote_addr`、`duration`、`is_success`、
  `is_finished`、`date_start`、`date_end`、`ip`、`backend`、`status`、`datetime`、
  `user_agent`、`reason`、`reason_display`、`terminal`），未知字段丢弃，只留标量或带
  `value` 的枚举对象；未知状态保留，不强制算失败。`--json` schema v1 含 `server`、
  `snapshot_at`、`since`、`until`、`scope:"current_user"`、`sessions`、`logins`、`queries`、
  `summary`。人类摘要对服务端提供的用户名/host/资产标签先替换控制字符再输出（JSON 本身
  转义控制字符），末尾提示“审计会话不等于底层 SSH 认证次数”。
- **与 tunnel 验收的关系**：创建 owner 始终产生一条资产 shell 会话，`Login` 实际认证时
  才产生平台登录；Web 缓存有效时平台登录也可以为 0，因此不能单独用零平台登录证明 SSH
  复用。未发生会话过期/恢复时，复用操作不应再产生登录/资产会话；但自动续期或自动续期
  失败后 CLI 重新 `Login` 经 `RenewSession` 热替换会话，会在审计窗口新增一条平台登录日志，
  这是文档化行为（不重建 owner、不新增资产会话）。固定窗口必须放在 owner 创建/setup 完成
  之后、包围待测复用操作，并核对 `queries` 完整；验证“过期/恢复新增平台登录”需单独设计
  窗口。TUN-16 真机审计窗口观察到 7 条 login logs（含 Web/platform 登录），但未做精确
  单条归因，不能声称某次自动续期只产生一条日志。`stat` 单次结果不能单独证明实现一般正确。
  真机固定窗口结果见
  TUNNEL_CHECKLIST（窗口内 0 会话/0 登录，查询页跨过 `since` 且有完整证据）。
- **代码与测试**：`internal/jumpserver/audit.go`、`internal/stat/{stat.go,time.go}`、
  `internal/cli/stat.go`；测试用 httptest/fake 会话覆盖分页、重叠/漂移/预算/不完整错误、
  时间窗口/时区、脱敏、JSON/人类输出、登录前捕获、flag 与退出码，全部离线、不接触真实
  凭据/钥匙串；不是验收证据。

## 6. 公开 Go 库

- 门面文件：`jms.go`（包文档、`Version`）、`config.go`、`auth.go`、`terminal.go`、
  `transfer.go`、`errors.go`。所有导出符号必须有文档注释；导出签名不得暴露 `internal/`
  类型。错误哨兵/类型必须保持 `errors.Is/As` 可判定。
- 入口函数 context-first（`Login`/`OpenTerminal`/`RunDirect`/`RunRelay` 容忍 nil ctx）；
  `Store` 同步方法不接收 context。库不改变调用方的 `slog` 配置；数据传输进度只通过
  `Progress`/`Status` 回调，回调串行调用。
- `OpenStoreWithKeyring` 允许注入自定义 `Keyring`；`RegisterBackend` 允许注册额外后端
  （`auto` 仍只尝试内置 `ssh`/`ws`）。修改公开 API 需同步 README、包文档与测试；P2 之后
  不做无必要的 API 变更。

## 7. 开发与测试规则

### 代码风格

- `gofmt` 必须干净（CI 会检查）；`go vet ./...` 无告警；`go test -race ./...` 通过。
- 代码与注释用英文；`DEVELOP.md`/`AGENTS.md`/`CONTRIBUTING.md`/`docs/go-tunnel.md` 用
  中文，README 用英文；验收清单与 `e2e/README.md` 沿用英文。
- 错误用 `fmt.Errorf("...: %w", err)` 包装并保留哨兵；错误文本永不含凭据。
- 不引入全局可变状态；并发安全由测试和 race 覆盖；不新增未使用的依赖或提前抽象。

### 常用命令

```bash
go version                                    # 需要 Go 1.27.5+（以 go.mod 为准）
make build                                   # 或 go build -o bin/jms ./cmd/jms
make fmt                                     # gofmt
make vet
make test            # CI=1 go test ./...（跳过真实钥匙串；e2e 不激活）
make test-race       # CI=1 go test -race ./...
make e2e-fake        # JMS_E2E=1 go test ./e2e -run '^TestFake'（仅本地回归，非验收）
make snapshot        # goreleaser release --snapshot --clean --skip=publish
```

无 `make` 时直接用对应 `go` 命令；`Makefile` 只是便捷入口，不承载发布逻辑。

### 条件测试门控

| 测试/套件 | 门控 | CI 行为 |
|---|---|---|
| 普通单测（配置、认证、SSH/WS 测试服务器、CLI fake） | 无 | 运行（`CI=1`） |
| `internal/config` `TestSystemKeyringIntegration` | 桌面默认运行；CI/CD、Linux 无会话 D-Bus、非支持 OS 或唯一服务预检失败时 Skip | **Skip**，且在接触钥匙串前跳过 |
| `e2e` 整个包 | `JMS_E2E=1`（`TestMain`） | 未设置时惰性退出（仅编译检查），不构建 CLI、不联网 |
| `TestFake*` 本地假服务 | `JMS_E2E=1` | 不运行；只做协议回归，**不是验收证据** |
| P0/P1/P2 实时测试（`TestLive*`） | `JMS_E2E=1` + `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET` | 不运行（无凭据，自动 Skip） |
| `TestLiveConfigAddInteractiveKeyring` | 非 CI/CD + `JMS_E2E=1` + `JMS_TEST_*`（含 OTP）+ 唯一测试服务预检 | 不运行；只由负责人在真实 HOME 桌面按需运行 |
| `internal/tunnel/rpc`、`helper`、`runtime` 包测试 | 无（Linux/macOS）；真实本地 PTY/子进程/Unix socket 与注入 opener；`daemon_identity_test.go` 覆盖 daemon 自身构建校验；`ssh_e2e_test.go` 绑定 loopback `:2222`，端口不可用则 skip | 运行（`CI=1`）；只做协议/生命周期回归，不是验收证据 |
| `internal/jumpserver/revalidate_test.go` | 无（httptest/fake HTTP 会话） | 运行（`CI=1`）；覆盖实时权限列表通过/撤销/空列表回退，不是验收证据 |
| `internal/stat`、`internal/cli` 的 stat/tunnel 测试 | 无（httptest/fake 会话、fake 依赖） | 运行（`CI=1`）；不接触真实账号/钥匙串，不是验收证据 |

CI（GitHub Actions）不配置任何服务器凭据，`CI=1` 让真实钥匙串测试跳过；e2e 因缺少
`JMS_E2E` 而惰性。**Skip 永远不等于通过**；环境不具备的项目在清单里标记 BLOCKED/NOT RUN。
当前 `e2e/` 没有 tunnel/stat 的 live 测试；该部分真机结果只在 `TUNNEL_CHECKLIST.md` 记录。

### 真实证据 vs 本地回归

- **验收证据必须来自真实资源**：真实授权的 JumpServer（含 KoKo SSH/WS/SFTP）、真实本地
  PTY、真实本地文件/rsync、桌面真实 OS 钥匙串（隔离服务/alias/临时配置）。Tunnel/stat
  验收还需要 KoKo 开启 `ENABLE_VSCODE_SUPPORT`/`ENABLE_LOCAL_PORT_FORWARD`、匹配构建的
  资产 helper，以及用户授权的真实审计数据；本地假 JumpServer/KoKo、内存传输、注入 fake
  只用于协议细节、错误注入和快速回归，**不得写入验收结果表或冒充通过**。
- 真实测试失败必须记录脱敏后的原始错误并标记 FAIL/BLOCKED，不得用 fake 结果替代；
  网络/TLS/凭据问题导致失败就是失败，不是 skip。
- 远端测试只使用随机生成的精确名称（如 `jms-p1-xfer-*`），`t.Cleanup` 只删除本次生成的
  精确路径；不触碰既有数据、不扫描、不使用通配符；不得读写用户真实配置/钥匙串/安装的
  CLI 配置。
- 交互测试必须有超时上限并在失败时杀死子进程；PTY 退出/取消路径必须恢复终端。
- Tunnel 验收只清理本次生成的精确远端临时路径/临时 helper，并核对临时安装（例如资产
  `PATH` 上的临时 `jms`）在验证前不存在、验证后移除；不自动上传 helper、不修改服务端
  配置。`stat` 验收使用固定窗口并在 owner setup 之后测量复用操作，不能仅凭一次空窗口就
  宣称一般正确；临时产物路径不是产品路径。
- 记录位置：`testdata/acceptance/CHECKLIST.md`（P0）、`P1_CHECKLIST.md`（P1）、
  `TUNNEL_CHECKLIST.md`（tunnel/serve/stat）；迁移过程说明见 `docs/go-p0.md`、
  `docs/go-p1.md`。历史 Python 验收记录随 Python 源文件
  在主线切换时处理，不作为 Go 行为的证据。

## 8. 发布、版本与 CI

- 版本变量：根包 `jms.Version`，源码构建默认 `"dev"`；发布时用
  `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<version>"` 注入。`jms --version` 输出
  `jms version <value>`（exit 0）。`version_test.go` 可用 `JMS_EXPECT_VERSION=<v>` 验证注入。
- **Tunnel 构建身份**：`internal/buildinfo` 从 Go build metadata 读取 `vcs.revision`，与
  `jms.Version` 组成 `Version+Revision`；源码 checkout 中的 `go build` 会带 revision，
  裸 `dev` 且无 revision 的二进制不能建立 tunnel。Tunnel 要求本地 CLI、owner 与 helper
  的 `Version+Revision` 完全相同；同 commit 的不同 OS/arch 构建可配套（真机为 macOS CLI +
  Linux helper）。没有可验证身份的构建（或不同版本/旧 Python 实现）不能参与 tunnel；
  发布新版本后需验证发布产物的 tunnel 构建身份。
- `.goreleaser.yaml`（v2）：`CGO_ENABLED=0`，`main: ./cmd/jms`，`binary: jms`；构建
  `linux`/`darwin` × `amd64`/`arm64` 与 `windows/amd64`（忽略 `windows/arm64`）；
  ldflags `-s -w -X github.com/GCS-ZHN/jms-cli.Version={{ .Version }}`；Linux/macOS 用
  tar.gz、Windows 用 zip，归档名 `jms-cli_<version>_<os>_<arch>`（含 `LICENSE`、`README.md`）；
  `checksums.txt` 为 SHA256；仅 GitHub Releases，**不接** Homebrew/Scoop/WinGet/PyPI/npm。`dist/`、`bin/`
  已忽略。
- CI：`.github/workflows/ci.yml`（名称 `CI`）在 `main` push、Pull Request 和
  `workflow_dispatch` 上运行，矩阵为 `ubuntu-latest` + `macos-15-intel`（Intel macOS
  避免 GitHub 托管 arm64 队列容量抖动；发布仍构建 amd64/arm64），每任务超时 20 分钟；
  同一 ref 的旧运行自动取消。检查 `gofmt`、`go mod tidy` 后 `go.mod`/`go.sum` 无差异、
  `go vet ./...`、`go test -race ./...`（`CI=1`）、`go build -o bin/jms ./cmd/jms`，以及
  `--version`/`--help` 冒烟。不配置真实凭据、用户配置或真实钥匙串。
- 发布：`.github/workflows/release.yml` 在 `v*` tag 上运行：checkout `fetch-depth: 0`；
  校验 tag 为合法 `vMAJOR.MINOR.PATCH[-prerelease]`、annotated 且提交在 `main` 上可达；
  setup-go 按 `go.mod`；`go test ./...`（`CI=1`，普通单测；e2e 惰性）；固定版本
  GoReleaser v2.20.7 执行 `release --clean`，`GITHUB_TOKEN` + `permissions: contents: write`，
  同一 tag 发布不取消旧运行。旧 Python `ci.yml`/`publish.yml` 已移除，`v*` tag 不会再触发
  PyPI 发布；不引用任何真实密钥。
- 发布前离线校验：
  `goreleaser check`；`goreleaser release --snapshot --clean --skip=publish`（不发布）；
  检查 `dist/` 归档名与 `dist/.../jms --version` 是否显示注入版本，并确认产物可报告
  tunnel 所需的 `Version+Revision` 身份（如存在 VCS metadata）。
- 版本与标签流程以 [CONTRIBUTING.md](CONTRIBUTING.md) 为准：semver、annotated
  `vX.Y.Z`、只能从 `main` 发布；已发布 tag 不可移动或复用。**不要在任务分支上自行
  tag/push/release**，必须获得明确授权。旧 Python `scripts/pre-commit`、`scripts/pre-push`
  与 `uv build` 校验已随主线切换移除；Go 发布只依赖 `ci.yml`、`release.yml` 与
  `.goreleaser.yaml`。

## 9. 主线切换与首发记录

- 已移除 Python 实现与工具：`src/`、`tests/`、`pyproject.toml`、`uv.lock`、`.flake8`、
  `.python-version`、Python 时代的旧域 `skills/`、Python 时代 `scripts/` 与 `uv` 专用本地
  环境；旧 Python CI/PyPI 工作流已删除。历史版本保留在已有的 `v0.1.0`、`v0.2.0` 标签中。
  当前 Go 主线维护单一 `skills/jms` 使用 skill。
- `docs/go-p0.md`、`docs/go-p1.md` 保留为阶段记录，其中“下一步”均指当时状态；最终状态以
  本文件、README 与 TUNNEL 验收记录为准。
- Go 主线以 **v1.0.0** 作为首个正式发布版本；**v1.1.0** 新增 `tunnel`/`serve`/
  `--via tunnel`/`stat`、Web 登录状态缓存与 `skills/jms`，并移除本地 MCP server；
  **v1.1.1** 增加 tunnel stdin credit 背压与 `--stdin-window`；**v1.2.0** 新增
  `forward`、交互 `login` 本地 trzsz 与 Windows amd64 客户端；**v1.2.1** 修复 tunnel
  会话续期/热替换；**v1.2.2** 修复 helper 常见 `PATH` 查找；
  **v1.2.3** 为当前正式发布版本，修复健康 tunnel/forward 链路复用时的每连接权限校验开销。
  GitHub Release 由 `release.yml` 从 `main` 上的 annotated tag 构建；许可证随源码与归档
  保留为 MITNC-1.0。发布与真机验收结果记录在 GitHub Releases 与
  `testdata/acceptance/` 下的验收清单。
- `jms tunnel`/`serve`/`--via tunnel`/`jms stat` 及相应文档已随 **v1.1.0** 发布；其真机
  验收记录在 `testdata/acceptance/TUNNEL_CHECKLIST.md`。其中 TUN-12 完成于 `fb69299`，
  TUN-13 完成于 `2f03fb3`，TUN-14 完成于 `818e1a6`；这些较早 revision 的真机运行不等同于
  对最终发布产物的真机验收，最终产物的构建身份另行核对。
- Tunnel/stat 的最终审阅树为 clean commit `93a46dc`（在 `fb69299` 之上修复 helper ready 顺序：
  先在内存发布 ready 状态再写 ready 行、写失败回滚；仅 `internal/tunnel/helper/helper.go`
  改动）。真机复审 TUN-12 在 `fb69299`（daemon 自身构建校验、实时权限列表 revalidation、
  status protocol 字段等）上完成并成功；`93a46dc` 的 helper-ready 顺序修复以 helper stress
  （`TestHelperStartupSequenceAndShutdown -count=20`）与 helper race（`-count=2`）重测通过，
  未重跑真机（`fb69299` 真机流程已成功）。更早的 `27f72d4` 运行（TUN-1..TUN-11）仍作为该
  revision 的证据保留。测试记录：`fb69299` 上 `go test ./...` 与 `CI=1 go test -race ./...`
  通过（负责人）；`93a46dc` 的 helper stress/race 通过；这些都仍是回归，不替代 TUN-12
  真机证据。
