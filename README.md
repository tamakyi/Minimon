# Minimon

自研的轻量服务器状态聚合工具：**一个二进制、两个子命令**（`server` / `agent`），零数据库、零前端构建、零消息队列、无任何外部服务依赖。

- **Dashboard（`minimon server`）**：接收 Agent 上报、判定离线、计算阈值告警、分发通知，并内嵌一个单文件看板页面（`//go:embed`，无 CDN、无 npm）。
- **Agent（`minimon agent`）**：每 10 秒（可调）采集并推送 CPU 使用率、内存、磁盘、1 分钟负载、网速、运行时长。
- **上下线通知**：超过 `offline_after` 秒没收到上报即判定离线并**立即**推送；恢复上报后推送“恢复上线”。
- **资源异常通知**：CPU / 内存 / 磁盘连续 N 次超过阈值才告警，支持冷却期重复提醒、滞回恢复。
- **通知渠道**：企业微信、钉钉、飞书群机器人、Bark、Telegram、通用 Webhook（结构化 JSON）。
- **持久化**：单个 JSON 文件，原子写入；重启后服务器清单、离线状态、告警状态不丢、不重复告警。

## 实测占用

| 项目 | 实测值 |
|---|---|
| 二进制体积 | Linux amd64 8.4 MB / Linux arm64 8.1 MB / Windows 8.4 MB（单文件，无动态库） |
| 内存（Windows 工作集） | Server ≈ 17 MB，Agent ≈ 18 MB（Linux 上通常更低） |
| 磁盘状态文件 | 2 KB 量级（1 台服务器 + 7 条事件时 2,083 字节） |
| 外部依赖 | 仅 Agent 采集用 `gopsutil`；Server 纯标准库 |

## 目录结构

```
minimon/
├── main.go              # 入口：server / agent / version
├── config.go            # 配置加载、默认值、首次运行生成配置
├── store.go             # 核心状态机：上下线、阈值告警、事件、持久化
├── notify.go            # 通知渠道与顺序分发队列
├── server.go            # HTTP 服务、API、离线巡检
├── agent.go             # 指标采集与上报
├── web/index.html       # 内嵌看板（单文件，原生 JS + SVG 迷你折线图）
├── store_test.go        # 状态机单测
├── notify_test.go       # 通知渠道单测（本地 httptest 模拟各渠道）
├── server.example.json  # 配置示例
├── docs/preview.html    # 看板静态预览（模拟数据，直接双击可看效果）
└── dist/                # 三个平台的预编译产物
```

## 快速开始

要求：Go 1.21+（仅自行编译时需要）。

```bash
# 1. 构建（国内网络拉不下依赖时先执行：GOPROXY=https://goproxy.cn,direct go mod tidy）
go build -o minimon .

# 2. 启动 Dashboard（首次运行自动生成 server.json，并在日志里打印接入 Token）
./minimon server -config server.json

# 3. 在每台被监控服务器上运行 Agent（二进制可直接复制到目标机，无需装运行时）
./minimon agent -server http://<Dashboard地址>:8080 -token <TOKEN> -name hk-1 -interval 10s

# 4. 浏览器打开 http://<Dashboard地址>:8080
```

交叉编译（`dist/` 下已带现成产物）：

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o dist/minimon-linux-amd64 .
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o dist/minimon-linux-arm64 .
```

Agent 也可用环境变量配置：`MINIMON_SERVER`、`MINIMON_TOKEN`、`MINIMON_ID`、`MINIMON_NAME`、`MINIMON_INTERVAL`、`MINIMON_ROOT`（磁盘挂载点，Linux 默认 `/`，Windows 默认系统盘）。其他参数：`-once`（采集上报一次后退出，调试用）、`-verbose`（打印每次上报）。

## 配置说明（server.json）

| 字段 | 默认 | 说明 |
|---|---|---|
| `listen` | `:8080` | 监听地址 |
| `token` | 首次运行随机生成 | Agent 上报凭据，请求头 `Authorization: Bearer <token>` 或 `X-Token` |
| `offline_after` | `30` | 超过多少秒未上报判定离线（秒） |
| `alert_after` | `3` | 连续多少次超过阈值才触发告警 |
| `cooldown` | `600` | 持续超阈值时重复提醒的最小间隔（秒） |
| `hysteresis` | `5` | 指标回落到 `阈值 - hysteresis` 以下才算恢复（防止临界抖动） |
| `history_limit` | `60` | 每台服务器保留的采样点数（用于看板 CPU 趋势） |
| `state_file` | `minimon-state.json` | 状态文件路径，相对路径以配置文件所在目录为基准 |
| `thresholds.cpu/mem/disk` | `90` | 百分比阈值，设为 `0` 关闭对应告警 |
| `notifiers` | `[]` | 通知渠道列表，见下 |

### 通知渠道

```json
{
  "notifiers": [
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
- **钉钉 / 飞书**自定义机器人如果启用了“签名校验”，本工具不支持加签；请改用“自定义关键词”，关键词填 `Minimon`（所有通知标题都以 `[Minimon]` 开头）。
- **Bark**：`url` 填你的推送地址（`https://api.day.app/<key>`），分组固定为 `minimon`。
- **Webhook** 收到的是结构化 `Alert` JSON：`{time, server, kind, level, message, title}`，`kind` ∈ `offline / online / cpu / mem / disk`，`level` ∈ `alert / ok`。
- 通知文案示例：`[Minimon] hk-1 已离线` + 正文 `hk-1 已离线，最后上报于 2026-12-19 16:25:33，已超过 30 秒未上报。`
- 通知由单个 worker 顺序发送，保证“离线 / 恢复”不会乱序；未配置任何渠道时告警仍会写入日志和看板“最近事件”。

## 判定逻辑

- **上线 / 离线**：后台每秒扫描一次；`now - last_seen > offline_after` 即判定离线，立即产生离线告警，并静默复位该机的阈值连续计数（避免离线期间残留误报）。离线期间不重复告警；恢复上报的第一笔数据产生“恢复上线”（带离线时长）。状态落盘，服务重启不会重复告警或漏判离线。
- **资源阈值**：`值 ≥ 阈值` 记一次超限，连续 `alert_after` 次才触发；触发后处于 `firing`，每 `cooldown` 秒最多再提醒一次（标题带“仍过高”）；只有回落到 `阈值 - hysteresis` 以下才解除并发送恢复通知。中途出现一次正常值会把连续计数清零。
- **时间**：全部以 Dashboard 本机时间（秒级 Unix 时间戳）为准。

## 接口

| 方法与路径 | 鉴权 | 说明 |
|---|---|---|
| `GET /` | 无 | 内嵌看板页面 |
| `GET /api/servers` | 无 | 看板快照：`now/total/online/firing/servers/events/thresholds` |
| `POST /api/report` | Token | Agent 上报（JSON，≤64KB） |
| `GET /healthz` | 无 | 健康检查，返回 `ok`（适合做外部心跳） |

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
```

```bash
systemctl daemon-reload && systemctl enable --now minimon-server minimon-agent
```

注意事项：

- **Dashboard 不要和被监控的业务放在同一台机器上**，否则那台机器宕机时收不到告警。
- Dashboard 只给 `/api/report` 做了 Token 校验，**看板与 `/api/servers` 没有登录鉴权**，不要直接暴露公网；需要公网访问时套 Nginx/Caddy 加 Basic Auth 或 IP 白名单，并启用 HTTPS。
- 监控系统自身也可能挂：用外部免费心跳服务定时访问 `http://<Dashboard>/healthz`，超时未访问就提醒你。
- Agent 只主动外连 Dashboard（`POST /api/report`），被监控服务器**不需要开放任何入站端口**；Agent 侧只需要能出站访问 Dashboard 端口。
- 如果 Dashboard 在反代后面，Agent 的 `-server` 填反代后的 `https://` 地址即可。

## 开发与测试

```bash
go vet ./...
go test ./...    # 14 个测试：离线/恢复、阈值触发/滞回/冷却重提醒、离线复位规则、重启持久化、配置默认值、通知报文
```

看板预览：直接用浏览器打开 `docs/preview.html`（内置 3 台模拟服务器：正常 / 超阈值 / 离线）。真实运行时看板每 5 秒拉取一次 `/api/servers`，页面内嵌在二进制里，无需单独部署静态文件。

## 刻意没做的（保持简单）

- 长期历史与时序库：只保留每台最近 `history_limit` 个采样点，不做任意时间范围查询。
- 登录、多租户、RBAC、Agent 自动注册（Agent 首次上报即注册，之后请保持 `id` 稳定）。
- HTTP / Ping / 端口 / SSL 证书等外部拨测（目前只采集服务器自身指标）。
- 集群 / 高可用：单 Dashboard 实例即可，状态文件拷走就能迁移。

## 后续可扩展的方向

1. 在 `store.go` 的阈值规则里增加“负载超阈值”（Agent 已上报 `load1`，目前只展示、不告警）。
2. 加 `GET /api/servers` 的简易 Basic Auth，或反向代理层做。
3. 增加进程/端口存活检查（Agent 执行指定命令并上报结果）。
4. 将状态文件换成 SQLite，保留更长的历史曲线。
5. 企业微信/钉钉/飞书的“加签”支持。
