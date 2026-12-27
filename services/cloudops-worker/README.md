# cloudops-worker

CloudOps 平台的**异步任务与定时任务执行器**。

> 2026-12-28 新建。此前该目录只有 `.gitkeep`。cicd 触发构建后要轮询 Jenkins、
> 巡检/清理这类周期性动作都没有统一的地方跑，只能塞在 HTTP 请求里超时。

## 能力

- **任务队列**：内存队列 + N 个并发 worker（`WORKER_CONCURRENCY`，默认 4）
- **状态机**：`pending → running → succeeded / failed`，带 `attempts` 与 `durationMs`
- **内置任务类型**：`http_call` / `k8s_abnormal_scan` / `notify` / `noop`
- **cron 调度**：标准 5 字段（分 时 日 月 周），支持注册 / 删除 / 启停 / 立即触发
- **任务历史**：保留最近 1000 条，可按 `status`、`kind` 过滤
- **cron 预演**：`/api/v1/worker/cron/validate` 可校验表达式并预览未来 5 次触发时间

零第三方依赖（cron 解析自己写），`GOPROXY=off` 可离线构建。

## 明确不做的边界

| 不做 | 原因 / 替代 |
|---|---|
| 任务持久化 | 进程重启后队列与历史清空。需要持久化换 Redis/Postgres 后端 |
| 分布式锁 | 多副本会各跑一份定时任务。要单实例语义用 `replicas=1`，或用 K8s CronJob 替代 |
| 秒级 cron | 只支持 5 字段标准 cron，最小粒度 1 分钟 |
| `L`/`W`/`#` 等扩展语法 | 自研解析器只支持 `*` `,` `-` `/` 和数字 |

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `HTTP_ADDR` | `:8080` | 监听地址 |
| `WORKER_CONCURRENCY` | `4` | 并发 worker 数，1..64 |
| `K8S_MANAGER_URL` | `http://cloudops-k8s-manager.cloudops-dev.svc.cluster.local:8080` | `k8s_abnormal_scan` 依赖 |
| `NOTIFY_URL` | `http://cloudops-notify.cloudops-dev.svc.cluster.local:8080` | `notify` 依赖 |

## HTTP 接口

| Path | 方法 | 说明 |
|---|---|---|
| `/healthz`, `/readyz` | GET | 探针 |
| `/api/v1/worker/tasks` | GET / POST | 列表 / 提交任务 |
| `/api/v1/worker/tasks/{id}` | GET | 单任务详情 |
| `/api/v1/worker/stats` | GET | 任务与调度统计 |
| `/api/v1/worker/schedules` | GET / POST | 定时任务列表 / 注册 |
| `/api/v1/worker/schedules/{id}` | GET / DELETE | 详情 / 删除 |
| `/api/v1/worker/schedules/{id}/{trigger\|enable\|disable\|toggle}` | POST | 立即触发 / 启停 / 切换 |
| `/api/v1/worker/kinds` | GET | 支持的任务类型与依赖地址 |
| `/api/v1/worker/cron/validate?spec=` | GET / POST | 校验 cron 并预览 |
| `/metrics` | GET | Prometheus 指标 |

### 提交任务

```bash
# 调任意 HTTP 接口
curl -s -X POST localhost:8080/api/v1/worker/tasks -d '{
  "kind": "http_call",
  "params": {"url":"http://cloudops-k8s-manager:8080/api/v1/k8s/summary","method":"GET"},
  "maxRetries": 2
}'

# 扫异常 Pod
curl -s -X POST localhost:8080/api/v1/worker/tasks -d '{"kind":"k8s_abnormal_scan"}'

# 发通知
curl -s -X POST localhost:8080/api/v1/worker/tasks -d '{
  "kind":"notify",
  "params":{"channel":"dingtalk-ops","title":"巡检完成","text":"无异常","level":"info"}
}'
```

### 注册定时任务（每 10 分钟扫一次异常 Pod）

```bash
curl -s -X POST localhost:8080/api/v1/worker/schedules -d '{
  "id": "abnormal-scan-10m",
  "kind": "k8s_abnormal_scan",
  "spec": "*/10 * * * *",
  "enabled": true
}'
```

### 校验 cron

```bash
curl -s "localhost:8080/api/v1/worker/cron/validate?spec=0%202%20*%20*%20*"
# {"valid":true,"spec":"0 2 * * *","next_run":"...","preview":[5 个时间]}
```

## 设计要点

- **重试在任务内部**，不用重新入队：`maxRetries` 控制在 `execute` 里循环，
  避免重试风暴把队列塞满
- **队列满时不静默丢弃**：返回 `503 queue_full` 并把任务标记为 `failed`，前端能感知
- **历史裁剪不删运行中的任务**：`addTask` 裁剪超过 1000 条时跳过 `pending`/`running`
- **调度循环 15 秒 tick**：比最小粒度 1 分钟更细，保证 cron 不漂移

## 镜像

```text
harbor-server.jianggan.cn/cloudops/cloudops-worker:<tag>
```

## 快速验证

```bash
go run . &
sleep 1

# 校验 cron
curl -s "localhost:8080/api/v1/worker/cron/validate?spec=*/5%20*%20*%20*%20*" | python3 -m json.tool

# 提交 noop 任务
TASK=$(curl -s -X POST localhost:8080/api/v1/worker/tasks -d '{"kind":"noop"}' | python3 -c 'import json,sys;print(json.load(sys.stdin)["task"]["id"])')
sleep 1
curl -s "localhost:8080/api/v1/worker/tasks/$TASK" | python3 -m json.tool

# 注册并立即触发
curl -s -X POST localhost:8080/api/v1/worker/schedules -d '{"id":"t1","kind":"noop","spec":"*/5 * * * *"}' >/dev/null
curl -s -X POST localhost:8080/api/v1/worker/schedules/t1/trigger | python3 -m json.tool

curl -s localhost:8080/api/v1/worker/stats | python3 -m json.tool
```
