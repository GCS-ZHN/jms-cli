# jms-cli

[![CI](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/ci.yml)
[![Release](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml/badge.svg)](https://github.com/GCS-ZHN/jms-cli/actions/workflows/release.yml)
[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](LICENSE)

[English](README.md) | **简体中文**

`jms` 是个人开发的命令行客户端与 Go 库，用于访问
[JumpServer v4](https://docs.jumpserver.org/zh/v4/) 堡垒机背后的资产：
远程命令执行、交互式终端、并行 SFTP 传输、基于 SSH stdio 桥的 rsync 上传、
可复用 SSH tunnel、本地 TCP 端口转发，以及当前用户审计快照。

它是**客户端自动化工具**，不是 JumpServer 服务器、管理平台或管理 API。
Tunnel 功能会在工作站按目标启动本地 owner 进程，并在资产侧临时运行
`jms serve` helper；二者都不是 JumpServer 服务或通用 daemon。

- **已发布平台：** Linux 与 macOS（amd64/arm64）以及 Windows amd64 客户端
  （zip）。不支持 Windows 资产机、Windows arm64 与资产侧 Windows helper。
  交互登录需要真实终端（Unix TTY 或支持 VT 输出的 Windows 控制台）。
- `jms-cli` 是项目名；`jms` 是二进制名、配置名与 Go 包名。安装脚本还会提供
  `jumpserver` 别名（Windows 为 `jumpserver.exe`）。
- **当前发布版本：Go v1.3.0** —— 功能版本：新增签名 P-384 自更新与可验证的
  Linux/macOS/Windows 安装器、原地 `jms config update`（以及库方法
  `Store.Update`），并让活动 `trz`/`tsz` 传输期间的 `Ctrl+]` 退出延迟到传输
  完成后执行。发布安装器与 `jms update` 会校验由程序内固定的 ECDSA P-384
  公钥签名的发布描述；v1.2.3 的纯数据面 tunnel 行为保持不变。详见
  [发布记录](docs/releases_zh.md)与
  [GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases)。

## 功能

- **远程命令** —— `jms exec` 支持 KoKo SSH 与 WebSocket（`auto` 优先 SSH，
  仅在连接建立阶段回退）。
- **交互终端** —— `jms login` 提供原始 PTY、窗口大小同步、`Ctrl+]` 退出
  （活动 `trz`/`tsz` 传输期间延迟到传输完成），以及 SSH/tunnel 上默认启用的
  本地 `trz`/`tsz` 传输。
- **文件传输** —— `jms sftp`（并行 worker、递归目录、分块、MD5 校验/重试、
  同资产中继）与供 rsync `-e` 使用的 `jms ssh-pipe`。
- **Tunnel** —— `jms tunnel up|status|down` 让 `exec`/`login`/`sftp`/
  `ssh-pipe` 通过 `--via tunnel` 复用同一条已认证 KoKo SSH 连接。
- **端口转发** —— `jms forward up|status|down` 由 tunnel owner 持有本地 TCP
  监听，从资产侧访问目标服务。
- **审计快照** —— `jms stat` 只读取当前用户在固定半开窗口内的资产会话与平台
  登录记录，输出脱敏 JSON。
- **配置** —— 多服务器 YAML v2、优先系统钥匙串的凭据后端、AES 文件回退、
  原地 `jms config update`、显式 v1→v2 迁移与加密的 Web 登录状态复用。
- **自更新** —— `jms update` 校验 ECDSA P-384 签名发布描述，支持通过
  `JMS_RELEASE_BASE` 使用 HTTPS 镜像，原子替换带发布标记的本机程序，绝不更新
  资产端 helper。
- **Go 库** —— 引入 `github.com/GCS-ZHN/jms-cli`（包名 `jms`），可分别使用
  配置、认证、终端与传输能力，不产生 CLI 副作用。

## 安装

从源码构建需要 Go **1.27.5 或更新版本**（见 `go.mod`）。

### curl 安装脚本

在 Linux 或 macOS（amd64/arm64）上安装最新签名 GitHub Release。脚本需要
OpenSSL，用固定 ECDSA P-384 公钥验证发布描述，再核对归档和程序哈希，安装
`jms`，并创建指向它的 `jumpserver` 相对软链。

```bash
curl -fsSL https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.sh | sh
# root 用户安装到 /usr/local/bin：
curl -fsSL https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.sh | sudo sh
```

非 root 安装到 `~/.local/bin`，不使用 `sudo`。安装脚本从不修改 shell 配置；
如果安装目录不在 `PATH` 中，会打印需要添加的 `PATH` 行。

两个安装脚本和 `jms update` 都支持通过 `JMS_RELEASE_BASE` 使用 HTTPS 镜像。
镜像必须提供与 GitHub 相同的发布路径和稳定的“最新稳定版”入口；完整 GitHub
地址也可以作为 URL 前缀转发的基址。镜像只加速描述、签名和归档。安装脚本
本身仍应从官方来源或已经信任的副本取得：能同时替换脚本和其中公钥的镜像
可以授权任何内容。详见[更新与镜像](docs/usage_zh.md#jms-update)。

### PowerShell 安装脚本（Windows）

在 Windows amd64 上安装最新签名 GitHub Release。脚本使用 Windows 密码学
接口和固定 ECDSA P-384 公钥验证发布描述，再核对归档和程序哈希，安装
`jms.exe`，并将其复制为 `jumpserver.exe` 作为别名。不要求安装 OpenSSL。在
Windows PowerShell 5.1+ 或 PowerShell 7+ 中运行：

```powershell
irm https://raw.githubusercontent.com/GCS-ZHN/jms-cli/main/scripts/install.ps1 | iex
```

以管理员身份运行 PowerShell 时安装到 `%ProgramFiles%\jms`；否则无需提权，
安装到 `%LOCALAPPDATA%\Programs\jms`。安装脚本不修改 `PATH`：如果安装目录不在
`PATH` 中，脚本会打印需要执行的添加命令。Windows 构建只是客户端：匹配的
`jms serve` helper 必须运行在 Linux 或 macOS 资产上。

### GitHub Releases

从 [GitHub Releases](https://github.com/GCS-ZHN/jms-cli/releases) 下载
`jms-cli_<version>_<os>_<arch>.tar.gz` 与 `checksums.txt`：

```bash
shasum -a 256 -c checksums.txt --ignore-missing
tar -xzf jms-cli_<version>_<os>_<arch>.tar.gz
sudo install -m 0755 jms /usr/local/bin/jms
sudo ln -sfn jms /usr/local/bin/jumpserver
```

### Go install

```bash
go install github.com/GCS-ZHN/jms-cli/cmd/jms@latest
go install github.com/GCS-ZHN/jms-cli/cmd/jms@v1.3.0   # 固定版本
```

`go install` 产物没有发布标记，会拒绝 `jms update`，应继续用 `go install`
更新。官方安装脚本和归档安装带有该标记。自更新只替换本机 `jms` 程序，不更新
资产端 helper；详见 [`jms update`](docs/usage_zh.md#jms-update)。

### 从源码构建

```bash
git clone https://github.com/GCS-ZHN/jms-cli.git
cd jms-cli
go build -o bin/jms ./cmd/jms
```

发布构建会在链接时注入版本号；`-ldflags` 写法与 tunnel 参与者的构建身份
规则见 [DEVELOP_zh.md](DEVELOP_zh.md)。

## 快速开始

```bash
jms config add prod                 # 交互式；保存前先验证登录
jms ls                              # 默认服务器上的资产
jms ls @prod -q mysql               # 在服务器 'prod' 上按关键字搜索
jms stat @prod --json               # 当前用户审计快照
```

当 JumpServer 同时启用 **VS Code tunnel** 与 **SSH 本地端口转发**，且资产上
安装了匹配版本的 `jms` helper 时，`exec`、`login`、`sftp`、`ssh-pipe` 优先
使用 tunnel 模式：

```bash
jms tunnel up web-01@prod
jms exec --via tunnel web-01@prod 'uname -a'
jms login --via tunnel web-01@prod
jms sftp --via tunnel ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
```

否则使用直连模式：

```bash
jms exec web-01@prod 'uname -a'
jms login web-01@prod
jms sftp ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

> **Tunnel 前提。** KoKo 必须启用 `ENABLE_VSCODE_SUPPORT` 与
> `ENABLE_LOCAL_PORT_FORWARD`，且本地 CLI、本地 owner 与资产 helper 必须有
> 相同的 `Version` 与可验证的 `Revision`。任一服务端特性未启用时，tunnel
> 建链必然失败：改用直连模式，不要反复重试 tunnel。已经开始的操作绝不重放。
> 详见 [tunnel 优先指引](docs/usage_zh.md#tunnel-优先指引)与 [tunnel 设计](docs/tunnel_zh.md)。

目标语法为 SSH 风格 `<asset>[@<server>]`，省略服务器时使用配置的默认服务器。
`jms` 选项放在目标之前。退出码：`0` 成功，`1` 运行/配置/认证/连接错误，`2`
用法错误；`exec` 与 `ssh-pipe` 透传远端退出码。完整 flag、默认值与行为见
[docs/usage_zh.md](docs/usage_zh.md)。

## 文档

| 文档 | 内容 | 中文 |
|---|---|---|
| [docs/usage.md](docs/usage.md) | 配置、凭据、全部命令、flag、状态字段、退出码与用户可见限制 | [中文](docs/usage_zh.md) |
| [docs/library.md](docs/library.md) | 公开 Go 库：示例、API、错误与扩展点 | [中文](docs/library_zh.md) |
| [docs/tunnel.md](docs/tunnel.md) | tunnel、`serve`、`forward`、`stat` 的设计、协议、信任边界与验收范围 | [中文](docs/tunnel_zh.md) |
| [DEVELOP.md](DEVELOP.md) | 架构、模块职责、安全模型、测试与发布机制 | [中文](DEVELOP_zh.md) |
| [CONTRIBUTING.md](CONTRIBUTING.md) | 分支/PR 流程、质量门禁、兼容性、评审、发布与安全 | [中文](CONTRIBUTING_zh.md) |
| [docs/releases.md](docs/releases.md) | 发布历史与验证状态 | [中文](docs/releases_zh.md) |
| [docs/history.md](docs/history.md) | 精简后的迁移与历史设计记录（P0/P1、issue #10） | — |
| [AGENTS.md](AGENTS.md) | 在本仓库工作的编码代理操作规则 | — |
| [e2e/README.md](e2e/README.md) | 黑盒 harness 用法、门控与通过标准 | — |
| [testdata/acceptance/](testdata/acceptance/) | 真机验收清单与证据 | — |
| [benchmarks/tunnel-forward/](benchmarks/tunnel-forward/) | 可复现的 tunnel/forward 基准 harness 与报告 | — |
| [skills/jms/SKILL.md](skills/jms/SKILL.md) | 驱动 CLI 的 agent skill | — |

**文档语言政策。** 所有文档以英文为主文档。面向人的指南提供 `*_zh.md`
中文版。面向代理与内部工程记录 —— `AGENTS.md`、`skills/`、`e2e/README.md`、
验收清单、基准报告与 `docs/history.md` —— 仅提供英文。源码注释、错误文本、
commit、PR 与发布说明均使用英文。

## 限制

- **Windows：** 已发布 amd64 客户端；不支持 Windows 资产机、Windows arm64 与
  资产侧 Windows helper。Windows 真机验收仍有未完成/部分通过项，见
  [WINDOWS_CHECKLIST.md](testdata/acceptance/WINDOWS_CHECKLIST.md)。不要把
  Windows rsync（含 cwRsync/Cygwin）用作 `ssh-pipe -e`（即使加 `--via tunnel`）；
  请使用 `jms sftp`（直连或 `sftp --via tunnel`）。重定向的交互 stdin/stdout 会被拒绝。
- **rsync 下载：** 受 KoKo 通道半关闭行为影响，`jms ssh-pipe` 下载大于约 4 KB
  的文件可能挂起。只支持上传方向；下载请用 `jms sftp`。
- **快速退出输出（KoKo）：** 立即以非零状态退出的命令可能丢失 stdout/stderr；
  退出码可靠。需要输出时在远端退出前短暂延迟或重定向。
- **部分 KoKo 部署的直连 SSH exec：** 可能合并远端 stdout/stderr、报告状态 0，
  或在通道关闭后仍保留远端命令。有匹配 helper 时，`jms exec --via tunnel`
  可保留独立流/退出码并通过 helper 清理进程。
- **WebSocket 输出：** 只有合并后的 stdout/stderr，且会清理 ANSI/换行。
- **Tunnel 前提：** 需要上述两项 KoKo 特性，且 CLI、owner 与 helper 的
  `Version` + `Revision` 兼容。混版本构建或旧 Python owner 不会建立 tunnel；
  不自动上传 helper，不修改服务端配置。
- **端口转发：** 仅本地到资产方向（`-L`）；不支持反向转发、SOCKS 或 Unix
  socket。本地监听是不鉴权的 TCP 端点；非回环绑定必须显式指定。转发路径没有
  逐目标 JumpServer ACL、`PermitOpen` 或载荷审计；中断的连接不会重连或重放。
- **验收范围：** 部分 tunnel/stat、Windows、Linux 桌面/钥匙串与跨服务器中继
  场景在验收清单中仍为 NOT RUN 或 PARTIAL。本地假服务测试只是回归，不是验收
  证据。
- **跨服务器中继：** 引擎已用独立 SFTP 服务器测试，同资产真机中继已通过；
  两台真实 JumpServer 资产之间的中继（直连或 `--via tunnel`）尚未真机验证。
- **凭据：** 优先使用系统钥匙串；AES 文件加密只防随意泄露，不等同于系统
  钥匙串。Web 认证缓存使用每用户本地密钥加密，不存入系统钥匙串。
- **未实现：** JumpServer 管理 API、JumpServer 服务端服务或 daemon、包管理器
  分发（Homebrew、Scoop、WinGet、PyPI、npm）。

细节与证据见 [docs/usage_zh.md](docs/usage_zh.md)、
[docs/tunnel_zh.md](docs/tunnel_zh.md)、[docs/releases_zh.md](docs/releases_zh.md)。

## 开发

```bash
go build -o bin/jms ./cmd/jms
CI=1 go test ./...          # 普通单测；跳过真实系统钥匙串测试
CI=1 go test -race ./...
go vet ./...
```

贡献流程、评审与发布政策见 [CONTRIBUTING_zh.md](CONTRIBUTING_zh.md)。
架构、模块边界、安全模型与发布机制见 [DEVELOP_zh.md](DEVELOP_zh.md)。
真实服务器 harness 见 [e2e/README.md](e2e/README.md)。绝不在临时 `HOME`
下运行真实系统钥匙串测试。编码代理还必须遵守 [AGENTS.md](AGENTS.md)。

## 许可证

[MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)，SPDX 标识符
`LicenseRef-MITNC-1.0`。完整条款（包括再分发条件与排除方）见
[LICENSE](LICENSE)。
