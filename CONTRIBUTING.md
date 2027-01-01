# 贡献与维护指南

本文规定 `jms-cli` Go 主线上的开发、评审、发布与维护规则。架构与实现细节见
[DEVELOP.md](DEVELOP.md)；自动化编码代理还必须遵守 [AGENTS.md](AGENTS.md)；
tunnel/`serve`/`stat` 实现说明见 [docs/go-tunnel.md](docs/go-tunnel.md)；真机验收的夹具、
门控与命令见 [e2e/README.md](e2e/README.md) 与
[TUNNEL_CHECKLIST.md](testdata/acceptance/TUNNEL_CHECKLIST.md)。

## 1. 基本原则

- Go 主线（`v1.0.0` 起）的发布平台为 Linux/macOS（amd64/arm64）与 Windows amd64 客户端
  （zip，client only）；Windows 资产机、Windows arm64 客户端与资产侧 Windows helper
  不在范围内。真实 Windows 验收的未完成/待复测项仍需按 `testdata/acceptance/` 清单记录。
  交互终端必须使用真实终端：Unix TTY 或支持 VT 输出的 Windows 控制台。
- `main` 始终应可构建、可测试、可发布；不把未完成的实验性改动直接留在主线上。
- Python v0.2.0 已归档到原有 `v0.1.0`/`v0.2.0` 标签，不再从 `main` 恢复或发布。
- Tunnel 参与者（本地 CLI、本地 owner、资产 helper）必须为可验证的匹配构建
  （`Version`+`Revision`）；不混用不同版本/revision 或 Python 实现，不自动上传 helper 或
  修改服务端配置。`jms tunnel`/`serve`/`--via tunnel`/`jms stat` 随 **v1.1.0** 正式发布。
- 优先修复真实问题，保持改动小而完整；不为了抽象而抽象，不引入没有明确用途的依赖。
- 许可证为 **MIT + NO CLAUDE License (MITNC-1.0)**；许可证与发布约束见第 9 节。

## 2. 分支、提交与 Pull Request

- 非平凡改动使用生命周期短的分支（如 `feat/config-...`、`fix/ssh-...`、`docs/...`），
  通过 Pull Request 合入 `main`。纯文档或小型维护改动可由维护者直接提交，但必须
  通过同样的 CI。
- 外部贡献必须经过维护者评审；涉及公开 API、CLI 契约、凭据、配置迁移或发布
  流程的改动要特别说明兼容性与安全影响。
- 不强制推送 `main`，不改写共享分支历史，不删除或移动已发布标签。合并策略可以使
  用 merge commit 或 squash，但发布标签必须指向 `main` 历史上的提交。
- 一个逻辑改动一个提交。提交信息一律用英文、带模块前缀，例如：

  ```text
  cli: add tunnel status command
  transfer: retry corrupted chunks after md5 mismatch
  docs: document config migration limits
  ```

- PR 标题、描述、评审/回复评论、GitHub Release 说明、annotated tag 说明、发布公告与
  changelog 一律使用英文；即使是内部中文文档或中文基准报告，PR/发布摘要也必须为英文。
  PR 描述说明：改了什么、为什么、用户可见行为、测试与验收证据、已知限制。真实
  测试输出必须脱敏；`SKIP`、未运行和 fake 结果不能写成通过。
- 行为、配置、CLI 契约、兼容性或开发流程变化时，同步更新 README、
  DEVELOP.md、AGENTS.md、相关验收记录与本文档；tunnel/stat 细节同步更新
  `docs/go-tunnel.md` 与 `testdata/acceptance/TUNNEL_CHECKLIST.md`。

## 3. 质量门禁

本地提交前至少运行：

```bash
gofmt -l .
go vet ./...
CI=1 go test ./...
CI=1 go test -race ./...
go build -o bin/jms ./cmd/jms
```

或统一运行 `make check`。`CI=1` 让真实系统钥匙串测试在接触钥匙串前跳过；`e2e`
包还需要 `JMS_E2E=1`，普通单测不会启动真实服务或加载用户配置。

Tunnel/stat 的本地自动化覆盖在 `internal/tunnel/{rpc,helper,runtime}`、
`internal/stat` 与 `internal/cli`：使用真实本地 PTY、子进程、Unix socket 或 Windows
命名管道、注入 opener 或 fake 会话/httptest；`internal/tunnel/runtime` 的本地 fake KoKo
绑定 `127.0.0.1:2222`，端口不可用时 skip。Windows 目标必须另有真实 Windows 主机的
`testdata/acceptance/WINDOWS_CHECKLIST.md` 验收；交叉编译、CI 单测、fake 和旧 Python
issue 1 都不算 Windows 验收。它们都是协议/生命周期回归，**不是真机验收证据**；当前 `e2e/` 没有
tunnel/stat live 测试。Tunnel 安全回归还包括 `internal/jumpserver/revalidate_test.go`
（实时权限列表通过/撤销/空列表回退，`ResolveAsset` override 非证明）和
`internal/tunnel/runtime/daemon_identity_test.go`（daemon 自身编译构建/协议不匹配时拒绝）；
另有 `internal/jumpserver/handoff_test.go`、runtime/CLI 回归覆盖内存续期凭据交接与脱敏、
401/明确认证 403 自动续期并重试原 REST 一次、续期失败返回认证错误并记录内部待刷新诊断
（不进入 status）且保留 owner/forward 映射、下一次链路重建经 `RenewSession` 热替换会话后
继续且不重建 owner/不丢 forward 映射；健康链路复用与并发重建失败 singleflight 也有独立
回归，`ssh-pipe` 不交互、不重放已开始操作、`status`/`down` 不触发刷新。

CI（[.github/workflows/ci.yml](.github/workflows/ci.yml)）在 `main` 推送、Pull
Request 和手动触发时运行，矩阵为 `ubuntu-latest` 与 `macos-15-intel`。使用
Intel macOS runner 以避免 GitHub 托管 arm64 队列的容量波动；发布仍构建 amd64 与
arm64，arm64 行为另需在本地 macOS 验证。每个矩阵任务
执行：

1. `gofmt` 检查；
2. `go mod tidy` 后确认 `go.mod`/`go.sum` 无差异；
3. `go vet ./...`；
4. `CI=1 go test -race ./...`；
5. 构建 `bin/jms` 并冒烟 `--version`、`--help`。

CI 不配置任何 JumpServer 凭据、真实配置或系统钥匙串权限。真实 JumpServer、PTY、
rsync 和 tunnel 验收由维护者在授权环境单独运行并记录到
`testdata/acceptance/`（tunnel/`serve`/`stat` 记录到 `TUNNEL_CHECKLIST.md`）；本地 fake
测试只用于协议回归，不是验收证据。Tunnel 真机验收还需要 KoKo 开启 VS Code 隧道/本地端口
转发、真实本地 PTY/rsync/文件与匹配构建的资产 helper；`stat` 必须用固定窗口并在 owner
setup 后测量，写明未运行项。

测试规则、钥匙串红线与真实资源隔离要求以 [DEVELOP.md](DEVELOP.md) 和
[AGENTS.md](AGENTS.md) 为准。任何新增测试都不得依赖用户真实配置、写入真实凭据进入
仓库/日志，或静默跳过失败。

## 4. 兼容性与变更控制

以下都属于公开契约，修改时需要明确动机、兼容性评估、测试和文档：

- 根包 `github.com/GCS-ZHN/jms-cli`（package `jms`）的导出符号及行为；
- CLI 命令、参数、退出码、stdout/stderr 语义与目标语法；
- `tunnel up|status|down`、`serve`、`--via tunnel`（仅 `tunnel`）、`jms stat` 的参数/窗口/
  退出码/输出 schema；tunnel status JSON 字段、`protocol_version`（本地=2，含向后兼容的
  `RenewSession` 请求，仅同构建 owner 使用）与 `helper_protocol_version`（RPC=3）、构建
  身份/能力检查及不接管/不重放语义；`state` 仅 `ready`/`degraded`/`shutting_down`，状态
  只展示隧道自身信息（不含 `auth` 字段，人类输出无 `auth=...`；认证续期失败仅作 owner
  内部待刷新诊断与操作错误原因）；
- 配置路径、v1/v2 YAML 结构、凭据后端选择、迁移与安全删除行为；
- SFTP/ssh-pipe 传输语义及 `auto` 后端的回退/不重试边界。

兼容性规则：

- 遵守语义化版本；破坏性变更只进入新的主版本。Go 的 v2 及以后模块必须使用
  `/v2`（或更高）模块路径，不能在同一导入路径下静默破坏 API。
- 可向后兼容的新功能进入次版本；向后兼容的修复进入补丁版本。
- 废弃接口或行为应先在文档和发布说明中声明，尽可能保留至少一个次版本后再移除。
- v1 配置必须继续可读；v1 → v2 只能显式迁移，不得静默升级或自动降级。
  keyring 配置不得回退为 AES 明文/可解密凭据。
- 不无理由改变全局 `--config`、后端回退、退出码和 CLI 契约。
- Tunnel 与 `stat` 是 CLI-only 扩展；根包公开 API 不增加 tunnel/stat 能力。
  修改 tunnel 协议版本、能力集合、status 字段或 helper 启动协议属于兼容性变更，
  需评估新旧构建/owner 的拒绝与显式停止策略，不得引入静默混版本或自动接管。

## 5. 依赖、工具链与工作流维护

- Go 版本以 `go.mod` 为准（当前 1.27.5）；CI 使用 `setup-go` 的
  `go-version-file: go.mod`。升级 Go 要单独提交，并在 Linux/macOS 上通过完整 CI
  与一次发布快照验证。
- 只添加必要依赖；使用 `go get module@version` 后运行 `go mod tidy`，同时提交
  `go.mod`、`go.sum`，在 PR 中说明用途与许可证影响。
- GitHub Actions 使用明确的已发布主版本标签；GoReleaser 在发布工作流中固定到
  已验证版本（当前 `v2.20.7`）。升级 Actions/GoReleaser 作为独立维护改动，保留
  CI 与 `goreleaser check`/snapshot 证据。
- 不在 CI 中引入需要真实凭据、真实钥匙串或外部个人配置的步骤。新增工作流必须
  设置最小权限、明确权限范围并避免在 tag 发布中执行任意脚本。

## 6. 评审清单

评审者重点确认：

- 行为是否符合目标，是否覆盖错误、取消、超时、并发和资源关闭；
- 是否破坏公开契约、配置 v1 读取或安全边界；
- 是否包含凭据、真实主机信息、日志泄密或未脱敏输出；
- 测试是否真实、稳定、可重复；是否误把 skip/fake 当作真实验收；
- 涉及 tunnel 时：构建身份/RPC 协议/能力是否在发 token 前校验、会话是否只经私有管道交接且
  续期凭据仅存内存且不落盘/不进 argv/env/status/日志、owner 是否不读配置/钥匙串/Web 缓存、
  401/明确认证 403 是否用内存凭据有界续期并只重试原 REST 一次、续期失败后是否经
  owner-only 本地控制端点 `RenewSession` 热替换而不重建 owner/不丢 forward 映射、
  Open 型命令是否仅在操作开始前失败后重试 Open 一次、`forward up`/`tunnel up` 是否主动
  检查内部待刷新诊断后刷新并继续（不调用/不重试 Open）、CLI `tunnelRenewState` 是否先以
  `ListAssets(limit=1)` 轻量已认证 GET 验证新会话、交互命令可 MFA 而 `ssh-pipe` 不读
  stdin、操作是否不重放、取消/down/helper 死亡是否清理
  进程组与本地控制端点、本地控制是否
  仅 owner-only 本地端点（Unix socket 或当前用户 ACL 命名管道+对端 SID，且无本地 TCP）、
  Windows readiness 是否只传非秘密管道名并校验 PID、状态是否不含 token/cookie、helper 是否只绑定 loopback 且不转发
  任意环境变量/不查 `PATH`、daemon 是否以自身编译构建核对请求的 owner/helper 构建与 RPC
  协议、是否只在建立/重建资产链路时按实时 `permed_accounts`/`permed_protocols` 校验账号/
  协议且把权限撤销映射为身份变更而非认证过期、健康链路下所有 `--via tunnel` 操作与
  forward 新连接是否完全不访问 JumpServer API/不创建 token、`state`/`link` 投影（status
  只展示隧道自身状态，不含
  `auth` 字段）与续期失败后的内部待刷新/恢复语义是否正确（不是 tunnel 过期、不阻塞已有流、
  有 forward listener 时不因 idle 退出）、旧 protocol-2 owner 遗留 `state=auth_expired` 是否
  在展示层归一化为 `state=degraded`、
  正在 setup 的 open 是否阻止 idle 抢跑且失败不重置 idle；
  涉及 `stat` 时：窗口/退出码、登录前捕获上界、分页不完整是否报错而非 0、脱敏白名单与未知
  状态是否保留、人类输出是否替换服务端标签控制字符；
- 是否更新了文档、验收记录、许可证/依赖说明（如适用）；
- 涉及 tunnel/forward 数据面、链路复用/重建、helper RPC/建连/背压或权限校验位置时，
  是否按 [AGENTS.md](AGENTS.md) 的“Tunnel/forward 数据面变更强制基准回归”要求在真实
  JumpServer/KoKo 环境完成对比基准，并把 Markdown 报告与可复现脚本随代码一起提交；
  原始结果/日志只保存在本地并被 gitignore，不得提交；是否如实记录 NOT RUN，不得用单测、
  旧报告或 fake 数据声称延迟/吞吐达标；
- 是否完成公开记录脱敏审计：PR diff/正文、代码、脚本、报告、示例和提交信息中不得出现
  真实测试账号/资产账号、密码、OTP/token/cookie/私钥、真实主机名/私有 IP、SSH 用户名、
  密钥路径或真实 config 片段；基准脚本不得内置个人环境默认值；`results/`、`.work/`、
  原始日志等过程文件必须被 gitignore 且不在 PR 中；误提交必须从分支历史清除，真实凭据
  泄漏需按安全事件轮换；
- CI 所需检查是否全部通过，新增工作流是否有最小权限。

## 7. 版本与发布

版本格式为 `vMAJOR.MINOR.PATCH`，必要时使用 `vX.Y.Z-rc.N` 预发布标签。所有正式
发布使用 annotated tag，且只能从 `main` 上的提交创建：

```bash
git tag -a v1.0.1 -m "v1.0.1"
git push origin main
git push origin v1.0.1
```

发布工作流（[.github/workflows/release.yml](.github/workflows/release.yml)）
会验证标签格式、annotated 类型和 `main` 可达性，然后运行单测并由 GoReleaser
构建 Linux/macOS × amd64/arm64 四个 tar.gz 归档、Windows amd64 zip 归档与
`checksums.txt`，创建 GitHub Release。Windows arm64 不在发布矩阵中。
不发布 PyPI、npm、Homebrew、Scoop 或 WinGet。

发布前检查：

1. `main` 与远端同步、工作树干净，普通单元测试和 race 门禁通过；
2. 需要真实环境的变更已完成真机验收并写入对应清单，未覆盖项明确记录；
3. 运行 `goreleaser check` 并通过 `goreleaser release --snapshot --clean --skip=publish`
   验证归档与版本注入；
4. 更新 README 发布状态、兼容性/限制和验收记录；若发布包含 tunnel，确认发布产物带可验证的
   `Version`+`Revision` 构建身份，并核对 `TUNNEL_CHECKLIST.md` 中真机复审结果
   （TUN-12 在 `fb69299`、TUN-13 在 `2f03fb3`、TUN-14 在 `818e1a6` 上完成；`93a46dc`
   的 helper ready 顺序修复以 stress/race 测试复核）与仍在范围内的 NOT RUN 限制；
5. 创建并推送 annotated tag，监控 Release workflow，核对四个归档、
   `checksums.txt` 和产物内 `jms --version`。

已发布的 tag 不可移动或复用；发现缺陷时发布新的补丁版本，并在发布说明中解释。
`v0.1.0`/`v0.2.0` 是 Python 历史标签，永久保留为历史。

## 8. 安全与凭据

- 绝不把真实服务器密码、OTP secret、cookie、Bearer token、配置或私钥写入仓库、
  issue、PR、日志、CI 变量或发布产物。测试只通过环境变量或临时配置提供授权凭据。
- 真实钥匙串只能在真实 HOME、唯一测试服务和精确 ID 下操作；禁止在临时 HOME 下
  访问真实系统钥匙串，禁止批量删除或枚举。CI 中必须跳过且不得先接触钥匙串。
- 安全问题不要公开开 issue；使用仓库的 GitHub Security Advisories 私下报告，
  并附最小化、脱敏的复现信息。
- 处理依赖、工作流或发布凭据时遵循最小权限；不提交 `bin/`、`dist/`、
  `config.yaml`、`.env`、覆盖率产物或任何真实凭据。
- Tunnel 的已认证 API 会话与当前服务器内存续期凭据（username/password/OTP secret）只经
  继承 stdin 私有管道交给本地 owner（仅存内存），不落盘、不进 argv/env/status/日志；owner
  可持有内存凭据做有界 API 登录刷新 bearer，但不读配置/钥匙串/Web 缓存，也不持久化。
  自动续期失败后 CLI 重新 `Login` 得到的新会话与凭据只经 owner-only 本地控制端点
  `RenewSession` 热替换，不重建 owner、不丢 forward 映射、不重放已开始操作；helper 私有
  token 不进入状态/日志/错误；本地控制不使用 TCP，helper 只绑定 loopback。
  daemon 不信任父进程传入的构建身份，而以自身编译的 `Version`+`Revision` 核对请求的
  owner/helper 构建和 RPC 协议；仅在建立/重建资产链路时用已认证 GET 重新校验实时资产权限，
  权限撤销按 `ErrIdentityChanged` 处理而非认证过期；健康链路复用与 forward 数据连接不再
  逐次校验或访问 API；401/明确认证 403 走自动续期/CLI 刷新路径，
  `status`/`down` 不触发刷新。
  真机验收使用用户真实配置时不复制凭据或主机身份到记录；临时 helper 路径/临时 PATH 安装
  只是测试产物，验证前确认不存在、验证后清理；不自动上传 helper 或修改服务端配置。

## 9. 许可证、文档与长期维护

- 仓库根 [LICENSE](LICENSE) 为 MITNC-1.0（SPDX：
  `LicenseRef-MITNC-1.0`）。源码分发和发布归档必须保留该许可证；不得删除、替换
  或弱化其中的许可条件。
- 除非明确声明，提交的贡献按相同的 MITNC-1.0 条款提供；项目不使用 CLA。
  新增第三方依赖必须确认其许可证与再分发要求，并在文档或发布说明中如实记录。
- 维护者负责保持 `main` 绿灯、及时响应安全报告、更新受支持的 Go 版本和工具链，
  并在每个版本后核对 README 发布状态与验收记录。
- 文档语言：README 用英文；DEVELOP.md、AGENTS.md、CONTRIBUTING.md 用中文；
  源码注释和错误文本用英文；`docs/go-tunnel.md` 用中文，验收清单与 `e2e/README.md` 用英文；
  commit message、PR 标题/正文/评论、GitHub Release 说明、tag 说明、changelog 与发布公告
  一律用英文。内部文档可保留中文，但对外协作与发布材料不得使用中文。新增文档遵循同一分工。
