# CONTRIBUTING.md — 贡献与维护指南

> 主文档为英文：[CONTRIBUTING.md](CONTRIBUTING.md)；本文是中文译本：[CONTRIBUTING_zh.md](CONTRIBUTING_zh.md)。
> 架构与实现：[DEVELOP_zh.md](DEVELOP_zh.md)；agent 规则：[AGENTS.md](AGENTS.md)。
> 用户文档：[README_zh.md](README_zh.md)、[docs/usage_zh.md](docs/usage_zh.md)；Go 库：
> [docs/library_zh.md](docs/library_zh.md)；tunnel/`serve`/`forward`/`stat` 设计与协议：
> [docs/tunnel_zh.md](docs/tunnel_zh.md)；发布历史/状态：[docs/releases_zh.md](docs/releases_zh.md)；
> 验收 harness：[e2e/README.md](e2e/README.md) 与 [testdata/acceptance/](testdata/acceptance/)。

## 1. 基本原则与范围

- 主线为 Go（自 **v1.0.0** 起）；当前发布版本是 **v1.3.0**。发布平台为 **Linux/macOS**
  （amd64/arm64 tar.gz）与 **Windows amd64 客户端**（zip，自 v1.2.0 起）。Windows 资产机、
  Windows arm64 与资产侧 Windows helper 不在范围内。真实 Windows 验收仍有未完成/待复测项，
  记录在 [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md) 与
  [TRZSZ_CHECKLIST.md](testdata/acceptance/TRZSZ_CHECKLIST.md)。[FORWARD_CHECKLIST.md](testdata/acceptance/FORWARD_CHECKLIST.md)
  记录九个 WIN-FWD 行全部 PASS（含已记录的 scope exclusion）；其中仍未完成的 FWD-5/FWD-8
  PARTIAL 与 FWD-9 NOT RUN 是非 Windows 项。已发布、能编译、CI 单测或部分通过都不等于完整
  验收。交互式登录需要真实终端。
- `main` 必须始终可构建、可测试、可发布；不要把未完成的实验留在主线上。Python v0.2.0 归档在
  `v0.1.0`/`v0.2.0` 标签中，绝不从主线恢复或发布。
- Tunnel 参与方（本地 CLI、本地 owner、资产 helper）必须是带可验证 `Version`+`Revision` 的匹配
  构建；不支持混版本/混 revision 或 Python 互通。`jms` 绝不上传 helper，也不修改服务端配置。
- 优先修复真实问题，改动小而完整；不为抽象而抽象，不引入没有明确用途的依赖。许可证为
  **MIT + NO CLAUDE License (MITNC-1.0)**；许可证与再分发约束见第 9 节。
- **v1.2.3 数据面规则：** 健康的 tunnel 链路必须保持为纯数据面。每次 `--via tunnel` 操作与每条
  新 forward TCP 连接都复用该链路，不做资产 revalidation、不调用 JumpServer API、不创建新
  token。revalidation/token 只在链路建立/重建时发生；并发重建共享同一个 in-flight 尝试（含
  失败）。不得合并会重新引入逐连接或逐操作校验的改动。

## 2. 分支、提交与 Pull Request

- 非平凡改动使用生命周期短的分支（如 `feat/forward-...`、`fix/tunnel-...`、`docs/...`），通过
  Pull Request 合入 `main`。小型文档或维护改动可由维护者直接提交，但必须通过相同 CI。
- 外部贡献必须经过维护者评审。涉及公开 API、CLI 契约、凭据、配置迁移或发布流程的改动必须明确
  说明兼容性与安全影响。
- 绝不强制推送 `main`，不改写共享分支历史，不删除或移动已发布 tag。可使用 merge commit 或
  squash，但发布 tag 必须指向 `main` 历史中的提交。
- 一个逻辑改动一个提交。commit message 用英文并带模块前缀，例如：

  ```text
  cli: add tunnel status command
  transfer: retry corrupted chunks after md5 mismatch
  docs: document config migration limits
  ```

- **所有对外沟通使用英文：** commit message、PR 标题/正文/评论/review、GitHub Release 说明、
  annotated tag 说明、changelog、发布公告与 issue 回复。PR 标题与正文不得出现中文段落。PR 描述
  须说明改了什么、为什么、
  用户可见行为、测试与验收证据、已知限制。真实测试输出必须脱敏；`SKIP`、`BLOCKED`、`NOT RUN`
  与 fake 结果绝不能写成通过。
- 行为、配置、CLI 契约、兼容性或流程变化必须同步文档：入口/安装/限制 →
  [README_zh.md](README_zh.md) + [README.md](README.md)；用户行为 →
  [docs/usage_zh.md](docs/usage_zh.md) + [docs/usage.md](docs/usage.md)；Go 库 →
  [docs/library_zh.md](docs/library_zh.md) + [docs/library.md](docs/library.md)；
  tunnel/forward/stat 设计 → [docs/tunnel_zh.md](docs/tunnel_zh.md) + [docs/tunnel.md](docs/tunnel.md)；
  架构/测试/工程 → [DEVELOP_zh.md](DEVELOP_zh.md) + [DEVELOP.md](DEVELOP.md)；工作流/发布 →
  [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md) + [CONTRIBUTING.md](CONTRIBUTING.md)；发布状态 →
  [docs/releases_zh.md](docs/releases_zh.md) + [docs/releases.md](docs/releases.md)；agent 规则 →
  [AGENTS.md](AGENTS.md)。把验收记录写入对应的 `testdata/acceptance/*CHECKLIST.md`。英文主文档
  与其中文译本必须在同一改动中一起更新。

## 3. 质量门禁与验收规则

提交前运行：

```bash
gofmt -l .
go vet ./...
CI=1 go test ./...
CI=1 go test -race ./...
go build -o bin/jms ./cmd/jms
```

`make check` 汇总格式、vet、race 与构建。`CI=1` 让真实系统钥匙串测试在接触钥匙串前跳过；未设置
`JMS_E2E=1` 时 `e2e` 包惰性。包级测试不得依赖网络、真实账号、真实钥匙串、用户配置或用户认证
缓存；缓存测试注入临时目录。

- CI（`.github/workflows/ci.yml`）在 `main` push、Pull Request 与 `workflow_dispatch` 上运行。
  `test` 矩阵为 `ubuntu-latest` + `macos-15-intel`（Intel macOS 避免 arm64 runner 容量问题；
  发布仍构建两者）：`gofmt`、`go mod tidy` + `go.mod`/`go.sum` 差异、`go vet`、
  `CI=1 go test -race ./...`、构建与 `--version`/`--help` 冒烟。`windows-latest` 上的 `windows`
  任务（`CGO_ENABLED=0`、`CI=1`）运行 vet、`go test ./...`、构建与冒烟。CI 不配置 JumpServer
  凭据、真实配置或钥匙串访问。Windows 交叉编译（`GOOS=windows GOARCH=amd64 CGO_ENABLED=0`）
  vet/构建/测试包编译是必需的本地回归，见 `make windows-compile-check`。
- Tunnel/stat 自动化覆盖位于 `internal/tunnel/{rpc,helper,runtime}`、`internal/stat` 与
  `internal/cli`。它使用真实本地 PTY/子进程/Unix socket 或 Windows 命名管道、注入 opener 与
  fake 会话/httptest；`internal/tunnel/runtime` 的 fake KoKo 绑定 loopback
  `127.0.0.1:2222`，端口占用则 skip。这些是协议/生命周期回归，**不是验收证据**；`e2e/` 当前
  没有 tunnel/stat live 测试。安全回归包括：`internal/jumpserver/revalidate_test.go`（实时
  权限列表通过/撤销/空列表回退；`ResolveAsset` override 不是证明）、
  `internal/tunnel/runtime/daemon_identity_test.go`（daemon 自身构建/协议不匹配时在任何
  API/socket 之前拒绝）、`internal/jumpserver/handoff_test.go`（仅内存续期凭据、401 有界续期、
  不读写 Web 缓存）、runtime/CLI 续期与 `RenewSession` 热替换测试、健康链路复用回归
  （`exec`/`pty`/`sftp`/`stdio` 与并发 forward 连接零资产 API/token）、权限变化只在重建时观察，
  以及 single-flight 重建失败共享一次校验。
- 真实证据来自真实授权资源：真实 JumpServer/KoKo（SSH/WS/SFTP）、真实本地 PTY、真实本地
  文件/rsync，以及（适用时）隔离的真实 OS 钥匙串。Tunnel/stat 还需 KoKo 开启
  `ENABLE_VSCODE_SUPPORT` 与 `ENABLE_LOCAL_PORT_FORWARD`、匹配构建 helper 与授权审计数据。本地
  fake 服务、内存传输与注入 fake 只用于协议回归，绝不可记为 PASS。`SKIP` 永远不等于 `PASS`：
  缺凭据/无钥匙串/无桌面会话记为 BLOCKED/NOT RUN；真实失败记为 FAIL 并保留脱敏错误。远端测试
  使用随机精确名称（如 `jms-p1-xfer-*`），只清理本次创建的内容；不扫描、不通配删除、不触碰既有
  数据、用户生产配置/钥匙串或已安装 CLI 配置。交互测试必须有超时上限、失败时杀死子进程，并在
  所有退出路径恢复终端。固定 `stat` 窗口须在 owner setup 之后开始并具备完整分页证明；不能凭
  一次空窗口声称一般正确。临时 tunnel helper 路径与临时资产 PATH 安装是测试产物，验证前确认
  不存在、验证后清理。
- 真实运行记录到对应的 `testdata/acceptance/*CHECKLIST.md`（`CHECKLIST.md`、
  `P1_CHECKLIST.md`、`TUNNEL_CHECKLIST.md`、`FORWARD_CHECKLIST.md`、`WINDOWS_CHECKLIST.md`、
  `TRZSZ_CHECKLIST.md`、`AUTH_CACHE_CHECKLIST.md`）；命令或门控变更时更新
  [e2e/README.md](e2e/README.md)。真实 Windows 控制台/Credential Manager/ACL/命名管道/detach/
  forward/完整矩阵需按清单在真实 Windows 主机执行；交叉编译、CI 单测或旧 Python issue 1 都不是
  验收。Windows 上不要把 Windows rsync（cwRsync/Cygwin）用作 `ssh-pipe -e`；改用 `jms sftp` 或
  `--via tunnel`。
- **Tunnel/forward 数据面变更必须做真实基准回归（强制）。本节是该门禁的唯一权威定义；
  AGENTS.md 与 DEVELOP.md 只做摘要。** 任何触及已建立 tunnel/forward 数据
  路径、链路复用/重建、revalidation 或认证恢复位置、`handleOpen`、`serveForwardConn`、
  `bridgeForward`、`ssh_opener`/`direct-tcpip` 建连、forward 监听/映射生命周期、
  `RenewSession`、RPC 帧/握手/半关闭/stdin credit/背压、helper 启动或 TCP/stdio 数据路径、CLI
  `--via tunnel`/`forward` 传输/复用/默认窗口，以及其他逐连接/逐操作重构的改动，都必须用真实
  JumpServer/KoKo、真实资产与匹配构建 helper 做对比测量。相同目标与时间窗、严格串行、轮换路径
  顺序，对比 jms forward、直连资产 SSH 转发、raw 转发与官方 KoKo 转发。**每个正式阶段至少 3
  轮：** 四路径对比、新建连接首字节延迟（顺序、8 路、16 路；p50/p95/最大/错误数）、稳态
  64 B echo RTT（p50/p95），以及改动所需的每个附加阶段（iperf3、并行流、满载 probe 延迟或
  等价严格指标；涉及吞吐、背压、并发流或大文件时加 sshping）。单轮测量只能作为明确标注的
  **reference-only 补充**记录；它不满足正式阶段要求、不能支撑通过/无回归结论，相关项仍视为
  未解决。`REPORT-retest-20270101.md` 的 4 路并行结果就是这种 reference-only 补充（并行吞吐
  仍未解决）；该报告中其他正式阶段均满足 3 轮。jms 必须与直连 SSH 处于同一延迟量级，不得出现
  用户可感知的额外延迟，不得重新引入逐连接/逐操作校验、API 或 token 开销；残余毫秒级差距须
  解释。未测项保持 NOT RUN 并保留脱敏日志/元数据；不得用旧报告、fake 或推测替代。把 Markdown
  报告（Version+Revision、命令、环境、结果表、残余差距、NOT RUN、清理）与可复现脚本（优先
  `scripts/run_bench.py`）提交到 `benchmarks/tunnel-forward/`（基线 `REPORT.md`、优化后
  `REPORT-post-opt.md`、后续按日期/主题命名）。原始结果/日志/失败尝试只保存在本地
  `results/`（已 gitignore），不得提交，也不得含 secrets 或真实环境身份。报告/脚本不得覆盖
  本地基线 `results/main/`。

## 4. 兼容性与变更控制

以下均为公开契约；修改需要明确动机、兼容性评估、测试与文档：根包 `github.com/GCS-ZHN/jms-cli`
（包 `jms`）的导出符号与行为；CLI 命令、flag、默认值、退出码、stdout/stderr 语义与目标语法；
`tunnel up|status|down`、`forward up|status|down`、`serve`、`--via tunnel`（仅 `tunnel`）与
`stat` 的参数/窗口/退出码/输出 schema；status JSON 字段、`protocol_version`（本地=2，含仅在
同构建 owner 上使用的向后兼容 `RenewSession` 请求）与 `helper_protocol_version`（RPC=3）、
构建身份/能力检查、不接管/不重放语义，以及 `state` 仅限 `ready`/`degraded`/`shutting_down`
（无 `auth` 字段、无 `auth=...` 输出；旧 `state=auth_expired` 展示为 `degraded`）；配置路径、
v1/v2 YAML 结构、凭据后端选择、迁移与安全删除；SFTP/ssh-pipe 语义与 `auto` 回退/不重试边界。

- 遵守语义化版本：破坏性变更只进入新主版本；Go v2+ 模块必须使用 `/v2`（或更高）模块路径。
  向后兼容的新功能进入次版本；兼容修复进入补丁版本。废弃接口/行为应先在文档和发布说明中声明，
  并尽可能保留至少一个次版本。
- v1 配置必须继续可读；v1 → v2 只能显式迁移，绝不静默升级或降级。keyring 配置不得静默降级为
  AES。不无理由改变全局 `--config`、后端回退、退出码或 CLI 契约。
- Tunnel 与 `stat` 是 CLI-only 扩展；不得向根包新增 tunnel/stat 能力。修改 tunnel 协议版本、
  能力集合、status 字段或 helper 启动协议属于兼容性变更：需评估新旧构建的拒绝与显式停止行为。
  不得静默混版本互通或自动接管 owner。v1.2.3 的纯数据面规则是硬性的兼容性/性能契约。

## 5. 依赖、工具链与工作流维护

- Go 版本以 `go.mod` 为准（当前 1.27.5）；CI 用 `setup-go` 的 `go-version-file: go.mod`。升级
  Go 要单独提交，并在完整 CI 与一次发布快照验证之后。
- 只在必要时新增依赖：`go get module@version`，然后 `go mod tidy`；同时提交 `go.mod` 与
  `go.sum`，并在 PR 中说明用途与许可证影响。仅 Windows 使用的依赖（如 `go-winio`）应放在
  Windows 构建约束之后。
- GitHub Actions 使用明确的已发布主版本标签；GoReleaser 在发布工作流中固定到已验证的
  **v2.20.7**。升级 Actions/GoReleaser 作为独立维护改动，并保留 CI 与 `goreleaser check`/
  snapshot 证据。
- 不在 CI 中引入需要真实凭据、真实钥匙串或个人配置的步骤。新增工作流必须最小权限、明确权限
  范围，并避免在 tag 发布中执行任意脚本。CI 使用 `contents: read`；发布仅在发布时使用
  `contents: write`。

## 6. 评审清单

评审者确认：

- 行为符合目标，覆盖错误、取消、超时、并发与资源关闭；公开契约、v1 配置读取与安全边界未被
  破坏。
- 不含凭据、真实主机名/IP/账号、日志泄密或未脱敏输出；测试真实、稳定、可重复，且 skip/fake
  结果没有被记作验收。
- **Tunnel/forward：** 在发出任何 token 之前校验构建身份（`Version`+`Revision`）、RPC 协议 3
  与所需能力；helper 先 announce 再接收私有 token；会话/续期凭据只经继承的 stdin 私有管道或
  owner-only 本地控制端点传递，仅存内存，绝不出现在文件、argv、环境变量、status、日志或错误
  中；owner 绝不读配置/钥匙串/Web 认证缓存。检查 401/明确认证 403 的有界内存续期与一次 REST
  重试；失败时内部待刷新诊断不进入 status，且保留 owner/listener/forward 映射。检查
  `RenewSession` 经 owner-only 端点对同构建 owner 热替换，不重建 owner、不丢映射、不重放已
  开始操作；Open 型命令只重试一次操作开始前的重建/Open；`forward up`/`tunnel up` 主动处理待
  刷新诊断；`ssh-pipe` 绝不读 stdin；`status`/`down` 不登录、不刷新。检查 daemon 自身构建校验；
  只在建链/重建时调用 `RevalidateAsset`，账号在 `permed_accounts`、协议在 `permed_protocols`；
  权限撤销映射为 `ErrIdentityChanged` 而非认证过期；健康链路下全部 `--via tunnel` 操作与
  forward 连接（含并发）零资产 API/token；single-flight 重建含失败结果；不得把权限校验重新加回
  每个连接；已开始操作不重放。检查本地控制仅 owner-only（Unix socket；Windows 当前用户 ACL
  命名管道 + 对端 SID；不建本地 TCP）；helper 只绑定 loopback、只转发固定终端环境白名单、
  `sftp-server` 不查 `PATH`/不经 shell；Windows readiness 只经环境变量传随机非秘密管道名并校验
  父/子 PID；status 不含 token/cookie、无 `auth` 字段；pending open 阻止 idle 抢跑且 setup 失败
  不重置 idle；存在待刷新诊断时保留 forward listener；`state` 取值与旧 `auth_expired` 投影；
  取消/down/helper 死亡时清理进程组与控制端点。端口转发专项：映射绑定/回滚、持久与前台生命
  周期、通过 helper RPC `tcp` 与显式 EOF 帧实现独立 TCP 半关闭（KoKo channel EOF 无法表达）、
  helper 协议 3、映射计数、非回环显式告警。
- **`stat`：** 窗口/退出码、登录前捕获上界、分页不完整报错而非 0、固定窗口与完整查询证明、
  白名单脱敏与未知状态保留、人类输出标签中的控制字符替换。
- **数据面基准：** 对属于第 3 节强制触发范围的改动，检查已提交的报告与脚本是否满足第 3 节：
  每个必需正式阶段至少 3 轮；任何单轮测量都明确标为 reference-only，且不计为已完成的正式阶段；
  原始产物仅本地且被 gitignore；NOT RUN 项如实记录；不得引用旧报告、单测或 fake 数据作为
  延迟/吞吐证明。
- **脱敏审计：** PR diff、正文、代码、脚本、报告、示例与 commit message 不得包含真实测试/资产
  账号、密码、OTP secret、Bearer/cookie/token、私钥、真实主机名/私有 IP、SSH 用户名、密钥路径
  或真实配置片段。基准脚本不得内置个人默认值（输入在运行时来自 CLI 参数/环境变量/本地配置）。
  `results/`、`.work/`、原始日志等过程产物必须被 gitignore 且不在 PR 中。误提交必须在合并前从
  分支工作树与提交历史中清除（必要时 force-push 该未合并分支；绝不 force-push `main` 或已发布
  tag）；真实凭据泄漏按安全事件处理，必须轮换并评估影响。
- CI 检查全部通过；新增工作流具有最小权限。

## 7. 版本与发布流程

版本格式为 `vMAJOR.MINOR.PATCH`，预发布可用 `vX.Y.Z-rc.N`。所有正式发布都使用 annotated tag，
且只能指向 `main` 可达提交：

```bash
git tag -a v1.2.4 -m "v1.2.4"
git push origin main
git push origin v1.2.4
```

**未经维护者明确授权，不要 tag、push 或发布。** 发布工作流
（[.github/workflows/release.yml](.github/workflows/release.yml)）会验证 tag 格式、annotated
类型与 `main` 可达性，运行普通单测，并由 GoReleaser **v2.20.7** 构建四个 Linux/macOS tar.gz 归档
（`jms-cli_<version>_<os>_<arch>`）、一个 Windows amd64 zip 与 `checksums.txt`，创建 GitHub
**草稿** Release。Windows arm64 不在发布矩阵中。不发布到 PyPI、npm、Homebrew、Scoop 或 WinGet。已发布
tag 不可移动或复用；缺陷修复发新补丁版本并在发布说明中解释。`v0.1.0`/`v0.2.0` 是永久的 Python
历史标签。发布历史与验证状态记录在 [docs/releases_zh.md](docs/releases_zh.md)，不在本文重复。

稳定版 tag 需要在受保护的 `release` 环境中提供 `JMS_RELEASE_SIGNING_KEY` secret：PKCS#8 PEM
格式的 ECDSA P-384 私钥，其公钥必须已经写入信任列表和两个安装脚本。只有在轮换密钥期间才额外
配置 `JMS_RELEASE_SIGNING_KEY_PREVIOUS`。secret 只在发布作业中使用，不写入仓库、日志、发布产物
或构建输出。签名工具读取 GoReleaser 实际生成的归档，把归档和程序的 SHA-256 写入带版本号的
清单，用 SHA-384 签署清单原始字节，并用固定公钥核对结果；签名和清单先上传到草稿，之后才公开
release。缺少签名条件时 release 保持草稿，不会成为最新版。预发布不生成更新清单，也不会被
`jms update` 读取。`checksums.txt` 继续供旧安装器使用，不是更新的信任根。

密钥轮换靠发布完成，不能在线进行。先把新公钥加入 Go 信任列表及两个安装器，将其配置为额外签名
密钥，发布一个由旧、新密钥共同签名的版本。该过渡版本中的客户端同时信任两者，之后的版本才可
去掉旧签名。早于过渡版本的客户端无法在线撤销信任。唯一受信私钥丢失或失陷时，旧安装只能通过
受信重装恢复。修改固定公钥、清单语法、URL/签名契约或安装器校验都应按安全变更评审，并保持 Go、
POSIX shell 与 PowerShell 中的信任副本同步。

发布前检查：

1. `main` 已同步且干净；`gofmt`/vet/单测/race 门禁通过（CI 绿灯）。
2. 需要真实环境的变更已在对应清单中完成验收记录；未执行项保持 NOT RUN/BLOCKED 并附脱敏详情。
3. `goreleaser check` 与 `goreleaser release --snapshot --clean --skip=publish` 在本地验证归档
   与版本注入（不发布）。
4. 更新 [README_zh.md](README_zh.md)/[README.md](README.md) 与受影响的中英文文档、
   [DEVELOP_zh.md](DEVELOP_zh.md)/[DEVELOP.md](DEVELOP.md)、[AGENTS.md](AGENTS.md)、
   [docs/releases_zh.md](docs/releases_zh.md)/[docs/releases.md](docs/releases.md)、兼容性/限制与
   验收记录。若发布包含 tunnel/forward/stat，确认产物带可验证 `Version`+`Revision`，并核对
   [TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md) 真机结果与 NOT RUN 限制。
5. 创建并推送 annotated tag（需授权），监控 Release 工作流，核对五个归档、`checksums.txt`、归档
   内容（`jms`/`jms.exe`、`LICENSE`、`README.md`）、`jms --version` 与构建身份。
6. 若版本包含更新元数据，还要用公开信任列表核对清单和每个签名，在真实主机上运行新安装器，并
   在各平台完成一个已签名的 N-1 到 N 更新；本地测试资源只算回归，不算真实系统验收。

## 8. 安全与凭据

- 绝不把真实服务器密码、OTP secret、cookie、Bearer token、配置文件或私钥写入仓库、issue、PR、
  日志、CI 变量或发布产物。测试只能通过环境变量或临时配置接收授权凭据；真实输出必须脱敏。
  若此类内容进入 commit，按第 6 节处理：在合并前从未合并分支历史中移除（必要时 force-push
  该分支；绝不 force-push `main` 或已发布 tag），轮换泄漏凭据并评估影响。
- 真实钥匙串操作只在真实 HOME、唯一测试服务/alias 与记录的精确 ID 下进行。**绝不在临时 HOME
  下访问真实系统钥匙串**；绝不批量删除或枚举钥匙串条目。CI/无桌面环境在接触钥匙串之前跳过；
  fake keyring 只测错误分支。
- 安全问题通过仓库的 GitHub Security Advisories 私下报告，提供最小化、脱敏的复现信息；不要为
  漏洞公开开 issue。
- 处理依赖、工作流与发布凭据时遵循最小权限。不提交 `bin/`、`dist/`、`config.yaml`、`.env`、
  覆盖率产物或任何真实凭据。
- Tunnel 规则：已认证 API 会话与内存续期凭据（username/password/OTP secret）只经继承的 stdin
  私有管道交给本地 owner（仅内存；绝不落盘/进 argv/env/status/日志）。owner 可用它们做有界 API
  bearer 续期，但不读配置/钥匙串/Web 缓存，也不持久化。自动续期失败后，新 CLI `Login` 只能经
  owner-only 本地控制端点的 `RenewSession` 交接，不重建 owner、不丢 forward 映射、不重放已开始
  操作。helper 私有 token 绝不出现在 status/日志/错误中；本地控制不建 TCP；helper 只绑定
  loopback。daemon 以自身编译的 `Version`+`Revision` 核对请求构建与 RPC 协议；实时资产权限
  校验只发生在建链/重建时，权限撤销是 `ErrIdentityChanged`，不是认证过期。健康链路复用与
  forward 数据连接绝不访问 API 或创建 token；401/明确认证 403 走有界续期/CLI 刷新；
  `status`/`down` 不触发刷新。v1.2.3 优化的证据与剩余 NOT RUN 项见
  `benchmarks/tunnel-forward/` 与 `testdata/acceptance/TUNNEL_CHECKLIST.md`。
- 真实 tunnel 验收使用用户授权配置，不把凭据或主机身份复制到记录中。临时 helper 路径与临时
  资产 PATH 安装是测试产物：运行前确认不存在，运行后清理。绝不上传 helper 或修改服务端配置。

## 9. 许可证与文档维护

- 根目录 [LICENSE](LICENSE) 为 MITNC-1.0（SPDX：`LicenseRef-MITNC-1.0`）。源码分发与发布归档
  必须保留它；绝不可删除、替换或弱化其条款。
- 除非明确声明，贡献按相同 MITNC-1.0 条款提供；项目不使用 CLA。新增第三方依赖必须完成许可证/
  再分发审查并如实记录。
- 维护者负责保持 `main` 绿灯、响应安全报告、更新受支持的 Go 版本与工具链，并在每个版本后核对
  README/发布状态与验收记录。
- **文档语言政策：** 主文档为英文。面向用户的指南有 `_zh` 后缀的中文译本：`README.md`/
  `README_zh.md`、`docs/usage.md`/`docs/usage_zh.md`、`docs/library.md`/`docs/library_zh.md`、
  `docs/tunnel.md`/`docs/tunnel_zh.md`、`docs/releases.md`/`docs/releases_zh.md`、
  `DEVELOP.md`/`DEVELOP_zh.md`、`CONTRIBUTING.md`/`CONTRIBUTING_zh.md`。`AGENTS.md`、
  `skills/jms/*`、`e2e/README.md`、`testdata/acceptance/*` 验收清单、
  `benchmarks/tunnel-forward/*` 报告/脚本与 `docs/history.md` 仅英文。源码注释与错误文本用英文；
  所有 commit、PR 与发布沟通使用英文。行为变化时，英文主文档与其中文译本必须一起更新。原
  `docs/go-tunnel.md`、`docs/go-p0.md`、`docs/go-p1.md` 与
  `docs/issue-10-tunnel-rsync-backpressure.md` 已移除；旧历史已精简到
  [docs/history.md](docs/history.md)，tunnel/`serve`/`forward`/`stat` 设计现位于
  [docs/tunnel_zh.md](docs/tunnel_zh.md)。不要链接到已移除路径，并更新你触及的旧引用。
- 文档职责：[README_zh.md](README_zh.md) 是简洁落地页；[docs/usage_zh.md](docs/usage_zh.md) 是
  用户指南与完整 CLI 参考；[docs/library_zh.md](docs/library_zh.md) 是 Go 库指南；
  [docs/tunnel_zh.md](docs/tunnel_zh.md) 负责 tunnel/`serve`/`forward`/`stat` 设计；
  [DEVELOP_zh.md](DEVELOP_zh.md) 负责架构/实现；[CONTRIBUTING_zh.md](CONTRIBUTING_zh.md) 负责
  工作流/评审/发布；[docs/history.md](docs/history.md) 保存精简工程历史；
  [docs/releases_zh.md](docs/releases_zh.md) 保存发布历史/状态。
