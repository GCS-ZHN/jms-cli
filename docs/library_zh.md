# Go 库指南

[English](library.md) | **简体中文**

根模块路径即公开包：`github.com/GCS-ZHN/jms-cli`（包名 `jms`）。它是内部实现之上的
自包含门面，调用方只引入该根包，绝不引入 `internal/...`。CLI 用法见
[usage_zh.md](usage_zh.md)；架构、模块边界与测试规则见
[../DEVELOP_zh.md](../DEVELOP_zh.md)。

## 约定

- 库调用绝不读取 stdin、提示输入、打印结果或进度、安装信号处理器或配置日志。MFA 以及
  传输进度/状态通过注入回调提供，结果由调用方自行呈现。
- 所有网络与传输调用均为 context-first。公开入口（`Login`、`OpenTerminal`、`RunDirect`、
  `RunRelay`）把 nil context 视为 `context.Background()`；调用 `Session` 与 `Terminal`
  方法时应传入非 nil 的 context。Store 操作对应同步的文件/钥匙串调用，不接受 context。
- 共享引擎与后端通过标准 `log/slog` 默认 logger 输出诊断（常规重试为 debug，异常情况为
  warning/error），绝不写到 stdout；门面从不修改 slog 配置，应用可安装自己的 handler 来
  捕获或静默它们。
- tunnel 管理、`--via tunnel`、`forward` 与 `stat` 仅属于 CLI：没有对应的公开 Go 库 API，
  根包的导出表面不变。
- 引入该包会向 `OpenTerminal` 使用的进程级后端注册表注册内置 `ssh` 与 `ws` 终端后端。
- 安全：`ServerConfig`、`ServerUpdate` 与 `Token` 以明文字符串承载密码、OTP secret、会话
  cookie 与一次性连接 token 值。调用方不得打印或持久化这些结构体。`Login` 可能把 Bearer 与
  会话 cookie 值写入仅当前用户可访问的加密认证缓存；可用 `LoginOptions.DisableAuthCache`
  或 `AuthCacheDir` 控制。实现返回的错误消息已脱敏。

## 示例：登录、解析资产、终端与 exec

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/GCS-ZHN/jms-cli"
)

func main() {
	ctx := context.Background()

	store, err := jms.OpenStore("") // "" selects the platform config path
	if err != nil {
		log.Fatal(err)
	}
	server, err := store.Resolve("prod") // Load() is metadata-only; Resolve reads credentials
	if err != nil {
		log.Fatal(err)
	}
	session, err := jms.Login(ctx, server, jms.LoginOptions{
		// Set MFA when the server demands MFA and no OTPSecret is configured:
		// MFA: func(ctx context.Context) (string, error) { return askUser(ctx) },
		// Set DisableAuthCache to skip persistent Web-authentication reuse, or
		// AuthCacheDir to use a specific cache directory.
	})
	if err != nil {
		log.Fatal(err)
	}
	asset, err := session.ResolveAsset(ctx, "web-01", "", "")
	if err != nil {
		log.Fatal(err)
	}
	term, err := jms.OpenTerminal(ctx, "auto", session, asset)
	if err != nil {
		log.Fatal(err)
	}
	defer term.Close()

	result, err := term.Execute(ctx, "uname -a", jms.ExecOptions{Timeout: 30 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(result.Stdout))
	if result.ExitCode != 0 {
		log.Fatalf("remote exit status %d: %s", result.ExitCode, result.Stderr)
	}
}
```

`OpenTerminal` 接受 `auto`、`ssh` 或 `ws`（`websocket` 是 `ws` 的别名）。`auto` 优先尝试
SSH，仅在连接建立阶段回退到 WebSocket；命令一旦发出，后端绝不重试或重放。
`Terminal.Execute` 在结果中以 nil error 返回非零 `ExitCode`；发生传输/取消错误时，已捕获
的输出也会随错误一并返回。同时实现 `InteractiveTerminal` 的 `Terminal` 值可中继本地交互
shell。务必 `Close` 终端。

## 示例：传输

传输使用与 CLI 相同的解析结果与选项：

```go
parsed, err := jms.ParseTransferSpec("./report.pdf", "web-01@prod:/tmp/report.pdf")
if err != nil {
	log.Fatal(err)
}
if parsed.Direct != nil {
	summary, err := jms.RunDirect(ctx, session, asset, *parsed.Direct, jms.TransferOptions{
		Workers: 4,
		Status:  func(line string) { log.Println(line) },
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d file(s), %d bytes\n", summary.Direction, summary.Files, summary.TotalBytes)
}
// Remote-to-remote: parsed.Relay + jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, *parsed.Relay, opts).
// Each endpoint is resolved and authenticated separately (Login + ResolveAsset).
```

`TransferOptions` 的零值选择引擎默认值：4 个 worker、`ChunkPolicyFull`、`ChunkSplitSeek`、
256 MiB 分块阈值、16 MiB 最小块、MD5 校验与 3 轮重试、不做 chroot 路径转换，以及生产
SSH/SFTP 连接器。`RunDirect` 为远端端点恰好创建一个连接 token 与一条 SSH 连接；`RunRelay`
为每个端点各创建一个，即使两端是同一服务器或同一资产。取消与超时会关闭连接、等待 worker
退出，并返回匹配 context 错误的 error。

## API 一览

- **配置/凭据：** `OpenStore`、`OpenStoreWithKeyring`、`LoadConfig`、`Store`（`Path`、
  `Load`、`Resolve`、`Add`、`Update`、`Remove`、`SetDefault`、`Migrate`）、`ServerConfig`
  （含 `BaseURL`）、`ServerUpdate`、`AppConfig`、`SaveReport`、`CredentialBackend`
  （`BackendAuto`、`BackendKeyring`、`BackendAES`）、`KeyringService`，以及可注入的
  `Keyring` 接口。
- **认证/资产：** `Login`、`LoginOptions`（`MFA`、`HTTPClient`、`RequestTimeout`、
  `DisableAuthCache`、`AuthCacheDir`）、`MFAProvider`、`Session`（`BaseURL`、`SessionID`、
  `ListAssets`、`ResolveAsset`、`CreateConnectionToken`）、`Asset`、`Token`。
- **终端：** `OpenTerminal`（`"auto"`、`"ssh"`、`"ws"`）、`Terminal`（`Execute`、`Close`、
  `BackendName`）、`InteractiveTerminal`、`ExecOptions`、`ExecResult`、`RegisterBackend`、
  `ListBackends`、`BackendCapabilities`、`OpenFunc`、`Capability`（`CapabilityExec`、
  `CapabilityInteractive`、`CapabilityDisplay`）。
- **传输：** `ParseTransferSpec`、`ParsedSpec`、`TransferSpec`、`RelaySpec`、
  `TransferOptions`、`TransferSummary`、`ChunkPolicy`（`ChunkPolicyFull`、
  `ChunkPolicyFilesOnly`）、`ChunkSplitPolicy`（`ChunkSplitSeek`、`ChunkSplitFiles`）、
  `ParseChunkPolicy`、`ParseSplitPolicy`、`RunDirect`、`RunRelay`、`FileTask`、
  `ProgressFunc`、`StatusFunc`。
- **错误：** 可用 `errors.Is`/`errors.As` 匹配的哨兵：
  `ErrConfigNotFound`、`ErrServerNotFound`、`ErrSecretNotFound`、`ErrAuth`、
  `ErrMFARequired`、`ErrAPI`、`ErrAssetNotFound`、`ErrConnectionToken`、
  `ErrUnknownBackend`、`ErrNoBackends`、`ErrInvalidSpec`、`ErrInvalidOption`、
  `ErrUnsupported`、`ErrNotFound`、`ErrLocalIO`、`ErrSFTP`、`ErrSSH`、
  `ErrVerify`、`ErrRemoteCommand`。同时导出类型化 error 别名：
  `AuthError`、`MFARequiredError`、`APIError`、`AssetNotFoundError`、`AssetError`、
  `ConnectionTokenError`、`LocalIOError`、`SFTPError`、`NotFoundError`、
  `RemoteCommandError`、`MergeError`、`VerificationError`。
- **版本：** `jms.Version` 默认为 `dev`；发布构建通过
  `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=..."` 注入。CLI 的 `jms --version`
  读取同一值。

## 扩展点

- **钥匙串后端：** `OpenStoreWithKeyring` 接受自定义 `Keyring` 实现（`Set`、`Get`、
  `Delete`）；nil 选择操作系统钥匙串。账户不存在时 `Get` 必须返回 `ErrSecretNotFound`；
  账户名对调用方不透明（生产实现使用 `<id>:password` 与 `<id>:otp`）。自定义钥匙串可让
  测试避开生产钥匙串。
- **Store 语义：** `Load` 只读元数据，绝不触碰钥匙串；`Resolve` 只从该服务器记录的 backend
  读取密钥，绝不回退到其他 backend。`Add` 创建或替换单个服务器。
  `Update` 原地修改已存在的 alias：配置缺失返回 `ErrConfigNotFound`，alias 不存在返回
  `ErrServerNotFound`；alias、默认服务器选择与记录的 backend 保持不变，可修改 host、
  username、密码与 OTP secret 的任意子集。留空字段保留当前值（`ClearOTPSecret` 删除已保存
  的 OTP secret，不能与非空 `OTPSecret` 同时使用）。host/username 变化时，被保留的 AES
  密钥会用新的 host/username 重新加密；只有被保留的凭据才会被解析；合并后的 host、
  username 与密码必须非空。`Update` 不联系 JumpServer，也不校验凭据（只做上述必填字段
  检查）；完整认证校验由调用方负责，CLI 会在调用 `Update` 之前完成校验。`Update` 以新
  服务器 id 暂存新凭据，只在文件提交后才删除被取代的钥匙串条目（清理失败为 warning）；
  钥匙串暂存失败会保留旧配置与旧凭据不动。
  `Add`/`Update`/`Migrate` 会把旧 v1 文件升级到 v2。`Store` 不做进程内或跨进程锁，同一
  文件的并发修改需由调用方串行化。`SaveReport` 从不包含密钥。
- **终端后端：** `RegisterBackend(name, open, capabilities...)` 在内置 `ssh`、`ws` 之外
  增加应用专属后端。名称必须非空且唯一，`open` 必须非 nil；`auto` 只会尝试 `ssh` 与 `ws`。
  注册的名称会原样传给 `OpenTerminal`；未知的显式名称会以 `ErrUnknownBackend` 失败。

完整契约见包文档：`go doc github.com/GCS-ZHN/jms-cli`。相关文档：
[CLI 用法与参考](usage_zh.md)、[架构](../DEVELOP_zh.md)。
