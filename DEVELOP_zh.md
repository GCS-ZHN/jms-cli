# DEVELOP.md — jms-cli 开发指南

> 主文档为英文：[DEVELOP.md](DEVELOP.md)；本文是中文译本：[DEVELOP_zh.md](DEVELOP_zh.md)。
> 读者：维护者与 coding agent。贡献/评审/发布流程见 [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md)
> （英文主文档 [CONTRIBUTING.md](CONTRIBUTING.md)）；agent 运行规则见 [AGENTS.md](AGENTS.md)
> （仅英文）。本文负责架构、实现与工程约束。用户指南/CLI 参考见 [README_zh.md](README_zh.md)、
> [docs/usage_zh.md](docs/usage_zh.md)；Go 库见 [docs/library_zh.md](docs/library_zh.md)；
> tunnel/`serve`/`forward`/`stat` 设计与协议见 [docs/tunnel_zh.md](docs/tunnel_zh.md)；
> 工程历史见 [docs/history.md](docs/history.md)（仅英文）；发布历史/状态见
> [docs/releases_zh.md](docs/releases_zh.md)；验收证据在 [testdata/acceptance/](testdata/acceptance/)
> 与 [e2e/README.md](e2e/README.md)。

## 1. 定位与范围

- `jms` 是个人开发的**客户端** CLI + Go 库，用于访问
  [JumpServer v4](https://docs.jumpserver.org/zh/v4/) 资产：远程命令、交互式终端、并行 SFTP、
  经 `ssh-pipe` 的 rsync、可复用 SSH tunnel、经 tunnel 的本地 TCP 端口转发，以及当前用户审计
  快照。它**不是** JumpServer 服务端、管理平台或管理 API。
- `jms tunnel` 按目标启动本地 owner 与资产侧临时的 `jms serve` helper；二者均由客户端发起、
  用完即退出，不是 JumpServer 服务或通用 daemon。目标语法：`<asset>[@<server>]`；最后一个 `@`
  分隔资产与服务器别名，省略服务器时使用配置的默认服务器。
- 当前发布版本：Go **v1.3.0**（上一版本 v1.2.3；v1.2.0 新增 `forward`、交互式登录 trzsz 与
  Windows amd64 客户端）。Go **1.27.5+**（以 `go.mod` 为准）；模块
  `github.com/GCS-ZHN/jms-cli`；许可证 MITNC-1.0。Python v0.2.0 只保留在历史标签
  `v0.1.0`/`v0.2.0` 中。
- **v1.3.0 行为：** `jms update` 与安装器只信任由程序及脚本内固定 ECDSA P-384 公钥签名的
  带版本发布描述；`jms config update`/`Store.Update` 原地修改既有 alias，并保留其后端与
  默认服务器选择；活动 `trz`/`tsz` 传输期间按下的 `Ctrl+]` 会被记录，并在传输完成后退出。
- **v1.2.3 行为：** 健康的 tunnel 链路是纯数据面。每次 `--via tunnel` Open
  （`exec`/`login`/`sftp`/`ssh-pipe`）与每条新 `forward` TCP 连接都复用已建立的 SSH/helper
  链路，不做 `RevalidateAsset`、不访问 JumpServer API、不创建连接 token。校验/token 只在链路
  建立或重建时发生；链路 down 时并发操作共享同一个 in-flight 尝试（含失败结果）。会话续期与
  `RenewSession` 热替换语义不变。
- 发布平台：**Linux/macOS**（amd64/arm64 tar.gz）与 **Windows amd64 客户端**（zip，自
  v1.2.0 起）。Windows 资产机、Windows arm64 与资产侧 Windows helper 明确不支持；真实 Windows
  验收仍有未完成/待复测项，记录在
  [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md) 与
  [TRZSZ_CHECKLIST.md](testdata/acceptance/TRZSZ_CHECKLIST.md)。
  [FORWARD_CHECKLIST.md](testdata/acceptance/FORWARD_CHECKLIST.md) 记录九个 WIN-FWD 行全部 PASS
  （scope exclusions），其余 FWD-5/FWD-8 PARTIAL 与 FWD-9 NOT RUN 是非 Windows 项；已发布、能
  编译或部分通过不等于完整验收。交互式登录需要真实终端。`tunnel`/`forward`/`serve`/`stat` 与 Web 认证缓存是
  CLI-only，不提供公开库 API。

## 2. 分层架构与依赖规则

```mermaid
flowchart TD
    CMD["cmd/jms/"] --> CLI["internal/cli/"]
    CLI --> ROOT["root package jms"] & CFG["internal/config/"] & JS["internal/jumpserver/"] & TR["internal/transport/"] & XFER["internal/transfer/"]
    CLI --> BR["internal/bridge/"] & SSH["transport/ssh"] & TUN["tunnel/{rpc,helper,runtime} + buildinfo"] & STAT["internal/stat/"]
    ROOT --> CFG & JS & TR & XFER
    SSH & WS["transport/ws"] --> TR & JS & CON["internal/console/"]
    XFER --> SSH & JS
    TUN --> JS & SSH
    STAT --> JS
    JS --> CFG
```

`CLI --> SSH` 是 `ssh-pipe` 直接调用 `ssh.Dial`；`TUN --> JS & SSH` 表示 tunnel runtime 复用
`jumpserver` 会话与资产解析，并通过 `transportssh` 建连，同时导入 helper/rpc/buildinfo。CLI 与
根包还空白 import 两个后端包以触发自注册（图中省略这些边）。

1. **只有根包 `jms` 是公开 API。** 调用方只 import `github.com/GCS-ZHN/jms-cli`；
   `internal/...` 不是契约。根包只做门面，不复制协议逻辑。`internal/` 不得 import 根包，
   只有一条窄例外：`internal/cli` 仅为了读取导出的 `jms.Version` 值而引入根包。
2. **适配器不承载协议知识。** `internal/cli` 只处理 flag、提示、输出与退出码，不拼 JumpServer
   HTTP。协议逻辑属于 `internal/jumpserver`，传输逻辑属于 `internal/transport` 与
   `internal/tunnel/rpc`，`stat` 的分页/脱敏属于 `internal/stat`。
3. **库层零 CLI 副作用。** 不读 stdin、不提示、不向 stdout/stderr 打印、不安装信号处理器、不改
   `slog` 配置。交互通过回调注入（`LoginOptions.MFA`、`TransferOptions.Progress/Status`）；
   诊断使用标准 `log/slog` 默认 logger。
4. **`os.Exit` 只出现在 `cmd/jms/main.go`**；`cli.Run` 返回退出码；库绝不调用 `log.Fatal`。
5. **最小依赖。** 能用标准库就用标准库；新增第三方依赖必须有明确理由，并可控地修改
   `go.mod`/`go.sum`。
6. **Tunnel/forward/stat 不扩大公开契约。** 会话交接、审计读取、`internal/tunnel/...` 与
   `internal/stat` 不向根包新增导出或 flag。
7. **每类关注点单一所有者。** `internal/console` 拥有本地终端状态，`internal/tunnel/runtime`
   拥有 owner/链路/forward 映射，`internal/jumpserver` 拥有全部 JumpServer HTTP 语义。

## 3. 模块职责

| 路径 | 职责 |
|---|---|
| `cmd/jms/`、根包 `*.go` | 入口（`cli.Run` → `os.Exit`）；公开门面：配置 `Store`、`Login`/`Session`、`OpenTerminal`、`RunDirect`/`RunRelay`、错误哨兵/类型、注册表、`Version` |
| `internal/cli/` | Cobra 命令树、flag、隐藏 `--config`、提示、输出、退出码；`Deps` 注入便于离线测试 |
| `internal/config/`、`internal/authcache/` | 平台路径、YAML v1/v2、`0600` 原子写、AES-256-GCM、系统钥匙串、v1→v2 与凭据迁移；Web 登录缓存（随机本地密钥、跨进程锁、清理代次） |
| `internal/jumpserver/` | REST 重试、双重登录、MFA/TOTP、资产、账号/协议选择、token、脱敏；`handoff.go`（内存会话+续期凭据）、`audit.go`（只读分页）、`assets.go`（`RevalidateAsset`） |
| `internal/transport/`、`internal/transport/{ssh,ws}/` | 终端契约、注册表、`auto`；KoKo SSH exec/PTY/keepalive/`Dial`；WebSocket 握手、marker、合并输出、PING |
| `internal/console/`、`internal/terminaltransfer/` | 共享 raw mode、trzsz 传输期间延迟处理 `Ctrl+]`、resize、输出转发、所有退出路径恢复；Unix poll/SIGWINCH 与 Windows 控制台句柄/VT 标志/DECCKM；在现有 PTY 内运行 trzsz-go 过滤器 |
| `internal/transfer/`、`internal/bridge/` | SFTP 直接/中继引擎（并行 worker、分块、MD5 校验/重试、split-files、chroot、取消）与 ssh-pipe 字节透明 stdio 桥；为 tunnel 复用保留进程/SFTP 连接缝 |
| `internal/buildinfo/`、`internal/stat/` | 构建身份 `Version`+`Revision` 与严格比较；`stat` 窗口校验、完整分页证明、白名单脱敏、摘要/JSON |
| `internal/release/`、`internal/update/` | 固定 ECDSA P-384 信任列表与严格签名清单语法；发布产物哈希；HTTPS 发布来源、镜像回退和完整性校验；安装归属记录、Unix 原子替换及 Windows 延迟事务/回滚；普通命令启动只做 Windows 待处理更新检查 |
| `internal/tunnel/rpc/` | 有界版本化帧 RPC（`exec`/`pty`/`stdio`/`sftp`/`tcp`）、进程组清理、PTY 环境白名单、stdin credit 背压 |
| `internal/tunnel/helper/` | 资产侧 `jms serve`：announce→token→ready 启动、loopback 监听、并发上限、关闭；先在内存发布 ready 状态再写 ready 行 |
| `internal/tunnel/runtime/` | 本地 owner：目标锁、owner-only 本地控制端点（Unix socket / Windows 命名管道 + 对端 SID）、idle/pending-open、自身构建校验（`RunDaemon(version)`）、仅建链/重建时 revalidation、健康链路复用、内存续期 + `RenewSession`、forward 监听与 helper TCP RPC |
| `e2e/`、`testdata/acceptance/`、`benchmarks/tunnel-forward/`、`skills/jms/` | 黑盒 CLI harness（`JMS_E2E=1`，无 tunnel/stat live 测试）；验收夹具/清单（不含真实凭据）；数据面基准 harness 与已提交报告（原始 `results/` 仅本地）；英文 agent skill |

## 4. 后端、注册表与共享控制台

- `transport/ssh` 与 `transport/ws` 在 `init` 中调用 `RegisterBackend` 自注册；
  `internal/cli/backends.go` 与根包 `terminal.go` 空白 import 两者。新增后端只需新包、自注册与
  适配器处空白 import；`auto` 不变。
- `auto` **只在连接建立阶段**做 SSH→WS 回退；命令发出后，超时/取消/失步/失败绝不重试或切换。
  显式未知后端返回 `ErrUnknownBackend`；`auto` 全部失败时聚合各后端错误。能力标志只是元数据；
  可调用契约是 `Terminal`/`InteractiveTerminal` 接口。
- `internal/console` 拥有 raw mode、`Ctrl+]`、resize、输出转发与恢复。`login` 成功/shell 关闭/
  `Ctrl+]` 退出码为 0，运行错误 1，用法错误 2。交互 SSH/tunnel 登录默认启用 trzsz；
  传输进行中，`ExitByteGuard` 会消费 `Ctrl+]`、记录退出请求，并在传输结束后断开；期间
  `Ctrl+C` 仍可取消传输。`--no-trzsz` 关闭，`--download-path` 跳过选择器；WS 与 ZMODEM
  不支持；Linux 需要 `zenity`。
- Windows 交互式登录要求真实控制台 stdin/stdout，并明确拒绝重定向的交互 I/O；`Ctrl+C` 是远端
  字节，`Ctrl+Break` 只能本地取消。

## 5. 协议要点（最易踩坑）

1. **双重认证。** `POST /api/v1/authentication/auth/` 取 Bearer token；`GET`+`POST
   /core/auth/login/`（CSRF）取 `jms_sessionid`；缺 cookie 即失败，即使 API 登录成功。默认复用
   加密缓存，只执行缺失/过期部分。API 401 或明确的认证 403 最多触发一次有界恢复；传输失败、
   超时、普通 403 与操作开始后的失败不重试。
2. **MFA** 同时检查响应 `code` 与 `error` 是否为 `mfa_required`。配置了 OTP secret 时自动
   RFC 6238 TOTP，否则调用注入的 `MFAProvider`；challenge 走
   `/api/v1/authentication/mfa/challenge/`，随后重试登录一次。两者皆无时返回
   `ErrMFARequired`；库绝不读 stdin。
3. **连接 token** 使用 SSH 端口 **2222**，用户名 `JMS-{token.ID}`、密码 `token.Value`；
   终端/SFTP 使用 `protocol="ssh"` + `connect_method="web_cli"`，SFTP 使用 `web_sftp`。
   token 一次性。健康 tunnel 链路只在建链/重建时创建 token，绝不逐操作/逐连接创建；setup 可
   重试握手，但已开始的操作绝不重试或重放。
4. **WebSocket 终端** 使用 `/koko/ws/terminal/`（不是 `/koko/ws/token/`）并带 cookie；二进制
   输出帧、文本输入帧、完成 marker 提取输出/退出码、单一合并流（无独立 stderr；清理 ANSI/换行）。
   失步/超时/取消会关闭终端。只有明确拒绝 cookie 才做完整 API/MFA 加表单登录的恢复（表单本身
   也可能要求 MFA）；普通 403/CSRF/token 错误不触发恢复。
5. **Keepalive 与 HTTP 重试。** SSH keepalive 30s；WS 使用应用层 JSON PING/PONG 文本帧，绝不用
   opcode `0x9`。HTTP 重试覆盖连接失败/超时与 502/503/504（total=3、backoff 0.5s）。启用认证
   缓存时，401 或明确认证 403 先刷新 Bearer 并重试原请求一次；其他非 2xx 为 `*APIError`。绝不
   因认证恢复而重放超时或结果不明的请求。
6. **快速退出竞态。** 立即非零退出的远端命令可能丢失 stdout/stderr，因为 KoKo 转发是尽力而为；
   退出码可靠。不要把这件事说成实现 bug，也不要用 fake 结果宣称已修复。
7. **审计端点与证据。** `stat` 只读当前用户的 `/api/v1/terminal/my-sessions/`（`date_start`）与
   `/api/v1/audits/my-login-logs/`（`datetime`），最新优先，并给出完整分页证明（页重叠、
   `count` 漂移、`next`、页预算）；不完整链即报错，绝不返回 0。审计会话不等于底层 SSH 认证
   次数：创建 owner 始终新增一条资产 shell 会话，真实 `Login` 会新增平台登录（暖 Web 缓存可能
   省去），因此零平台登录本身不能证明 tunnel 复用；自动续期/刷新会新增平台登录但不重建 owner、
   不新增资产会话。固定 `stat` 窗口须在 owner setup 之后开始。
8. **Tunnel 前置与握手。** KoKo 必须启用 `ENABLE_VSCODE_SUPPORT` 与
   `ENABLE_LOCAL_PORT_FORWARD`。owner 复用一条 KoKo SSH 连接（一个一次性 token），在无 PTY 的
   登录 shell 中运行 `jms serve`，每个操作向资产 loopback helper 开一条 `direct-tcpip` 通道。
   helper 先 announce 构建/startup 协议/RPC 协议/能力；校验通过后 owner 才发送私有 256-bit
   token，helper 绑定 loopback 并报告 ready（真实 serve PID/端口）。参与方必须匹配
   `Version`+`Revision`、RPC 协议 3 与所需能力；本地 CLI/owner 协议为 2。混版本、Python 实现与
   不匹配 owner 一律拒绝/不接管（同一本地协议的匹配构建可显式 `down` 或等 idle）。隐藏 daemon
   在恢复会话、建立链路或绑定 socket 前以自身编译构建校验身份。不自动上传 helper，也不修改
   服务端配置。
9. **仅建链/重建时 revalidation 与 single-flight 重建。** owner 只在建立或重建链路时调用
   `RevalidateAsset`。绑定账号必须仍在 `permed_accounts`（alias 或 username），协议仍在
   `permed_protocols`（大小写不敏感）；空列表保留 `@INPUT`/`ssh` 回退。`ResolveAsset` 的
   override 不是权限证明。权限撤销返回 `ErrAssetPermission`，映射为 `ErrIdentityChanged` 而非
   认证过期。健康链路的所有 `--via tunnel` 操作与新 forward 连接都在纯数据面完成，不做
   `RevalidateAsset`、不访问 API、不创建 token。链路 down 时并发操作共享同一个 in-flight
   校验/重建尝试及其结果；不要把权限校验重新加回每个连接。
10. **会话恢复。** 建链/重建时，`RevalidateAsset`/`CreateConnectionToken` 遇 401 或明确认证 403
    会用内存凭据做一次有界 API 续期（自动 TOTP；不重做表单登录/cookie）并重试原 REST 一次。
    失败时 owner 只记录内部待刷新诊断、把认证错误返回本次操作、保留 owner/listener/映射，链
    路保持 degraded 直到带上新会话的重建。Open 型命令（`exec`/`login`/`sftp`/`ssh-pipe`）只在
    操作开始前失败后执行 `Login`，然后 `RenewSession` 并只重试一次操作开始前的重建/Open；
    `ssh-pipe` 绝不读 stdin。`forward up`/`tunnel up` 会主动刷新待刷新诊断。任何路径都不重建
    owner、不丢映射、不重放已开始操作；`tunnel status`/`down` 与 `forward status`/`down` 不
    登录、不触发刷新。状态只暴露隧道状态（`state` 为 `ready`/`degraded`/`shutting_down`，无
    `auth` 字段；旧 `state=auth_expired` 展示为 `degraded`）。细节见
    [docs/tunnel_zh.md](docs/tunnel_zh.md)。

## 6. 凭据、配置与安全模型

- **单一配置文件。** 设置 `$XDG_CONFIG_HOME` 时 `config.yaml` 位于
  `$XDG_CONFIG_HOME/jms/config.yaml`（macOS 同样优先），否则为 macOS
  `~/Library/Application Support/jms/config.yaml`、Linux `~/.config/jms/config.yaml` 或 Windows
  `%APPDATA%\jms\config.yaml`（忽略 XDG；APPDATA 缺失则失败）。不自动发现 `./config.yaml`，不
  支持 `.env`；隐藏 `--config PATH` 可选择其他文件。写入原子；Unix 为 `0600`；Windows 依赖当前
  用户 profile/ACL 边界，而非 POSIX mode。
- **Schema v2。** `version: 2.0`，每服务器含随机持久 `id`、`host`、`username`、
  `credential_backend: keyring|aes`。keyring 模式不写密钥字段；AES 模式写 `enc:v1:` 密文。v1
  仍可读，`config add`/`config update` 在写入时升级文件，`config migrate` 显式迁移。**Python
  v0.2.0 读不了 v2 keyring 配置**；迁移不可随意回退。
- **后端。** `auto` 只是写入偏好：钥匙串优先，失败回退 AES 并给非敏感 warning；`keyring` 强制
  失败而不回退；`aes` 强制文件加密。读取严格按记录的 backend，不自动降级。`Load`/`config list`
  只读元数据，绝不碰钥匙串。
- **钥匙串红线。** 服务名 `jms-cli`；账户 `<id>:password`/`<id>:otp`，`id` 随机且与 alias/host
  无关。更新时先写新 ID、原子提交 YAML 后再删旧 ID；清理失败只 warning。**只精确删除当前记录
  的这两个 ID**；禁止 `DeleteAll`、按服务枚举、按 alias/host 匹配或批量删除。`config remove`
  一次一个 alias，默认确认（`-y/--yes` 跳过）。
- **Update 路径。** `config update` 保留 alias、默认服务器与记录的 backend（keyring 仍为
  keyring，aes 仍为 aes；旧 v1 条目升级到 v2 时使用 AES）；需要更改后端/默认服务器请用
  `config migrate`/`config set-default`。它可修改 host/username/密码/OTP 的任意子集（留空保留，
  OTP 输入 `-` 删除），只解析被保留的凭据，host/username 变化时用新值重新加密被保留的 AES
  密钥，以新 id 暂存，且只在提交后才删除被取代的钥匙串条目（清理失败为 warning）。写入前校验
  属于 CLI 层：CLI 先经内部只读的 `ResolveUpdate` 合并（返回不透明状态快照），再执行完整双重
  认证（含 MFA）校验，之后才调用内部 `UpdateIfUnchanged`；若校验期间目标条目或被保留凭据发生
  变化，提交会被拒绝。库 `Store.Update` 不联系 JumpServer，但仍强制 alias、必填字段、OTP
  设置/清除互斥与 backend 约束。显式 keyring 写入失败绝不降级到 AES。
- **真实钥匙串红线。** 绝不在临时 `HOME` 下调用真实系统钥匙串（macOS 会弹钥匙串对话框）。真实
  测试保留真实 HOME，使用临时 `--config` 与唯一测试服务/alias，只删除记录的精确账户；在
  CI/CD、无桌面 Linux、不支持 OS 或预检失败时，在接触钥匙串之前 Skip。
  `TestLiveConfigAddInteractiveKeyring` 仅由维护者在真实桌面按需运行；fake keyring 只测错误
  分支，不作验收。
- **AES 范围。** PBKDF2-HMAC-SHA256（200,000 次，输入为公开的 `host|username`）+ AES-256-GCM
  与 `enc:v1:` 只是随意泄露防护，不等同于系统钥匙串。
- **Web 认证缓存。** 独立位于用户缓存目录下的 `jms/auth`：随机本地密钥 + AES-256-GCM，Unix 文件
  `0600`/目录 `0700`；Windows `%LOCALAPPDATA%\jms\auth`，受保护 DACL（当前用户、SYSTEM、
  Administrators）并拒绝重解析点；锁为 flock/LockFileEx。不保存密码/OTP/连接 token；损坏记录
  视为未命中；清理代次防止清理前开始的登录写回。`cache clear` 只删本缓存，不碰配置、钥匙串或
  已打开会话。
- **Tunnel 凭据/会话红线。** 创建 owner 时前台运行 `Login`（可能认证/MFA，可能命中独立的 Web
  缓存）。API 会话与当前服务器内存续期凭据（username/password/OTP secret）只经继承的 stdin
  私有管道传递、仅存内存，绝不进磁盘/argv/环境变量/status/日志。owner 用它们做有界 API bearer
  续期（自动 TOTP；不重做表单登录/cookie），但不持久化任何东西，也不读配置/钥匙串/Web 缓存。
  自动续期失败后，新 CLI `Login` 只能经 owner-only 本地控制端点的 `RenewSession` 交给同构建
  owner（本地协议 2；helper RPC 3）。helper 的 256-bit RPC token 只经 helper shell stdin 与 RPC
  `HELLO` 传递。本地控制仅 owner-only（Unix socket；Windows 当前用户 ACL 命名管道 + 对端 SID；
  不建本地 TCP）；只有显式 `forward up` 映射绑定本地 TCP 监听（默认回环；非回环显式告警）；
  helper 只绑定 loopback。Windows readiness 只把随机非秘密管道名放进环境变量，配置/会话仍走
  stdin，并校验父/子 PID。只转发固定的终端环境白名单；`sftp-server` 绝不查 `PATH`/经 shell。
  status/错误/日志不含 token/cookie/密码/续期凭据。
- **测试凭据与公开记录脱敏。** 凭据只通过 `JMS_TEST_*` 环境变量或临时配置进入测试；绝不写入
  仓库、提交、argv、日志、输出或 shell 历史，错误与工具结果必须脱敏。公开记录（commit、PR
  标题/正文/评论、日志、基准报告、脚本、示例）不得包含真实账号、密码、OTP secret、
  token/cookie、私钥、真实主机名、私有 IP、SSH 用户名、密钥路径、真实配置片段或其他可识别环境
  路径。统一使用 `<asset>`、`<asset-host>`、`<ssh-user>`、`<asset-account>`、`<identity-file>`、
  `<asset-home>` 等占位符；基准脚本必须在运行时从显式 CLI 参数/环境变量/本地配置读取环境
  信息。`results/`、`.work/`、原始日志、抓包与临时密钥被 gitignore；禁止 `git add -f`。提交前
  审计 diff、暂存文件与 PR 文本；误提交必须在合并前从分支工作树**和提交历史**中清除（必要时
  force-push）。真实凭据泄漏是安全事件，必须立即轮换并评估影响，不能当作格式问题。真实 tunnel
  验收使用用户授权配置，不复制凭据；临时 helper 路径/临时资产 PATH 安装是测试产物，验证前确认
  不存在、验证后清理。

## 7. SFTP 与 ssh-pipe 引擎

- **直接传输（`transfer.Direct`）。** 本地↔远端单文件/递归：每个端点共享一条 SSH 连接与一个
  token，每 worker 一个 SFTP channel，默认 4 workers。`--policy full` 下 **>256 MiB** 的文件
  才分块（最小 16 MiB）；`files_only` 整文件传输。远端写入用 `seek`（默认，预分配+按 offset
  写）或 `split-files`（`<dst>.partNNNN` 后远端 `cat` 合并）；下载始终 seek。传输后整文件 MD5
  校验，坏块最多重传 3 轮；`--no-verify` 跳过。chroot：`./`=HOME，`/` 禁用转换，其他值为前缀；
  目标遵循 `cp` 语义；只有 `--skip-hidden` 跳过隐藏文件。
- **中继（`transfer.Relay`）。** 两个端点各有独立会话、token 与 SSH 连接，即使同一资产/服务器
  也如此；SFTP→SFTP 使用有界缓冲，不落本地磁盘，沿用相同的 worker/分块/校验/重试/合并规则。
- **资源上限与取消。** 内存有界；ctx 取消/超时关闭连接并等待 worker 结束。错误类型化/哨兵化
  （`ErrInvalidSpec`、`ErrInvalidOption`、`ErrNotFound`、`ErrLocalIO`、`ErrSSH`、`ErrSFTP`、
  `ErrVerify`、`ErrRemoteCommand` 等），支持 `errors.Is/As`。
- **ssh-pipe（`internal/bridge.Relay`）。** 一条 SSH exec 通道字节透明地复制
  stdin/stdout/stderr，保留远端退出码。stdin EOF 只发送 channel EOF；不改写命令、不引入 PTY；
  stdout 只承载 rsync 字节，诊断/远端 stderr 走 stderr；不注入 MFA stdin 提示（已配置 OTP 仍
  自动计算）。jms 选项只在第一个位置参数前解析，其余原样传递。
- **Tunnel 复用。** transfer/bridge 保留进程/SFTP 连接缝，使 tunnel 模式复用相同规则；直连语义
  不变。`sftp --via tunnel` 直接驱动资产可信系统 `sftp-server`（或创建 owner 时的绝对路径
  `--sftp-server`），因此权限/审计可能与原生 KoKo SFTP 不同；同资产中继复用一个 owner，跨服务器
  中继每端点一个 owner。
- **已知缺陷。** 经 `ssh-pipe` 的 rsync **下载**大于约 4 KB 可能因 KoKo 半关闭问题挂起（stdin
  EOF 拆除通道）。验收只覆盖上传；修复需专门研究并真机验证。下载请用 `jms sftp`；Windows 上
  绝不要把 Windows rsync（含 cwRsync/Cygwin）用作 `-e`。

## 8. 公开 Go 库契约

- 门面文件：`jms.go`（包文档、`Version`）、`config.go`、`auth.go`、`terminal.go`、`transfer.go`、
  `errors.go`。导出符号必须有文档注释；导出签名不得暴露 `internal/` 类型；错误哨兵/类型必须支持
  `errors.Is/As`。
- **配置：** `OpenStore`、`OpenStoreWithKeyring`、`LoadConfig`、`Store` 方法
  `Path`/`Load`/`Resolve`/`Add`/`Update`/`Remove`/`SetDefault`/`Migrate`，类型
  `AppConfig`/`ServerConfig`/`ServerUpdate`/`SaveReport`/`CredentialBackend`/`Keyring`，常量
  `KeyringService`。`Store` 方法同步且不接收 context。`Load` 不碰钥匙串；只有 `Resolve` 与
  `Update` 解析被保留凭据时严格按记录的 backend 取凭据。`Update` 保留 alias/默认服务器/记录的
  backend，以新 id 暂存，并且只校验非空的必填字段（完整登录校验属于 CLI 层）。自定义
  `Keyring` 对缺失账户返回 `ErrSecretNotFound`。
- **认证/资产：** `Login`、`Session`、`LoginOptions`、`MFAProvider`、`Asset`、`Token`。`Login`
  context-first（nil ctx 视为 background），不读 stdin、不打印，支持 `DisableAuthCache`、
  `AuthCacheDir`、`HTTPClient`、`RequestTimeout`。`Session` 并发安全：`BaseURL`、`SessionID`、
  `ListAssets`、`ResolveAsset`、`CreateConnectionToken`。错误不含凭据。
- **终端：** `OpenTerminal`、`Terminal`、`InteractiveTerminal`、`ExecOptions`/`ExecResult`、
  `Capability`、`OpenFunc`、`RegisterBackend`、`ListBackends`、`BackendCapabilities`。import 本包
  会注册 `ssh` 与 `ws`；`auto` 只尝试这两个内建后端，自定义后端须按名称显式请求。
- **传输：** `ParseTransferSpec`、`TransferSpec`、`RelaySpec`、`ParsedSpec`、`RunDirect`、
  `RunRelay`、`TransferOptions`、`TransferSummary`、`ProgressFunc`/`StatusFunc`、
  `ChunkPolicy`/`ChunkSplitPolicy`、`FileTask`。进度/状态回调串行调用。默认：4 workers、
  256 MiB 分块阈值、16 MiB 最小块、3 轮重试。
- **边界与变更控制：** 不读 stdin/不提示/不打印/不装信号处理器/不改 `slog`；诊断使用标准
  `log/slog` 默认 logger。调用方不得打印或持久化含凭据的结构体（`ServerConfig`、`Token`）；
  `Login` 可能把 Bearer/cookie 状态写入仅属主可读的加密缓存，除非禁用。tunnel/forward/serve/
  stat/cache 没有库 API；公开 API 变更须同步更新包文档、[docs/library_zh.md](docs/library_zh.md)、
  [README_zh.md](README_zh.md) 与测试。

## 9. 开发与测试规则

- `gofmt` 干净、`go vet ./...` 与 `go test -race ./...` 通过。代码、注释与错误文本用英文；错误用
  `%w` 包装并保留哨兵；绝不泄漏凭据。不引入全局可变状态、提前抽象或未使用依赖；无必要不改
  `go.mod`/`go.sum`，不无理由改公开 API、CLI 契约与退出码。不存在 Python 时代 pre-commit 钩子；
  Go 门禁在 CI 与 `.goreleaser.yaml`。

```bash
make build                 # go build -o bin/jms ./cmd/jms
make fmt-check             # gofmt check (make fmt rewrites)
make vet
make test                  # CI=1 go test ./... (real keyring skipped; e2e inert)
make test-race             # CI=1 go test -race ./...
make e2e-fake              # JMS_E2E=1 go test ./e2e -run '^TestFake' (regression only)
make windows-compile-check # GOOS=windows GOARCH=amd64 CGO_ENABLED=0 vet/build/test compile
make snapshot              # goreleaser release --snapshot --clean --skip=publish
make check                 # fmt-check vet test-race build
```

`Makefile` 只是便捷入口，不承载发布逻辑。包级测试保持离线：不依赖网络、真实账号、真实钥匙串、
用户配置或用户认证缓存；缓存测试注入临时目录。Go 工具链不在常规位置时：加入 `PATH` 并设置
`GOTOOLCHAIN=local`。

| 测试/套件 | 门控 | CI 行为 |
|---|---|---|
| 普通单测（配置、认证、SSH/WS 测试服务器、CLI fake） | 无 | 以 `CI=1` 运行 |
| `internal/config` `TestSystemKeyringIntegration` | 桌面默认运行；CI/CD、无桌面 Linux、不支持 OS 或预检失败 → skip | **在接触钥匙串前跳过** |
| `e2e` 包 | `JMS_E2E=1`（`TestMain`） | 未设置时惰性（仅编译检查） |
| `TestFake*` fake 服务 | `JMS_E2E=1` | 不运行；只做协议回归，**不是验收** |
| 实时测试（`TestLive*`、`TestLiveConfigAddInteractiveKeyring`） | `JMS_E2E=1` + `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET`；交互钥匙串另需非 CI + OTP + 唯一服务预检 | 不运行（无凭据）；交互钥匙串仅维护者手动 |
| `internal/tunnel/{rpc,helper,runtime}`、`internal/stat`、CLI tunnel/forward/stat 测试 | Linux/macOS 无门控；真实本地 PTY/子进程/Unix socket；fake KoKo 绑定 loopback `:2222`，占用则 skip | 以 `CI=1` 运行；离线回归，不是验收 |
| `internal/jumpserver` revalidate/handoff 测试 | 无（httptest/fake HTTP） | 以 `CI=1` 运行；仅回归 |
| Windows 客户端 | `GOOS=windows GOARCH=amd64 CGO_ENABLED=0` vet/build/test 包编译是必需回归；CI `windows-latest` 跑 vet/test/build/smoke | 真实控制台、Credential Manager、ACL/命名管道、detach、forward 与完整矩阵需按 `WINDOWS_CHECKLIST.md` 与 `TRZSZ_CHECKLIST.md` 在真机执行（`FORWARD_CHECKLIST.md` 的 Windows 行均为 PASS） |

SKIP 永远不等于 PASS：缺凭据、无钥匙串或无桌面会话记为 BLOCKED/NOT RUN；真实失败记为 FAIL 并保留
脱敏错误。`e2e/` 没有 tunnel/stat live 测试；不要虚构，也不要用 fake 运行作为验收。

- **真实证据 vs 本地回归。** 验收必须来自真实授权 JumpServer/KoKo、真实本地 PTY、真实本地
  文件/rsync 与隔离的真实 OS 钥匙串；tunnel/stat 还需要 KoKo 开启两个必需特性、匹配构建的
  helper 与授权审计数据。本地 fake 服务、内存传输与注入 fake 只用于协议细节、错误注入与快速
  回归；绝不可记为 PASS。远端测试使用随机精确名称（如 `jms-p1-xfer-*`），只清理本次创建的路径；
  不扫描、不通配删除、不触碰既有数据、用户生产配置/钥匙串或已安装 CLI 配置。交互测试必须有
  超时上限、失败时杀死子进程，并在所有退出路径恢复终端。临时 tunnel helper 路径与临时资产
  PATH 安装是测试产物，不是产品路径。结果记录到对应的 `testdata/acceptance/*CHECKLIST.md`，命令/
  门控变更时同步更新 [e2e/README.md](e2e/README.md)。历史 Python 验收不是 Go 证据。
- **Tunnel/forward 数据面变更必须做真实基准回归。** 任何触及已建立数据路径或其延迟/吞吐的改动
  都触发 [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md) 第 3 节定义的强制门禁。必需正式阶段、至少
  3 轮与 reference-only 补充（不计入正式阶段）、报告内容、可复现脚本与原始产物规则均以该节为准。单测/race 或旧
  报告不足以替代；没有真实环境时停止并报告，不要合并。
- **Windows。** 交叉编译/vet/测试包编译是必需回归；CI `windows-latest` 运行测试。真实控制台/
  Credential Manager/ACL/命名管道/detach/forward/完整矩阵需按 `WINDOWS_CHECKLIST.md` 与
  `TRZSZ_CHECKLIST.md` 在真实 Windows 主机执行（`FORWARD_CHECKLIST.md` 的 Windows 行均为
  PASS）；交叉编译、CI 单测或旧 Python issue 1 都不是验收。

## 10. 发布、版本、CI 与 GoReleaser

- **版本。** `jms.Version` 默认 `"dev"`；发布构建注入
  `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<v>"`；`jms --version` 输出
  `jms version <value>`（exit 0）。`version_test.go` 使用 `JMS_EXPECT_VERSION`。发布工作流会
  去掉 tag 前导 `v`（`v1.2.3` → `1.2.3`）。
- **Tunnel 构建身份。** `internal/buildinfo` 从 Go build metadata 读取 `vcs.revision`，与
  `jms.Version` 组合；裸 `dev` 且无 revision 不能建立 tunnel。CLI、owner 与 helper 必须精确匹配
  `Version`+`Revision`；同一 commit 的不同 OS/arch 构建可配套。在发布产物中核对身份；逐版本状态
  见 [docs/releases_zh.md](docs/releases_zh.md)，不在本文重复。
- **发布机制。** 只在 `main` 上使用 annotated `vMAJOR.MINOR.PATCH` tag。
  `.github/workflows/release.yml` 由 `v*` 触发，校验合法 semver、annotated 类型与从
  `origin/main` 可达；checkout 完整历史，按 `go.mod` 安装 Go，以 `CI=1` 跑普通单测，再用
  GoReleaser **v2.20.7** `release --clean`（`GITHUB_TOKEN`、`contents: write`）创建**草稿**
  GitHub Release：四个 Linux/macOS tar.gz 归档（`jms-cli_<version>_<os>_<arch>`）、一个
  Windows amd64 zip 与 `checksums.txt`；不接 PyPI/Homebrew/Scoop/WinGet/npm。稳定 tag 的发布
  作业运行在受保护的 `release` 环境中，读取 `JMS_RELEASE_SIGNING_KEY`（轮换时另加旧密钥），
  生成并核对由 P-384 签名的 `release.manifest`，上传后公开草稿。未签名或格式错误的元数据不会
  成为最新版。预发布不带更新元数据。已发布 tag 不可移动或复用；缺陷修复发新补丁版本。
  **未经维护者明确授权，绝不 tag、push 或发布。** Python `v0.1.0`/`v0.2.0` 仅为历史标签。
- **安装脚本。** `scripts/install.sh`（Linux/macOS）与 `scripts/install.ps1`（Windows amd64，
  PowerShell 5.1+）会先验证签名清单及其中的哈希，再安装最新 GitHub Release。两个安装脚本和
  `jms update` 都用 `JMS_RELEASE_BASE` 替换官方 HTTPS 发布来源；值可以含路径，以支持静态镜像
  或 URL 前缀转发。Unix 安装脚本需要 OpenSSL，使用自己的 PEM 公钥副本；Windows 使用同一 P-384
  公钥的 CNG 表示。测试会比较这两个副本与 Go 信任列表。安装脚本本身不受该机制签名，必须从
  可信渠道取得。二者都不修改
  `PATH` 或 shell 配置；安装目录不在 `PATH` 中时打印需要添加的内容。Unix 脚本创建
  `jumpserver` 软链；Windows 脚本安装 `jms.exe`，并复制出 `jumpserver.exe`；提权时安装到
  `%ProgramFiles%\jms`，否则安装到 `%LOCALAPPDATA%\Programs\jms`。CI 在 Ubuntu 与 macOS 上
  分别以非 root（`~/.local/bin`）和 `sudo`（`/usr/local/bin`）真实运行 `install.sh`，并在
  Windows 上以 Windows PowerShell 5.1 与 PowerShell 7 针对最新已发布 Release 真实运行
  `install.ps1`；每个测试都会执行安装后的 `jms`/`jumpserver`（`--version`/`--help`）并检查别名。
  稳定 tag 发布后，`release.yml` 会重复两类安装测试（`install.sh` 在
  `ubuntu-latest`/`macos-15-intel` 上以非 root 与 root 运行，`install.ps1` 用于
  `windows-latest`）并要求安装版本与 tag 一致；pre-release tag 跳过这些任务，因为
  `/releases/latest` 只返回稳定版。安装脚本行为与 README 安装说明必须保持同步。
- **CI。** `.github/workflows/ci.yml` 在 `main` push、Pull Request 与 `workflow_dispatch` 上
  运行（`contents: read`，按 ref 取消旧运行）。`test` 矩阵：`ubuntu-latest` + `macos-15-intel`
  （Intel 避免 arm64 runner 短缺；发布仍构建两者），20 分钟超时：`gofmt`、`go mod tidy` +
  `git diff --exit-code -- go.mod go.sum`、`go vet`、`CI=1 go test -race ./...`、构建、
  `--version`/`--help` 冒烟，以及上述真实 `install.sh` 测试（非 root 与 root）。
  `windows-latest`（20 分钟，`CGO_ENABLED=0`，`CI=1`）：vet、`go test ./...`、构建
  `bin/jms.exe`、冒烟，以及上述真实 PowerShell 安装脚本测试。CI 不配置服务器凭据、真实配置或
  钥匙串访问；钥匙串测试先跳过，`e2e` 惰性。真实
  JumpServer/PTY/rsync/tunnel/forward/Windows 真机验收仍需手动，记录在
  `testdata/acceptance/`。
- **GoReleaser。** `.goreleaser.yaml` v2：`CGO_ENABLED=0`、`-trimpath`、main `./cmd/jms`、
  binary `jms`；linux/darwin/windows × amd64/arm64 并忽略 `windows/arm64`；ldflags
  `-s -w -X github.com/GCS-ZHN/jms-cli.Version={{ .Version }} -X
  github.com/GCS-ZHN/jms-cli/internal/update.BuildChannel=release`；归档 `tar.gz`（Windows 用 zip
  覆盖），名 `jms-cli_<version>_<os>_<arch>`，包含 `LICENSE` 与 `README.md`；`checksums.txt`
  SHA256；`draft: true`、`prerelease: auto`；changelog 排除 Merge/docs/test/ci/chore。本地校验：
  `goreleaser check` 与 `goreleaser release --snapshot --clean --skip=publish`（不发布）；检查
  归档内容、`jms --version` 与构建身份。不要提交 `bin/`、`dist/`、覆盖率、`config.yaml`、
  `.env` 或凭据。

## 11. 文档与语言政策

- **主文档为英文。** 面向用户的指南有 `_zh` 后缀的中文译本：[README.md](README.md)、
  [docs/usage.md](docs/usage.md)、[docs/library.md](docs/library.md)、
  [docs/tunnel.md](docs/tunnel.md)、[docs/releases.md](docs/releases.md)、[DEVELOP.md](DEVELOP.md)
  与 [CONTRIBUTING.md](CONTRIBUTING.md) 各有同目录 `*_zh.md`（示例：[README_zh.md](README_zh.md)、
  [DEVELOP_zh.md](DEVELOP_zh.md)、[CONTRIBUTING_zh.md](CONTRIBUTING_zh.md)）。
- **仅英文的内部记录：** [AGENTS.md](AGENTS.md)、`skills/jms/*`、[e2e/README.md](e2e/README.md)、
  `testdata/acceptance/` 下的验收清单、`benchmarks/tunnel-forward/` 下的基准报告/脚本，以及
  [docs/history.md](docs/history.md)。源码注释与错误文本用英文。所有 commit message、PR
  标题/正文/评论/review、GitHub Release 说明、annotated tag 说明、changelog 与公开发布公告一律
  用英文。
- **翻译须同步。** 行为、配置、CLI 契约或政策变化时，在同一改动中一起更新英文主文档及其中文
  译本；中文文件是译本，不是独立分支。
- **职责：** [README_zh.md](README_zh.md) 是简洁落地页；[docs/usage_zh.md](docs/usage_zh.md) 是
  用户指南与完整 CLI 参考；[docs/library_zh.md](docs/library_zh.md) 是 Go 库指南；
  [docs/tunnel_zh.md](docs/tunnel_zh.md) 负责 tunnel/`serve`/`forward`/`stat` 设计与协议；本文
  负责架构、实现与工程规则；[CONTRIBUTING_zh.md](CONTRIBUTING_zh.md) 负责贡献、评审与发布流程；
  [docs/history.md](docs/history.md) 保存精简工程历史；[docs/releases_zh.md](docs/releases_zh.md)
  保存发布历史与状态。
- **已移除文档：** 原 `docs/go-tunnel.md`、`docs/go-p0.md`、`docs/go-p1.md` 与
  `docs/issue-10-tunnel-rsync-backpressure.md` 已由 [docs/tunnel_zh.md](docs/tunnel_zh.md) 与
  [docs/history.md](docs/history.md) 取代。不要链接到已移除路径；触及旧引用时一并更新。

## 12. 历史指针

Python v0.2.0 已从主线移除，只保留在 `v0.1.0`/`v0.2.0` 标签中；Go **v1.0.0** 是首个 Go 正式
发布。**v1.1.0** 新增 `tunnel`/`serve`/`--via tunnel`/`stat`、Web 登录缓存与 `skills/jms`，并
移除本地 MCP server；**v1.1.1** 新增 stdin 字节 credit 背压与 `--stdin-window`；**v1.2.0**
新增 `forward`、原生交互式登录 trzsz 与 Windows amd64 客户端；**v1.2.1** 修复 tunnel 会话续期/
热替换；**v1.2.2** 修复 helper 在常见 PATH 目录的查找；**v1.2.3** 让健康 tunnel/forward 链路
成为纯数据面；**v1.3.0** 新增签名 P-384 自更新与可验证安装器、原地配置更新，以及终端传输
期间延迟 `Ctrl+]` 退出。逐版本验证、tag 提交、产物核对与未完成项见
[docs/releases_zh.md](docs/releases_zh.md)；精简的 P0/P1/issue-10 记录见
[docs/history.md](docs/history.md)；真实验收证据与 NOT RUN 项保留在
`testdata/acceptance/*CHECKLIST.md`；性能报告在
[benchmarks/tunnel-forward/](benchmarks/tunnel-forward/)。
