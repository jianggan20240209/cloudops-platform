# cloudops-notify

CloudOps 平台的**统一通知分发服务**。

> 2026-12-28 新建。此前该目录只有 `.gitkeep`。cicd / aiops / observe 各自拼
> webhook 消息，格式不一、没有重试、没有去重，告警风暴时会把群刷爆。

## 解决的问题

| 问题 | 本服务的做法 |
|---|---|
| 各服务各自拼消息体，钉钉/企微格式写错才发现 | 按通道类型自动组装（`dingtalk` / `wecom` / `feishu` / `slack` / `generic`） |
| webhook 偶发 5xx 就丢消息 | 3 次指数退避重试（0.3s → 1.2s → 2.7s） |
| 同一告警反复通知 | `dedupKey` 静默窗口，默认 15 分钟 |
| 告警风暴刷屏 | 每通道每分钟限流，默认 20 条 |
| 钉钉返回 HTTP 200 但 `errcode != 0` 被误判成功 | 解析业务响应体，`errcode`/`code`/`ok` 非成功值也算失败 |
| 不知道发没发出去 | 内存环形缓冲保留最近 500 条投递记录，可查询 |

零第三方依赖，`GOPROXY=off` 可离线构建，镜像 `FROM scratch`。

## 通道配置

`NOTIFY_CHANNELS`：`name=url` 用 `;` 分隔。`name` 省略时按 URL 推断。

```bash
NOTIFY_CHANNELS="dingtalk-ops=https://oapi.dingtalk.com/robot/send?access_token=xxx;wecom=https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=yyy;slack=https://hooks.slack.com/services/zzz"
```

通道类型从 URL 自动识别：

| 包含 | kind |
|---|---|
| `oapi.dingtalk.com` | `dingtalk` |
| `qyapi.weixin.qq.com` | `wecom` |
| `open.feishu.cn` | `feishu` |
| `hooks.slack.com` | `slack` |
| 其他 | `generic`（原始 JSON） |

> **安全提醒**：`/api/v1/notify/channels` 只返回 `url_host` 与 `url?<redacted>`，
> 不暴露 `access_token` / `key`。但通道 URL 本身以环境变量/Secret 形式存在，
> 不要写进 git。

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `HTTP_ADDR` | `:8080` | 监听地址 |
| `NOTIFY_CHANNELS` | 空 | 通道表，见上 |
| `NOTIFY_DEDUP_TTL` | `15m` | 去重静默窗口 |
| `NOTIFY_RATE_PER_MINUTE` | `20` | 每通道每分钟上限 |

## HTTP 接口

| Path | 方法 | 说明 |
|---|---|---|
| `/healthz`, `/readyz` | GET | 探针 |
| `/api/healthz`, `/api/readyz` | GET | Ingress `/api` 前缀探针 |
| `/api/v1/version` | GET | 版本 |
| `/api/v1/notify/channels` | GET | 已配置通道（脱敏） |
| `POST /api/v1/notify/send` | POST | 发消息，`channel` 留空则广播到所有通道 |
| `POST /api/v1/notify/test` | POST | 发一条测试消息（**不走去重**，避免被静默窗口吞掉） |
| `GET /api/v1/notify/history?limit=&status=` | GET | 投递记录 |
| `POST /api/v1/notify/alert` | POST | **Alertmanager webhook 入口** |
| `/metrics` | GET | Prometheus 指标 |

### 发送消息

```bash
curl -s -X POST localhost:8080/api/v1/notify/send -d '{
  "channel": "dingtalk-ops",
  "title": "发布完成",
  "text": "cloudops-gateway main-25 已上线",
  "level": "info",
  "dedupKey": "release:cloudops-gateway:main-25",
  "extra": {"namespace": "cloudops-dev", "app": "cloudops-gateway"}
}'
```

响应：

```json
{
  "total": 1,
  "results": [
    {"id":"a1b2...","channel":"dingtalk-ops","kind":"dingtalk","status":"sent",
     "title":"发布完成","level":"info","dedupKey":"release:...","attempts":1,"httpCode":200}
  ]
}
```

`status` 取值：`sent` / `failed` / `skipped_dedup` / `rate_limited`。

### 接 Alertmanager

Alertmanager 配置：

```yaml
receivers:
  - name: cloudops-notify
    webhook_configs:
      - url: http://cloudops-notify.cloudops-dev.svc.cluster.local:8080/api/v1/notify/alert
        send_resolved: true
```

服务会按 `fingerprint + status` 自动去重，`severity=critical` 映射为 `critical` 级别。

## 镜像

```text
harbor-server.jianggan.cn/cloudops/cloudops-notify:<tag>
```

## 快速验证

```bash
# 用 httpbin 或本地 echo 服务当通道
NOTIFY_CHANNELS="test=http://127.0.0.1:9999/hook" go run . &
sleep 1
curl -s -X POST localhost:8080/api/v1/notify/test | python3 -m json.tool
curl -s "localhost:8080/api/v1/notify/history?limit=5" | python3 -m json.tool
curl -s localhost:8080/api/v1/notify/channels | python3 -m json.tool
```
