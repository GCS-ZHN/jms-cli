# AGENTS.md

## 项目定位

个人开发的 `jms` CLI + Go 库 + 本地 MCP server（`jms` = JumpServer 缩写；项目名
`jms-cli`，规避 JumpServer 官方名称/商标），用于访问
[JumpServer v4](https://docs.jumpserver.org/zh/v4/) 堡垒机资产：远程执行命令、交互式
终端、SFTP 文件传输、rsync 上传桥、MCP 工具。

这是**客户端自动化工具，不是 JumpServer 服务器/管理平台/常驻 daemon**，不实现管理 API。
目标语法：`<asset>[@<server>]`，省略 `@server` 用默认服务器。

支持平台：**Linux、macOS**（发布 amd64/arm64）；**Windows 不支持**，不要承诺 Windows
行为。交互登录只支持真实 TTY。

## 当前状态

- 当前代码树是 Go 实现：P0/P1/P2 已落地（配置/认证/SSH/WS/PTY/SFTP/中继/ssh-pipe/
  公开库/MCP/发布配置与文档）。Go **v1.0.0** 是首个 Go 正式发布版本；CI/CD 已切换为
  Go 工作流，当前许可证为 MITNC-1.0。
- Python v0.2.0 源码/测试/工具已从主线移除，只保留在既有标签中作为历史；不要在普通任务里
  恢复或依赖 Python 实现。
- 迁移记录：`docs/go-p0.md`、`docs/go-p1.md`；验收记录：`testdata/acceptance/CHECKLIST.md`、
  `P1_CHECKLIST.md`、`P2_CHECKLIST.md`；验收 harness 用法：`e2e/README.md`。
- 架构与实现细节详见 **DEVELOP.md**（中文）；贡献、评审、发布与维护流程详见
  **CONTRIBUTING.md**（中文）；对外 README 为英文。

## 技术栈与命令

- Go **1.27.5+**（`go.mod`）；模块 `github.com/GCS-ZHN/jms-cli`；根包 `jms` 是公开库门面。
- 依赖：Cobra、x/crypto/ssh、x/term、gorilla/websocket、pkg/sftp、pquerna/otp、
  zalando/go-keyring、go.yaml.in/yaml/v3、官方 MCP Go SDK、x/sys。
- 若环境把 Go 工具链放在非常规位置（如 `/tmp/.../go/bin`），先
  `export PATH=<toolchain>/go/bin:$PATH GOTOOLCHAIN=local`。
- 测试离线；lint 即 `gofmt` + `go vet`；竞态用 `go test -race`。

```bash
go build -o bin/jms ./cmd/jms
CI=1 go test ./...          # 普通单测；跳过真实钥匙串；e2e 惰性
CI=1 go test -race ./...
go vet ./...
gofmt -l .                  # 或 make fmt-check
JMS_E2E=1 go test ./e2e -run '^TestFake' -v   # 本地假服务回归，不是验收证据
# Makefile 便捷入口：make build|fmt|fmt-check|vet|test|test-race|e2e-fake|snapshot|check
```

## 架构速查

- `cmd/jms/`：入口，只做 `cli.Run` → `os.Exit`。
- 根包 `jms`（`jms.go`/`config.go`/`auth.go`/`terminal.go`/`transfer.go`/`errors.go`）：
  公开门面；不读 stdin、不提示、不打印、不装信号、不改 slog。导出签名不得暴露 internal 类型。
- `internal/cli/`：Cobra 命令、flag、隐藏 `--config`、交互提示、输出、退出码；不含协议知识。
- `internal/config/`：路径、YAML v1/v2、AES、钥匙串、迁移、原子写 `0600`。
- `internal/jumpserver/`：双重登录、MFA、资产、连接 token、HTTP 重试、脱敏。
- `internal/transport/`：`Terminal`/`InteractiveTerminal` 契约、后端注册表、`auto` 序列；
  `ssh/` 与 `ws/` 在 `init` 自注册（CLI 与根包需空白 import）；`internal/console/` 共享
  raw mode/Ctrl+]/SIGWINCH/终端恢复。
- `internal/transfer/`：并行分块 SFTP 引擎、md5 校验/坏块重试、split-files 合并、chroot、
  远程中继；`internal/bridge/`：ssh-pipe 单通道 stdio 桥。
- `internal/mcp/`：7 个无状态工具，每次调用重新加载配置/登录/解析资产；stdout 只走 MCP 协议，
  日志走 stderr；
- `e2e/`：黑盒测试真实 CLI 进程，`JMS_E2E=1` 门控；`testdata/acceptance/`：夹具与验收记录。

## CLI 契约要点

- 命令：`config add|list|remove|set-default|migrate`、`ls`、`exec`、`login`、`sftp`、
  `ssh-pipe`、`mcp`；全局 `-l/--log-level`、`-v/--version`、隐藏 `--config PATH`。
- 退出码：0 成功；1 运行/配置/认证/连接错误；2 用法错误；`exec` 与 `ssh-pipe` 透传远端
  退出码 N。`login` 正常结束/shell 关闭/Ctrl+] 为 0，非 TTY 为 1。
- 后端：`-b auto|ssh|ws`（`websocket` 是 `ws` 别名），`auto` 只在连接建立阶段 SSH→WS
  回退；命令发出后绝不重试/切换/重发。WS 输出是合并流（无独立 stderr），会清理 ANSI/换行。
- `exec` flag 只在目标前解析；目标后的全部 token（包括 `-` 开头和 `--`）原样作为远端命令。
- `sftp` 默认 `-j 4`、`--policy full`、`--split-policy seek`、`--chroot ./`、md5 校验开启；
  方向自动识别（上传/下载/远程中继）；状态写 stderr，成功一行摘要写 stdout。
- `ssh-pipe`：jms 选项只在第一个位置参数前解析；`-l` 是资产 flag（全局日志级别放在
  `ssh-pipe` 之前或用 `--log-level`）；stdout 只承载 rsync 协议字节；不注入 MFA 提示回调。
- `mcp`：无位置参数；`JMS_CONFIG` 只被 `mcp` 读取，优先级 `--config` > `JMS_CONFIG` > 平台默认；
  `--help` 不启动 server；正常 EOF/取消退出 0。
- `--version` 输出 `jms version <value>`，值来自根包 `jms.Version`（默认 `dev`）。

## JumpServer 协议要点（Go 实现）

1. **双重认证**：`POST /api/v1/authentication/auth/` 取 Bearer；`GET`+`POST /core/auth/login/`
   取 `jms_sessionid` cookie（缺 cookie 即失败）。
2. **MFA**：同时检查 `code == "mfa_required"` 与 `error == "mfa_required"`；有 OTP secret 自动
   TOTP，否则注入 `MFAProvider`；challenge 走 `/api/v1/authentication/mfa/challenge/`；无
   secret 且无 provider 返回 `ErrMFARequired`，库/MCP 绝不读 stdin。
3. **连接 token**：KoKo SSH 端口 2222，`JMS-{token.ID}` / `token.Value`；SSH 终端/SFTP 用
   `protocol="ssh"` + `connect_method="web_cli"`，SFTP 用 `web_sftp`；token 一次性且每次新建。
4. **WS 终端**：`/koko/ws/terminal/`（不是 `/koko/ws/token/`），带 session cookie；输出为二进制
   帧、输入文本帧；marker 协议提取输出与远端退出码；应用层 JSON PING 保活（不用 WS opcode
   0x9）；失步/超时/取消后关闭终端；合并 stdout/stderr。
5. **SSH keepalive 30s**；**HTTP 重试**覆盖连接失败/超时与 502/503/504（total=3、backoff
   0.5s），401→`ErrAuth`，其他非 2xx→`*APIError`。
6. **快速退出竞态**：立即非零退出的远端命令可能丢失 stdout/stderr（KoKo 上游转发尽力而为），
   退出码可靠；不要把它伪装成实现 bug，也不要靠 fake 结果宣称已解决。

## 凭据与安全红线

- 只存 `config.yaml`；路径：`$XDG_CONFIG_HOME/jms/config.yaml`（设置时，macOS 也优先），
  否则 macOS `~/Library/Application Support/jms/config.yaml`、Linux
  `~/.config/jms/config.yaml`。不自动发现 `./config.yaml`，不支持 `.env`；`--config PATH`
  显式指定；写入原子且 `0600`。
- schema v2（`version: 2.0`）：每服务器随机持久 `id`、`host`、`username`、
  `credential_backend: keyring|aes`；keyring 模式 YAML 不写密钥；AES 模式写 `enc:v1:` 密文。
  v1 可读，`config migrate` 显式升级。**v2 keyring 配置 Python v0.2.0 读不了**，迁移不可随意回退。
- 默认 `--credential-backend auto`：钥匙串优先，失败回退 AES 并给非敏感 warning；`keyring`
  强制失败；`aes` 强制文件加密。读取按记录的 backend，不自动降级。`Load`/`config list`/
  `jms_config_list` 只读元数据，不碰钥匙串。
- 钥匙串：服务 `jms-cli`，账户 `<id>:password`、`<id>:otp`，`id` 随机且与 alias/host 无关。
  更新时先写新 ID，原子提交 YAML 后再删旧 ID；清理失败只 warning。
- **删除只精确按当前记录的 ID 删这两个账户**；禁止 `DeleteAll`、按服务枚举、按 alias/host
  匹配、批量删除。没有批量删除命令；`config remove` 一次一个 alias，默认确认（`-y` 跳过）。
- AES 是 PBKDF2(host|username)+AES-256-GCM 的文件保护，只是随意泄露防护，不等同钥匙串。
- **真实钥匙串红线**：绝不在临时 `HOME` 下调用真实系统钥匙串（macOS 会弹钥匙串对话框）；
  真实测试保留真实 HOME、用临时 `--config` + 唯一测试服务/alias，只清理自己记录过的精确账户；
  CI/无桌面会话时 Skip 且在接触钥匙串前跳过；fake keyring 只测错误分支，不作验收。
- 凭据只通过 `JMS_TEST_*` 环境变量或临时配置进入测试；**绝不写入仓库、提交、argv、日志、
  输出或 shell 历史**；错误和工具结果必须脱敏。测试用非真实占位凭据。

## 测试与验收规则

- 真实证据优先：验收必须用真实授权的 JumpServer/KoKo、真实本地 PTY、真实本地文件/rsync、
  桌面真实钥匙串（隔离）。“本地假服务/内存传输/注入 fake”只用于协议回归，**不得作为验收
  证据**；不得伪造通过。
- **SKIP 不是 PASS**：缺凭据/无钥匙串/无桌面会话导致的跳过记为 BLOCKED/NOT RUN；真实失败记
  FAIL 并保留脱敏错误；不要用 fake 结果替代。
- 条件门控：`e2e` 整包由 `JMS_E2E=1` 启用（否则惰性）；真实测试需 `JMS_E2E=1` +
  `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET`；`TestSystemKeyringIntegration` 在桌面默认运行，
  CI/CD、Linux 无 D-Bus 或预检失败时跳过；`TestLiveConfigAddInteractiveKeyring` 需非 CI +
  实时凭据，只由负责人在真实 HOME 桌面按需运行；`TestLiveMCP` 需同上实时环境。
- CI 不配置服务器凭据，`CI=1` 让钥匙串测试跳过；e2e 惰性。普通单测不得依赖网络/真实账号/
  真实钥匙串/用户配置。
- 传输/交互测试：只清理本次生成的精确唯一远端路径；PTY/子进程必须有超时上限并能在失败时
  被杀死；失败/取消路径必须恢复本地终端；不得触碰既有数据或用户生产配置。
- 记录到对应的 `testdata/acceptance/*CHECKLIST.md`，并同步 `e2e/README.md`（如命令/门控有变）。

## 代码风格

- `gofmt` 必须干净；`go vet ./...`；`go test -race ./...`。代码/注释/文档注释用英文，README
  英文，DEVELOP/AGENTS/CONTRIBUTING 中文。
- 公开符号必须有文档注释；错误用 `%w` 包装并保留哨兵；不泄露凭据；context-first。
- 不引入全局可变状态；不提前抽象；不新增无必要依赖；不修改 `go.mod`/`go.sum`，除非任务明确
  需要且已协调。不无理由改动公开 API / MCP 工具契约 / CLI 退出码。

## Git 与发布

- 一个 feature/修复一个 commit，信息带模块名（如 `cli: add ...`、`transfer: ...`、
  `docs: ...`）；不批量混改。不要改写历史、不要动 `.git` 元数据。
- 未经明确授权**不要 tag、push、release**。发布由负责人打 annotated `vX.Y.Z` tag；
  `.github/workflows/release.yml` 仅接受合法 semver、annotated 且在 `main` 上可达的 tag，
  跑单测后执行 GoReleaser `release --clean`（`GITHUB_TOKEN`、`contents: write`），只发
  GitHub Releases，不接 PyPI/Homebrew 等。CI 见 `.github/workflows/ci.yml`（Ubuntu+macOS
  矩阵：格式、模块文件、vet、race 测试、构建与冒烟）；不配置真实凭据。
- 版本通过 `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<v>"` 注入，`jms --version` 与
  MCP serverInfo 共用；源码构建默认 `dev`。GoReleaser 配置见 `.goreleaser.yaml`；本地验证用
  `goreleaser check` 与 `goreleaser release --snapshot --clean --skip=publish`（不发布）。
- 许可证为位于根目录的 MITNC-1.0（`LicenseRef-MITNC-1.0`）；源码分发和发布归档必须保留
  `LICENSE`，不得删除或改写许可条件。
- Python 时代的 `scripts/pre-commit`、`scripts/pre-push`、`.flake8`、`skills/` 和
  `.opencode/opencode.jsonc` 已随主线切换移除；Go 发布不依赖它们。
- 不要提交 `bin/`、`dist/`、覆盖率产物、`config.yaml`、`.env` 或任何真实凭据。
