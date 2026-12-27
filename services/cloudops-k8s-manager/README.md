# cloudops-k8s-manager

CloudOps 平台的**集群管理服务**。为前端控制台和 aiops 提供 Kubernetes 只读视图，
并在显式开启写权限后提供受控的运维动作（删 Pod / 滚动重启 / 伸缩副本）。

> 2026-12-28 新建。此前该目录只有 `.gitkeep`，平台缺这一层，前端只能间接靠
> `cloudops-observe` 拿资源数据，拿不到节点、事件、异常 Pod 的完整视图。

## 设计取舍：为什么不用 client-go

**零第三方依赖，直接说 Kubernetes REST API。**

原因：本实验室 Harbor 到 Go module 代理的链路不稳定，引入 `client-go` 会让
`CGO_ENABLED=0` 的离线镜像构建在 Harbor VM 上失败。本服务只需要
`list / get / patch / delete`，用标准库 `net/http` + `encoding/json` 足够，
`GOPROXY=off` 也能构建，Dockerfile 因此可用 `FROM scratch`。

代价：需要自己维护最小的 JSON 结构体。只在 `main.go` 里定义用到的字段，
不追求覆盖完整 API，新增接口时按需扩字段。

## 认证

| 场景 | 需要的环境变量 |
|---|---|
| 集群内（正常部署） | 无。自动读 `/var/run/secrets/kubernetes.io/serviceaccount/{token,ca.crt}` 与 `KUBERNETES_SERVICE_HOST/PORT` |
| 集群外调试 | `K8S_API_SERVER=https://192.168.1.101:6443` + `K8S_TOKEN=...` + `K8S_CA_FILE=...`，或 `K8S_INSECURE=true` |

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `HTTP_ADDR` | `:8080` | 监听地址 |
| `K8S_API_SERVER` | 空（用集群内地址） | API Server URL |
| `K8S_TOKEN` | 空（读 SA token） | Bearer token |
| `K8S_CA_FILE` | 空（读 SA ca.crt） | CA 证书路径 |
| `K8S_INSECURE` | `false` | 跳过 TLS 校验，**只用于临时调试** |
| `WRITE_ENABLED` | `false` | 是否允许写操作。**默认关闭** |

## HTTP 接口

### 探针与元信息

| Path | 说明 |
|---|---|
| `/healthz`, `/readyz` | 存活 / 就绪 |
| `/api/healthz`, `/api/readyz` | Ingress `/api` 前缀下的探针 |
| `/api/v1/version` | 版本与 `write_enabled` 状态 |
| `/metrics` | Prometheus 指标 |

### 只读接口

| Path | 说明 |
|---|---|
| `GET /api/v1/k8s/nodes` | 全部节点：Ready、角色、污点、可分配 CPU/内存、内核、运行时、Age |
| `GET /api/v1/k8s/nodes/{name}` | 单节点原始对象 |
| `GET /api/v1/k8s/namespaces` | 命名空间列表 |
| `GET /api/v1/k8s/pods?namespace=&node=&phase=&limit=` | Pod 列表，带 `ready`、`restarts`、`reason`、`abnormal` 判定 |
| `GET /api/v1/k8s/pods/{ns}/{name}` | Pod 详情 + 该 Pod 的事件 |
| `GET /api/v1/k8s/deployments?namespace=` | Deployment 列表 |
| `GET /api/v1/k8s/statefulsets?namespace=` | StatefulSet 列表 |
| `GET /api/v1/k8s/daemonsets?namespace=` | DaemonSet 列表 |
| `GET /api/v1/k8s/events?namespace=&limit=` | 事件流，按时间倒序，带 Warning 计数 |
| `GET /api/v1/k8s/abnormal` | **核心接口**：一次性返回所有异常 Pod + 异常节点 + 原因分类 |
| `GET /api/v1/k8s/summary` | 集群概览：节点、Pod 相位分布、总重启数、命名空间 Top10 |

`abnormal` 判定一个 Pod「需要人管」的规则（见 `isAbnormalPod`）：

- 相位不是 `Running` / `Succeeded`
- 有容器 `Ready=false`
- 容器处于 `CrashLoopBackOff` / `ErrImagePull` / `ImagePullBackOff` 等
  非过渡态等待（`ContainerCreating`、`PodInitializing` 视为正常过渡）
- 重启次数 ≥ 5

节点异常判定：`Ready != True`，或 `MemoryPressure` / `DiskPressure` /
`PIDPressure` / `NetworkUnavailable` 任一为 `True`。

### 写接口（需 `WRITE_ENABLED=true`）

| Path | Body | 说明 |
|---|---|---|
| `POST /api/v1/k8s/pods/delete` | `{"namespace","name","gracePeriodSeconds"}` | 删 Pod（由控制器重建） |
| `POST /api/v1/k8s/workloads/restart` | `{"kind":"deployment\|statefulset\|daemonset","namespace","name"}` | 打 `restartedAt` 注解触发滚动重启 |
| `POST /api/v1/k8s/workloads/scale` | `{"kind":"deployment\|statefulset","namespace","name","replicas":0..100}` | 伸缩副本 |

写操作全部打 `warn` 级结构化日志，含 `remote`，便于事后审计。

## 镜像

```text
harbor-server.jianggan.cn/cloudops/cloudops-k8s-manager:<tag>
```

## RBAC

只读接口需要 `get/list` 权限；若开启 `WRITE_ENABLED`，还需 `delete pods`
与 `patch deployments/statefulsets/daemonsets`。参考 `cloudops-gitops`
里的 ClusterRole 定义。

## 构建

```bash
docker build -t harbor-server.jianggan.cn/cloudops/cloudops-k8s-manager:dev .
```

`GOPROXY` 默认为 `off`，因为不需要任何外部模块。

## 本地跑

```bash
K8S_API_SERVER=https://192.168.1.101:6443 \
K8S_TOKEN=$(kubectl -n cloudops-dev create token cloudops-k8s-manager --duration=1h) \
K8S_CA_FILE=/etc/kubernetes/ssl/ca.pem \
go run .
```
