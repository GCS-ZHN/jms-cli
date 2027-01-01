# AGENTS.md

## 项目定位

个人开发的 `jms` CLI + Go 库（`jms` = JumpServer 缩写；项目名
`jms-cli`，规避 JumpServer 官方名称/商标），用于访问
[JumpServer v4](https://docs.jumpserver.org/zh/v4/) 堡垒机资产：远程执行命令、交互式
终端、SFTP 文件传输、rsync 上传桥、可复用 SSH tunnel、当前用户审计快照。

这是**客户端自动化工具，不是 JumpServer 服务器/管理平台/JumpServer 常驻服务**，不实现管理 API。
`jms tunnel` 会在本地按目标启动 owner 进程，并在资产侧临时运行 `jms serve` helper；二者都是
客户端发起、使用结束即退出的组件，不是 JumpServer 服务端组件或通用 daemon。
目标语法：`<asset>[@<server>]`，省略 `@server` 用默认服务器。

支持平台：**Linux、macOS**（amd64/arm64）与 **Windows amd64 客户端**为已发布平台；
Windows 客户端发布为 zip 归档。Windows 资产机、Windows arm64 客户端、Windows 资产侧
helper 明确不支持。真实 Windows 真机验收仍有未完成/待复测项
（`testdata/acceptance/WINDOWS_CHECKLIST.md`、`FORWARD_CHECKLIST.md`、
`TRZSZ_CHECKLIST.md`）；不要把已发布、能编译或部分通过当作全部验收通过。
交互登录要求真实终端：Unix TTY 或支持 VT 输出的 Windows 控制台。

## 当前状态

- 当前代码树是 Go 实现：P0/P1/P2 已落地（配置/认证/SSH/WS/PTY/SFTP/中继/ssh-pipe/
  公开库/发布配置与文档）。Go **v1.2.3** 是当前正式发布版本（v1.2.2 为上一发布，v1.2.1、
  v1.2.0 更早，v1.0.0 是首个 Go 正式发布版本）；CI/CD 已切换为 Go 工作流，当前许可证为
  MITNC-1.0。
- **v1.2.3** 是 tunnel/forward 连接体验的 bugfix release（PR #20，merge `94bffa1`，
  优化提交 `2537f69`）：健康链路成为纯数据面，所有 `--via tunnel` 操作（`exec`/`login`/
  `sftp`/`ssh-pipe` 的每次 Open）与 `forward` 每条新 TCP 连接直接复用既有 SSH/helper
  链路，不再逐操作/逐连接调用 `RevalidateAsset`、访问 JumpServer API 或创建 token；
  仅在建立或重建链路时校验绑定资产与账号/协议，链路 down 时并发操作共享同一个 in-flight
  校验/重建 attempt（含失败结果），会话续期与 `RenewSession` 热替换语义不变。回归测试覆盖
  健康链路上 `exec`/`pty`/`sftp`/`stdio` 与顺序/并发 forward 连接零资产 API、零 token、
  零登录、权限变化仅在重建时观察，以及并发重建失败只触发一次共享校验。真机基准见
  `benchmarks/tunnel-forward/REPORT-post-opt.md`（clean `9d6bcf2`）与
  `REPORT-retest-20270101.md`（clean `1.2.3-dev` + revision `e2deedf`）；两者被测生产
  代码均与 `2537f69` 相同。新建连接首字节 p50 由 v1.2.2 的 102.7/179.7/276.5 ms 降至
  顺序 12.2、8 并发 22.2、16 并发 27.2 ms（全部 0 错误），稳态 64B echo p50 6.58 ms
  （直连 5.27、KoKo 5.97），并补齐 iperf3 单流吞吐、满载 probe 与 sshping；4 流并行仅
  1 轮（偏离至少 3 轮规则，仅作参考；jms 下行 17.0 MiB/s 偏低，不足以判定并行吞吐无
  退化）。顺序残余约 3.6 ms、并发约 10–15 ms，来自每条连接固有的 `direct-tcpip` +
  helper RPC 路径。真机性能基准仅直接覆盖 `forward` TCP 数据面；`exec`/`login`/`sftp`/
  `ssh-pipe` 由共享 fast path 与离线回归覆盖，未做逐命令真机性能对照。原始结果/日志仅在
  本地 `results/`（已忽略）不随发布分发。修复为共享 Go 代码，Linux/macOS 归档与 Windows
  amd64 zip 均包含；Windows 真机未单独复测该优化，最终 v1.2.3 发布产物未另跑基准或真机
  验收。
- **v1.2.2** 是 tunnel helper 查找的 bugfix release：`--serve-command` 裸命令名（默认
  `jms`）在资产 shell 中使用显式常见 `PATH` 前缀（`$HOME/.local/bin`、`$HOME/bin`、
  `/usr/local/bin`、`/opt/homebrew/bin`、`/usr/bin`、`/bin`、`/usr/local/sbin`、
  `/usr/sbin`、`/sbin`）加现有 `PATH` 查找，不依赖资产 shell profile 是否设置用户目录；
  含 `/` 的显式路径按原样执行（不展开 `~`）。真机 TUN-17 验证见
  `TUNNEL_CHECKLIST.md`（helper 仅以裸名 `jms-pathfix` 放在 `~/.local/bin`，非交互 PATH 中
  不存在，新 owner 成功找到并运行）。修复为共享 Go 代码，Linux/macOS 归档与 Windows amd64
  zip 均包含（Windows 资产 helper 仍不支持）。
- **v1.2.1** 是 tunnel Web 会话过期修复的 bugfix release：owner 用创建时经内存交接的
  refresh 凭据自动续期，自动续期失败时下一次复用命令正常 Login 并经 owner-only 本地
  控制端点 `RenewSession` 热替换会话，只重试操作前校验，不重建 owner、不丢 forward 映射、
  不重放已开始操作；`tunnel status` 只展示隧道本身状态（不含 `auth` 字段）。真机验证
  记录见 `TUNNEL_CHECKLIST.md` TUN-16（真实 401 自动续期 + CLI 重登/热替换 + forward 映射
  保留；自然 24h TTL、无 OTP 交互 MFA、`ssh-pipe`/`forward up`/`tunnel up` 主动刷新、
  forward 数据面 401 等子项仍 NOT RUN）。修复位于共享 Go 代码，Linux/macOS 归档与
  Windows amd64 zip 均包含；无 Windows 专属文件改动，Windows 真机会话过期恢复未单独验收。
- **v1.2.0** 是功能版本，包含三个功能 PR：issue #14 的 `jms forward up|status|down`
  （PR #15，owner 持有本地 TCP 监听，连接经 helper RPC 3 的 `tcp` 操作访问资产侧目标，
  本地控制协议 2；真机验收 PARTIAL 7 PASS / 2 PARTIAL / 1 NOT RUN）、issue #13 的交互式
  `login` 本地 trzsz（PR #16，SSH/tunnel 默认启用，`--no-trzsz`/`--download-path`，
  WebSocket 不支持、ZMODEM 未实现）与 issue #9 的 Windows amd64 客户端实现（PR #12，
  发布产物包含 windows/amd64 客户端 zip；资产侧 helper 仍为 Linux/macOS）。发布产物为
  Linux/macOS × amd64/arm64 四个 tar.gz 归档、Windows amd64 zip 与 `checksums.txt`。
- 交互 SSH/tunnel `login` 已默认接入本地 trzsz（`trz`/`tsz`，随 v1.2.0 发布）：通过现有 PTY
  调起本机文件选择器/进度界面并传输，`--no-trzsz` 可关闭，`--download-path`
  可跳过下载选择器；WebSocket 不支持，ZMODEM 未实现。验收记录见
  `testdata/acceptance/TRZSZ_CHECKLIST.md`。
- **v1.1.1** 是 issue #10 的 bugfix release：helper RPC 增加可选协商的 stdin 字节 credit
  背压、按字节有界的环形队列、`FrameStdinClosed` 与写序/取消修正；runtime daemon relay
  改为字节队列；`tunnel up`/`serve` 新增 `--stdin-window SIZE`（默认 1 MiB，32 KiB..64 MiB）。
  真机 TUN-15 在基线 `9fa1da1` 复现真实 KoKo tunnel + 真实 rsync 的慢消费者
  `stdin_overflow`（exit 10），在修复构建 `b3e4d79` 同场景、默认增量递归 1280 文件/160 MiB
  及 `--stdin-window 4MiB` 下均 exit 0 且哈希一致；真实 NFS/68 GB 全树/吞吐基准仍 NOT RUN。
- Windows 客户端（随 v1.2.0 发布，Windows amd64 客户端归档已进入发布产物）：Windows amd64 覆盖配置/认证缓存、SSH/WS 非交互、
  `sftp` 的 Windows 本地盘符/UNC 路径、`exec`/`stat`/`ssh-pipe`、Windows 控制台交互
  `login`（含默认本地 trzsz 过滤、Windows 原生文件选择器和 ExitByteGuard）、
  本地 tunnel owner/client（命名管道 + 当前用户 ACL/对端 SID、LockFileEx、
  daemon 命名管道 readiness）与 `forward`（owner 持有本地 TCP 监听、helper TCP RPC 3）。
  `jms serve` 仍是 Linux/macOS 资产侧 helper。CI 增加 `windows-latest` 的 vet/test/build；
  `.goreleaser.yaml` 发布 windows/amd64（zip）与 Linux/macOS 归档，忽略 windows/arm64；
  真机验收的未完成项仍需如实记录。初轮真机验收
  36 PASS / 7 FAIL / 3 BLOCKED 的详情与后续修复记录在 `WINDOWS_CHECKLIST.md`；
  0f906b48 第二轮结果：WIN-42、WIN-FWD-1..9、WIN-41 PASS，WIN-TRZ 为 5 PASS/2 PARTIAL/
  1 BLOCKED；WIN-13 直连 SSH 远端清理为共享 KoKo/传输限制（`exec --via tunnel` 可清理）、
  WIN-21 诊断已改为检查 `os.Stdin` 实际句柄并增加错误分类（待复测），WIN-34 仍 BLOCKED，
  WIN-TRZ-3/4 原生对话框在受限 UI 会话中仍为 PARTIAL。Windows 上不要使用 Windows rsync
  （含 cwRsync/Cygwin）作为 `jms ssh-pipe` 的 `-e`，改用 `jms sftp` 或 `--via tunnel`。
- **v1.1.0** 包含 tunnel（`tunnel up|status|down`、`serve`、`--via tunnel`）、`jms stat`、
  Web 登录状态缓存与 `skills/jms` 使用 skill，并移除本地 MCP server；公开 Go 库契约未因
  tunnel/stat 变化。设计与协议见 `docs/go-tunnel.md`，真机验收见
  `testdata/acceptance/TUNNEL_CHECKLIST.md` 与 `AUTH_CACHE_CHECKLIST.md`。
- issue 14 的 `jms forward up|status|down` 已随 v1.2.0 发布：owner 持有本地 TCP 监听，
  连接经 helper RPC `tcp` 操作（RPC 协议 3）访问资产侧目标；本地控制协议升到 2。真机验收
  为 PARTIAL（7 PASS / 2 PARTIAL / 1 NOT RUN），证据与未跑项见 `FORWARD_CHECKLIST.md`。
  Windows 客户端使用同一 owner/forward 代码；Windows forward 行为在 0f906b48 第二轮
  真机验收 WIN-FWD-1..9 通过（LAN/跨主机与 ACL/SID 对抗探测等范围排除）。
- Tunnel/stat 最终审阅树为 clean commit `93a46dc`（`fb69299` + helper ready 顺序修复）；
  `fb69299` 含 daemon 自身构建校验、实时资产权限 revalidation、status protocol 字段与
  `--via` help 更新，`TUNNEL_CHECKLIST.md` TUN-12 是在 `fb69299` 上完成的最终真机复审；
  `93a46dc` 的 helper-ready 修复以 stress/race 测试复核，未重跑真机；更早 `27f72d4` 的
  TUN-1..TUN-11 仍作为该 revision 的证据保留。
- `8a36396` 增加当前 owner 的累计操作次数（`pty_count`/`exec_count`/`sftp_count`/
  `stdio_count` 与人类 `operations:` 行）；在 clean `2f03fb3` 构建上以 `1.1.0-dev` 完成
  TUN-13 真机验证，并更新安装为本地 `jms-go` 与资产 `/usr/local/bin/jms` 供手动测试。
- `f6d4a94` 修复 `ssh-pipe` openrsync 目标省略 `@server` 时错误拒绝的问题（与 login 一致使用
  默认 alias）；clean `818e1a6` 以 `1.1.0-dev` 完成 TUN-14 直连与 `--via tunnel` 真机验证，
  并已安装到本机与资产侧供手动测试。
- Python v0.2.0 源码/测试/工具已从主线移除，只保留在既有标签中作为历史；不要在普通任务里
  恢复或依赖 Python 实现。
- 迁移记录：`docs/go-p0.md`、`docs/go-p1.md`；tunnel/stat 实现说明：`docs/go-tunnel.md`；
  验收记录：`testdata/acceptance/CHECKLIST.md`、`P1_CHECKLIST.md`、`TUNNEL_CHECKLIST.md`、
  `FORWARD_CHECKLIST.md`（端口转发，真机 PARTIAL：7 PASS/2 PARTIAL/1 NOT RUN）；
  验收 harness 用法：`e2e/README.md`（当前没有 tunnel/stat live 测试）。
- 架构与实现细节详见 **DEVELOP.md**（中文）；贡献、评审、发布与维护流程详见
  **CONTRIBUTING.md**（中文）；对外 README 为英文。

## 技术栈与命令

- Go **1.27.5+**（`go.mod`）；模块 `github.com/GCS-ZHN/jms-cli`；根包 `jms` 是公开库门面。
- 依赖：Cobra、x/crypto/ssh、x/term、gorilla/websocket、pkg/sftp、pquerna/otp、
  zalando/go-keyring、trzsz-go（本地交互传输过滤器）、go.yaml.in/yaml/v3、x/sys；
  Windows 本地控制管道使用
  `github.com/Microsoft/go-winio`（仅 Windows 平台代码引用）。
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
# Makefile 便捷入口：make build|fmt|fmt-check|vet|test|test-race|e2e-fake|windows-compile-check|snapshot|check
# make windows-compile-check 只做 Windows 交叉构建/vet/测试包编译，不执行 Windows 测试。
```

## 架构速查

- `cmd/jms/`：入口，只做 `cli.Run` → `os.Exit`。
- 根包 `jms`（`jms.go`/`config.go`/`auth.go`/`terminal.go`/`transfer.go`/`errors.go`）：
  公开门面；不读 stdin、不提示、不打印、不装信号、不改 slog。导出签名不得暴露 internal 类型。
- `internal/cli/`：Cobra 命令、flag、隐藏 `--config`、交互提示、输出、退出码；不含协议知识。
- `internal/config/`：路径、YAML v1/v2、AES、钥匙串、迁移、原子写（Unix `0600`；
  Windows 使用 `%APPDATA%` 与当前用户 profile/ACL）。
- `internal/authcache/`：Web 登录状态缓存、随机本地密钥加密、跨进程锁与清理代次。
- `internal/jumpserver/`：双重登录、MFA、资产、连接 token、HTTP 重试、脱敏；`handoff.go`
  负责内存 API 会话与内存续期凭据交接（脱敏、不读写 Web 缓存），`audit.go` 提供用户范围
  只读审计分页，`assets.go` 的
  `RevalidateAsset` 用已认证 GET 校验实时 `permed_accounts`/`permed_protocols`，权限缺失为
  `ErrAssetPermission`。
- `internal/transport/`：`Terminal`/`InteractiveTerminal` 契约、后端注册表、`auto` 序列；
  `ssh/` 与 `ws/` 在 `init` 自注册（CLI 与根包需空白 import）；`internal/console/` 共享
  raw mode/Ctrl+]/resize/终端恢复，Unix 用 poll/SIGWINCH，Windows 用 Win32 控制台句柄、
  `ReadConsoleInputW` 事件翻译、Go 控制台 Unicode 输出与 VT 处理标志（不修改代码页），
  跟踪远端 DECCKM/DECKPAM 并支持 F1–F12，在所有退出路径恢复控制台模式；
  Windows 要求真实控制台 stdin/stdout，重定向交互输入输出会明确拒绝。
  Windows 的 Ctrl+C 作为远端字节，Ctrl+Break 是控制台控制事件，只能本地取消（help 已说明）。
- `internal/transfer/`：并行分块 SFTP 引擎、md5 校验/坏块重试、split-files 合并、chroot、
  远程中继；`internal/bridge/`：ssh-pipe 单通道 stdio 桥；两者都有供 tunnel 复用的
  进程/SFTP 连接缝，直连语义不变。
- `internal/buildinfo/`：工具构建身份 `Version`+`Revision`（Go build metadata），tunnel 参与者
  严格比较；裸 `dev` 无 revision 不可建立身份。
- `internal/tunnel/rpc/`：有界版本化帧 RPC（`exec`/`pty`/`stdio`/`sftp`/`tcp`）、进程组清理、PTY
  终端环境白名单；`internal/tunnel/helper/`：资产侧 `jms serve` 与 version-first 启动协议
  （先在内存发布 ready 状态再写 ready 行、写失败回滚）；
  `internal/tunnel/runtime/`：本地 owner、平台本地控制端点（Linux/macOS 是 owner-only
  Unix socket；Windows 是当前用户 ACL 的命名管道并对端校验进程 SID）、目标锁
  （flock / LockFileEx）、idle/pending open、daemon 自身编译构建校验（`RunDaemon(version)`）、
  仅建链/重建时的实时权限 revalidation、健康链路纯转发复用、内存凭据有界续期与
  `RenewSession` 热替换、SSH/helper 链路与
  direct-tcpip 操作；`forward` 的本地 TCP 监听、映射生命周期与 helper TCP RPC 通道也在
  runtime。Unix readiness 走继承 fd 3，Windows 走
  父进程创建的随机命名管道，名称经非秘密环境变量传递，配置/session 仍只走 stdin。
- `internal/stat/`：`jms stat` 的窗口校验、完整分页证明、字段白名单脱敏、摘要/JSON。
- `e2e/`：黑盒测试真实 CLI 进程，`JMS_E2E=1` 门控；当前**没有** tunnel/stat live 测试；
  `testdata/acceptance/`：夹具与验收记录（含 `TUNNEL_CHECKLIST.md`）。

## CLI 契约要点

- 命令：`config add|list|remove|set-default|migrate`、`ls`、`exec`、`login`、`sftp`、
  `ssh-pipe`、`stat [server]`、`tunnel up|status|down`、`forward up|status|down`、`serve`、
  `cache status|clear`；
  全局 `-l/--log-level`、`-v/--version`、隐藏 `--config PATH`。
- 退出码：0 成功；1 运行/配置/认证/连接错误；2 用法错误；`exec` 与 `ssh-pipe` 透传远端
  退出码 N。`login` 正常结束/shell 关闭/Ctrl+] 为 0，非 TTY 为 1。`stat` 的非法时间/
  反向窗口/未来上界（逻辑错误）为 1，非法分页参数/时区/未知 flag 为 2，且都在访问配置/
  网络前失败；认证/API/不完整分页为 1。
- 认证日志不得在缓存命中时打印“正在登录”的 INFO；真实初始认证才打印
  `Authenticating to JumpServer`（带 `api_login`/`web_login`），后续恢复打印
  `Reauthenticating JumpServer session`（带 `reason`）。
- 后端：`-b auto|ssh|ws`（`websocket` 是 `ws` 别名），`auto` 只在连接建立阶段 SSH→WS
  回退；命令发出后绝不重试/切换/重发。WS 输出是合并流（无独立 stderr），会清理 ANSI/换行。
- `--via`：只接受 `tunnel`；其他值是用法错误（exit 2）。`exec`/`login` 的 `--via tunnel`
  不能与显式 `-b/--backend` 组合；tunnel 拥有传输，不重试/重放已开始的操作。当前
  `exec --help`/`login --help` 已说明冲突与 login 环境来源，`ssh-pipe --help` 已说明
  `--via tunnel` 须在目标前且不读 MFA 提示。
- `exec` flag 只在目标前解析；目标后的全部 token（包括 `-` 开头和 `--`）原样作为远端命令。
- `sftp` 默认 `-j 4`、`--policy full`、`--split-policy seek`、`--chroot ./`、md5 校验开启；
  方向自动识别（上传/下载/远程中继）；状态写 stderr，成功一行摘要写 stdout。`--via tunnel`
  为每个远端端点复用 tunnel，保持并行/分块/md5/重试/chroot 规则；同资产 relay 复用 owner。
- `ssh-pipe`：jms 选项只在第一个位置参数前解析；`-l` 是资产 flag（全局日志级别放在
  `ssh-pipe` 之前或用 `--log-level`）；`--via tunnel` 必须在目标前；stdout 只承载 rsync
  协议字节；不注入 MFA 提示回调（首次创建 tunnel 也不弹 MFA，仅用已配置 OTP）。
  openrsync 目标的 `[<asset>@]<server>` 与 login 一致：单个 `<asset>` 使用默认 JumpServer
  alias，`<asset>@<server>` 才显式指定；classic `-l <asset> <server>` 仍带独立 server 参数。
- `--version` 输出 `jms version <value>`，值来自根包 `jms.Version`（默认 `dev`）。Tunnel 还需
  可验证的源码 revision（`buildinfo`）；裸 `dev` 无 revision 不能建立 tunnel。
- `tunnel`：`up [flags] <asset>[@<server>]`、`status [target]`、`down [--all] [target]`；`up`
  的 flag 为 `--account`、`--protocol`（须解析为 ssh）、`--serve-command`（默认 `jms`）、
  `--sftp-server`（绝对路径）、`--stdin-window`（默认 1MiB，32KiB..64MiB）、`--idle-timeout`
  （默认 30m，0=永不过期）、`--json`；`status`
  为 `--account`/`--protocol`/`--json`；`down` 为 `--all`/`--account`/`--protocol`。`up`/
  `status`/`down` 的人类输出与 JSON 字段以实际 `--help`/`internal/cli/tunnel.go` 为准；状态
  含 daemon/helper/client 版本+revision、`protocol_version`（本地线协议=2）、
  `helper_protocol_version`（资产 RPC=3）、`compatible`、本地 `pid`、单调 `uptime` 与
  `uptime_seconds`、资产侧 `serve_pid`/`port`、`active_operations`、`idle_*`、`capabilities`、
  `pty_count`/`exec_count`/`sftp_count`/`stdio_count`（当前 owner 自启动以来已开始的高层
  CLI 操作累计数；一次 sftp 传输多通道只计一次，内部 SFTP 验证 exec 不计数，失败取消不回滚）。
  人类输出 daemon 行 protocol=2、helper 行 protocol=3；状态/`down` 不登录、不建资产会话、
  不重置 idle；不暴露 token/cookie。状态只展示隧道自身信息，**不包含 `auth` 字段**，人类输出
  也没有 `auth=...`；`state` 仅 `ready`/`degraded`/`shutting_down`。认证续期失败仅是 owner
  内部“待 CLI 刷新”诊断与操作错误原因（可恢复、不是 tunnel 过期，不移除 owner 或已有
  forward listener/映射；link 保持 degraded 直到下一次带新会话的重建成功，续期本身不拆除
  已开始数据流），
  不进入状态展示；旧 protocol-2 owner 上报的遗留内部 `state=auth_expired` 在 CLI 展示层被
  归一化为 `state=degraded`，不把认证状态显示为隧道状态。人类另有
  `operations: pty(logins)=N exec=N sftp=N stdio=N` 行。
  `--serve-command` 的裸命令名（默认 `jms`）在资产侧使用显式常见 `PATH` 前缀
  `$HOME/.local/bin:$HOME/bin:/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin`
  加现有 `PATH` 查找，不依赖资产 shell profile 是否设置用户目录；含 `/` 的显式路径按原样
  执行（不展开 `~`）。这补充了 v1.2.1 之后的小 bug fix（helper 自动查找）。
- `forward`：`up -L [bind:]lport:host:rport TARGET`（默认绑定 127.0.0.1、本地端口可为 0、
  `--foreground` 随控制会话撤销、`--max-connections` 默认 64）、`status [TARGET] [--json]`、
  `down [--local ADDR:PORT] TARGET`/`--all`。映射由 owner 持有，跨 CLI 退出存活；健康
  链路直接经 owner 的 helper RPC `tcp` 操作从资产侧连接目标，不再逐连接复查权限、访问
  JumpServer API 或创建 token；只有链路未建立/已断开需重建时才校验绑定资产。KoKo 的 SSH
  channel EOF 不能可靠表达 TCP 半关闭，因此由 helper 使用真实 TCP socket 和显式 RPC EOF
  帧完成双向半关闭。`forward down` 移除映射并关闭其连接但不停止 owner；`tunnel down` 一并停止。
  非回环监听必须显式并显示为暴露。状态新增 `forward_listeners`、`forward_count`，转发
  连接以 `forward` active kind 计数。helper RPC 升至 3，新增 `tcp` 操作和输出 EOF 帧。
  认证暂时失败（owner 内部待刷新）不会清除映射或监听，也不因 idle 停止持有 listener 的
  owner；下次复用操作刷新会话后映射继续可用。
- `serve`：资产侧 helper（`--listen` 默认 `127.0.0.1:0`、`--protocol` 默认 3、
  `--sftp-server`、`--stdin-window` 默认 1MiB、`--max-connections` 默认 16；tunnel 启动时传 64）。只接受 loopback；
  stdout 只走 announcement→token prompt→ready 启动协议，先宣告 build/protocol/能力、校验
  通过后才接收私有 token；退出时清理活跃 session/进程组。正常由 owner 启动，不是通用服务。
- `stat`：`stat [server]`（可带或不带 `@`）；flag `--since`/`--until`/`--timezone`
  （默认 `Asia/Shanghai`）/`--json`/`--page-size`（默认 1000，1..1000）/`--max-pages`
  （默认 20，1..10000）。半开窗口 `[since, until)`；省略 since 为时区当天午夜、until 为
  登录前捕获的当前时间；`since < until <= 捕获时间`。只读当前用户 `/api/v1/terminal/my-sessions/`
  （`date_start`）与 `/api/v1/audits/my-login-logs/`（`datetime`），不打开资产会话；分页不完整/
  漂移/失去重叠/超预算返回错误而非 0；JSON 固定白名单脱敏；人类摘要提示审计会话不是底层
  SSH 认证次数，并把服务端提供的账号/host/资产标签中的控制字符替换后再输出。`jms stat`
  自己的登录在快照上界之后，不含在窗口内。

## JumpServer 协议要点（Go 实现）

1. **双重认证**：`POST /api/v1/authentication/auth/` 取 Bearer；`GET`+`POST /core/auth/login/`
   取 `jms_sessionid` cookie（缺 cookie 即失败）。默认先复用加密缓存中的 Bearer/cookie；
   只补缺失或已过期部分，API 认证拒绝和明确的 cookie 认证拒绝最多恢复并重试一次。
2. **MFA**：同时检查 `code == "mfa_required"` 与 `error == "mfa_required"`；有 OTP secret 自动
   TOTP，否则注入 `MFAProvider`；challenge 走 `/api/v1/authentication/mfa/challenge/`；无
   secret 且无 provider 返回 `ErrMFARequired`，库绝不读 stdin。
3. **连接 token**：KoKo SSH 端口 2222，`JMS-{token.ID}` / `token.Value`；SSH 终端/SFTP 用
   `protocol="ssh"` + `connect_method="web_cli"`，SFTP 用 `web_sftp`；token 一次性且每次新建。
4. **WS 终端**：`/koko/ws/terminal/`（不是 `/koko/ws/token/`），带 session cookie；输出为二进制
   帧、输入文本帧；marker 协议提取输出与远端退出码；应用层 JSON PING 保活（不用 WS opcode
   0x9）；失步/超时/取消后关闭终端；合并 stdout/stderr。握手只有明确拒绝 cookie（不是
   token、CSRF 或普通权限 403）时才完整重认证（先 API/MFA 再表单登录）并换新 token
   重试一次。表单登录自身可能要求 MFA，不能假设只重提表单即可建立 Web 会话。
5. **SSH keepalive 30s**；**HTTP 重试**覆盖连接失败/超时与 502/503/504（total=3、backoff
   0.5s）。启用认证缓存时 401 或明确的认证 403 先刷新 Bearer 并重试原请求一次；
   其他非 2xx→`*APIError`，不因认证恢复而重放超时或结果不明的请求。
6. **快速退出竞态**：立即非零退出的远端命令可能丢失 stdout/stderr（KoKo 上游转发尽力而为），
   退出码可靠；不要把它伪装成实现 bug，也不要靠 fake 结果宣称已解决。
7. **审计端点**：`stat` 只读当前用户 `/api/v1/terminal/my-sessions/`（`date_start`）与
   `/api/v1/audits/my-login-logs/`（`datetime`），带认证、`display=1`、最新优先
   （`order=-<字段>`）、limit/offset 分页；页重叠、`count` 漂移、`next`、页预算都要验证，
   不完整即报错。审计会话不等同底层 SSH 认证次数；创建 tunnel owner 始终产生一条资产
   shell 会话，`Login` 实际认证时还会产生平台登录。Web 缓存在暖状态时可能省去后者，
   因此零平台登录不单独证明 tunnel 复用；未发生会话过期/恢复时，复用操作不应增加资产会话
   或平台登录。自动续期或 CLI 刷新会话会新增一条平台登录日志，但不应重建 owner 或新增资产
   会话。
8. **Tunnel 协议与前置**：KoKo 需 `ENABLE_VSCODE_SUPPORT` 与 `ENABLE_LOCAL_PORT_FORWARD`；
   owner 复用一条 KoKo SSH 连接（一个一次性 token）、在无 PTY 登录 shell 中运行 `jms serve`，
   每操作开一条 `direct-tcpip` 到资产 loopback helper。helper 先 announce（build/startup
   protocol/RPC protocol/能力）→ 校验后 owner 才发私有 256-bit token → helper 绑定 loopback
   并 ready（真实 serve PID/port）。工具构建必须 `Version`+`Revision` 相等、RPC 协议 3、
  所需能力齐全；本地 CLI/owner 线协议为 2。混版本、旧 Python 实现、不匹配 owner 一律拒绝/
   不接管（可用同一本地线协议的构建/匹配构建显式 down 或等 idle）；无自动 helper 上传或
   服务端改动。隐藏 daemon 由 `RunDaemon(buildVersion())` 以自身编译版本计算构建身份；在恢复
   会话/建立资产链路/绑定 socket 前，要求自身构建等于请求的 owner/helper 构建且 RPC 协议=3，
   不匹配直接 incompatible readiness 失败（无 API/socket），被替换的 daemon 不能冒充旧构建。
9. **仅建链/重建时实时资产权限 revalidation**：owner 只在建立或重建 SSH/helper 链路时调具体
   session 的 `RevalidateAsset`，只做已认证 GET（资产搜索 + 详情），要求绑定账号仍在
   `permed_accounts`（alias 或 username）且协议仍在 `permed_protocols`（大小写不敏感）；
   空列表保留 `@INPUT`/`ssh` 回退。`ResolveAsset` 的非空 override 只是回填，不能证明权限。
   权限撤销返回 `ErrAssetPermission`，owner 映射 `ErrIdentityChanged`；401/明确认证 403 进入
   下面的会话续期/CLI 刷新路径，不再永久锁存为不可恢复状态并拒绝后续操作。链路健康时，
   所有 `--via tunnel` 操作（`exec`/`login`/`sftp`/`ssh-pipe` 的每次 Open）与 `forward` 的每条
   新 TCP 连接都直接复用既有链路，是纯数据面流量：不调用 `RevalidateAsset`、不访问
   JumpServer API、不创建连接 token；权限撤销/会话过期只在下一次链路重建时被观察到。这与
   SSH 直连/KoKo 的会话级授权语义一致，不得把权限校验重新加回每个数据连接。链路 down 时
   并发操作共享同一个 in-flight 建链校验/重建 attempt 及其结果（成功或失败），不会因连接
   突发而串行重复校验。
10. **Tunnel 会话续期与热替换**：创建 owner 时前台 `Login` 一次；`SessionState` 额外携带当前
    服务器的内存续期凭据（username/password/OTP secret），只经继承 stdin 私有管道、仅存内存，
    不落盘、不进 argv/env/status/日志；owner 不读配置/钥匙串，也不读写 Web 认证缓存。建链/
    重建时 `RevalidateAsset` 与 `CreateConnectionToken` 遇 401 或明确认证 403 时，owner 复用
    `autoRefresh` 用内存凭据做有界 API 登录（有 OTP secret 自动 TOTP；不重做表单登录/cookie）
    并重试原 REST 请求一次；成功则继续。健康链路不会因这些 API 校验失败而被拆除；权限变化
    只在重建时拒绝，绝不重放已开始命令。
    自动续期失败时 owner 只在内部记录“待 CLI 刷新”的可恢复诊断，并把认证错误返回给本次
    操作；该诊断不进入 `tunnel status`/`tunnel up --json` 或人类输出，不表示 owner 失效，
    不移除已有 forward listener/映射；link 保持 degraded 直到下一次带新会话的重建成功。
    恢复分两条路径：Open 型命令（`exec`/`login`/`sftp` 的
    `--via tunnel`、`ssh-pipe --via tunnel`）在操作开始前 Open 返回认证失败后执行正常
    `Login`（`exec`/`login`/`sftp` 可交互 MFA；`ssh-pipe` 仅非交互 OTP/cache，不读 stdin），
    经 owner-only 本地控制端点以 `RenewSession`（本地协议 2 下向后兼容的新增请求，仅对同构建
    owner 使用）热替换会话，再仅重试操作开始前的链路重建/Open 一次；`forward up`/`tunnel up` 不
    调用 Open，复用 owner 时检查其内部待刷新诊断，若存在则先执行正常 `Login`（可交互 MFA）
    → `RenewSession` 热替换，再继续添加映射/返回状态，若不存在则直接继续。两条路径都不重建
    owner、不丢 forward 映射、不重放已开始命令。CLI 的 `tunnelRenewState` 在 `Login` 后先做
    一次轻量已认证 GET（`ListAssets`，`limit=1`）验证，确保暖缓存中“尚未本地过期但已被服务端
    拒绝”的 Bearer 触发正常有界恢复（交互命令此时会提示 MFA），再把新 `SessionState` 交给
    owner。复用 owner 时若待刷新诊断已存在，CLI 也可能在 Open 前主动刷新；Open 阶段才暴露
    的拒绝走 Open 失败重试路径。成功恢复后清除内部待刷新诊断。`state` 仅
    `ready`/`degraded`/`shutting_down`；状态只展示隧道自身信息，不包含 `auth` 字段，人类输出
    没有 `auth=...`。存在 forward listener 时即使认证暂时失败也继续持有 owner、不因 idle
    退出。`tunnel status`/`down`、`forward status`/`down` 仍只读/不登录、不触发刷新。本地
    `protocol_version` 仍为 2（含向后兼容的 `RenewSession`，仅同构建 owner 使用），helper RPC
    协议仍为 3。

## 凭据与安全红线

- 只存 `config.yaml`；路径：`$XDG_CONFIG_HOME/jms/config.yaml`（设置时，macOS 也优先），
  否则 macOS `~/Library/Application Support/jms/config.yaml`、Linux
  `~/.config/jms/config.yaml`、Windows `%APPDATA%\jms\config.yaml`（忽略 XDG，APPDATA
  缺失则失败）。不自动发现 `./config.yaml`，不支持 `.env`；`--config PATH` 显式指定；
  写入原子；Unix 为 `0600`，Windows 依赖当前用户 profile/ACL 边界而非伪造 POSIX mode。
- schema v2（`version: 2.0`）：每服务器随机持久 `id`、`host`、`username`、
  `credential_backend: keyring|aes`；keyring 模式 YAML 不写密钥；AES 模式写 `enc:v1:` 密文。
  v1 可读，`config migrate` 显式升级。**v2 keyring 配置 Python v0.2.0 读不了**，迁移不可随意回退。
- 默认 `--credential-backend auto`：钥匙串优先，失败回退 AES 并给非敏感 warning；`keyring`
  强制失败；`aes` 强制文件加密。读取按记录的 backend，不自动降级。`Load`/`config list`
  只读元数据，不碰钥匙串。
- 钥匙串：服务 `jms-cli`，账户 `<id>:password`、`<id>:otp`，`id` 随机且与 alias/host 无关。
  更新时先写新 ID，原子提交 YAML 后再删旧 ID；清理失败只 warning。
- **删除只精确按当前记录的 ID 删这两个账户**；禁止 `DeleteAll`、按服务枚举、按 alias/host
  匹配、批量删除。没有批量删除命令；`config remove` 一次一个 alias，默认确认（`-y` 跳过）。
- AES 是 PBKDF2(host|username)+AES-256-GCM 的文件保护，只是随意泄露防护，不等同钥匙串。
- Web 认证状态单独缓存在用户缓存目录的 `jms/auth`：随机本地密钥 + AES-256-GCM，文件
  `0600`、目录 `0700`（Unix），Windows 使用 `%LOCALAPPDATA%\jms\auth` 并设置/验证仅当前
  用户、SYSTEM、Administrators 的受保护 DACL，拒绝重解析点；跨进程锁 Unix 用 flock，
  Windows 用 LockFileEx。不写配置、不保存密码/OTP/连接 token；记录损坏视为未命中。清理
  使用代次防止并发登录写回；`cache clear` 只删本机认证缓存，不碰配置、钥匙串或已打开会话。
- **真实钥匙串红线**：绝不在临时 `HOME` 下调用真实系统钥匙串（macOS 会弹钥匙串对话框）；
  真实测试保留真实 HOME、用临时 `--config` + 唯一测试服务/alias，只清理自己记录过的精确账户；
  CI/无桌面会话时 Skip 且在接触钥匙串前跳过；fake keyring 只测错误分支，不作验收。
- **Tunnel 凭据/会话红线**：创建 owner 时前台 `Login` 可能认证/MFA（可能命中独立的 Web
  认证缓存）；交接的 API 会话与当前服务器内存续期凭据（username/password/OTP secret）只经
  继承 stdin 私有管道、仅存内存，不落盘、不进 argv/env/status/日志；owner 可持有内存凭据并
  自动进行有界 API 登录刷新 bearer（配置 OTP secret 时自动 TOTP；不重做表单登录/cookie），
  但仍不持久化密码/token、不读配置/钥匙串、不读写 Web 缓存。自动续期失败后，CLI 重新
  `Login` 得到的新 `SessionState` 与凭据只经 owner-only 本地控制端点热替换给 owner；
  不重建 owner、不丢 forward 映射、不重放已开始命令。
  daemon 以自身编译构建核对请求的 owner/helper 构建与 RPC 协议，不信任父进程提供的身份；
  仅在建立/重建链路时按实时权限列表校验绑定账号/协议，权限撤销按 `ErrIdentityChanged` 处理而非
  当作认证过期；健康链路的所有操作与 forward 新连接不再逐次校验/访问 API/创建 token；
  401/明确认证 403 走自动续期/CLI 会话刷新路径，不再永久锁存为不可恢复状态
  （续期失败只作 owner 内部待刷新诊断与操作错误原因，不进入 status）。helper token 只走
  helper shell stdin 与 RPC `HELLO`；
  本地控制只用 owner-only 本地端点（Unix socket；Windows 为当前用户 ACL 的命名管道并校验
  对端 SID，均不建本地 TCP 控制面）；只有用户显式 `forward up` 的映射才由 owner 绑定本地
  TCP 数据监听，默认回环、非回环显式告警，helper 只绑定 loopback；Windows readiness 管道
  只把随机非秘密名称放环境变量，配置/session 仍只走 stdin 且校验父/子 PID；不转发任意本地
  环境变量（仅固定终端白名单），sftp-server 不查 `PATH`/不经 shell。状态/错误/日志不含
  token/cookie。真机验收使用用户真实配置时不复制凭据；临时 helper 路径（如
  `/tmp/jms-tunnel-e2e-2359`、`/tmp/jms-tunnel-e2e-mismatch`、`/tmp/jms-tunnel-e2e-final`、
  临时安装到资产 PATH 的 `jms`）是测试产物、不是产品路径，验证后清理。
- 凭据只通过 `JMS_TEST_*` 环境变量或临时配置进入测试；**绝不写入仓库、提交、argv、日志、
  输出或 shell 历史**；错误和工具结果必须脱敏。测试用非真实占位凭据。
- **基准与公开记录脱敏红线**：提交到仓库、PR 标题/正文/评论、commit message、测试日志、
  基准报告、脚本和示例中的环境信息必须脱敏，不得包含真实测试账号/资产账号/资产别名、
  密码、OTP secret、Bearer/cookie/token、私钥、真实主机名、私有/内网 IP、SSH 用户名、
  密钥文件名、真实 config 片段或其他可识别环境路径。基准文档统一使用 `<asset>`、
  `<asset-host>`、`<ssh-user>`、`<asset-account>`、`<identity-file>`、`<asset-home>` 等
  占位符；基准脚本不得把个人主机、用户名、资产名或密钥路径写成默认值，必须从显式 CLI
  参数、环境变量或用户本地 config 在运行时读取。`results/`、`.work/`、原始 JSON/日志、
  抓包、临时证书/密钥、askpass/解密运行产物等过程文件必须由 `.gitignore` 忽略，禁止用
  `git add -f` 或随 commit/PR 分发。提交前必须审计当前 PR diff、待提交文件与 PR 描述
  （检索真实主机/IP/用户名/账号/密钥路径/凭据模式）；一旦误提交，必须在合并前从分支
  工作树和提交历史中清除（必要时 force-push 重写该 PR 分支并更新 PR），不能只用后续
  commit 删除；若暴露密码/OTP/token/私钥等真实凭据，必须按安全事件立即轮换并评估影响，
  不得隐瞒或淡化为普通格式问题。

## 测试与验收规则

- 真实证据优先：验收必须用真实授权的 JumpServer/KoKo、真实本地 PTY、真实本地文件/rsync、
  桌面真实钥匙串（隔离）。“本地假服务/内存传输/注入 fake”只用于协议回归，**不得作为验收
  证据**；不得伪造通过。
- **SKIP 不是 PASS**：缺凭据/无钥匙串/无桌面会话导致的跳过记为 BLOCKED/NOT RUN；真实失败记
  FAIL 并保留脱敏错误；不要用 fake 结果替代。
- 条件门控：`e2e` 整包由 `JMS_E2E=1` 启用（否则惰性）；真实测试需 `JMS_E2E=1` +
  `JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET`；`TestSystemKeyringIntegration` 在桌面默认运行，
  CI/CD、Linux 无 D-Bus 或预检失败时跳过；`TestLiveConfigAddInteractiveKeyring` 需非 CI +
  实时凭据，只由负责人在真实 HOME 桌面按需运行。
- CI 不配置服务器凭据，`CI=1` 让钥匙串测试跳过；e2e 惰性。普通单测不得依赖网络/真实账号/
  真实钥匙串/用户配置/用户认证缓存；缓存测试必须注入临时目录。
- 传输/交互测试：只清理本次生成的精确唯一远端路径；PTY/子进程必须有超时上限并能在失败时
  被杀死；失败/取消路径必须恢复本地终端；不得触碰既有数据或用户生产配置。
- Tunnel/stat 测试：包级 `internal/tunnel/{rpc,helper,runtime}` 与 `internal/stat`/CLI 测试为
  离线回归（真实本地 PTY/子进程/Unix socket、本地 fake KoKo 绑定 `127.0.0.1:2222`，端口占用
  则 skip；fake 会话/httptest 等），**不是验收证据**；当前 `e2e/` 无 tunnel/stat live 测试，
  不要虚构。真实 tunnel/stat 验收必须用真实 KoKo（开启 VS Code 隧道/本地端口转发）、真实
  本地 PTY/rsync/文件与匹配构建 helper；固定 `stat` 窗口须在 owner setup 之后包围复用操作，
  核对分页完整证据，不能拿单次空窗口证明一般正确。记录在 `TUNNEL_CHECKLIST.md`，写明 NOT RUN。
  重点回归：`internal/jumpserver/revalidate_test.go`（实时权限通过/撤销/空列表回退，
  ResolveAsset override 非证明）、`internal/tunnel/runtime/daemon_identity_test.go`（daemon
  自身构建/协议不匹配时无 API/socket）、`runtime_unit_test.go`（权限撤销映射
  `ErrIdentityChanged` 且不锁存 auth expiry）；健康链路复用回归还须覆盖 `exec`/`pty`/
  `sftp`/`stdio` 与 forward 新连接（含并发连接）零资产 API、零 token、忽略后续权限变化，
  只有链路重建时才重新校验并可能失败；链路 down 且校验失败时并发请求共享一次校验
  （singleflight，含失败结果）；401/明确认证 403 自动续期成功、
  自动续期失败返回认证错误并记录内部待刷新诊断（不进入 status）但保留 owner/forward 映射、
  下一次重建经 `RenewSession` 热替换会话后继续且不重建 owner/不丢 forward 映射、
  `ssh-pipe` 不交互、不重放已开始操作、`status`/`down` 不触发刷新。真实会话过期恢复项见
  `TUNNEL_CHECKLIST.md` TUN-16（**PASS**：真实 401 owner 自动续期、CLI 重新 Login +
  `RenewSession` 热替换、owner/helper PID 与 forward mapping 保留、status 无 `auth`、旧
  protocol-2 owner 归一化；自然 24h TTL、无 OTP 交互 MFA、`ssh-pipe` 真机 401、`forward up`/
  `tunnel up` 主动刷新、forward 数据面 401、活跃 stream 跨过期仍 NOT RUN）。
  端口转发回归覆盖映射绑定/回滚、持久与前台
  生命周期、独立 TCP 半关闭、owner 退出清理，以及 fake KoKo 下的 helper TCP RPC 通道（不是验收）。
  真机端口转发验收按 `FORWARD_CHECKLIST.md` 记录，未执行项保持 NOT RUN。
  测试记录：`fb69299` 上完整 `go test ./...`
  与 `CI=1 go test -race ./...` 通过（负责人）；`fb69299` 曾暴露 helper ready 顺序竞态，已在
  `93a46dc` 修复（先发布内存 ready 再写 ready 行、写失败回滚），并以
  `TestHelperStartupSequenceAndShutdown -count=20` 与 helper race `-count=2` 重测通过
  （负责人及 docs author 均复核）；仍只是本地回归。
- 记录到对应的 `testdata/acceptance/*CHECKLIST.md`，并同步 `e2e/README.md`（如命令/门控有变）。
- **Tunnel/forward 数据面变更强制基准回归**：后续任何调整只要涉及 tunnel/forward 建立后的
  数据路径或可能改变其延迟/吞吐/行为，就必须执行真实环境对比基准，不能只跑单测、race 或
  引用旧报告。触发范围包括但不限于：`internal/tunnel/runtime/` 的 `ensureLink`、权限
  revalidation/认证恢复位置、`handleOpen`、`serveForwardConn`、`bridgeForward`、
  `ssh_opener`/`direct-tcpip` 建连、forward 监听与映射生命周期、`RenewSession` 热替换；
  `internal/tunnel/rpc/` 的帧/握手/半关闭/stdin credit 背压；`internal/tunnel/helper/`
  的启动或 TCP/stdio 数据路径；CLI `--via tunnel`/`forward` 的传输、连接复用或默认窗口
  调整；以及其他会改变每连接/每操作路径的重构或配置变更。基准必须使用真实授权的
  JumpServer/KoKo、真实资产与匹配构建 helper，在相同目标、相同时间窗内严格串行、轮换
  路径顺序并至少重复 3 轮，对比 jms forward、直连资产 SSH 转发，并保留 raw 与官方 KoKo
  转发作为参照。必须测量并报告：新建连接到对端首字节延迟（顺序、8 并发、16 并发，
  p50/p95/最大值/错误数）与稳态 64B echo RTT（p50/p95）；若改动涉及吞吐、窗口/背压、
  并发流或大数据传输，还必须测量 iperf3 吞吐、并行流与满载 probe 延迟（或等价严格指标）
  及 sshping 等相关项。验收标准：jms 新建连接与稳态延迟必须与直连 SSH 同量级、不得出现
  用户可感知的额外延迟，不得重新引入每连接/每操作的权限校验、JumpServer API 或 token
  开销；残余毫秒级差距须在报告中说明来源。若某项因链路/环境失败未完成，保留脱敏失败
  日志与元数据并明确标为 NOT RUN，不得用旧报告、fake 或推测数据替代，也不得声称该项达标。
  每次基准必须把 Markdown 报告（含被测构建 Version+Revision、命令、环境、结果表、残余
  差距、NOT RUN 项与清理记录）写入 `benchmarks/tunnel-forward/`（优化前基线
  `REPORT.md`、优化后报告 `REPORT-post-opt.md`，后续按日期/主题命名），并把 Markdown
  报告与可复现脚本（优先 `scripts/run_bench.py`）随对应代码、测试、文档一起提交；原始结果、
  日志、失败尝试等过程产物只保存在本地 `results/` 并由 `.gitignore` 忽略，不得提交。报告与
  脚本不得包含密码/OTP/token/cookie/配置密文或真实环境身份，不得覆盖本地基线
  `results/main/`。
- Windows：`GOOS=windows GOARCH=amd64 CGO_ENABLED=0` 交叉编译与测试包编译是必需回归；
  CI 用 `windows-latest` 跑 vet/test/build。真实 Windows 控制台、Credential Manager、
  ACL/命名管道、detach、forward 与完整命令矩阵必须在真实 Windows 主机按
  `WINDOWS_CHECKLIST.md` / `FORWARD_CHECKLIST.md` 执行；不能把交叉编译、CI 单测或旧的
  Python issue 1 当作验收证据。

## 代码风格

- `gofmt` 必须干净；`go vet ./...`；`go test -race ./...`。代码/注释/文档注释用英文，README
  英文，DEVELOP/AGENTS/CONTRIBUTING 与 `docs/go-tunnel.md` 中文；验收清单与 e2e README 英文。
- **对外协作与发布材料统一用英文**：commit message、PR 标题/正文/评论/review、GitHub
  Release 标题与说明、annotated tag 说明、changelog/发布公告、对外 issue 回复等一律使用
  英文；不得用中文撰写 PR 描述、PR 评论或发布说明。仓库内部中文设计文档（DEVELOP/AGENTS/
  CONTRIBUTING、`docs/go-tunnel.md`）与内部基准报告可保留中文，但其中的 PR/Release 摘要、
  发布说明与对外公告必须为英文。
- 公开符号必须有文档注释；错误用 `%w` 包装并保留哨兵；不泄露凭据；context-first。
- 不引入全局可变状态；不提前抽象；不新增无必要依赖；不修改 `go.mod`/`go.sum`，除非任务明确
  需要且已协调。不无理由改动公开 API / CLI 契约 / CLI 退出码。Tunnel、forward 与 stat 是
  CLI-only，不新增根包导出/工具；不要改动已定的 status JSON 字段/协议版本而不评估兼容性。

## Git 与发布

- 一个 feature/修复一个 commit，信息带模块名（如 `cli: add ...`、`transfer: ...`、
  `docs: ...`），commit message 一律英文；不批量混改。不要改写历史、不要动 `.git` 元数据。
- **PR 与发布内容必须英文**：PR 标题、PR 正文、评审/回复评论、GitHub Release 标题与正文、
  annotated tag 说明、发布公告与 changelog 全部使用英文，即使内部设计文档或基准报告为
  中文；提交前确认 PR 标题/正文没有中文段落，发布说明与 tag message 为英文。
- 未经明确授权**不要 tag、push、release**。发布由负责人打 annotated `vX.Y.Z` tag；
  `.github/workflows/release.yml` 仅接受合法 semver、annotated 且在 `main` 上可达的 tag，
  跑单测后执行 GoReleaser `release --clean`（`GITHUB_TOKEN`、`contents: write`），只发
  GitHub Releases，不接 PyPI/Homebrew 等。CI 见 `.github/workflows/ci.yml`（Ubuntu+macOS
  任务：格式、模块文件、vet、race 测试、构建与冒烟；另有 `windows-latest` 的 vet/test/
  构建/冒烟）；不配置真实凭据。Windows amd64 客户端已加入 `.goreleaser.yaml` 发布目标
  （zip；Windows arm64 忽略）；真实 Windows 未完成/待复测项仍需按验收清单记录。
- 版本通过 `-ldflags "-X github.com/GCS-ZHN/jms-cli.Version=<v>"` 注入，`jms --version`
  使用该值；源码构建默认 `dev`。GoReleaser 配置见 `.goreleaser.yaml`；本地验证用
  `goreleaser check` 与 `goreleaser release --snapshot --clean --skip=publish`（不发布）。
- Tunnel 参与者按 `Version`+`Revision` 严格匹配；裸 `dev` 无 revision 不可用于 tunnel。发布
  产物需保留可验证构建身份；tunnel/stat 已随 **v1.1.0** 发布，发布时核对 README、
  TUNNEL_CHECKLIST 与发布产物身份。
- Tunnel/stat 最终审阅树为 clean commit `93a46dc`（`fb69299` 的 helper ready 顺序修复）；
  TUN-12 真机复审在 `fb69299` 上完成（最新状态/实时权限 revalidation/SFTP/固定窗口
  stat/down）；`93a46dc` 只以 stress/race 复核 helper ready 顺序。更早 `27f72d4` 的
  TUN-1..TUN-11 仍作为该 revision 的证据保留。不要把三个提交混为同一提交。
- `8a36396` 的累计次数功能在 `2f03fb3` 上完成 TUN-13 真机验证；该构建为 `1.1.0-dev`，
  验证时已作为手动测试版本安装到本机和资产侧。
- `f6d4a94` 的默认 alias 修复在 `818e1a6` 上完成 TUN-14 真机验证并安装为当前 `jms-go` /
  资产 `/usr/local/bin/jms`（验证时的构建）。
- **v1.2.3** 已发布：annotated tag `v1.2.3` 指向
  `ad210b043e58f1fb80176b0e599b01d7eeca28af`（PR #21 合并提交，含 PR #20 的
  tunnel/forward 健康链路复用优化 `2537f69`、完整基准复测报告与 runner 加固、发布状态
  文档），Release workflow `53084009707` 成功；GitHub Release 已发布 Linux/macOS ×
  amd64/arm64 四个 tar.gz、Windows amd64 zip 与 `checksums.txt`，五个归档的 SHA256 与
  `checksums.txt` 及 GitHub 资产 digest 一致；归档内容（`jms`/`jms.exe`、`LICENSE`、
  `README.md`）与构建身份已核对（`Version=1.2.3`、Go 1.27.5、revision `ad210b04...`、
  `vcs.modified=false`、预期 GOOS/GOARCH；本机 `darwin_arm64` 产物 `jms --version`
  输出 `jms version 1.2.3`）。英文发布说明已写入 GitHub Release。真机基准证据见
  `benchmarks/tunnel-forward/REPORT-post-opt.md` 与 `REPORT-retest-20270101.md`（被测
  生产代码与 `2537f69` 相同）；最终 v1.2.3 发布产物未另跑基准或真机验收；Windows 资产
  helper 仍不支持，Windows 真机未复测该优化；FWD-9/live 权限撤销重建等仍 NOT RUN；
  本机与资产侧安装未在本次发布中更新。
- **v1.1.0** 已发布：annotated tag `v1.1.0` 指向 `9c1f83d`，Release workflow
  `52323536644` 成功；四个归档与 `checksums.txt` 已核对 SHA256/GitHub 摘要、归档内容和
  构建身份（`Version=1.1.0` + revision `9c1f83d`、`vcs.modified=false`）。本机 `jms`、
  `jumpserver`、`jms-go` 已更新为 v1.1.0 正式产物；资产侧 helper 仍为验证时的
  `1.1.0-dev`，与正式版构建不匹配，使用 tunnel 前需另行更新到匹配构建。
- **v1.1.1** 已发布：annotated tag `v1.1.1` 指向 `93e5b1d`（PR #11 合并提交，含
  `9aeb794`/`b3e4d79`/`81a9d0c`），Release workflow `52544212870` 成功；四个归档与
  `checksums.txt` 已核对 SHA256/GitHub 摘要、归档内容（`jms`/`LICENSE`/`README.md`）和
  构建身份（`Version=1.1.1` + revision `93e5b1d`、`vcs.modified=false`）；本机 `jms`、
  `jumpserver`、`jms-go` 已按官方安装流程更新为 v1.1.1 正式产物；资产侧
  `/usr/local/bin/jms` 与登录 PATH 优先的 `~/.local/bin/jms`（及 `jumpserver` 软链）也已按
  相同校验/安装步骤更新为 v1.1.1，默认 `jms` helper 自动启动验证通过（daemon/helper 均
  `1.1.1` + `93e5b1d`、`compatible: true`，`exec --via tunnel` 成功）。TUN-15 真机证据在
  代码相同的 `b3e4d79` 上完成，最终发布产物未另跑慢消费者 rsync；真实 NFS/68GB 全树仍
  NOT RUN。
- **v1.2.2** 已发布：annotated tag `v1.2.2` 指向 `65e7b05`（PR #19 合并提交，含
  `8962a4d` helper 常见 PATH 查找修复与 `d485996` 发布状态文档），Release workflow
  `52971650408` 成功；GitHub Release 已发布 Linux/macOS × amd64/arm64 四个 tar.gz、
  Windows amd64 zip 与 `checksums.txt`，Release 资产 SHA256 digest 与 `checksums.txt`
  一致；英文发布说明已写入 GitHub Release。TUN-17 真机证据在修复代码相同的
  `1.2.2-dev-pathfix` + revision `a96f47eb0fa6156db1cc84d3ad7258ef142a730f`
  （`vcs.modified=true`）上完成，发布产物未另跑 TUN-17；Windows 资产 helper 仍不支持，
  Windows 真机路径查找未单独验收（修复为共享 Go 代码，`GOOS=windows` 构建/vet/测试包
  编译与 CI windows-latest 通过）。
- **v1.2.1** 已发布：annotated tag `v1.2.1` 指向 `d56ade9`（PR #18 合并提交，含
  `0801b21` tunnel 会话续期修复与 `9c81972` 发布状态文档），Release workflow
  `52961038347` 成功；GitHub Release 已发布 Linux/macOS × amd64/arm64 四个 tar.gz、
  Windows amd64 zip 与 `checksums.txt`，Release 资产 SHA256 digest 与 `checksums.txt`
  一致（未本地解压核对归档内二进制身份）。TUN-16 真机证据在修复代码相同的
  `1.2.0-dev-authfix` + revision `242fef8`（`vcs.modified=true`）上完成，发布产物未另跑
  TUN-16；Windows 真机会话过期恢复未单独验收（修复为共享 Go 代码，无 Windows 专属文件
  改动，交叉构建/vet/测试包编译通过）。发布说明已写入 GitHub Release。
- **v1.2.0** 已发布（2026-12-31 按维护者要求重新发布以加入 Windows 归档）：annotated tag
  `v1.2.0` 指向 `b4ca054`（在 PR #15 forward、PR #16 trzsz、PR #12 Windows 客户端合并、
  `e80cde0` 测试竞态修复与 `9f72600` 发布状态文档之上，新增 `6fa4e3e` Windows 发布配置与
  `b4ca054` Windows 安装文档；首次发布的 tag `9f72600` 已被替换），Release workflow
  `52898580439` 成功；五个归档（Linux/macOS × amd64/arm64 tar.gz + Windows amd64 zip）与
  `checksums.txt` 已核对 SHA256/GitHub 摘要。Windows zip 已下载核对内容
  （`jms.exe`/`LICENSE`/`README.md`）与构建身份（`Version=1.2.0`、revision `b4ca054a`、
  `vcs.modified=false`、`GOOS=windows`、`GOARCH=amd64`、Go 1.27.5）；四个 Linux/macOS 归档
  沿用首次发布已验证的 GoReleaser 归档配置。发布前 main CI `52898376054`
  （Ubuntu/macOS/windows-latest）与 PR #12 最终 head `63c32b1` CI `52892997526` 全绿；
  英文发布说明已写入 GitHub Release（列出 forward、trzsz、Windows 归档、tunnel
  协议 1→2 / helper RPC 2→3 升级要求与限制）。WinGet 清单 PR 已撤回，不发布 WinGet。
  未新增真机验收，各清单 PARTIAL/NOT RUN/BLOCKED 记录不变。
- 许可证为位于根目录的 MITNC-1.0（`LicenseRef-MITNC-1.0`）；源码分发和发布归档必须保留
  `LICENSE`，不得删除或改写许可条件。
- Python 时代的 `scripts/pre-commit`、`scripts/pre-push`、`.flake8`、旧域 `skills/` 和
  `.opencode/opencode.jsonc` 已随主线切换移除；当前 Go 主线只维护并发布单一 `skills/jms`
  使用 skill；Go 发布不依赖这些脚本。
- 不要提交 `bin/`、`dist/`、覆盖率产物、`config.yaml`、`.env` 或任何真实凭据。
