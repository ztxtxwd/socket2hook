<img src="assets/icon.svg" width="64" height="64" alt="">

# socket2hook

飞书 WebSocket 长连接 → Webhook 中继：通过与飞书建立长连接，把收到的事件**原封不动**地转发到每个应用配置的 `target_url`，从而让内网（无公网地址）的服务也能像处理 Webhook 一样处理飞书事件。

- **单个程序**：Go + [MyGo](https://mygo.run) 构建的原生桌面客户端，Linux 发行包约 12.9 MB，无额外运行时依赖、无 cgo；Windows 安装包另带一个同源的控制台版供终端 CLI 使用（见「在 Windows 上使用 CLI」）。
- **桌面常驻**：图形界面管理应用（增删改、状态、日志），关闭窗口后退到系统托盘继续中继，可设置开机自动启动。
- **无界面常驻**：同一二进制也支持 `start --daemon` 后台守护进程与 systemd 托管，适合服务器。
- **完整 CLI**：不管运行的是桌面客户端还是无界面守护进程，都能在终端里增删改应用、看实时状态、重启单个连接、管配置——与界面共用同一份配置文件，秒级热生效。
- **多应用热增删**：随时新增/删除/修改应用配置，秒级生效，无需重启整个服务；直接手动编辑配置文件同样会热重载。
- **至少一次投递**：转发成功（目标返回 2xx）后才向飞书确认；失败退避重试，最终失败回失败码由飞书重投递。目标方应按 `header.event_id` 幂等去重。

## 快速开始

### 安装

从源码构建（需要 Go 1.27+）：

```sh
git clone <仓库地址> socket2hook && cd socket2hook
go mod tidy

# 开发模式运行桌面客户端（窗口）
go tool mygo dev

# 打包发布产物（当前平台的可执行文件 + deb/rpm/tar.gz 等）
go tool mygo build -platform linux/amd64   # 64 位 Linux
go tool mygo build -platform darwin/universal  # macOS 通用二进制（Apple Silicon + Intel，生成 .dmg）

# Windows 安装包：先构建控制台版命令行程序（安装时放进 bin\ 并加入 PATH）
go build -trimpath -tags cli -ldflags "-s -w" -o resources/windows-amd64/bin/socket2hook.exe .
go tool mygo build -platform windows/amd64

# 或者不用 MyGo 打包链、只要一个裸二进制：
go build -trimpath -ldflags "-s -w" -o socket2hook .
```

### 打开界面，添加第一个应用

双击运行桌面客户端，点击「＋ 添加应用」，填写三个必填项：

| 字段 | 说明 |
|---|---|
| App ID | 飞书应用的 `app_id`（`cli_` 开头），在开发者后台「凭证与基础信息」查看 |
| App Secret | 对应的 `app_secret` |
| 目标 Webhook URL | 你的内网服务地址，如 `http://127.0.0.1:8080/feishu/webhook` |

### 在飞书后台打开长连接

应用必须先在飞书开发者后台开启长连接，否则不会有任何事件送达：

1. 打开该自建应用的「事件与回调」；
2. 「订阅方式」选择 **使用长连接接收事件/回调**；
3. 在事件列表中订阅需要的事件（例如 `im.message.receive_v1`）；
4. 发布版本生效。

之后给机器人发条消息试试：界面中对应应用的状态变为「已连接」，日志里出现「已转发事件…」，你的 `target_url` 服务应收到与 Webhook 模式完全相同的 JSON 报文。

## 配置文件

桌面客户端的配置默认保存在 `~/.socket2hook/socket2hook.config.json`（当前目录若已有 `socket2hook.config.json` 则优先使用它）。无界面模式与桌面客户端共用同一解析规则，无界面模式也可用 `--config` 指定路径，家目录配置同样会被找到。

```json
{
  "apps": [
    {
      "app_id": "cli_0123456789abcdef",
      "app_secret": "在飞书开发者后台中获取",
      "target_url": "http://127.0.0.1:8080/feishu/webhook"
    }
  ]
}
```

每个应用必填 `app_id`、`app_secret`、`target_url` 三项（配置来源优先级见下文），可选字段：

| 字段 | 默认 | 说明 |
|---|---|---|
| `name` | `app_id` | 界面与日志中的显示名称 |
| `domain` | `feishu` | 开放平台域，国际版 Lark 应用填 `lark` |
| `headers` | — | 转发时附带的额外请求头，如 `{"Authorization": "Bearer ..."}` |
| `timeout_ms` | 10000 | 单次转发超时（毫秒） |
| `retries` | 2 | 失败重试次数（指数退避：1s、2s、4s…上限 30s） |
| `retry_delay_ms` | 1000 | 首次重试等待（毫秒） |
| `disabled` | false | 为 `true` 时保留配置但不建立长连接（界面「断开连接」或 CLI `apps disconnect` 会置为 `true`） |

顶层对象还可写全局默认项 `verbose`、`timeout_ms`、`retries`、`retry_delay_ms`（应用级字段优先）。顶层写成数组或单个应用对象同样合法。

**配置来源优先级**（无界面模式）：命令行三标志 → `--config` / 环境变量 `SOCKET2HOOK_CONFIG` / 当前目录默认配置文件 → 环境变量三件套（单个应用）：

```sh
socket2hook start --app-id cli_xxx --app-secret xxx --target-url http://localhost:8080/webhook
FEISHU_APP_ID=cli_xxx FEISHU_APP_SECRET=xxx FEISHU_TARGET_URL=http://localhost:8080/webhook socket2hook start
```

运行中的守护进程/客户端会监视配置文件：保存后自动比对，新增应用即建立新连接、删除应用即断开、改了字段即重启该连接，写坏的配置会被拒绝并保持原状（日志有提示）。

## 转发语义

每次收到事件，socket2hook 向该应用的 `target_url` 发一个 POST：

```
POST /feishu/webhook
Content-Type: application/json; charset=utf-8
User-Agent: socket2hook/1.0.0
X-Socket2Hook-App-Id: cli_0123456789abcdef

{"schema":"2.0","header":{"event_id":"...","event_type":"im.message.receive_v1",...},"event":{...}}
```

- 请求体与飞书 Webhook 模式下收到的报文**逐字节一致**（含 `schema`、`header.token` 等全部字段）；你的 Webhook 处理逻辑几乎可以无改动迁移。加密事件则原样转发 `{encrypt}` 密文，仍由目标方用其 `encrypt_key` 解密。
- 返回 **2xx** 视为成功；408/429/5xx、网络错误与超时按配置重试（每次重发的请求体完全一致）；其余 4xx 视为目标确定性拒绝，不重试。
- 全部尝试失败后向飞书回复失败码，飞书会择时重投递——因此同一事件可能被送达多次（至少一次语义），请以 `header.event_id` 幂等处理，并尽快返回 2xx（慢处理请异步做）。
- **卡片回包**：若目标的响应体是 JSON 对象，它会被作为长连接回包发回飞书（`card.action.trigger` 更新卡片、URL 预览等场景依赖于此），与 Webhook 模式下用 HTTP 响应体回包的行为对应。
- `app_ticket` 事件不转发（自建应用不需要；业务 Webhook 也不处理它）。

## 桌面客户端

- 窗口中可查看每个应用的连接状态（已连接/连接中/重连中/已终止/已断开）、连接时间、累计转发次数与最近错误，底部有运行日志。
- 点「编辑」修改任意字段（App Secret 留空表示不修改），点「删除」会先确认；保存即写回配置文件。
- 点「断开连接」会关闭该应用的长连接但保留配置（写入 `disabled: true`，已断开的连接不再自动重连），按钮变为「连接」，点一下即可恢复；「重启连接」仅在连接未断开时可用。
- **关闭窗口不会退出程序**：它会隐藏到系统托盘，程序继续在后台中继。托盘菜单可以「打开 socket2hook」「添加应用」、查看连接状态汇总、开关「开机自动启动」与真正退出。
- 同一时间只运行一个实例，重复双击应用只会把已有窗口切到前台。若无界面守护进程已在运行，桌面客户端也会拒绝再启动一套连接。
- 程序在后台运行时会阻止系统对不可见进程的节流（App Nap / EcoQoS），保证长连接与转发稳定。
- **断网、休眠唤醒后自动恢复**：连接建立后立即 ping，心跳间隔取服务端配置与 20 秒的较小值；超过「一个心跳周期 + 10 秒」收不到任何数据（含 pong）就判定连接已死并重连。首次重连只做 0–2 秒抖动，网络恢复后一两秒内即可连回，之后按服务端间隔退避，且**不会因重连次数用尽而永久停止**，无需手动重启应用。

## 命令行（CLI）

不管有没有界面，终端都能完成全部操作：界面与 CLI 改的是同一份配置文件，
运行中实例（桌面客户端、后台守护进程或前台 `start`）都会自动监视并秒级热重载，
输出会注明本次修改是否会对运行实例生效。退出码：`0` 成功、`1` 运行/配置错误、`2` 用法错误，
需要脚本编排时可用 `--json`（`status`/`apps`/`config` 主要命令均支持）。

### 在 Windows 上使用 CLI

Windows 安装程序会安装桌面程序 `socket2hook.exe`（窗口与托盘）和控制台版
`bin\socket2hook.exe`（同一个 CLI，供终端使用），并把 `bin` 目录加入**当前用户**的
`PATH`；卸载时只移除安装程序添加的那一条。安装后**新开**的 cmd / PowerShell / Windows Terminal
即可直接运行 `socket2hook status`；安装前已打开的终端需要重开才能读到新的 `PATH`。
从源码打包时也要先执行上面「安装」一节的 `go build -tags cli ...`，否则安装包只有桌面程序，
安装程序不会修改 `PATH`。

macOS 的 `.dmg` 只有 `.app`，不会修改 `PATH`；需要在终端使用 CLI 时，可把包内二进制链到
`/usr/local/bin`（桌面版与 CLI 是同一个二进制）：

```sh
sudo ln -sf "/Applications/socket2hook.app/Contents/MacOS/socket2hook" /usr/local/bin/socket2hook
```

### 服务生命周期

```sh
socket2hook gui                       # 启动桌面客户端（不带参数运行二进制等价）
socket2hook start --daemon --config ./socket2hook.config.json   # 后台启动（Unix）
socket2hook start --config ./socket2hook.config.json            # 前台常驻（Ctrl+C 优雅退出）
socket2hook status                    # 运行状态：pid、模式、配置、每个应用的实时连接/转发数/错误
socket2hook status --json             # 同上，结构化输出
socket2hook logs -f                   # 跟随日志（桌面与守护模式共用 ~/.socket2hook/socket2hook.log）
socket2hook reload                    # 立即重载配置（向无界面实例发 SIGHUP；直接改文件也会自动热重载）
socket2hook restart --config ./socket2hook.config.json          # 重启整个守护进程
socket2hook stop                      # 停止运行实例 (pid：~/.socket2hook/socket2hook.pid)
```

systemd 示例（`/etc/systemd/system/socket2hook.service`）：

```ini
[Unit]
Description=socket2hook Feishu event relay
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/socket2hook start --config /etc/socket2hook/socket2hook.config.json
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

`SIGKILL` 后 pidfile 会过期，下次 `status`/`stop` 会自动清理；向无界面进程发送 `SIGHUP` 可立即手动重载（桌面客户端不需要信号，自动监视即生效）。

### 在终端管理应用

```sh
{{SECRET_6cf7bd47}} apps list                                   # 列出应用与实时状态（永不显示密钥）
{{SECRET_6cf7bd47}} apps add --app-id cli_xxx --app-secret xxx --target-url http://127.0.0.1:8080/hook
echo "$FEISHU_APP_SECRET" | {{SECRET_6cf7bd47}} apps add --app-id cli_xxx --target-url http://127.0.0.1:8080/hook --app-secret-stdin   # 密钥走管道，不入 shell 历史
{{SECRET_6cf7bd47}} apps edit cli_xxx --target-url http://127.0.0.1:9090/new --name 客服机器人   # 选择器也可用名称/app_id 前缀
{{SECRET_6cf7bd47}} apps show cli_xxx --json
{{SECRET_6cf7bd47}} apps restart cli_xxx                      # 重启该应用的连接（服务整体不重启）
{{SECRET_6cf7bd47}} apps disconnect cli_xxx                   # 断开该应用的长连接但保留配置（也可 --all 断开全部）
{{SECRET_6cf7bd47}} apps connect cli_xxx                      # 重新连接已断开的应用（也可 --all 恢复全部）
{{SECRET_6cf7bd47}} apps remove cli_xxx --yes                 # 删除（交互终端会确认；删光后实例继续运行待命）
```

`add/edit` 支持可选字段 `--name/--domain/--timeout-ms/--retries/--retry-delay-ms/--header K=V`（重复）；
`edit` 另支持 `--remove-header K`、`--clear-headers`，不给 `--app-secret` 即保留原值。
`disconnect` 与 `connect` 通过修改配置文件中的 `disabled` 字段生效（与界面共用同一热重载通道），
运行中实例会在数秒内断开/重连该应用；服务未运行时设置也会持久化，下次启动按该状态执行。
`apps restart` 只重启启用中的应用，对已断开的应用会提示改用 `apps connect`。
重复添加同一 `app_id` 会报错并指向 `apps edit`。删到最后一个应用时配置文件保留空列表，
运行实例断开全部连接但继续监视文件，可随时 `apps add` 热添加回来。

### 在终端管理配置

```sh
{{SECRET_6cf7bd47}} config init                               # 交互式创建配置文件（或带 --app-id/--app-secret/--target-url 一步建好）
{{SECRET_6cf7bd47}} config validate                           # 不启动服务即可校验（含至少一个应用的要求）
{{SECRET_6cf7bd47}} config path                               # 打印实际使用的配置文件路径
{{SECRET_6cf7bd47}} config edit                               # 用 $EDITOR 编辑，保存后自动校验
{{SECRET_6cf7bd47}} help apps                                 # 各命令帮助（也能用 <命令> --help）
```

运行实例会把每个应用的实时状态写到 `~/.socket2hook/socket2hook.status.json`
（请求头凭据落盘前打码），`status`/`apps list` 据此展示；该文件缺失时自动降级为
只展示已配置的应用。状态文件路径可用 `--statusfile`/环境变量 `SOCKET2HOOK_STATUSFILE` 指定。

## 无界面/守护进程模式

适合服务器、容器与 systemd：用法见上节「命令行（CLI）」的服务生命周期部分；
前台 `start` 仍支持原有三标志方式（重复出现 `--app-id` 可叠加多个应用）与环境变量单应用方式。

## 安全注意事项

- 配置文件包含 app_secret：通过界面保存时始终使用 `0600` 权限，请勿提交进版本库（仓库的 `.gitignore` 已排除它）。
- 日志中 `target_url` 的查询串会被打码，但请求头中的自定义凭据（如 Authorization）只发往你的目标服务，不会写入日志。
- 桌面客户端仅在本机界面操作，不对外开放任何端口；CLI 的状态文件（socket2hook.status.json）同样只记连接状态，请求头值落盘与输出时一律打码，`app_secret` 任何终端输出中都不会出现。

## 开发

```sh
go mod tidy
go test ./...        # 含帧编解码、配置校验、转发重试、GUI 视图（无窗口）与守护进程全链路测试
go vet ./...
go tool mygo dev     # 开发模式运行桌面客户端
```

测试中可用环境变量 `SOCKET2HOOK_FEISHU_ENDPOINT` 把长连接地址发现请求指到本地服务，以离线方式验证守护进程行为（正常运行无需设置）。

## 许可证

MIT，见 `LICENSE`。
