# 用法与 CLI 参考

[English](usage.md) | **简体中文**

`jms` 是访问 JumpServer v4 堡垒机背后资产的命令行客户端。本页是用户指南与完整 CLI 参考：
配置与凭据、目标语法、全局选项、退出码以及全部命令。tunnel、`serve`、`forward` 与 `stat`
的设计、协议与信任边界见 [tunnel_zh.md](tunnel_zh.md)；发布历史见
[releases_zh.md](releases_zh.md)；Go 库见 [library_zh.md](library_zh.md)。

## 目标语法、全局选项与退出码

### 目标语法

- 目标格式为 `<asset>[@<server>]`。最后一个 `@` 分隔资产与服务器别名；省略服务器时使用
  配置的默认服务器（首次添加的服务器，或 `jms config set-default` 指定的服务器）。
  `jms ls` 与 `jms stat` 的服务器参数可带或不带前导 `@`；`jms sftp` 的远端一侧写作
  `<asset>[@<server>]:<path>`。
- 把 `jms` 选项放在目标之前。`exec` 与 `ssh-pipe` 在目标处停止解析自身选项：目标之后的
  所有 token 都原样作为远端命令，包括以 `-`/`--` 开头的 token。可在目标前用 `--` 显式
  结束选项解析。

### 全局选项

| 选项 | 默认值 | 含义 |
|---|---|---|
| `-l, --log-level LEVEL` | `info` | 日志级别：`debug`、`info`、`warning` 或 `error`（大小写不敏感）。日志写到 stderr。 |
| `--config PATH` | 平台配置路径 | 隐藏全局选项；用于读取配置的命令指定另一个配置文件（`cache` 与 `serve` 忽略它）。 |
| `-h, --help` | — | 打印该命令帮助并退出。 |
| `-v, --version` | — | 仅根命令可用：打印 `jms version <value>` 并退出；子命令不接受该选项。 |

在 `ssh-pipe` 中，`-l` 是 rsync 传入的资产 flag，且选项只在目标之前解析；请使用
`--log-level LEVEL`（放在 `ssh-pipe` 之后），或把 `jms -l LEVEL` 放在 `ssh-pipe` 之前。

### 退出码

| 退出码 | 含义 |
|---|---|
| `0` | 成功（包括帮助与版本输出）。 |
| `1` | 运行时、配置、认证、连接、传输或文件传输失败；远端登录/会话失败。 |
| `2` | 用法错误：未知命令/flag、非法 flag 值、缺少或非法参数。用法错误会在 stderr 打印 `Error: ...` 与 `Run 'jms <command> --help' for usage.`。 |
| `N` | `jms exec` 与 `jms ssh-pipe` 原样透传远端命令的退出状态 `N`（1–255）。 |

- `jms exec`：远端非零退出时，把已捕获的 stdout（去掉首尾空白）与 stderr（原样）写到
  stderr，stdout 保持为空，并以 `N` 退出，不额外打印通用 `Error:` 行。传输/认证/超时失败
  退出 `1`。
- `jms login`：正常结束、远端 shell 关闭与 `Ctrl+]` 退出均为 `0`；非 TTY stdin（或 Windows
  重定向的 stdin/stdout）干净失败并返回 `1`。
- `jms sftp`：成功 `0`，运行时失败 `1`，非法 flag 或传输规格 `2`（在任何网络访问之前）。
- `jms stat`：非法 flag/值（`--page-size`、`--max-pages`、`--timezone`、未知 flag、参数
  过多）为 `2`，且发生在配置/网络访问之前；非法时间戳、反向或未来窗口（同样发生在配置/
  网络访问之前）以及认证/API/分页不完整错误为 `1`。
- `jms tunnel up` 非法 `--stdin-window`、`jms forward up` 显式 `--max-connections` 超出 1–4096（含 0），以及被拒绝的选择器/`--all` 组合（见下文）都是用法错误（`2`）。
- `jms cache`、`jms tunnel` 与 `jms forward` 不带子命令时打印帮助并退出 `0`；未知子命令是用法错误（`2`）。
  无 target 的 `forward status`/`tunnel status` 与 `tunnel down --all`/`forward down --all` 不接受
  `--account`/`--protocol`；`forward down --all` 还拒绝 target 与 `--local`。

## 配置与凭据

### 配置文件路径

`jms` 读取一个 YAML 文件 `config.yaml`：

- 设置了 `XDG_CONFIG_HOME` 时为 `$XDG_CONFIG_HOME/jms/config.yaml`（macOS 也优先）；
- 否则 macOS 为 `~/Library/Application Support/jms/config.yaml`，Linux 为
  `~/.config/jms/config.yaml`，Windows 为 `%APPDATA%\jms\config.yaml`（Windows 忽略
  `XDG_CONFIG_HOME`，`APPDATA` 未设置则失败）。

不支持自动发现 `./config.yaml`，也不支持 `.env`。读取配置的命令可以用隐藏的 `--config PATH`
指向别处。写入是原子的；Unix 模式为 `0600`，Windows 依赖当前用户 profile 与 ACL 边界，
而非 POSIX mode 位。

### Schema v2

```yaml
version: 2.0
default: prod
servers:
  prod:
    id: 0123456789abcdef0123456789abcdef   # random, persistent, opaque server id
    host: jump.example.com                 # hostname/IP or full http(s):// URL
    username: alice
    credential_backend: keyring            # keyring | aes
    # keyring mode stores no password/otp_secret fields in YAML
  legacy:
    id: fedcba9876543210fedcba9876543210
    host: jump2.example.com
    username: bob
    credential_backend: aes
    password: enc:v1:...                   # AES-256-GCM ciphertext
    otp_secret: enc:v1:...                 # optional TOTP secret
```

每个服务器有随机、持久、不透明的 `id`、`host`、`username` 与 `credential_backend`。
keyring 模式下 YAML 只保存元数据；AES 模式下 `password` 与可选 `otp_secret` 为
`enc:v1:` 密文。旧 `version: 1.0` 文件（明文或 `enc:v1:` 值、无 id）仍可读取。
`jms config migrate` 显式升级到 v2；`jms config add` 与 `jms config update` 在写入时也会
升级文件。**v2 keyring 配置无法被旧 Python v0.2.0 CLI 读取**，因此迁移不是可自由回退的
降级——若可能需要旧文件，请保留私有备份。

### 凭据后端

`jms config add` 与 `jms config migrate` 接受
`--credential-backend auto|keyring|aes`（默认 `auto`）：

- **`keyring`（推荐）：** 密码与可选 OTP secret 存入操作系统钥匙串，固定服务名 `jms-cli`，
  账户为 `<id>:password` 与 `<id>:otp`。macOS 使用 Keychain；Linux 使用 Secret Service，
  需要带 D-Bus session bus 与 Secret Service provider 的桌面会话。显式请求 `keyring` 失败时
  不会回退。无头 Linux 与 CI 没有可用钥匙串：请使用 `aes`，或接受 `auto` 回退及其 warning。
- **`aes`：** 密钥以 `enc:v1:` 密文存于 YAML。密钥由服务器的 `host` 与 `username`
  （公开元数据）经 PBKDF2-HMAC-SHA256（200,000 次迭代）派生：这只是随意泄露防护，
  **不等同于**操作系统钥匙串。
- **`auto`：** 仅是写入时的偏好。优先使用钥匙串；钥匙串不可用或被拒绝时回退 AES，并以
  非敏感 warning 报告回退。`auto` 从不持久化；读取始终使用该服务器记录的 backend。记录为
  keyring 但条目无法读取的服务器会显式失败，绝不静默回退 AES。

`jms config update` 没有 backend flag：它保留该 alias 记录的 backend（`keyring` 仍为
keyring，`aes` 仍为 aes）；旧 v1 条目升级到 v2 时使用 AES。需要更改 backend 时请使用
`jms config migrate`。

### 安全属性

- `jms config list` 与库的 `Load` 只读取元数据：绝不解析或解密密钥，也不触发钥匙串提示。
- `config add`、`config update` 与 `config migrate` 先用新服务器 id 暂存新凭据，原子替换
  YAML 后才删除被取代的条目。`config remove` 只删除该服务器精确的 `<id>:password` 与
  `<id>:otp` 账户。没有 `DeleteAll`、没有服务级枚举、没有批量删除命令。
- `config remove` 一次只接受一个 alias，除非给出 `-y/--yes` 否则要求确认。删除默认服务器
  后，默认值提升为剩余 alias 中字典序最前者；若没有剩余服务器则无默认值。
- **不要在临时 `HOME` 下运行真实钥匙串命令或测试。** 替换 `HOME` 但仍访问真实 macOS
  Keychain 会触发钥匙串对话框。真实钥匙串测试保留真实 HOME，使用临时 `--config` 与唯一
  测试服务/alias，并受门控；CI/无头环境会跳过钥匙串测试。跳过不是通过。绝不要提交配置
  文件、密码、OTP secret 或 token；凭据不应出现在命令行或 shell 历史中。
- Web 认证缓存独立于 `config.yaml`，见 [`jms cache`](#jms-cache)。

## Tunnel 优先指引

当 JumpServer **同时**启用 VS Code tunnel（`ENABLE_VSCODE_SUPPORT`）与 SSH 本地端口转发
（`ENABLE_LOCAL_PORT_FORWARD`），且资产上装有匹配构建的 `jms` helper 时，`exec`、`login`、
`sftp` 与 `ssh-pipe` 优先使用 tunnel 模式：

```bash
jms tunnel up web-01@prod
jms exec --via tunnel web-01@prod 'uname -a'
jms login --via tunnel web-01@prod
jms sftp --via tunnel ./report.pdf web-01@prod:/tmp/report.pdf
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/
```

否则使用直连模式：`jms exec web-01@prod 'uname -a'`、`jms login web-01@prod`、
`jms sftp ./report.pdf web-01@prod:/tmp/report.pdf`、
`rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/`。

- 本地 CLI、本地 tunnel owner 与资产 helper 必须共享相同的工具 `Version`、可验证的源码
  `Revision`、RPC 协议与所需能力。版本不一致、Python 实现以及无法验证构建身份（例如裸
  `dev` 构建）的二进制都会被拒绝。
- 若任一服务端特性关闭，tunnel 建立不可能成功：请使用直连模式，不要盲目重试。若不确定
  服务端支持情况，最多做一次 tunnel 优先尝试，且只在远端操作开始前的建立阶段失败时回退。
  绝不重放已经开始执行的命令、PTY 会话、文件传输或 rsync 流。
- 自动启动 helper 时，请把匹配的 `jms` 发布版以 `jms` 名称安装到常见查找目录或资产登录
  `PATH`。裸 helper 名称按以下显式 PATH 前缀查找：`$HOME/.local/bin`、`$HOME/bin`、
  `/usr/local/bin`、`/opt/homebrew/bin`、`/usr/bin`、`/bin`、`/usr/local/sbin`、
  `/usr/sbin`、`/sbin`，再接资产 shell 现有 `PATH`。包含 `/` 的显式 helper 路径按原样
  执行（不展开 `~`）。也可预先创建 owner：
  `jms tunnel up --serve-command PATH [--sftp-server ABS_PATH] [--stdin-window SIZE]`。
  其他 `--via tunnel` 命令没有 `--serve-command` flag。`jms` 不会上传 helper，也不修改
  服务端配置。

tunnel 设计、协议版本、信任边界、认证恢复内部机制与验收范围见
[tunnel_zh.md](tunnel_zh.md)；真机验收证据位于
[../testdata/acceptance/](../testdata/acceptance/)。

## 命令

### `jms cache`

```bash
jms cache status [server]
jms cache clear [server]
```

没有命令专属 flag。

可选参数是配置中记录的服务器 alias（例如 `prod`），不是 `@server` 目标：前导 `@` 不会被剥离，因此
`@prod` 不会选中 `prod` alias。

- `Login` 跨进程复用 API Bearer token 与 Django 会话 cookie。首次可用的缓存条目在正常
  登录后产生。之后的命令——包括 `stat`、非交互 `exec`、WebSocket 终端、SFTP、
  `ssh-pipe` 以及创建 tunnel owner——只在缓存部分缺失、过期或被 JumpServer 明确拒绝时
  才认证。连接 token 与资产会话从不缓存。
- 若 WebSocket 握手拒绝缓存的会话 cookie，客户端会在发送任何终端命令前一次性完整续期。
  续期是完整登录（先 API 与 MFA，再表单登录），因为在表单本身要求 MFA 的部署上，只刷新
  表单会得到未认证的 MFA 页面 cookie。普通 403 权限错误、CSRF 错误与连接 token 错误不会
  触发续期。
- 默认 `INFO` 日志区分这些路径：真实认证打印 `Authenticating to JumpServer`，带
  `api_login`/`web_login` 字段；后续恢复打印 `Reauthenticating JumpServer session`，带
  reason；纯缓存命中不打印任何认证 `INFO` 行。
- 缓存状态位于 `$XDG_CACHE_HOME/jms/auth`；未设置时位于平台用户缓存目录下的 `jms/auth`
  （Windows 为 `%LOCALAPPDATA%\jms\auth`）。它使用随机本地密钥加密，仅当前用户可访问：
  Unix 用仅 owner 可读写的 mode 位保护；Windows 下目录与文件获得仅限当前用户、SYSTEM 与
  Administrators 的受保护 DACL，跨进程锁使用 `LockFileEx`。调用方自带的 cookie jar 会
  关闭持久化。缓存不可用不会阻止正常登录。它不保存密码、OTP secret 或连接 token，损坏的
  记录视为未命中。已有 tunnel owner 时，其操作通常复用 owner 内存中的 API 会话；磁盘缓存
  不参与 owner 复用（见 [`jms tunnel`](#jms-tunnel)）。
- `cache status` 列出 alias、URL、用户名以及存在的认证状态（`cookie`、带过期时间的
  `api`）；绝不显示 cookie、Bearer、CSRF 或密码值。`cache clear` 删除全部服务器或某个已
  记录 alias 的认证快照。它不改变配置、钥匙串条目、正在运行的 tunnel 或已经打开的远端
  会话。对改名 alias 或轮换凭据遗留的条目，请使用不带过滤的 clear。

```bash
jms cache status
jms cache status prod
jms cache clear prod
jms cache clear
```

### `jms config`

```bash
jms config add <alias> [--set-default] [--credential-backend auto|keyring|aes]
jms config update <alias>
jms config list
jms config remove <alias> [-y|--yes]
jms config set-default <alias>
jms config migrate [alias] [--credential-backend auto|keyring|aes]
```

| 命令 | Flag | 默认值 | 含义 |
|---|---|---|---|
| `add` | `--set-default` | off | 把正在添加的服务器设为默认服务器 |
| `add` | `--credential-backend auto\|keyring\|aes` | `auto` | 新建或替换条目的凭据后端 |
| `update` | — | — | 无命令专属 flag |
| `list` | — | — | 无命令专属 flag |
| `remove` | `-y, --yes` | off | 不询问确认 |
| `set-default` | — | — | 无命令专属 flag |
| `migrate` | `--credential-backend auto\|keyring\|aes` | `auto` | 目标凭据后端 |

- 不带子命令的 `config` 打印帮助。`add` 创建一个 alias 或替换它。它会提示输入 host、
  username、隐藏输入的密码（输入两次）以及可选的隐藏 OTP secret，然后在保存**之前**对
  服务器执行完整双重认证（含 MFA）校验凭据；校验失败时不写入任何内容。首次添加的服务器
  成为默认服务器；传入 `--set-default` 可让正在添加的服务器成为默认服务器。重新添加同一
  alias 会替换其元数据与凭据；写入时旧 v1 文件会升级到 v2。需要原地修改已存在的 alias
  请使用 `config update`。
- `update` 原地修改已存在的 alias；仅支持交互式，没有命令专属 flag。它在 stderr 上提示
  并以当前元数据作为默认值：host 与 username（留空保留当前值）、隐藏输入的密码（留空保留
  当前值；输入非空值时会要求再次确认，不匹配则不写入任何内容），以及可选的隐藏 OTP
  secret（留空保留当前值，`-` 删除已保存的 secret，此后登录改为手动输入 MFA 码，除非设置
  了新 secret）。写入**之前**会对合并后的服务器执行完整双重认证（含 MFA）校验；校验失败时
  不写入任何内容。若校验期间配置条目或被保留的凭据发生变化，更新会失败且不写入；
  并发修改需由调用方串行化。alias、默认服务器选择以及记录的凭据后端保持不变（`keyring` 仍为
  keyring，`aes` 仍为 aes；旧 v1 条目升级到 v2 时使用 AES）。需要更改后端请使用
  `config migrate`，更改默认服务器请使用 `config set-default`。只有被保留的凭据才从记录的
  backend 解析，因此即使旧钥匙串条目缺失，也可以同时替换密码与 OTP secret。新凭据先以新
  id 暂存，再原子替换文件；旧钥匙串条目只在提交后才删除，清理失败会报告为 warning。显式
  keyring 写入失败会保留旧配置与旧凭据不动（绝不静默降级到 AES）。成功时打印
  `[OK] Server '<alias>' updated (<path>)`，后端已知时再打印
  `[OK] Credential backend: <backend>`，warning 输出到 stderr；绝不打印密钥。配置缺失或
  无效、或 alias 不存在时在提示前就失败（退出码 1），alias 不存在时错误会列出可用 alias；
  缺少、为空或多余的 alias 是用法错误（退出码 2）。对所有字段都接受默认值（一路回车）并非
  空操作：仍会校验并在新服务器 id 下重写条目（适用时会重新暂存钥匙串条目）。
- `list` 只从元数据打印 `Alias / Host / Username / Default`（默认项标记 `*`）；不解析或
  解密密钥、不触碰钥匙串，也不重写文件。`remove` 删除一个 alias 及其精确的钥匙串账户；
  `set-default` 在不解析凭据的情况下修改默认服务器。
- `migrate` 把 v1 文件升级到 v2，并把一个 alias（或省略时的全部）的凭据迁移到指定后端；
  `auto` 优先 keyring，再回退 AES。目标凭据在文件变更前先以新 id 暂存，因此迁移失败会保留
  旧配置与旧凭据；成功提交后的钥匙串清理失败只作为 warning。

```bash
jms config add prod
jms config add backup --set-default --credential-backend aes
jms config update prod
jms config migrate prod --credential-backend keyring
```

### `jms ls`

```bash
jms ls [server] [-q|--search KEYWORD] [-n|--limit N]
```

| Flag | 默认值 | 含义 |
|---|---|---|
| `-q, --search KEYWORD` | — | 搜索关键字；非空搜索会遍历所有页并忽略 limit |
| `-n, --limit N` | `50` | 最多列出的资产数 |

列出已授权资产，包含 `Name / Address / Platform / Type` 与总数；可选服务器参数可写作
`prod` 或 `@prod`。失败写到 stderr，不向 stdout 输出。无匹配时打印 `No assets found.`。

```bash
jms ls @prod
jms ls prod -q mysql
jms ls -n 10
```

### `jms exec`

```bash
jms exec [flags] <target> [command...]
```

| Flag | 默认值 | 含义 |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | 终端后端（`websocket` 是 `ws` 的别名） |
| `-t, --timeout N` | `30` | 命令总超时时间（秒，必须为正数） |
| `--account ALIAS` | — | 账号 alias 覆盖（例如 `@USER`） |
| `--protocol PROTO` | — | 协议覆盖 |
| `--via tunnel` | — | 复用持久 tunnel，而不是新建直连连接 |

- `exec` 只在目标之前解析自身 flag。目标之后的一切原样作为远端命令，包括以 `-` 或 `--`
  开头的 token；可在目标前用 `--` 显式结束 `exec` flag。各 token 以单个空格拼接并只发送
  一次。
- **`ssh`：** KoKo SSH exec 通道。stdout 与 stderr 保持分离。成功时远端 stdout 去空白后
  连同末尾一个换行写到 stdout，远端 stderr 原样写到 stderr。远端非零退出时，已捕获 stdout
  （去空白）与 stderr（原样）都写到 stderr，并以远端状态退出（不额外打印 `Error:` 行）。
- **`ws`：** KoKo WebSocket 终端。只有一条合并输出流（没有独立 stderr）；输出经 ANSI/换行
  清理后作为 stdout，成功时去空白写到 stdout，非零退出时写到 stderr。退出码会透传。
  **`auto`：** 先尝试 SSH，仅在 SSH 连接建立失败时回退 WebSocket。命令一旦发出，失败绝不
  触发重试或回退；超时或断连后绝不会重新执行远端命令。
- **`--via tunnel`：** 在服务端支持且存在匹配 helper 时优先使用；通过持久 tunnel owner
  路由命令（没有 owner 时先创建）。tunnel 拥有 SSH 传输，因此 `--via tunnel` 不能与显式
  `-b/--backend` 组合；其他任何 `--via` 值都是用法错误（退出 2）。远端退出状态、分离的 SSH
  stdout/stderr 与 `-t` 超时行为与直连 SSH 相同；超时或失败的 tunnel 操作绝不重放。

```bash
jms exec web-01@prod 'uname -a'
jms exec -b ws web-01 whoami
jms exec --account root -- web-01@prod df -h
jms exec --via tunnel web-01@prod 'hostname'
```

### `jms login`

```bash
jms login [flags] <target>
```

| Flag | 默认值 | 含义 |
|---|---|---|
| `-b, --backend auto\|ssh\|ws` | `auto` | 终端后端（`websocket` 是 `ws` 的别名） |
| `--account ALIAS` | — | 账号 alias 覆盖 |
| `--protocol PROTO` | — | 协议覆盖 |
| `--via tunnel` | — | 复用持久 tunnel 及其真实 PTY |
| `--trzsz` | `true` | 在交互式 SSH 与 tunnel 会话中启用本地 trzsz 集成（`trz`/`tsz`） |
| `--no-trzsz` | off | 关闭本地 trzsz 集成 |
| `--download-path DIR` | — | 把 trzsz 下载保存到该本地目录，而不使用文件选择器 |

- `login` 恰好接受一个目标，不接受远端命令。它运行交互式 PTY shell，直到远端 shell 关闭
  或你按 **`Ctrl+]`**；`Ctrl+C` 转发给远端 shell，窗口大小变化会传播，退出、取消或出错时
  都会恢复本地终端状态。`SIGTERM` 与 `SIGHUP`（以及外部 `SIGINT`）会优雅取消会话；第二次
  中断强制退出。Windows 上 `Ctrl+Break` 是控制台控制事件，只本地取消而不转发。
- 非 TTY stdin 会干净失败并返回退出码 1；Windows 交互登录还要求 stdout 是真实控制台，
  重定向交互 stdin/stdout 会被拒绝。正常结束会话、远端 shell 关闭与 `Ctrl+]` 退出均为
  退出码 0。
- SSH 与 tunnel 登录默认在同一 PTY 中启用原生
  [trzsz](https://github.com/trzsz/trzsz-go) 支持。若远端 shell 有 `trz` 或 `tsz`，远端
  命令会打开本地文件选择器或保存对话框并显示本地进度；不会创建第二条 JumpServer 连接，
  同一会话可在嵌套 SSH、容器与 tmux shell 中使用。传输进行中，`Ctrl+C` 取消传输，
  `Ctrl+]` 等其结束后断开。WebSocket 登录不支持字节透明传输，照常继续；不包含 ZMODEM
  （`rz`/`sz`）。Linux 上本地选择器需要 `zenity`；`--download-path` 可让下载绕过选择器。
  本地目录在运行 `jms` 的机器上选择。远端命令请求覆盖时没有单独确认（例如 `tsz -y`）；
  对不受信任的目标请避免使用 `--download-path`。Windows 上相同 flag 通过控制台中继运行，
  使用原生 Windows 文件对话框。
- **`--via tunnel`：** 在服务端支持且存在匹配 helper 时优先使用；通过持久 tunnel 的 PTY
  操作路由会话，不能与 `-b/--backend` 组合。终端类型、颜色能力与初始尺寸来自本次调用，
  而不是 daemon 启动环境。`TERM` 经校验后转发，缺失、为 `dumb` 或非法时回退
  `xterm-256color`；仅转发白名单终端变量（`COLORTERM`、`TERM_PROGRAM`、
  `TERM_PROGRAM_VERSION`、`COLORFGBG`、`NO_COLOR`、`FORCE_COLOR`、`CLICOLOR`、
  `CLICOLOR_FORCE`），本地 `TERM` 为 `dumb` 时会去掉颜色声明。`PATH`、`SSH_AUTH_SOCK`、
  locale 与其他任意变量不转发。原始 PTY 输出（含颜色与控制序列）、resize 传播与 `Ctrl+]`
  行为与直连登录相同。

```bash
jms login web-01@prod
jms login -b ssh --account root my-host@prod
jms login --no-trzsz web-01@prod
jms login --via tunnel web-01@prod
```

### `jms sftp`

```bash
jms sftp [flags] <src> <dst>
```

远端一侧使用 `<asset>[@<server>]:<path>`；服务器别名默认为配置的默认服务器。方向自动
识别：本地 -> 远端为上传，远端 -> 本地为下载，远端 -> 远端为中继（SFTP 到 SFTP 流式
传输，绝不写入本地磁盘）。目标路径遵循 `cp` 语义（已存在的目录接收源；否则目标即指定
路径）。Windows 上，带盘符的路径（如 `C:\data\report.pdf`）与 UNC 路径（如
`\\server\share\report.pdf`）始终是本地一侧，不是远端规格；单字母资产名不能写作
`C:/path`（请使用显式服务器别名，例如 `C@server:/path`）。

| Flag | 默认值 | 含义 |
|---|---|---|
| `-j, --parallel N` | `4` | 并行 worker 数 |
| `-p, --policy full\|files_only` | `full` | `full` 允许大文件分块；`files_only` 每个文件整体传输 |
| `--split-policy seek\|split-files` | `seek` | 写入远端目标时分块的方式；下载始终使用 `seek` |
| `--chroot PATH` | `./` | 以 SSH-exec 语义表示的 SFTP chroot：`./` = HOME，`/` 禁用转换，其他值作为前缀 |
| `--no-verify` | off | 跳过传输后 MD5 校验与块级重试 |
| `-R, --recursive` | off | 递归目录 |
| `--skip-hidden` | off | 跳过隐藏文件与目录（以 `.` 开头） |
| `--account ALIAS` | — | 账号覆盖，同时应用于中继两侧 |
| `--via tunnel` | — | 为远端端点复用持久 tunnel |

- 多文件在 `-j` 个 worker 上并发执行。每个端点共享一条 SSH 连接与一个连接 token；每个
  worker 使用自己的 SFTP 通道。远端到远端中继每个端点使用一条连接/token，即使两端是同一
  资产或同一服务器。中继两侧分别解析与认证，两侧都成功才会开始传输；`--account` 应用于
  两侧，`-R`/`--skip-hidden` 应用于中继的目录树。
- 启用 `--policy full` 且使用多个 worker 时，大于 **256 MiB** 的文件会分块（最小块 16 MiB）。远端目标可以
  用 seek 写入预分配文件（`seek`，默认），也可以写每块 part 文件后用远端 `cat` 合并
  （`split-files`）。传输后对远端文件做 MD5 校验；失败块默认最多重传三轮，然后再次校验。
  `--no-verify` 关闭这些。中继通过两个 SFTP 端点之间的有界缓冲区流式传输，不使用本地磁盘。
- **`--via tunnel`** 让每个远端端点走持久 tunnel：SFTP 数据使用资产可信的系统
  `sftp-server`（或创建 owner 时配置的绝对 `--sftp-server`），MD5/校验命令使用 tunnel exec
  通道。同资产中继复用一个 owner；跨服务器中继会为每个端点各用一个 owner。并行、分块、
  MD5 校验/重试与 `--chroot` 规则不变。因为 helper 直接运行资产的 `sftp-server`，文件系统
  权限与审计记录可能与原生 KoKo SFTP 不同。任何不是 `tunnel` 的 `--via` 值都是用法错误
  （退出 2）。
- 进度与状态行写到 stderr。成功时向 stdout 写一行摘要（`Transfer complete: ...`）并以 0 退出；
  运行时失败退出 1；非法 flag 或传输规格在任何网络访问前作为用法错误退出 2。
```bash
# Same-server upload/download (preferred when tunnel prerequisites are met):
jms sftp --via tunnel ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp --via tunnel web-01@prod:/tmp/data.tar.gz ./data.tar.gz

# Direct mode:
jms sftp ./data.tar.gz web-01@prod:/tmp/data.tar.gz
jms sftp web-01@prod:/tmp/data.tar.gz ./data.tar.gz
jms sftp -R --skip-hidden ./project/ web-01@prod:/tmp/project/
jms sftp src@one:/data/out.bin dst@two:/backup/out.bin
```

### `jms ssh-pipe`

```bash
jms ssh-pipe [--via tunnel] [--config PATH] [-l <asset>] <args...>
```

用作 rsync `-e` 传输的 stdio 桥。rsync 以下列两种形式之一调用它：

- classic rsync：`jms ssh-pipe -l <asset> <server> <remote command...>`
- openrsync：`jms ssh-pipe <asset>[@<server>] <remote command...>`

openrsync 形式中，不带 `@<server>` 的 `<asset>` 使用配置的默认 JumpServer alias，与
`jms login <asset>` 完全一致；只有当资产属于另一个配置服务器时才加 `@<server>`。被
JumpServer 资产解析接受的地址（例如 `<asset-address>:/tmp/file`）也可作为默认 alias 下的
host-only 目标。classic `-l` 形式保留独立的 `<server>` 参数。

| 选项（位于第一个位置参数之前） | 含义 |
|---|---|
| `--config PATH` | 选择另一个配置文件（也可写 `--config=PATH`） |
| `-l <asset>` | classic rsync 资产 flag；后面的位置参数是 `<server>` |
| `--log-level LEVEL` | 在 `ssh-pipe` 之后指定日志级别（或把 `jms -l LEVEL` 放前面） |
| `--via tunnel` | 通过持久 tunnel 执行远端命令（也可写 `--via=tunnel`） |
| `--` | 结束 jms 选项解析 |
| `-h`、`--help` | 打印 ssh-pipe 帮助并退出 |

- jms 选项只在第一个位置 token 之前解析；从目标开始的所有内容原样传给远端命令，token 以
  单个空格拼接。目标之前的未知 jms 选项是用法错误（退出 2）。`ssh-pipe` 之后，`-l` 是
  rsync 的资产 flag，不是全局 log-level 简写。
- stdout 只承载远端命令的 stdout 字节（rsync 协议）；诊断与远端命令的 stderr 写到
  stderr。绝不显示提示：stdin 作为协议输入转发。已配置的 OTP secret 会自动使用；若服务器
  要求交互式 MFA，命令会干净失败，而不是消耗协议字节。
- 远端退出状态原样透传。桥接或建立失败会在 stderr 打印一行
  `jms ssh-pipe: fatal: ...` 并退出 1。
- **`--via tunnel`** 复用持久 tunnel 的全双工 stdio 通道，且必须位于目标之前。没有 owner
  时桥接会先创建 tunnel owner，且不显示交互式 MFA 提示，因此已配置的 OTP secret 会自动
  使用，仅支持交互式 MFA 的服务器会干净失败。若已有 owner 在自动续期失败后需要刷新会话，
  该回退登录同样非交互，绝不读取 stdin。
- **已知限制：** 经桥的 rsync **下载**在文件大于约 4 KB 时可能挂起，原因是 KoKo 半关闭
  问题（stdin EOF 会拆除通道）。下载请使用 `jms sftp`；支持的 rsync 方向是上传。Windows
  上不要把 Windows rsync（含 cwRsync/Cygwin）作为本地 `-e` 传输，即使加 `--via tunnel`；
  文件传输请使用 `jms sftp`（直连或 `sftp --via tunnel`）。

```bash
# Preferred when tunnel prerequisites are met (default alias):
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01:/data/

# Preferred when tunnel prerequisites are met (explicit server alias):
rsync -avz -e 'jms ssh-pipe --via tunnel' ./project/ web-01@prod:/data/

# Direct upload (verified direction):
rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
```

### `jms tunnel`

```bash
jms tunnel up [flags] <asset>[@<server>]
jms tunnel status [target] [--account ALIAS] [--protocol PROTO] [--json]
jms tunnel down TARGET [--account ALIAS] [--protocol PROTO]
jms tunnel down --all
```

| 命令 | Flag | 默认值 | 含义 |
|---|---|---|---|
| `up` | `--account ALIAS` | — | 用于目标查找的账号 alias |
| `up` | `--protocol PROTO` | — | 资产协议覆盖；必须解析为 `ssh` |
| `up` | `--serve-command PATH` | `jms` | 资产侧 helper 可执行文件；裸名称使用常见 PATH 前缀加继承的 PATH，包含 `/` 的路径按原样执行 |
| `up` | `--sftp-server ABS_PATH` | — | 资产 `sftp-server` 的绝对路径；默认探测可信系统路径 |
| `up` | `--stdin-window SIZE` | `1MiB` | helper RPC stdin 字节信用窗口（`32KiB`..`64MiB`；接受 `KiB`/`MiB` 等二进制后缀） |
| `up` | `--idle-timeout DURATION` | `30m` | 空闲该时长后退出 owner；`0` 表示永不；负值被拒绝 |
| `up` | `--json` | off | 以 JSON 输出状态 |
| `status` | `--account ALIAS` | — | 用于选择歧义 tunnel 的账号 alias；需要目标 |
| `status` | `--protocol PROTO` | — | 用于选择歧义 tunnel 的协议；需要目标 |
| `status` | `--json` | off | 以 JSON 输出状态 |
| `down` | `--all` | off | 停止当前用户拥有的全部 Go tunnel |
| `down` | `--account ALIAS` | — | 用于选择歧义 tunnel 的账号 alias；需要目标 |
| `down` | `--protocol PROTO` | — | 用于选择歧义 tunnel 的协议；需要目标 |

- `tunnel up` 为一个 SSH 资产建立或复用持久 tunnel。本地 owner 持有一条已认证的 KoKo SSH
  连接与一个 JumpServer API 会话；`--via tunnel` 命令通常借用该连接，而不是重新登录。owner
  进程与资产侧 `jms serve` helper 都是客户端发起的组件，不是 JumpServer 服务或通用 daemon。
  目标必须解析为 `ssh` 协议；解析到其他协议的 `--protocol` 会被拒绝。前提条件见
  [Tunnel 优先指引](#tunnel-优先指引)。
- **一次前台登录：** 创建 owner 时在前台执行一次正常登录/MFA 流程。owner 通过私有继承
  stdin 管道获得已认证的 API 会话以及当前服务器的内存刷新凭据（username、password 与可选
  OTP secret）。凭据与 token 绝不持久化，也不写入 argv、环境变量、状态或日志。owner 不读取
  配置/钥匙串，也不读写 Web 认证缓存。
- **健康链路是纯数据面（v1.2.3）：** SSH/helper 链路健康后，每次 `--via tunnel` 操作与每条
  新的转发 TCP 连接都复用它，不再 revalidate 资产、调用 JumpServer API 或创建新连接 token。
  绑定账号/协议权限检查与新 token 只在链路建立或重建时进行。因此权限撤销或 API 会话过期
  只会在下一次链路重建时被观察到，而不是在健康链路上。解析时使用的显式账号/协议覆盖不能
  作为权限证明。
- **会话过期与恢复：** 若链路建立/重建的 REST 调用收到 401 或明确的认证 403，owner 先使用
  内存凭据做有界 API 登录（配置了 OTP secret 时自动 TOTP；不做表单登录/cookie），并重试
  该 REST 请求一次。若自动续期失败，owner 在内部记录可恢复的待刷新诊断，并把认证失败作为
  操作错误返回；owner、forward listener 与映射保留，已开始的流继续运行，链路保持 degraded
  直到下一次用新会话重建。恢复有两条路径：调用 `Open` 的命令（`exec`、`login`、`sftp`、
  `ssh-pipe` 经 `--via tunnel`）在操作开始前看到失败，执行正常 `Login`（`ssh-pipe` 保持
  非交互且绝不读取 stdin），用一次轻量已认证 GET 验证新会话，再经仅 owner 可访问的本地
  控制端点把会话与刷新凭据交给同一 owner，并只重试开始前的链路重建/Open 一次；不调用
  `Open` 的 `forward up` 与 `tunnel up` 会主动检查 owner 内部的待刷新诊断，若存在则在添加
  映射或返回状态前执行同样的正常 `Login` + 交接。恢复绝不重建 owner、不丢 forward 映射、
  不重放已开始的命令。`tunnel status` 与 `tunnel down` 绝不登录、触发续期、打开资产会话或
  重置 idle。续期失败不是 tunnel 过期，也不会作为 `auth` 字段出现。如果 owner 启动本身报告
  认证过期错误，CLI 只刷新一次并只重试 owner 启动请求一次。
- **Idle 超时：** 没有活跃操作时默认 **30 分钟**。活跃操作保持 owner 存活；只读 status/list
  探测、失败的 open 尝试与 `tunnel status` 不重置 idle 计时。`--idle-timeout 0` 禁用过期
  （`idle_disabled: true`、`idle_timeout: "never"`）。setup 阶段被接受的操作（链路复用或
  重建/进程启动）在 setup 完成前也会阻止 idle 关闭，但不计为活跃操作；setup 失败不重置
  计时。即使会话暂时等待 CLI 刷新，已有 forward listener 也会保持 owner 存活。
- **状态与停止选择：** 不带目标的 `tunnel status` 列出所有活动 Go owner，没有时打印
  `No active tunnels.`；不带目标的 `tunnel status --json` 返回 JSON 数组。`tunnel down`
  需要目标或 `--all`（不能同时给），并中断所选 owner 的活跃操作而不重放。
  `tunnel down --all` 只停止本运行时管理的 Go tunnel owner；绝不触碰 Python tunnel owner。无 target 的
  `tunnel status` 与 `tunnel down --all` 不接受 `--account`/`--protocol`；这两个选择器需要目标，
  在目标匹配多个 owner 时用于消除歧义（否则为用法错误 2）。构建不匹配的活动 owner 会报告为
  incompatible，绝不接管：请用同一本地线协议的构建（例如匹配构建）显式 `tunnel down`，或
  等待其 idle 超时。

#### 状态字段

`tunnel up --json` 与 `tunnel status [target] --json` 使用同一对象；不带目标的
`tunnel status --json` 返回所有活动 Go owner 的数组。对象只暴露 tunnel 自身字段；JSON 中
没有 `auth` 字段，人类输出也没有 `auth=...`。自动续期失败是 owner 内部诊断与操作错误，不是
状态字段。为兼容旧 protocol-2 owner，CLI 在展示投影中把遗留内部值 `state=auth_expired`
归一化为 `state=degraded`。

| 字段 | 含义 |
|---|---|
| `asset`、`server`、`account`、`protocol` | 绑定的目标与协议（`ssh`） |
| `state`、`link` | `ready`/`degraded`/`shutting_down`；链路 `up`/`down` |
| `daemon_version`、`daemon_revision` | 本地 owner 构建身份 |
| `helper_version`、`helper_revision` | 经校验的 helper 构建身份 |
| `client_version`、`client_revision` | 查询 CLI 的构建身份 |
| `protocol_version`、`helper_protocol_version` | 本地 CLI/owner 协议（`2`）与资产 RPC 协议（`3`） |
| `compatible`、`capabilities` | 客户端与 owner 构建/本地协议是否兼容；helper 实际宣布的能力（`exec`、`pty`、`stdio`、`sftp`、`tcp`） |
| `pid`、`uptime`、`uptime_seconds` | 本地 owner PID 与单调时钟 uptime |
| `serve_pid`、`port` | **资产侧** helper PID 与资产 loopback 端口（不是本地监听端口） |
| `active_operations`、`pty_count`、`exec_count`、`sftp_count`、`stdio_count` | 当前业务操作数；当前 owner 自启动以来已开始的高层用户可见操作累计数（`login`、`exec`、`sftp`、`ssh-pipe`）——一次 sftp 传输即使打开多个内部 SFTP 通道也只计一次 |
| `forward_listeners`、`forward_count` | 当前 owner 持有的转发监听数，以及自启动以来成功的 `forward up` 请求累计数 |
| `idle_timeout`、`idle_disabled`、`idle_for` | idle 策略与当前空闲时间 |
| `telemetry`（可选） | 近期内存态负载与延时：并发峰值、定向载荷速率/累计字节、open/link-setup 延时与 helper 探测样本 |

状态绝不暴露 token、cookie 或凭据。人类输出打印 daemon `protocol=2`、helper `protocol=3`、
`operations: pty(logins)=N exec=N sftp=N stdio=N` 行以及
`forwarding: listeners=N total=N` 行。计数在操作开始时增加；内部 SFTP 校验命令不会增加
`exec`；owner 重启后计数归零。

owner 支持时，`telemetry` 增加每秒采样、约五秒的载荷速率窗口，生命周期并发峰值、近期建立延时
（最多 60 秒与 128 个成功样本）和一次观测性 helper PING 样本。`traffic.out` 为本地到资产、
`traffic.in` 为资产到本地，只计已成功交给下一端的载荷，不含帧、重传和探测流量。`open`
包含链路重建与远端建立，不是应用首字节延时或 RTT。helper 探测每十秒经既有链路执行，
包含新建通道时间，因此不是某个转发服务的响应时间。helper 在业务连接限额之外为它预留名额；
探测失败不改变隧道状态、认证、idle 或重连行为。查询 status 本身不触发探测。缺少 telemetry
表示旧 owner，而不是零；没有近期样本的窗口显示为不可用。精确窗口与失败语义见
[tunnel_zh.md](tunnel_zh.md#81-实时负载与延时统计)。

```bash
jms tunnel up web-01@prod --serve-command /opt/jms/jms --sftp-server /usr/lib/openssh/sftp-server
jms tunnel status web-01@prod --json
jms tunnel down --all
jms exec --via tunnel web-01@prod 'uname -a'
```

### `jms forward`

```bash
jms forward up -L [bind:]local_port:target_host:target_port TARGET
jms forward up --foreground -L ... TARGET
jms forward status [TARGET] [--account ALIAS] [--protocol PROTO] [--json]
jms forward down --local ADDR:PORT TARGET
jms forward down TARGET
jms forward down --all
```

`forward up` 向持久 tunnel owner 添加一个或多个本地 TCP 映射（没有 owner 时先启动）。省略
bind 时选择 `127.0.0.1`；本地端口为 `0` 时由 owner 选择临时端口并报告实际端点。
`target_host` 从资产侧解析和连接，而不是从工作站；资产自身 loopback 上的服务请用
`127.0.0.1`。映射中的 IPv6 字面量使用方括号。一次调用中的多个 `-L` 原子绑定。命令在
owner 绑定全部监听后返回；CLI 退出后监听继续保持。

| 命令 | Flag | 默认值 | 含义 |
|---|---|---|---|
| `up` | `-L, --local SPEC` | — | 可重复的 `[bind:]local_port:target_host:target_port` 映射；至少一个 |
| `up` | `--foreground` | off | 该命令退出时移除这些映射并关闭其连接 |
| `up` | `--max-connections N` | `64` | 每个映射接受的最大并发连接数（1–4096）；显式 `0` 被拒绝（退出 2） |
| `up` | `--account ALIAS` | — | 用于目标查找的账号 alias |
| `up` | `--protocol PROTO` | — | 资产协议覆盖；必须解析为 `ssh` |
| `status` | `--account ALIAS` | — | 用于选择歧义 tunnel 的账号 alias；需要目标 |
| `status` | `--protocol PROTO` | — | 用于选择歧义 tunnel 的协议；需要目标 |
| `status` | `--json` | off | 以 JSON 输出状态 |
| `down` | `--local ADDR:PORT` | — | 要移除的实际本地 `address:port`；需要目标 |
| `down` | `--all` | off | 移除所有兼容 owner 上的全部转发映射，不停止 owner；存在任一不兼容 owner 时整体失败且不删除任何映射 |
| `down` | `--account ALIAS` | — | 用于选择歧义 tunnel 的账号 alias；需要目标且不能与 `--all` 组合 |
| `down` | `--protocol PROTO` | — | 用于选择歧义 tunnel 的协议；需要目标且不能与 `--all` 组合 |

- **归属与生命周期：** 映射保存在 owner 内存中，不持久化到配置。移除映射会关闭其监听与
  活跃连接，但不停止 owner；最后一个映射移除后，owner 回到正常 idle 策略。`tunnel down`
  也会停止该 tunnel 拥有的全部监听。若 owner 退出、崩溃或被停止，其映射与监听即消失；
  没有任何组件会重启它、重新登录或恢复映射。请先检查 `forward status`/`tunnel status`，
  再重新运行 `forward up`（可能需要登录/MFA）。映射不会在重启或 owner 重启后恢复。
- **`--foreground`：** 创建归属于该控制会话的临时映射。`Ctrl+C`、CLI 被杀或终端断开都会
  移除这些映射并关闭其连接；监听不会在本次前台命令结束后存活。若其 tunnel owner 丢失，
  命令也会以错误结束。
- **数据面与认证：** 健康链路上每条被接受的本地 TCP 连接都是纯转发。owner 在既有已认证
  KoKo SSH 连接上打开独立的 helper RPC `tcp` 操作，不重新检查 JumpServer 权限；只有建立或
  重建 down 资产链路时才校验绑定资产。helper 从资产侧连接目标，并用显式 RPC 帧在每个方向
  传递 EOF，因为 KoKo 的 SSH channel EOF 无法可靠表达 TCP 半关闭。双向 TCP 半关闭均被保留，
  转发数据面中没有 CLI 进程。若 owner 的 API 会话暂时被拒绝，owner、监听与映射保留，并在
  可能时自动续期。`forward up` 会主动检查 owner 内部的待刷新诊断，若存在则在添加映射前执行
  正常 `Login` + 会话交接；它不调用 `Open`，也不重试映射。`forward status` 与
  `forward down` 绝不登录或触发续期。
- **不重连也不重放：** 被中断的转发连接不会自动重连或恢复。既有流会关闭，已发送的字节不会
  重放，客户端必须重新连接。新的本地连接会尝试新的 helper TCP 操作，且可能在开始前重建
  down 的资产链路。结果不明的映射请求绝不静默重放。
- **状态与移除：** `forward status --json` 输出 owner 对象数组 `{asset, server, account,
  protocol, pid, mappings}`；每个映射包含 `id`、`bind`、`local_port`、`target_host`、
  `target_port`、`max_connections`、`active`，以及可选的 `foreground`/`exposed`。当前 owner
  还可在同一 list 快照中为每个映射附带可选 `telemetry`（`peak_active`、`accepted_total`、
  近期 `open` 和定向 `traffic`）。不带目标的 `forward status` 列出所有兼容 owner 的映射
  （没有映射的 owner 不显示），且不接受 `--account`/`--protocol`；带目标时这两个选择器用于
  消除歧义。人类输出打印 owner 行与映射行，非 loopback 监听标记 `EXPOSED-on-non-loopback`；
  没有映射时打印 `No active port forwards.`。
  `forward down` 有三种模式：`--local ADDR:PORT TARGET` 按 `forward status` 在绑定归一化后
  报告的**实际** `address:port` 移除单个映射（使用报告值，而不是原始 `-L` 写法）；
  `TARGET` 移除该目标 owner 的全部映射；`--all` 移除所有兼容 owner 上的全部映射且不停止
  owner。`--all` 不能与目标、`--local`、`--account` 或 `--protocol` 组合；
  `--account`/`--protocol` 只有带目标时有效（用于消除歧义）。若存在任一不兼容 owner，
  `forward down --all` 会整体失败且不删除任何映射，不会跳过不兼容者。被拒绝的组合是用法错误
  （退出 2）。状态查询与移除只使用 owner-only 本地控制端点（Unix socket 或 Windows 命名
  管道），绝不使用本地 TCP。
- **安全告警：** 非 loopback bind 必须显式指定，并会报告为 exposed；非 loopback 监听可在
  本机之外访问。这是真实的未认证 TCP 数据端点：其他本地用户也能连接 loopback 监听，因此
  loopback 不是用户认证边界。目标可达性受资产网络与 helper 账号网络权限限制。helper 直接
  打开目标 TCP 连接，因此这条路径上没有逐目标 JumpServer ACL、资产 sshd `PermitOpen` 强制
  或载荷审计；KoKo 看到的是已认证的 helper 通道，而不是各个转发目标。不要把映射当作服务端
  强制执行的策略边界。初始范围仅本地到资产转发（`-L`）；不包含反向转发、SOCKS 与 Unix
  socket 转发。

```bash
jms forward up -L 8080:127.0.0.1:80 web-01@prod
jms forward up --foreground -L 8080:127.0.0.1:80 web-01@prod
jms forward status --json
jms forward down --local 127.0.0.1:8080 web-01@prod
jms forward down web-01@prod
jms forward down --all
```

### `jms serve`

```bash
jms serve [--listen 127.0.0.1:0] [--protocol 3] [--sftp-server ABS_PATH] [--stdin-window 1MiB] [--max-connections 16]
```

| Flag | 默认值 | 含义 |
|---|---|---|
| `--listen HOST:PORT` | `127.0.0.1:0` | 要绑定的 loopback host:port |
| `--protocol N` | `3` | tunnel RPC 协议版本 |
| `--sftp-server ABS_PATH` | — | 资产 `sftp-server` 可执行文件的绝对路径 |
| `--stdin-window SIZE` | `1MiB` | helper stdin 字节信用窗口（`32KiB`..`64MiB`；接受 `KiB`/`MiB` 等二进制后缀） |
| `--max-connections N` | `16` | helper RPC 最大并发连接数 |

`jms serve` 是 `jms tunnel` 使用的资产侧 helper。它在 tunnel 注册的 shell 中自动启动；
不是通用网络服务，正常使用无需手动调用。它只绑定显式 loopback 地址，先在 stdout 宣告
构建身份（`version` + `revision`）、RPC 协议与能力，**然后**才从 stdin 接受私有单行 token，
随后报告带真实 PID 与资产 loopback 端口的 ready 行。stdout 仅用于此启动握手；诊断写到
stderr。stdin（tunnel shell）关闭或 context 取消时退出，并取消活跃会话与进程组。客户端、
owner 与 helper 必须来自兼容构建。资产侧 helper 仅支持 Linux 与 macOS（不支持 Windows
资产侧 helper）。tunnel owner 以
`--listen 127.0.0.1:0 --protocol 3 --max-connections 64` 调用它（配置了
`--sftp-server ABS_PATH` 与 `--stdin-window` 时一并传入）。

```bash
# Normally launched by the owner; the equivalent helper invocation is:
jms serve --listen 127.0.0.1:0 --protocol 3 --max-connections 64 --stdin-window 1MiB
```

### `jms stat`

```bash
jms stat [server] [--since TIME] [--until TIME] [--timezone TZ] [--json]
```

对当前用户在半开窗口 `[since, until)` 内的审计记录取**一次**快照：资产会话来自
`/api/v1/terminal/my-sessions/`（按 `date_start` 排序），平台登录来自
`/api/v1/audits/my-login-logs/`（按 `datetime` 排序）；两个集合在窗口内都按时间与 `id`
最旧在前排序。可选 `server` 参数可写作 `prod` 或
`@prod`；省略时使用默认服务器。只读取已认证用户自己的记录。不打开资产会话，也不创建 SSH
连接。认证与其他命令相同，可能提示 MFA。

| Flag | 默认值 | 含义 |
|---|---|---|
| `--since TIME` | `--timezone` 下今天午夜 | 包含式起点（ISO 日期/时间或 JumpServer 展示时间戳） |
| `--until TIME` | 当前时间 | 排除式终点；不得在未来 |
| `--timezone TZ` | `Asia/Shanghai` | 无显式偏移的日期/时间所用时区 |
| `--json` | off | 输出脱敏 JSON 快照 |
| `--page-size N` | `1000` | 每页请求的最大记录数（1–1000） |
| `--max-pages N` | `20` | 每个端点的页预算（1–10000）；数据不完整即报错 |

- 上界（`until` / 快照时间）在认证**之前**捕获，因此 `stat` 自己的登录不在快照窗口内。
  日期表示所选时区的午夜；接受 ISO 形式（含显式偏移与小数秒）以及 JumpServer 展示时间戳，
  例如 `2026/12/27 10:00:00 +0800`。无偏移值使用所选时区。强制满足
  `since < until <= 捕获时间`。
- 分页按最新优先完整读取，带基于重叠的去重与漂移/重叠/预算检查。不完整、漂移或自相矛盾的
  审计数据会报错而不是报告零；只有可证明完整的分页链才会返回空结果。
- `--json` 输出固定脱敏 schema：`schema_version: 1`、`scope: "current_user"`、`server`
  （`alias`、`host`、`username`）、`snapshot_at`、`since`、`until`、`queries`（每端点
  分页/完成证据）、`sessions`、`logins`、`summary`（每个集合的计数）。固定白名单之外的
  字段被丢弃，未知记录状态保留而不被强制归为失败。人类摘要以警告结尾：**审计会话不是底层
  SSH 认证次数**；服务端提供的账号/host/资产标签在终端输出前会替换控制字符（JSON 会转义）。
- 退出码：`0` 成功；非法 flag/值（`--page-size`、`--max-pages`、`--timezone`、未知 flag、
  参数过多）在任何配置/网络访问前为 `2`；非法时间戳、反向/未来窗口（同样在配置/网络访问
  前）以及认证/API/分页不完整错误为 `1`。只有收集到完整快照时才会向 stdout 写入内容。
- 审计记录语义与测量说明（资产会话与平台登录的差别、暖 Web 缓存、续期/交接）见
  [tunnel 设计 §9](tunnel_zh.md#9-jms-stat-审计快照)。

```bash
jms stat @prod --since 2026-12-27 --until 2026-12-28 --json
jms stat --timezone Asia/Shanghai --since '2026-12-27 10:00:00'
```

### `jms update`

```bash
jms update
jms update --check
jms update --source https://mirror.example/github.com/GCS-ZHN/jms-cli --check
JMS_RELEASE_BASE=https://mirror.example/github.com/GCS-ZHN/jms-cli jms update
```

`jms update` 检查配置的发布来源；未指定 `--check` 时安装更新的稳定版。`--check` 仍验证发布信息，
但不会下载归档或修改文件。`--source` 可以重复，并完整替换来源顺序；`github` 是官方来源的简写。
未给 `--source` 时，`JMS_RELEASE_BASE` 替换官方来源，变量也未设置时只访问 GitHub。退出码沿用普通
CLI 契约：检查成功（包括发现问题但有更新）为 0；网络、完整性、安装归属或替换失败为 1；flag
非法为 2。

只有经过签名发布流水线生成的稳定版构建参与更新。`jms update` 拒绝开发版、预发布版、`go install`
构建和包管理器管理的安装；不支持降级、固定任意版本、从任意 URL 安装、普通命令启动时自动检查或
自动提权。这些安装继续使用 `go install` 或原来的包管理器更新。

发布描述是一份带版本号的 ASCII 清单，使用 ECDSA P-384 和 SHA-384 签名。公钥固定在程序及安装器
中，绝不信任清单或镜像声明的密钥。必须先有一个受信公钥的签名验证通过，才能解析字段。被签名的
描述固定版本、提交、平台归档及归档和程序的大小与 SHA-256；更新程序检查下载大小和两个哈希，
解包时只接受指定名称的普通程序文件。拒绝 HTTP，重定向后也一样，没有关闭证书校验的选项。旧的
`checksums.txt` 仍随版本发布供旧安装器使用，但它不是信任根。

来源必须在 HTTPS 地址下提供 GitHub 的发布布局，包括
`/releases/latest/download/release.manifest`、每个受信密钥对应的签名文件，以及
`/releases/download/<tag>/<archive>`。把完整 GitHub 仓库地址写入 `JMS_RELEASE_BASE` 即可使用
URL 前缀转发。静态镜像必须先复制完描述、签名和归档，再切换自己的“最新”入口；有效但陈旧的镜像
可以拖延更新，不能强制降级。传输失败可以继续尝试显式列出的下一来源；未知密钥、签名错误、格式
错误或内容哈希不符会结束本次尝试且不改变安装，也不会跨尝试拼接文件。请求不携带 JumpServer
凭据、cookie、用户配置或 GitHub token，也不需要登录；系统代理和自定义 CA 设置仍生效。镜像能
观察请求了哪些版本。

官方安装器会在程序旁写入 `jms-install.receipt`。Unix 记录程序和相对 `jumpserver` 软链，更新以
原子重命名替换真实程序并保留软链。Windows 记录程序和复制出的别名；一个从已验证新程序启动的
临时 helper 等待更新进程退出后替换全部已登记文件、验证结果，并在失败时回滚。下一次运行 `jms`
会等待未完成的事务并报告结果。文件被其他进程占用或目录权限不足会使替换安全失败；`jms` 不结束
其他进程，也不提权。解压归档的安装没有这份记录，只更新当前真实程序。

存在持久的本地 tunnel/forward owner 时拒绝更新，因为 owner 与客户端要求构建身份一致。先用对应的
`jms tunnel down` 或 `jms forward down` 停止它们。更新不会重启链路、结束会话或向资产上传新
helper。已有进程和资产端 helper 保持旧版本；建立新 tunnel 链路前，还需通过资产端流程单独更新
helper。

安装脚本采用同一套签名清单和镜像规则，并在成功安装后写入记录。Linux/macOS 除 curl、tar 和
SHA-256 工具外还需要 OpenSSL；Windows PowerShell 5.1+ 使用内置密码学接口。缺少验证工具时直接
失败，不回退到校验值。安装脚本在执行前无法验证自身，因此脚本本身应从官方仓库或已经信任的副本
取得；镜像控制可用性，不决定被修改的内容是否可接受。

## 已知限制

- **平台范围：** 已发布 Linux/macOS（amd64/arm64）与 Windows amd64 客户端。不支持 Windows
  资产机、Windows arm64 客户端与资产侧 Windows helper。交互登录需要真实终端（Unix TTY 或
  支持 VT 输出的 Windows 控制台）。真实 Windows 验收仍存在未完成/部分完成项，见
  [WINDOWS_CHECKLIST.md](../testdata/acceptance/WINDOWS_CHECKLIST.md)。
- **KoKo 输出与传输限制：** 远端命令立即以非零状态退出时，KoKo 可能在转发前丢失
  stdout/stderr。退出码可靠。若输出重要，请在退出前加短暂延迟（约 0.3 秒）或重定向输出。
  **部分 KoKo 部署上的直连 SSH exec：** 远端 stdout/stderr 可能被合并、状态可能被报告为 0、
  远端命令可能在通道关闭或取消后继续存活；存在匹配 helper 时，`jms exec --via tunnel`
  会保留流/状态并通过 helper 清理。WebSocket 终端把 stdout 与 stderr 合并为一条清理后的文本
  流，不是 SSH 独立通道的字节等价替代。`ssh-pipe` 下载大于约 4 KB 时可能挂起；只支持上传
  方向。下载请使用 `jms sftp`。
- **验收范围与跨服务器中继：** 部分 tunnel/forward/stat 场景在验收清单中仍为 NOT RUN 或
  PARTIAL；本地假服务测试仅为回归，不是验收证据。Tunnel SFTP 上传、下载与同资产中继已通过
  真机验证；引擎已用两个独立 SFTP 服务器测试，同资产中继也已真机通过。两个真实 JumpServer
  管理资产之间的中继（直连或 `--via tunnel`）尚未真机验证。见 [tunnel_zh.md](tunnel_zh.md)
  与 [../testdata/acceptance/](../testdata/acceptance/)。
- **认证缓存保护：** 缓存的 Bearer 与 cookie 值使用随机每用户本地密钥加密，而非操作系统
  钥匙串。文件权限与加密只保护静态状态，不能抵御以同一用户运行的恶意进程。吊销服务器会话
  或清理本地缓存不会终止已经打开的连接。
- **钥匙串覆盖：** Linux Secret Service 与 CLI 级真实 AES 到 keyring 的 `config migrate` 未单独验证；
  macOS Keychain 的真实钥匙串 `config update` 与配置创建/删除流程已由包集成测试和 gated CLI
  钥匙串测试覆盖；CI/无头运行会跳过钥匙串测试。跳过不是通过。
- **未实现：** JumpServer 管理/管理 API（资产/用户/权限 CRUD）、服务端服务或管理 daemon，
  以及包管理器分发（Homebrew、Scoop、WinGet、PyPI、npm）。发布仅通过 GitHub Releases。
- **自更新范围：** `jms update` 只替换带发布标记的本机程序。不能更新 `go install` 或包管理器
  安装、正在运行的 tunnel/forward owner，也不能更新资产端 helper。Windows 替换在更新进程退出后
  完成；见 [`jms update`](#jms-update)。

相关文档：[README](../README_zh.md)、[tunnel 设计](tunnel_zh.md)、
[Go 库](library_zh.md)、[发布记录](releases_zh.md)、
[开发指南](../DEVELOP_zh.md)、[贡献指南](../CONTRIBUTING_zh.md)。
