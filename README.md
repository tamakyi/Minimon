# Minimon

轻量的服务器状态聚合工具：**一个二进制、两个子命令**（`server` / `agent`），状态保存在单文件 SQLite（纯 Go 驱动，无 CGO），看板内嵌单页、无前端构建、无消息队列、无外部服务依赖。

- **Dashboard（`minimon server`）**：接收 Agent 上报、判定离线、计算阈值与检查项告警、分发通知，并提供单文件看板（`//go:embed`）。
- **Agent（`minimon agent`）**：每 10 秒（可调）采集并推送 CPU、内存、磁盘、1 分钟负载、网速、运行时长，以及**指定端口连通性**与**指定进程是否在运行**。
- **上下线通知**：超过 `offline_after` 秒没收到上报即判定离线并**立即**推送；恢复上报后推送“恢复上线”。
- **资源异常通知**：CPU / 内存 / 磁盘连续 N 次超过阈值才告警，支持冷却期重复提醒、滞回恢复。
- **端口 / 进程检查告警**：检查项连续 N 次不通过才告警，持续失败定期提醒，恢复后发送“已恢复”。
- **访问控制**：看板页面与 `/api/servers` 必须通过 **HTTP Basic 认证**；Agent 上报使用独立的接入 Token；仅 `/healthz` 开放探活。
- **通知渠道**：企业微信、钉钉、飞书、Bark、Telegram、**MeoW（域名与用户 ID 可配置）**、通用 Webhook。
- **SQLite 持久化**：`servers / history / rule_states / checks / events` 五张表；重启后服务器清单、离线状态、告警状态不丢、不重复告警。

## 实测占用

| 项目 | 实测值（v0.2.0） |
|---|---|
| 二进制体积 | Linux amd64 17.9 MB / Linux arm64 16.9 MB / Windows 17.9 MB（Go 1.27.5 编译；单文件，纯 Go、无动态库） |
| 内存（Windows 工作集） | Server ≈ 15–17 MB；Agent ≈ 18 MB（未开进程检查），开启进程检查时 ≈ 27 MB（Linux 上通常更低） |
| SQLite 数据库 | 1 台服务器 + 8 个采样点 + 4 个检查项 + 5 条事件时 45 KB |
| 依赖 | Agent 采集用 `gopsutil v3`；SQLite 驱动 `modernc.org/sqlite v1.64.0`（纯 Go）；其余为标准库 |

## 目录结构

```
minimon/
├── main.go              # 入口：server / agent / version
├── config.go            # 配置加载、默认值、首次运行生成 Token 与看板密码
├── store.go             # 核心状态机（SQLite）：上下线、阈值告警、端口/进程检查、事件
├── notify.go            # 通知渠道（含 MeoW）与顺序分发队列
├── server.go            # HTTP 服务、Basic 认证、API、离线巡检
├── agent.go             # 指标采集、端口/进程检查与上报
├── web/index.html       # 内嵌看板（单文件，原生 JS + SVG 迷你折线图）
├── *_test.go            # 29 个单元测试（状态机 / 检查项 / 认证 / 配置 / 通知报文 / Agent 检查）
├── server.example.json  # 配置示例
├── docs/preview.html    # 看板静态预览（模拟数据，含端口/进程检查标签）
└── dist/                # 三个平台的预编译产物（不入库）
```

## 快速开始

要求：Go 1.27.5+（`go.mod` 已声明 `go 1.27.5`；仅自行编译时需要）。本机 Go ≥ 1.21 且 `GOTOOLCHAIN=auto`（默认）时会自动下载并使用 1.27.5 工具链，无需手工安装；国内网络可配合 `GOPROXY=https://goproxy.cn,direct` 与 `GOSUMDB="sum.golang.org https://goproxy.cn/sumdb/sum.golang.org"`。

```bash
# 1. 构建（国内网络拉不下依赖时先执行：GOPROXY=https://goproxy.cn,direct go mod tidy）
go build -o minimon .

# 2. 启动 Dashboard（首次运行自动生成 server.json，并在日志里打印接入 Token、看板账号与密码）
./minimon server -config server.json

# 3. 在每台被监控服务器上运行 Agent（二进制可直接复制到目标机，无需装运行时）
./minimon agent -server http://<Dashboard地址>:8080 -token <TOKEN> -name hk-1 -interval 10s \
                -ports 80,443,6379 -procs nginx,redis-server

# 4. 浏览器打开 http://<Dashboard地址>:8080，输入看板账号密码（默认 admin / server.json 中的 auth_password）
```

首次启动日志示例：

```
已生成默认配置: server.json
Agent 接入 Token: 3f9a...
看板登录账号: admin  密码: 8c1d...（HTTP Basic 认证；可在配置中修改 auth_user / auth_password 后重启）
Minimon Dashboard 已启动: http://localhost:8080 （SQLite: minimon.db）
```

交叉编译（`dist/` 下已带现成产物）：

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o dist/minimon-linux-amd64 .
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o dist/minimon-linux-arm64 .
```

### Agent 参数

| 参数 | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `-server` | `MINIMON_SERVER` | 必填 | Dashboard 地址，如 `http://10.0.0.5:8080` |
| `-token` | `MINIMON_TOKEN` | 必填 | 接入 Token（`server.json` 中的 `token`） |
| `-id` | `MINIMON_ID` | 主机名 | 服务器唯一 ID，注册后保持稳定 |
| `-name` | `MINIMON_NAME` | 等于 ID | 看板显示名称 |
| `-interval` | `MINIMON_INTERVAL` | `10s` | 上报间隔（≥1s） |
| `-root` | `MINIMON_ROOT` | `/` 或系统盘 | 磁盘使用率监控挂载点 |
| `-ports` | `MINIMON_PORTS` | 空 | 端口检查列表，逗号分隔，见下 |
| `-procs` | `MINIMON_PROCS` | 空 | 进程检查列表，逗号分隔，见下 |
| `-once` | — | false | 采集并上报一次后退出（调试用） |
| `-verbose` | — | false | 打印每次上报结果与未通过的检查项 |

## 端口 / 进程检查

```bash
# 端口：6379 等价于 127.0.0.1:6379；也可以写其他主机，如 10.0.0.8:3306
-ports 80,443,127.0.0.1:6379,10.0.0.8:3306
# 进程：按进程名匹配
-procs nginx,redis-server,my-worker
```

- **端口检查**：Agent 对目标发起 TCP 连接，单次超时 1.5 秒，多个端口并发拨号（不会拖慢上报）；连接成功即正常，失败时把系统错误（如 `connection refused`）作为原因随上报带给 Dashboard。
- **进程检查**：遍历本机进程，先按进程名匹配（忽略大小写；Windows 下 `nginx` 与 `nginx.exe` 等价；Linux 兼容 `comm` 15 字符截断），非 Windows 平台再用命令行首参数兜底（仅当第一次按名称没找到时才扫描命令行）。
- **告警规则**：Agent 每次上报当前全部检查结果；Dashboard 为每个 `(服务器, 类型, 目标)` 保存状态：
  - 连续 `alert_after` 次检查失败 → 告警：`[Minimon] hk-1 端口 127.0.0.1:6379 不可达` / `[Minimon] hk-1 进程 nginx 未运行`，正文带失败次数和原因；
  - 持续失败时每 `cooldown` 秒最多再提醒一次（标题带“仍不可达 / 仍未运行”）；
  - 一次检查通过立即发送恢复通知：`[Minimon] hk-1 端口 127.0.0.1:6379 已恢复` / `[Minimon] hk-1 进程 nginx 已恢复`。
- **变更与离线**：Agent 改了 `-ports` / `-procs` 后，不再上报的检查项会自动从 Dashboard 移除（不发恢复通知）；服务器离线时，该机检查项与阈值规则的告警状态会被静默复位，只发一条离线告警。
- **看板展示**：卡片上以标签呈现，如 `端口 127.0.0.1:80 ✓`、`进程 nginx ✓`（绿色）与 `端口 127.0.0.1:6379 ✗`（红色，鼠标悬停看失败原因）。

## 看板与接口认证

- `auth_user` / `auth_password` 保护 **`GET /`（看板页面）** 和 **`GET /api/servers`（数据接口）**：未带凭据返回 `401` 与 `WWW-Authenticate: Basic realm="Minimon"`，浏览器会弹出原生登录框，登录后看板内每 5 秒一次的 `fetch` 会自动携带凭据，无需额外登录页。
- 首次运行（或旧配置缺少这两个字段）会自动生成随机密码（`admin` / 16 位十六进制），写回 `server.json` 并打印在启动日志里；之后直接改配置里的 `auth_user`、`auth_password` 并重启即可改密码。
- `POST /api/report` 不使用 Basic 认证，仍只认 `Authorization: Bearer <token>` 或 `X-Token`；仅持看板账号密码无法上报，反之亦然。
- `GET /healthz` 无需认证，只返回 `ok`，用于外部心跳探活；未知路径在未认证时同样先返回 401。
- 命令行访问示例：`curl -u admin:你的密码 http://127.0.0.1:8080/api/servers`。

> Basic 认证是明文传输，**公网访问必须套 HTTPS 反向代理**（Caddy / Nginx），并建议再加防火墙或 IP 白名单。

## 配置说明（server.json）

| 字段 | 默认 | 说明 |
|---|---|---|
| `listen` | `:8080` | 监听地址 |
| `token` | 首次运行随机生成 | Agent 上报凭据（32 位十六进制） |
| `auth_user` | `admin` | 看板与 `/api/servers` 的登录用户名 |
| `auth_password` | 首次运行随机生成 | 看板与 `/api/servers` 的登录密码（16 位十六进制） |
| `offline_after` | `30` | 超过多少秒未上报判定离线（秒） |
| `alert_after` | `3` | 连续多少次超过阈值 / 检查失败才触发告警 |
| `cooldown` | `600` | 持续异常时重复提醒的最小间隔（秒） |
| `hysteresis` | `5` | 指标回落到 `阈值 - hysteresis` 以下才算恢复（防止临界抖动） |
| `history_limit` | `60` | 每台服务器保留的历史采样点数（用于看板 CPU 趋势） |
| `db_file` | `minimon.db` | SQLite 数据库路径，相对路径以配置文件所在目录为基准 |
| `thresholds.cpu/mem/disk` | `90` | 百分比阈值，设为 `0` 关闭对应告警 |
| `notifiers` | `[]` | 通知渠道列表，见下 |

手写配置缺省字段会自动补默认值；`token`、`auth_user`、`auth_password` 任一为空时会被补全并写回文件。旧的 `state_file` 字段已废弃并被忽略。

## 通知渠道

```json
{
  "notifiers": [
    { "type": "meow",     "domain": "https://api.chuckfang.com", "user_id": "你的MeoW昵称", "category": "服务器告警" },
    { "type": "wecom",    "url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxx" },
    { "type": "dingtalk", "url": "https://oapi.dingtalk.com/robot/send?access_token=xxx" },
    { "type": "feishu",   "url": "https://open.feishu.cn/open-apis/bot/v2/hook/xxx" },
    { "type": "bark",     "url": "https://api.day.app/你的key" },
    { "type": "telegram", "token": "123456:ABC...", "chat_id": "123456789" },
    { "type": "webhook",  "url": "http://你的服务/minimon" }
  ]
}
```

- 完整示例见 `server.example.json`，不需要的渠道删掉即可；某条配置写错只会在启动日志里提示并跳过，不影响其他渠道。

### MeoW 推送（`type: "meow"`）

对接 [MeoW 消息推送 API](https://www.chuckfang.com/MeoW/api_doc.html)，**通知域名与用户 ID 均可自行配置**：

| 字段 | 必填 | 说明 |
|---|---|---|
| `domain` | 是 | 推送域名，如 `https://api.chuckfang.com`；不带协议时自动补 `https://`，可指向官方服务或自建/镜像地址（也兼容用 `url` 字段填写） |
| `user_id` | 是 | MeoW 用户昵称（即接口路径里的 `{昵称}`，不能包含 `/`；中文会自动做 URL 编码） |
| `category` | 否 | 通知分类，默认 `服务器告警`，最多 10 个字 |

- 实际请求：`POST {domain}/{URL 编码后的 user_id}`，`Content-Type: application/json`，正文 `{"title": "[Minimon] hk-1 已离线", "msg": "hk-1 已离线，最后上报于 …", "category": "服务器告警"}`。
- 响应按文档解析 `{status, data, msg}`：`status=200` 且 `data=true` 才算成功；**HTTP 200 但业务失败**（如 `413` 内容过长、`429` 频率限制、`404` 昵称未注册、`400` 分类超长）会记为通知发送失败并写入日志，不会静默吞掉。
- MeoW 非会员限频为 3 秒 1 条、每分钟 15 条、每小时 60 条；7×24 的多服务器场景建议再配一个企业微信/Bark/Telegram 作为第二通道。

### 其他渠道

- **钉钉 / 飞书**自定义机器人如果启用了“签名校验”，本工具不支持加签；请改用“自定义关键词”，关键词填 `Minimon`（所有通知标题都以 `[Minimon]` 开头）。
- **Bark**：`url` 填你的推送地址（`https://api.day.app/<key>`），分组固定为 `minimon`。
- **Webhook** 收到结构化 `Alert` JSON：`{time, server, kind, level, message, title}`；`kind` ∈ `offline / online / cpu / mem / disk / port / proc`，`level` ∈ `alert / ok`。
- 通知由单个 worker 顺序发送，保证“离线 / 恢复”不会乱序；未配置任何渠道时告警仍会写入日志和看板“最近事件”。

## 判定逻辑

- **上线 / 离线**：后台每秒扫描一次；`now - last_seen > offline_after` 即判定离线，立即产生离线告警，并静默复位该机的阈值连续计数与检查项告警状态（避免离线期间残留误报）。离线期间不重复告警；恢复上报的第一笔数据产生“恢复上线”（带离线时长）。状态落库，服务重启不会重复告警或漏判离线。
- **资源阈值**：`值 ≥ 阈值` 记一次超限，连续 `alert_after` 次才触发；触发后处于 `firing`，每 `cooldown` 秒最多再提醒一次（标题带“仍过高”）；只有回落到 `阈值 - hysteresis` 以下才解除并发送恢复通知。中途出现一次正常值会把连续计数清零。
- **端口 / 进程检查**：同 `alert_after` / `cooldown` 规则；一次通过即恢复。
- **时间**：全部以 Dashboard 本机时间（秒级 Unix 时间戳）为准。

## 接口

| 方法与路径 | 鉴权 | 说明 |
|---|---|---|
| `GET /` | **Basic Auth** | 内嵌看板页面 |
| `GET /api/servers` | **Basic Auth** | 看板快照：`now/total/online/firing/servers/events/thresholds`，每台服务器含 `rules` 与 `checks` |
| `POST /api/report` | 接入 Token | Agent 上报（JSON，≤64KB，`checks` 最多 128 项） |
| `GET /healthz` | 无 | 健康检查，返回 `ok`（适合做外部心跳） |

## 数据存储（SQLite）

- 数据库文件由 `db_file` 指定（默认 `minimon.db`，与 `server.json` 同目录）；使用纯 Go 的 `modernc.org/sqlite`，无需 CGO，交叉编译直接可用。单连接 + 进程内互斥锁串行访问，无需额外调优。
- 表结构：`servers`（服务器与最新指标）、`history`（最近 `history_limit` 个 CPU/内存/磁盘采样点，按 `(server_id, ts)` 去重并自动裁剪）、`rule_states`（阈值规则状态）、`checks`（端口/进程检查项状态）、`events`（最近 50 条事件）。
- 备份：停服后直接拷贝 `minimon.db` 即可（或 `sqlite3 minimon.db ".backup backup.db"`）；迁移时把 `minimon.db` 与 `server.json` 一起拷走。

## 部署建议

**systemd（Dashboard）**

```ini
# /etc/systemd/system/minimon-server.service
[Unit]
Description=Minimon Dashboard
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/opt/minimon/minimon server -config /etc/minimon/server.json
WorkingDirectory=/opt/minimon
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

**systemd（Agent，Token 放 EnvironmentFile 避免出现在 `ps` 命令行里）**

```ini
# /etc/systemd/system/minimon-agent.service
[Unit]
Description=Minimon Agent
After=network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=/etc/minimon/agent.env
ExecStart=/opt/minimon/minimon agent -name hk-1 -interval 10s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
# /etc/minimon/agent.env  （chmod 600）
MINIMON_SERVER=http://10.0.0.5:8080
MINIMON_TOKEN=你的TOKEN
MINIMON_PORTS=80,443,6379
MINIMON_PROCS=nginx,redis-server
```

```bash
systemctl daemon-reload && systemctl enable --now minimon-server minimon-agent
```

注意事项：

- **Dashboard 不要和被监控的业务放在同一台机器上**，否则那台机器宕机时收不到告警。
- 看板已强制 Basic 认证，但 Basic 为明文传输：公网访问务必套 Caddy/Nginx 启用 HTTPS；也可以继续叠加 IP 白名单。`token`、`auth_password` 请各自独立生成，不要复用。
- `/etc/minimon` 目录权限建议 `700`、配置文件 `600`，因为里面保存了 Token、看板密码和通知渠道密钥；`minimon.db` 同样只给运行用户读写。
- 监控系统自身也可能挂：用外部免费心跳服务定时访问 `http://<Dashboard>/healthz`（该路径无需认证），超时未访问就提醒你。
- Agent 只主动外连 Dashboard（`POST /api/report`），被监控服务器**不需要开放任何入站端口**；端口检查由 Agent 在本机发起 TCP 连接。
- 如果 Dashboard 在反代后面，Agent 的 `-server` 填反代后的 `https://` 地址即可。

## 开发与测试

```bash
go vet ./...
go test ./...    # 29 个测试：SQLite 持久化、离线/恢复、阈值触发/滞回/冷却重提醒、端口/进程检查告警与恢复、检查项移除与离线复位、看板 Basic 认证、Agent Token 鉴权、MeoW 报文与业务错误、各通知渠道报文、配置默认值
```

看板预览：直接用浏览器打开 `docs/preview.html`（内置 3 台模拟服务器：正常 / 超阈值且检查失败 / 离线，含端口与进程检查标签）。真实运行时看板每 5 秒拉取一次 `/api/servers`（自动携带 Basic 凭据），页面内嵌在二进制里，无需单独部署静态文件。

## 从 0.1.x 升级

- 旧配置里的 `state_file` 字段会被忽略，首次用 0.2.0 启动时会在原 `server.json` 上自动补 `auth_user`、`auth_password`、`db_file` 并把**新生成的看板密码打印在启动日志里**（请查日志获取并妥善保存）。
- 0.1.x 的 JSON 状态文件（`minimon-state.json`）不再读取；旧服务器数据无需手工迁移，Agent 下一轮上报会自动重新注册（离线判定、阈值与检查项状态重新开始计算）。

## 刻意没做的（保持简单）

- 长期历史与降采样：只保留每台最近 `history_limit` 个采样点，不做任意时间范围查询。
- 多租户、RBAC、操作审计；只有一个看板账号。
- HTTP / Ping / SSL 证书等外部拨测（端口检查是 Agent 发起的 TCP 连接，不做 HTTP 状态码与证书检查）。
- 集群 / 高可用：单 Dashboard 实例即可。

## 后续可扩展的方向

1. 在 `store.go` 的阈值规则里增加“负载超阈值”（Agent 已上报 `load1`，目前只展示、不告警）。
2. 看板加“检查项历史”，或把 `history` 表按天聚合保留更长的曲线。
3. 支持 HTTP 状态码 / SSL 证书到期检查（Agent 或 Dashboard 侧发起）。
4. 企业微信 / 钉钉 / 飞书的“加签”支持。
5. 通知失败重试队列与通知日志页面。
