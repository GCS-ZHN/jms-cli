# 发布历史与验证状态

[English](releases.md) | **简体中文**

本文是已发布 Go 版本及其附带证据的维护记录。发布流程见
[CONTRIBUTING_zh.md](../CONTRIBUTING_zh.md)；当前行为见[用法](usage_zh.md)、
[tunnel 设计](tunnel_zh.md)与 [DEVELOP_zh.md](../DEVELOP_zh.md)。验收证据位于
[testdata/acceptance/](../testdata/acceptance/)。

标签遵循 `vX.Y.Z` 且为 annotated tag；发布由 GoReleaser 工作流从 `main`
构建。每个版本发布 Linux/macOS `amd64`/`arm64` 的 `tar.gz` 归档、Windows
`amd64` 客户端 `zip`（自 v1.2.0 起）与 `checksums.txt`。项目只发布到
GitHub Releases。

自 v1.3.0 起，带签名更新机制的稳定版还会发布 `release.manifest` 与独立的 ECDSA P-384
签名。安装器和 `jms update` 以清单作为可信来源；`checksums.txt` 继续用于旧
安装器和人工检查。v1.2.3 及更早版本没有更新机制，因此不能自更新。

## 版本概览

| 版本 | 类型 | 摘要 |
|---|---|---|
| **v1.3.0**（当前） | 功能 | 签名 P-384 自更新（`jms update`）与可验证的 Linux/macOS/Windows 安装器；原地 `jms config update` CLI 与库方法 `Store.Update`；活动 `trz`/`tsz` 传输期间延迟 `Ctrl+]` 退出。tunnel/forward 数据面与协议版本沿用 v1.2.3。 |
| v1.2.3 | 缺陷修复 | 健康的 tunnel/forward 链路成为纯数据面：不再逐操作或逐连接做资产 revalidation、访问 JumpServer API 或创建 token；校验与 token 创建只发生在链路建立/重建时，并发重建共享一次尝试。消除了 v1.2.2 在 `forward` 上测得的逐连接开销。 |
| v1.2.2 | 缺陷修复 | 裸 helper 名（默认 `jms`）使用显式常见 `PATH` 前缀（`$HOME/.local/bin`、`$HOME/bin`、`/usr/local/bin`、`/opt/homebrew/bin`、`/usr/bin`、`/bin`、`/usr/local/sbin`、`/usr/sbin`、`/sbin`）加继承的 `PATH` 查找；含 `/` 的显式路径按原样执行。 |
| v1.2.1 | 缺陷修复 | tunnel Web 会话过期：owner 用内存续期凭据刷新被拒绝的 API 会话；自动续期失败时，下一次复用命令重新登录一次，经 `RenewSession` 热替换会话，不重建 owner、不丢 forward 映射、不重放已开始操作。`tunnel status` 不含 `auth` 字段。 |
| v1.2.0 | 功能 | owner 持有的本地 TCP 端口转发（`jms forward up|status|down`）；`jms login` 原生交互式 `trz`/`tsz` 传输；Windows `amd64` 客户端。本地控制协议 1→2，helper RPC 2→3。 |
| v1.1.1 | 缺陷修复 | tunnel `ssh-pipe`/rsync 上传的可选字节 credit stdin 背压、按字节有界的队列、`FrameStdinClosed`，以及 `--stdin-window SIZE`（默认 1 MiB，32 KiB..64 MiB）。 |
| v1.1.0 | 功能 | 可复用 tunnel（`tunnel up|status|down`、`serve`、`--via tunnel`）、`jms stat`、加密的 Web 登录状态复用、`jms` agent skill；移除本地 MCP server。 |
| v1.0.0 | 首个 Go 版本 | Go 实现替换 Python（P0/P1/P2 完成）。 |
| v0.1.0 / v0.2.0 | Python 历史版本 | 仅保留为归档标签；Python 源码与工具已从 `main` 移除。 |

## 验证说明

以下说明区分产物核对与真机验收；未列出的验收项在对应清单中仍为
PARTIAL/NOT RUN。本地假服务测试只是回归，不是验收证据。

- **v1.2.3** —— annotated tag `v1.2.3` → `ad210b043e58f1fb80176b0e599b01d7eeca28af`
  （PR #21 合并提交，包含 PR #20 的 fast-path 改动 `2537f69`）；Release
  工作流 `53084009707` 成功。五个归档与 `checksums.txt`、GitHub 资产摘要
  一致；归档内容（`jms`/`jms.exe`、`LICENSE`、`README.md`）与构建身份已核对
  （`Version=1.2.3`、Go 1.27.5、revision `ad210b04...`、
  `vcs.modified=false`、预期 OS/架构；本机 `darwin_arm64` 产物输出
  `jms version 1.2.3`）。英文发布说明见 GitHub Release。基准：
  [REPORT-post-opt.md](../benchmarks/tunnel-forward/REPORT-post-opt.md) 与
  [REPORT-retest-20270101.md](../benchmarks/tunnel-forward/REPORT-retest-20270101.md)
  在 clean `1.2.3-dev` 构建 `9d6bcf2`、`e2deedf` 上测得，其生产代码与
  `2537f69` 相同；最终发布产物未重新跑基准，Windows 真机验收也未针对本优化
  复测。真机验收仍有 FWD-8（暴露；跨主机/LAN 可达性）为 PARTIAL，FWD-9
  （授权变更；forward 数据面 401 自动续期）为 NOT RUN，另有 live 权限撤销重建
  与会话过期若干子项为 NOT RUN。原始结果/日志仅保存在本地（`results/` 已忽略）。本机
  与资产侧安装未随本次发布更新。
- **v1.2.2** —— annotated tag `v1.2.2` → `65e7b05`（PR #19 合并提交，包含
  `8962a4d` 与发布状态文档 `d485996`）；Release 工作流 `52971650408` 成功；
  四个归档加 Windows zip 与 `checksums.txt` 和 GitHub 摘要一致。TUN-17 在
  `1.2.2-dev-pathfix` + revision
  `a96f47eb0fa6156db1cc84d3ad7258ef142a730f`（`vcs.modified=true`）上通过；
  发布产物未重跑 TUN-17。Windows 真机路径查找未单独验收（共享 Go 代码；
  交叉构建、vet、测试包编译与 CI `windows-latest` 均通过）。
- **v1.2.1** —— annotated tag `v1.2.1` → `d56ade9`（PR #18 合并提交，包含
  `0801b21` 与 `9c81972`）；Release 工作流 `52961038347` 成功；产物与
  `checksums.txt`/GitHub 摘要一致（未本地解压核对归档内二进制）。TUN-16 在
  `1.2.0-dev-authfix` + revision `242fef8`（`vcs.modified=true`）上通过；
  发布产物未重跑 TUN-16。Windows 真机会话过期恢复未单独验收。TUN-16 其余
  子项（自然 24 小时 TTL 过期、无 OTP 的交互 MFA、`ssh-pipe --via tunnel`
  真机 401 回退、`forward up`/`tunnel up` 主动刷新、forward 数据面 401、
  活跃流跨过期）仍为 NOT RUN。
- **v1.2.0** —— annotated tag `v1.2.0` → `b4ca054`，于 2026-12-31 重新创建以
  加入 Windows 归档（原 `9f72600` 标签已被替换）。Release 工作流
  `52898580439` 成功；五个归档与 `checksums.txt` 均与摘要一致。Windows zip
  （`jms.exe`、`LICENSE`、`README.md`；`Version=1.2.0`、revision
  `b4ca054a`、`vcs.modified=false`、Go 1.27.5）已下载核对；Linux/macOS 归档
  沿用首次发布已验证的 GoReleaser 配置。main CI `52898376054` 与 PR #12
  最终 head `63c32b1` 的 CI `52892997526` 全绿。WinGet 清单 PR 已撤回，未
  发布 WinGet。本版本验收记录（forward PARTIAL 7 PASS/2 PARTIAL/1 NOT RUN、
  Windows 各项、trzsz 各项）以各清单为准。
- **v1.1.1** —— annotated tag `v1.1.1` → `93e5b1d`（PR #11 合并提交，包含
  `9aeb794`、`b3e4d79`、`81a9d0c`）；Release 工作流 `52544212870` 成功；
  四个归档与 `checksums.txt` 和摘要、内容（`jms`、`LICENSE`、`README.md`）
  一致；构建身份为 `Version=1.1.1`、revision `93e5b1d`。TUN-15 证据在代码
  相同的 `b3e4d79` 上完成；最终发布产物未重跑慢消费者 rsync。真实 NFS 与
  68 GiB/152k 文件全树仍为 NOT RUN。本机与资产侧安装已更新到 v1.1.1，
  已验证 helper 自动启动（`daemon`/`helper` 均为 `1.1.1` + `93e5b1d`、
  `compatible: true`）。
- **v1.1.0** —— annotated tag `v1.1.0` → `9c1f83d`；Release 工作流
  `52323536644` 成功；四个归档与 `checksums.txt` 的摘要、内容和构建身份
  （`Version=1.1.0`、revision `9c1f83d`）均已核对。当时资产侧 helper 安装仍
  为 `1.1.0-dev` 构建，使用 tunnel 前需另行更新到匹配构建。
- **v1.0.0** —— 首个 Go 正式版本；Python 实现归档于 `v0.1.0`、`v0.2.0`
  标签，不再维护。

## 发布状态表

| 版本 | 标签提交 | Release 工作流 | 验收证据 |
|---|---|---|---|
| v1.2.3 | `ad210b0` | `53084009707` | 代码相同的 `9d6bcf2`/`e2deedf` 上的基准；最终产物未重跑基准 |
| v1.2.2 | `65e7b05` | `52971650408` | 代码相同开发构建上的 TUN-17 |
| v1.2.1 | `d56ade9` | `52961038347` | 代码相同开发构建上的 TUN-16 |
| v1.2.0 | `b4ca054` | `52898580439` | forward/Windows/trzsz 清单 |
| v1.1.1 | `93e5b1d` | `52544212870` | 代码相同 `b3e4d79` 上的 TUN-15 |
| v1.1.0 | `9c1f83d` | `52323536644` | 更早 revision 上的 TUN-1..TUN-12；见 TUNNEL_CHECKLIST |

`main` 可能包含未发布改动；这些改动请从源码构建。发布说明以英文发布在
GitHub Releases。
