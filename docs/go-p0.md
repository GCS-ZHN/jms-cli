# Go 重写 P0 说明

> 阶段记录：本文写于 P0 完成时，保留为迁移历史。后续 P1/P2 已完成，Python
> v0.2.0 源码已归档到既有标签并从当前主线移除；本文中“尚未实现”的 WS、交互
> PTY、SFTP、ssh-pipe、MCP 现已实现，详见 [go-p1.md](go-p1.md) 与 README。

本次记录时 P0 已实现并通过真机验收。范围是 Linux 和 macOS，Windows 明确不在
范围内。P0 只交付最基础的闭环：
凭据存储、登录/MFA、资产与 token、KoKo SSH exec、`config` / `ls` / `exec`。
WS、交互 PTY、SFTP、ssh-pipe 和 MCP 尚未实现。

## 构建与测试

需要 Go 1.27.5（`go.mod` 当前声明的最低版本）。

```bash
go build -o bin/jms ./cmd/jms
go test ./...
go test -race ./...
```

离线回归套件使用本地假 JumpServer 和假 KoKo，无需真实凭据：

```bash
JMS_E2E=1 go test ./e2e -run '^TestFake' -v
```

真实服务器验收由 `JMS_TEST_*` 环境变量控制，完整步骤见
[e2e/README.md](../e2e/README.md)，结果见
[CHECKLIST.md](../testdata/acceptance/CHECKLIST.md)。凭据只从环境变量进入，
不得写入仓库或日志。

本地假服务只用于快速回归和协议细节检查，不作为验收证据。验收由真实
JumpServer（有 `JMS_TEST_*` 时运行，否则跳过）和真实系统钥匙串（桌面环境
运行，CI/CD 或无可用钥匙串时跳过）承担。

## 代码边界

| 路径 | 职责 |
|---|---|
| `cmd/jms/` | 进程入口，只负责退出码 |
| `internal/cli/` | 参数解析、交互提示、输出和退出码映射；不含协议知识 |
| `internal/config/` | 配置 schema、平台路径、钥匙串/AES 后端、迁移 |
| `internal/jumpserver/` | 双重登录、MFA、资产、连接 token 和 REST 重试 |
| `internal/transport/` | 终端契约；SSH 后端在 `internal/transport/ssh/` |

## 凭据模型

`config add` 和 `config migrate` 默认 `--credential-backend auto`：优先把密码
和 OTP secret 存入操作系统钥匙串，失败时回退到 `enc:v1:` AES 文件加密并给出
非敏感警告。`keyring` 表示强制使用钥匙串，失败则整次操作失败；`aes` 表示强制
文件回退。

- 使用 `github.com/zalando/go-keyring`，macOS 对应 Keychain，Linux 对应
  Secret Service。服务名固定为 `jms-cli`。
- 每个服务器有随机、持久、与别名和主机无关的 `id`。钥匙串账户为
  `<id>:password` 和 `<id>:otp`。
- 钥匙串模式不在 YAML 写任何密码/OTP 字段；AES 模式写 `enc:v1:` 密文。
  两种模式绝不双写。
- `Load` 只读元数据，不访问钥匙串或解密；只有 `Resolve` 读取凭据。因此
  `config list` 不会弹出钥匙串请求。
- 读取严格使用配置记录的后端。记录为钥匙串但当前不可读时明确报错，不自动
  降级到 AES。升级/迁移先写入新记录，原子替换 YAML 成功后才删除旧记录。
- 删除只针对当前配置记录中的随机 ID，即精确的 `<id>:password` 和
  `<id>:otp` 两个账户；代码不使用 `DeleteAll`，也不会按服务枚举或批量删除
  其他条目。更新时使用新 ID，只有新配置提交成功后才清理旧 ID。
- AES 回退沿用 Python 的 PBKDF2-HMAC-SHA256（200000 次）和 AES-256-GCM
  格式，密钥由 host 和 username 派生；它只是文件保护，不等同于系统钥匙串。

配置 v2 示例（钥匙串模式）：

```yaml
version: 2.0
default: prod
servers:
  prod:
    id: 0123456789abcdef0123456789abcdef
    host: jump.example.com
    username: alice
    credential_backend: keyring
```

Go 能读取旧 v1（明文和 `enc:v1:`）并显式迁移；新写入 v2 后，旧 Python 版
不能读取钥匙串中的凭据，所以这不是可随意回退的双向升级。`config migrate`
前如需保留旧文件，应自行备份；不要把密文或备份交给不可信位置。

### 钥匙串测试与隔离

macOS 的系统钥匙串属于真实登录用户。测试或命令若把 `HOME` 换成临时目录却仍
调用真实系统钥匙串，可能触发系统弹窗（“找不到用于储存…的钥匙串”）。因此：

- 可注入的假钥匙串只用于单测中无法用真实环境触发的错误分支（回滚、部分失败、
  降级等），不作为钥匙串验收。
- `internal/config` 的 `TestSystemKeyringIntegration` 是真实集成测试：桌面环境
  默认运行，使用唯一测试服务 `jms-cli-test-<pid>-<nanos>`、真实 HOME 和临时
  配置，覆盖 Add→Resolve→Migrate(AES)→Migrate(Keyring)→Remove 的双向迁移。
  遇到 CI/CD 标记、Linux 无会话 D-Bus、不支持的 OS 或唯一测试服务预检失败时，
  在接触钥匙串之前 `Skip`。
- `e2e` 的 `TestLiveConfigAddInteractiveKeyring` 是真实 CLI 验收：仅在非
  CI、提供实时 `JMS_TEST_*`（含 OTP）且唯一测试服务预检成功时运行。它保留
  真实 HOME，只用临时 `--config` 和唯一随机别名；清理先走
  `config remove -y`，必要时只按本次生成的 32 位十六进制服务器 ID 删除两个
  精确账户。它不属于日常离线测试，只在桌面环境按需运行。
- 所有真实钥匙串测试都不得把临时 HOME 用于实际系统钥匙串调用，也不得按服务
  枚举或批量清理；测试结束只处理自己创建并记录的精确账户。

## CLI P0 契约

```bash
jms config add <alias> [--set-default] [--credential-backend auto|keyring|aes]
jms config list
jms config remove <alias> [-y|--yes]
jms config set-default <alias>
jms config migrate [alias] [--credential-backend auto|keyring|aes]
jms ls [server] [-q|--search KEYWORD] [-n|--limit N]
jms exec [flags] <target> [command...]
```

所有命令接受隐藏的 `--config PATH`；缺省路径复现 Python platformdirs 的结果
（当前版本在 macOS 上也优先 `XDG_CONFIG_HOME`，未设置时才是
`~/Library/Application Support/jms`；Linux 为 `$XDG_CONFIG_HOME/jms` 或
`~/.config/jms`）。

- `config add` 只在交互提示中读取密码和 OTP secret，并在保存前完成真实双重
  登录验证。密码不以命令行参数或环境变量传入。
- `exec` 在目标前解析自己的选项，目标之后的全部 token（包括以 `-` 开头）都
  原样拼成远端命令。`asset@server` 取最后一个 `@`，首尾 `@` 视为资产名。
- 退出码：成功 0；运行期/配置/认证/连接错误 1；用法错误 2；远端非零退出码 N
  原样透传。P0 只实现 SSH；`-b auto` 暂时等同 SSH，`-b ws` 明确报告未实现。
- 成功时清理后的远端 stdout 写 stdout，远端 stderr 写 stderr；远端非零时
  捕获的 stdout 和 stderr 都写 stderr，不额外打印 `Error:`。日志只进 stderr。
- 远端退出码和超时清理是硬要求。**对于立即退出的非零命令，KoKo 的上游输出
  转发是尽力而为**：真机验证显示 stdout 和 stderr 都可能丢失；Python 参考
  实现用同一命令 10 次中有 3 次拿不到 stdout。给命令加约 0.3 秒延迟后再退出
  可稳定拿到输出（Python 8/8，Go 延迟用例通过）。Go 在收到输出时不会把
  stderr 混入 stdout，也不会因为上游未发送输出而改变退出码。
- 所有远端命令只执行一次，不因超时或断线重发。

## 当前验证结果

在真实授权 JumpServer 上验证通过：带 TOTP 的登录、MFA、资产列表和
关键字搜索、连接 token、交互式添加 AES 配置、SSH exec 的 stdout、退出码
42 的透传、延迟退出的输出路由、超时、未知资产和未实现后端处理。

真实 macOS Keychain 的 CLI 流程也通过：`config add --credential-backend
keyring` 验证登录并只写元数据，`config list`、`ls` 和 SSH exec 使用钥匙串，
`config remove -y` 后密码和 OTP 条目均被删除。该验收使用真实 HOME、临时
`--config` 和临时别名，未改动用户原有配置。包级真实钥匙串集成测试和带
条件门控的 CLI 真实钥匙串测试均已通过；后者由负责人用授权测试账号运行一次。
包级测试还验证了真实钥匙串上的 AES→钥匙串迁移（生成新 ID、配置只留元数据、
从真实钥匙串恢复原密码和 OTP，并在删除后清理新账户）。

尚未单独实测的项目：Linux Secret Service（本机无对应桌面会话，测试按条件
跳过）；通过 CLI 执行的 AES→钥匙串真实迁移（Store 层真实验证已覆盖，CLI 的
迁移参数与调用另有离线测试）；真实服务器上的 `-l debug` 重跑。上述项目已记录
在验收清单中，不把条件跳过当成通过。

离线回归和单元测试另覆盖了 stdin 非终端回退、权限、损坏配置、失败回滚、
迁移失败清理、AES/Python 兼容夹具和并发安全。详细记录以
[CHECKLIST.md](../testdata/acceptance/CHECKLIST.md) 为准。

## 已知限制

- 只有 P0 能力；WS、交互终端、SFTP、中继、ssh-pipe、MCP 尚未开始。
- 不支持 Windows。
- 对于立即退出的非零命令，KoKo 的上游 stdout/stderr 转发可能丢失，如上；
  退出码仍可靠。需要保留输出时可在远端命令结束前加短暂延迟，或显式在远端
  命令中重定向（例如 `2>&1`）；CLI 不会替用户改写命令。
- 配置 v2 的钥匙串模式不能由 Python 版读取；混合配置只通过 Go 管理。
- Python 版已有的 rsync 下载、WS 失步等限制未被本次 P0 改变或修复。
