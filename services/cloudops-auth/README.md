# cloudops-auth

CloudOps 平台的**统一认证与鉴权服务**。

> 2026-12-28 新建。此前该目录只有 `.gitkeep`。平台所有服务都没有鉴权入口，
> 前端直接匿名调用 `/api/v1/cicd/*` 和 `/api/v1/aiops/*`，任何能访问 Ingress
> 的人都能触发 Jenkins 构建、改发布申请。这一层补上。

## 能力

1. **登录发放 token**：HMAC-SHA256 签名的无状态 Bearer token，不依赖数据库
2. **校验 token**：`/api/v1/auth/verify`，业务服务可转发校验
3. **RBAC 判定**：按角色给出权限集合，`/api/v1/authz/check` 供网关/业务服务做准入

不引第三方库（不用 JWT 库），全部标准库 `crypto/hmac` + `crypto/sha256`，
Dockerfile 可 `FROM scratch` + `GOPROXY=off` 离线构建。

## 角色与权限

| 角色 | 权限 |
|---|---|
| `admin` | `read:*` `write:*` `admin:*` |
| `operator` | `read:*`、`write:pods`、`write:deployments`、`write:builds`、`write:release` |
| `developer` | `read:pods`、`read:deployments`、`read:pipelines`、`read:alerts`、`read:logs`、`write:builds` |
| `viewer` | `read:*`（只读） |

action 采用 `verb:resource` 形式，例如 `read:pods`、`write:deployments`。
判定顺序：`admin:*` → 精确匹配 → `verb:*` 通配。

**命名空间边界**：若用户被限定在若干命名空间（`nss` 字段），
请求带 `namespace` 时该值必须落在列表内，否则拒绝。

## 用户配置

三选一，按优先级：

**1. `AUTH_USERS` 环境变量**（适合少量用户）

格式：`用户名:sha256(密码)hex:角色[:ns1|ns2];用户名2:...`

生成密码哈希：

```bash
printf '%s' 'your-password' | sha256sum | cut -d' ' -f1
```

示例：

```text
AUTH_USERS="admin:5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8:admin;alice:<hash>:developer:cloudops-dev|monitoring"
```

**2. `AUTH_USERS_FILE`**（推荐，便于用 Secret 挂载）

同格式，每行一条，`#` 开头为注释。

**3. 引导管理员**（仅首次启动方便用）

`AUTH_BOOTSTRAP_USER` + `AUTH_BOOTSTRAP_PASSWORD`（明文，服务启动时算哈希）。
**不要把这条用在长期环境。**

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `HTTP_ADDR` | `:8080` | 监听地址 |
| `AUTH_SECRET` | 随机生成 | HMAC 密钥。**生产必须显式设置**，否则重启后旧 token 全失效 |
| `AUTH_TOKEN_TTL` | `8h` | token 有效期，Go duration 格式 |
| `AUTH_ISSUER` | `cloudops` | 签发者标识 |
| `AUTH_USERS` | 空 | 内联用户表 |
| `AUTH_USERS_FILE` | 空 | 用户表文件路径 |
| `AUTH_BOOTSTRAP_USER` | `admin` | 引导用户名 |
| `AUTH_BOOTSTRAP_PASSWORD` | 空 | 引导用户密码，空则不建 |

## HTTP 接口

| Path | 方法 | 说明 |
|---|---|---|
| `/healthz`, `/readyz` | GET | 探针 |
| `/api/healthz`, `/api/readyz` | GET | Ingress `/api` 前缀下探针 |
| `/api/v1/version` | GET | 版本 |
| `/api/v1/auth/login` | POST | `{"username","password"}` → token + 权限 |
| `/api/v1/auth/verify` | GET/POST | 校验 token，GET 从 `Authorization` 取，POST 可从 body 取 |
| `/api/v1/auth/me` | GET | 当前 token 的主体信息 |
| `/api/v1/auth/users` | GET | 用户列表（只返回用户名与角色，**不含哈希**） |
| `/api/v1/authz/check` | POST | `{"token","action","namespace"}` → `allowed` 布尔 + 理由 |
| `/api/v1/authz/roles` | GET | 角色 → 权限矩阵 |
| `/metrics` | GET | Prometheus 指标 |

## 安全设计要点

- **密码不落盘明文**：只存 sha256 hex；比对用 `subtle.ConstantTimeCompare`
- **防用户名枚举**：用户不存在时仍与全零哈希做一次常数时间比较，响应时间一致
- **无状态**：token 自带 `exp`，服务不存 session，横向扩容无需共享状态
- **失败日志**：登录失败打 `warn` 日志含 `remote`，便于发现爆破

## 已知边界（下一轮要补）

- 没有 token 吊销列表：改密码或降权后，已发出的 token 在 `exp` 前仍有效
- 没有刷新 token / refresh 流程
- 没有对接 OIDC / LDAP

## 镜像

```text
harbor-server.jianggan.cn/cloudops/cloudops-auth:<tag>
```

## 快速验证

```bash
# 起服务
AUTH_BOOTSTRAP_PASSWORD=lab-pass AUTH_SECRET=lab-secret go run .

# 登录
curl -s -X POST localhost:8080/api/v1/auth/login \
  -d '{"username":"admin","password":"lab-pass"}' | tee /tmp/login.json

TOKEN=$(python3 -c 'import json;print(json.load(open("/tmp/login.json"))["token"])')

# 校验
curl -s localhost:8080/api/v1/auth/verify -H "Authorization: Bearer $TOKEN"

# 鉴权
curl -s -X POST localhost:8080/api/v1/authz/check \
  -d "{\"token\":\"$TOKEN\",\"action\":\"write:deployments\",\"namespace\":\"cloudops-dev\"}"
```
