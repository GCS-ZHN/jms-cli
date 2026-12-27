# DEVELOP.md — jms-cli 开发文档（Go）

> 内部开发文档（中文），面向开发者和 coding agent；对外上线文档是英文 [README.md](README.md)。
> 贡献、评审、发布与维护流程见 [CONTRIBUTING.md](CONTRIBUTING.md)。
> P0/P1 迁移记录见 [docs/go-p0.md](docs/go-p0.md)、[docs/go-p1.md](docs/go-p1.md)；
> 验收证据与命令见 [e2e/README.md](e2e/README.md) 及
> [testdata/acceptance/](testdata/acceptance/) 下的 `CHECKLIST.md`、`P1_CHECKLIST.md`、`P2_CHECKLIST.md`。

## 1. 定位与范围

- `jms` 是个人开发的 JumpServer v4 客户端工具：CLI + Go 库 + 本地 MCP stdio server。
  它不是 JumpServer 服务端、管理平台或常驻 daemon，也不实现资产管理/用户/权限等管理 API。
- 目标语法：`<asset>[@<server>]`，最后一个 `@` 分隔资产与服务器别名；省略时用默认服务器。
- 支持平台：**Linux 与 macOS**（发布 amd64/arm64）。**Windows 明确不在范围内**，
  不承诺构建/行为；交互登录只支持有真实 TTY 的 Linux/macOS 终端，非 TTY 必须干净报错。
- Go 版本：`go.mod` 声明 **Go 1.27.5**；模块路径 `github.com/GCS-ZHN/jms-cli`。
- 当前代码树是 Go 实现：P0（配置/认证/SSH exec）、P1（WS/交互终端/SFTP/ssh-pipe）、
  P2（Go 公开库/MCP/发布与文档）已完成并在授权环境验收。Python v0.2.0 已从主线移除，
  只保留在既有标签中作为历史。Go **v1.0.0** 为当前首个 Go 正式发布版本；CI/CD 已切换为
  Go 工作流，许可证为位于根目录的 MITNC-1.0。

## 2. 分层架构

```mermaid
graph TD
    CMD["cmd/jms/ — 进程入口，只映射退出码"]
    CLI["internal/cli/ — Cobra 命令、flag、交互提示、输出、退出码"]
    MCP["internal/mcp/ — MCP 7 个无状态工具"]
    ROOT["根包 jms（jms.go/config.go/auth.go/terminal.go/transfer.go/errors.go）— 公开库门面"]
    CFG["internal/config/ — schema、路径、钥匙串/AES、迁移"]
    JS["internal/jumpserver/ — 双重登录、MFA、资产、连接 token、REST 重试"]
    TR["internal/transport/ — 终端契约与后端注册表"]
    SSH["internal/transport/ssh/ — KoKo SSH"]
    WS["internal/transport/ws/ — KoKo WebSocket"]
    CON["internal/console/ — 本地 PTY raw mode、Ctrl+]、SIGWINCH、恢复"]
    XFER["internal/transfer/ — 并行/分块 SFTP 引擎与中继"]
    BR["internal/bridge/ — ssh-pipe stdio 桥"]

    CMD --> CLI
    CLI --> ROOT & CFG & JS & TR & XFER & BR & MCP & SSH
    MCP --> CFG & JS & TR & XFER
    ROOT --> CFG & JS & TR & XFER
    SSH & WS --> TR & JS & CON
    XFER --> SSH & JS
    JS --> CFG
```

> 图中 `SSH & WS --> TR & JS & CON` 表示 ssh/ws 包依赖 transport 契约、jumpserver 与
> console；`CLI --> SSH` 是 `ssh-pipe` 直接调用 `ssh.Dial` 的依赖。`internal/cli`、根包与
> `internal/mcp` 还通过
> 空白 import 同时链接 `internal/transport/ssh` 与 `internal/transport/ws` 以触发后端
> 自注册，图中省略这些注册边。

### 依赖规则

1. **只有根包 `jms` 是公开 API**。外部用户只 import `github.com/GCS-ZHN/jms-cli`；
   `internal/...` 不是契约。`internal/` 不得 import 根包（避免循环）；根包只做门面
   转发，不复制协议逻辑。
2. **适配器不承载协议知识**：`internal/cli` 只做参数解析、提示、输出和退出码映射，
   不直接拼 JumpServer HTTP 请求；`internal/mcp` 只做工具参数转换和文本结果。
   协议细节在 `internal/jumpserver`（登录/资产/token），传输细节在 `internal/transport`。
3. **库层零 CLI 副作用**：公开库调用不读 stdin、不提示、不向 stdout/stderr 打印结果
   或进度、不安装信号处理器、不改 `slog` 配置。交互一律注入回调
   （`LoginOptions.MFA`、`TransferOptions.Progress/Status`），诊断交给标准
   `log/slog` 默认 logger（stderr/调用方 handler）。CLI 与 MCP 是两个独立适配器。
4. **`os.Exit` 只出现在 `cmd/jms/main.go`**；`cli.Run` 返回退出码，便于测试。
   库与 MCP 不允许 `log.Fatal`。
5. **最小依赖**：能用标准库就不加依赖；新增第三方依赖必须说明必要性并在 `go.mod`/`go.sum`
   中可控。

### 模块职责

| 路径 | 职责 |
|---|---|
| `cmd/jms/` | 进程入口，调用 `cli.Run` 并把退出码交给 `os.Exit` |
| 根包 `*.go` | 公开 Go 库门面：配置 `Store`、`Login`/`Session`、`OpenTerminal`、`RunDirect`/`RunRelay`、错误哨兵、`Version` |
| `internal/cli/` | Cobra 命令树、flag 解析、隐藏 `--config`、终端提示、表格/摘要输出、退出码映射；`Deps` 注入便于离线测试 |
| `internal/config/` | 平台路径、YAML v1/v2、`0600` 原子写、AES-256-GCM、系统钥匙串、v1→v2 与凭据迁移 |
| `internal/jumpserver/` | REST 重试、双重登录、MFA/TOTP、资产搜索/解析、账号与协议选择、连接 token、错误脱敏 |
| `internal/transport/` | `Terminal`/`InteractiveTerminal` 契约、`RegisterBackend`/`OpenBackend`/能力元数据；`auto` 序列 |
| `internal/transport/ssh/` | KoKo SSH：exec、交互 PTY、keepalive、`Dial` 原始连接（供 SFTP/桥复用） |
| `internal/transport/ws/` | KoKo WebSocket：握手、二进制输出帧、marker 执行、合并输出、应用层 PING、交互 |
| `internal/console/` | 共享本地控制台：raw mode、Ctrl+]、SIGWINCH、尺寸同步、输出转发、终端恢复 |
| `internal/transfer/` | SFTP 直接传输与远程中继引擎：规划、并行 worker、分块、md5 校验/坏块重试、split-files 合并、chroot、取消收尾 |
| `internal/bridge/` | ssh-pipe 的单通道双向 stdio 中继，字节透明，保留远端退出码 |
| `internal/mcp/` | 官方 MCP Go SDK 的 7 工具 server；`Options`/`Deps` 可注入；协议消息只走 stdout |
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

### 协议要点（最易踩坑）

1. **双重认证缺一不可**：`POST /api/v1/authentication/auth/` 取 Bearer token；
   `GET`+`POST /core/auth/login/`（CSRF）取 `jms_sessionid` cookie；缺 cookie 即失败。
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
7. **KoKo 快速退出竞态**：远端命令立即以非零状态退出时，KoKo 的上游 stdout/stderr 转发
   是尽力而为，可能全部丢失；退出码可靠。需要输出时让远端在退出前短暂延迟（约 0.3s）
   或重定向；CLI 不替用户改写命令。

## 3. 凭据、配置与安全模型

- 配置文件只有一个 `config.yaml`：`$XDG_CONFIG_HOME/jms/config.yaml`（设置时，macOS 也
  优先）否则 macOS `~/Library/Application Support/jms/config.yaml`、Linux
  `~/.config/jms/config.yaml`。**不自动发现 `./config.yaml`，不支持 `.env`**；所有命令接受
  隐藏的 `--config PATH`。写入必须原子替换且从创建起 `0600`。`JMS_CONFIG` 只被 `jms mcp`
  读取（优先级：非空 `--config` > 非空 `JMS_CONFIG` > 平台默认）。
- schema：v1（无 `id`、明文或 `enc:v1:`）可读；写入为 v2：
  `version: 2.0`、`default`、`servers.<alias>` 含随机持久 `id`、`host`、`username`、
  `credential_backend: keyring|aes`；keyring 模式 YAML 不含密钥字段，AES 模式写
  `password`/可选 `otp_secret` 的 `enc:v1:` 密文。两种模式绝不双写。
- 后端语义：`auto` 只是写入偏好（优先钥匙串，失败回退 AES 并返回非敏感 warning）；
  `keyring` 强制、失败整次操作失败；`aes` 强制文件加密。读取严格按记录的 backend，
  **不自动降级**；钥匙串条目缺失/不可读必须明确报错。
- `Load` 只读元数据，不访问钥匙串/不解密；只有 `Resolve` 读取凭据。因此
  `config list`、MCP `jms_config_list` 不弹钥匙串请求。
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
- 凭据只从 `JMS_TEST_*` 环境变量或临时配置进入测试进程；不写入 argv、日志、仓库、
  提交记录或 shell 输出。错误消息与工具结果必须经过脱敏。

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
- MCP 的传输工具传 `transfer.Options{}`：库默认（4 workers、FULL/SEEK、md5 开启、
  不启用递归、无 chroot 转换），与 CLI `sftp` 的 `--chroot ./` 默认不同；递归目录和自定义
  策略走 CLI。
- `ssh-pipe`（`internal/bridge.Relay`）：在一条 SSH exec 通道上双向复制 stdin/stdout/stderr，
  保留字节透明与远端退出码；stdin EOF 只发送 channel EOF；不重写 rsync 命令、不引入 PTY；
  stdout 只承载 rsync 协议字节，诊断与远端 stderr 走 stderr；不注入 MFA stdin 回调
  （OTP secret 已配置时仍自动计算），以免污染协议流。jms 选项只在第一个位置参数前解析，
  之后全部原样交给远端命令。
- **已知缺陷**：rsync 下载方向 >约 4KB 会挂起（KoKo 通道半关闭问题）；验收只覆盖上传。
  修复需单独研究并真机验证，不能以本地测试替代；下载请用 `jms sftp`。

## 5. MCP（无状态工具）

- 包 `internal/mcp` 暴露恰好 7 个工具：`jms_config_list`、`jms_ls`、`jms_resolve_asset`、
  `jms_exec`、`jms_sftp_upload`、`jms_sftp_download`、`jms_sftp_relay`。不增加
  tools/resources/prompts；名称、必填/可选参数、成功文本与 `ERROR: ...` 文本对齐既有契约。
- **无状态**：每次调用重新打开配置、认证新会话、解析目标资产；不共享 session/token/config，
  没有全局状态；不读 stdin、不弹 MFA 提示（未配置 OTP secret 且服务器要求 MFA 时返回
  `ERROR:` 文本）。`jms_exec` 使用 `auto` 后端与整体超时（默认 30s，非正数报错）；
  非零远端退出仍返回已捕获输出，不当作工具错误。
- stdio 卫生：stdout 只写 MCP 协议消息；SDK/包日志走 stderr 的 slog；工具失败以文本结果
  返回而不是协议崩溃。`jms mcp` 的版本来自根包 `jms.Version`；正常 EOF/取消退出 0。
- 测试：`internal/mcp` 用官方 SDK 的内存传输 + 注入依赖覆盖协议、schema、文本、脱敏、
  无状态与并发、stdout 卫生；真实 stdio 进程验收在 `e2e/live_mcp_test.go`（`TestLiveMCP`，
  由 `JMS_E2E=1` + `JMS_TEST_*` 门控），记录在 `testdata/acceptance/P2_CHECKLIST.md`。
  2026-12-27 负责人真实运行通过 P2-M1..P2-M9（7 个工具、同资产中继、配置不变与清理）。
  本地/内存测试仍是回归，不冒充真机验收。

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
- 代码与注释用英文；`DEVELOP.md`/`AGENTS.md` 用中文，README 用英文。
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
| 普通单测（配置、认证、SSH/WS 测试服务器、CLI/MCP fake） | 无 | 运行（`CI=1`） |
| `internal/config` `TestSystemKeyringIntegration` | 桌面默认运行；CI/CD、Linux 无会话 D-Bus、非支持 OS 或唯一服务预检失败时 Skip | **Skip**，且在接触钥匙串前跳过 |
| `e2e` 整个包 | `JMS_E2E=1`（`TestMain`） | 未设置时惰性退出（仅编译检查），不构建 CLI、不联网 |
| `TestFake*` 本地假服务 | `JMS_E2E=1` | 不运行；只做协议回归，**不是验收证据** |
| P0/P1/P2 实时测试（`TestLive*`） | `JMS_E2E=1` + `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET` | 不运行（无凭据，自动 Skip） |
| `TestLiveConfigAddInteractiveKeyring` | 非 CI/CD + `JMS_E2E=1` + `JMS_TEST_*`（含 OTP）+ 唯一测试服务预检 | 不运行；只由负责人在真实 HOME 桌面按需运行 |
| `TestLiveMCP` | `JMS_E2E=1` + `JMS_TEST_*`（含 OTP 与可用的 POSIX 资产） | 不运行 |

CI（GitHub Actions）不配置任何服务器凭据，`CI=1` 让真实钥匙串测试跳过；e2e 因缺少
`JMS_E2E` 而惰性。**Skip 永远不等于通过**；环境不具备的项目在清单里标记 BLOCKED/NOT RUN。

### 真实证据 vs 本地回归

- **验收证据必须来自真实资源**：真实授权的 JumpServer（含 KoKo SSH/WS/SFTP）、真实本地
  PTY、真实本地文件/rsync、桌面真实 OS 钥匙串（隔离服务/alias/临时配置）。本地假
  JumpServer/KoKo、内存传输、注入 fake 只用于协议细节、错误注入和快速回归，**不得写入
  验收结果表或冒充通过**。
- 真实测试失败必须记录脱敏后的原始错误并标记 FAIL/BLOCKED，不得用 fake 结果替代；
  网络/TLS/凭据问题导致失败就是失败，不是 skip。
- 远端测试只使用随机生成的精确名称（如 `jms-p1-xfer-*`），`t.Cleanup` 只删除本次生成的
  精确路径；不触碰既有数据、不扫描、不使用通配符；不得读写用户真实配置/钥匙串/安装的
  CLI 配置。
- 交互测试必须有超时上限并在失败时杀死子进程；PTY 退出/取消路径必须恢复终端。
- 记录位置：`testdata/acceptance/CHECKLIST.md`（P0）、`P1_CHECKLIST.md`（P1）、
  `P2_CHECKLIST.md`（P2 MCP + 发布/版本记录）；迁移过程说明见 `docs/go-p0.md`、
  `docs/go-p1.md`。历史 Python 验收记录随 Python 源文件在主线切换时处理，不作为 Go
  行为的证据。

## 8. 发布、版本与 CI

- 版本变量：根包 `jms.Version`，源码构建默认 `"dev"`；发布时用
  `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<version>"` 注入。`jms --version` 输出
  `jms version <value>`（exit 0）；MCP serverInfo 使用同一值。`version_test.go` 可用
  `JMS_EXPECT_VERSION=<v>` 验证注入。
- `.goreleaser.yaml`（v2）：`CGO_ENABLED=0`，`main: ./cmd/jms`，`binary: jms`；只构建
  `linux`/`darwin` × `amd64`/`arm64`；ldflags `-s -w -X github.com/GCS-ZHN/jms-cli.Version={{ .Version }}`；
  tar.gz 归档名 `jms-cli_<version>_<os>_<arch>`（含 `LICENSE`、`README.md`）；`checksums.txt`
  为 SHA256；仅 GitHub Releases，**不接** Homebrew/Scoop/WinGet/PyPI/npm。`dist/`、`bin/`
  已忽略。
- CI：`.github/workflows/ci.yml`（名称 `CI`）在 `main` push、Pull Request 和
  `workflow_dispatch` 上运行，矩阵为 `ubuntu-latest` + `macos-15-intel`（Intel macOS
  避免 GitHub 托管 arm64 队列容量抖动；发布仍构建 amd64/arm64），每任务超时 20 分钟；
  同一 ref 的旧运行自动取消。检查 `gofmt`、`go mod tidy` 后 `go.mod`/`go.sum` 无差异、
  `go vet ./...`、`go test -race ./...`（`CI=1`）、`go build -o bin/jms ./cmd/jms`，以及
  `--version`/`--help`/`mcp --help` 冒烟。不配置真实凭据、用户配置或真实钥匙串。
- 发布：`.github/workflows/release.yml` 在 `v*` tag 上运行：checkout `fetch-depth: 0`；
  校验 tag 为合法 `vMAJOR.MINOR.PATCH[-prerelease]`、annotated 且提交在 `main` 上可达；
  setup-go 按 `go.mod`；`go test ./...`（`CI=1`，普通单测；e2e 惰性）；固定版本
  GoReleaser v2.20.7 执行 `release --clean`，`GITHUB_TOKEN` + `permissions: contents: write`，
  同一 tag 发布不取消旧运行。旧 Python `ci.yml`/`publish.yml` 已移除，`v*` tag 不会再触发
  PyPI 发布；不引用任何真实密钥。
- 发布前离线校验：
  `goreleaser check`；`goreleaser release --snapshot --clean --skip=publish`（不发布）；
  检查 `dist/` 归档名与 `dist/.../jms --version` 是否显示注入版本。
- 版本与标签流程以 [CONTRIBUTING.md](CONTRIBUTING.md) 为准：semver、annotated
  `vX.Y.Z`、只能从 `main` 发布；已发布 tag 不可移动或复用。**不要在任务分支上自行
  tag/push/release**，必须获得明确授权。旧 Python `scripts/pre-commit`、`scripts/pre-push`
  与 `uv build` 校验已随主线切换移除；Go 发布只依赖 `ci.yml`、`release.yml` 与
  `.goreleaser.yaml`。

## 9. 主线切换与首发记录

- 已移除 Python 实现与工具：`src/`、`tests/`、`pyproject.toml`、`uv.lock`、`.flake8`、
  `.python-version`、`skills/`、Python 时代 `scripts/`、`uv` 专用本地环境与旧 MCP 配置；
  旧 Python CI/PyPI 工作流已删除。历史版本保留在已有的 `v0.1.0`、`v0.2.0` 标签中。
- `docs/go-p0.md`、`docs/go-p1.md` 保留为阶段记录，其中“下一步”均指当时状态；最终状态以
  本文件、README 和 P2 验收记录为准。
- Go 主线以 **v1.0.0** 作为首个正式发布版本，GitHub Release 由 `release.yml` 从 `main`
  上的 annotated tag 构建；许可证随源码与归档保留为 MITNC-1.0。发布与真机验收结果记录在
  `testdata/acceptance/P2_CHECKLIST.md` 和 GitHub Releases。
