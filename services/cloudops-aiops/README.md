# cloudops-aiops

Week 18–22：本地 RAG 问答、LLM 增强生成、MCP 风格只读工具调用、诊断草稿、修复建议（不执行）、备份任务展示、复盘草稿。

## 架构要点

两层可独立工作的能力，**模型不可用时服务不失效**：

```
用户提问
   │
   ├─ 本地 RAG 检索（始终执行，纯 Go 实现，无外部依赖）
   │     中文 bigram 切分 + IDF 加权 + 标题 3 倍权重
   │
   ├─ 有模型 → 检索结果作为【参考资料】注入，由模型生成回答（mode=rag_plus_llm）
   └─ 无模型 → 直接返回检索摘要模板（mode=local_rag_fts，降级不报错）
```

设计原则（对齐 ADR-010「模型层可替换」）：

- 只依赖 **OpenAI Chat Completions 兼容协议**，不引入任何厂商 SDK。换供应商只改两个环境变量。
- 先检索再生成，而不是把问题直接丢给模型——模型只负责基于给它的资料组织语言，不负责凭空回忆集群细节。
- 检索为空时**明确告知模型「资料未覆盖」**，抑制编造型幻觉。
- 模型调用失败一律降级为本地检索并返回 200，不把 5xx 抛给用户（问答是只读能力，降级比报错有用）。

## 接口

| Path | 说明 |
|------|------|
| `POST /api/v1/aiops/ask` | 问答：本地 RAG + LLM（可 `local_only:true` 强制只用本地） |
| `POST /api/v1/aiops/diagnose` | 告警诊断：observe 数据 + KB + LLM 生成根因分析 |
| `GET /api/v1/aiops/llm/status` | 模型接入状态（**API Key 已脱敏**） |
| `POST /api/v1/aiops/llm/chat` | 不挂 KB 的裸对话，用于连通性自检与提示词调试 |
| `GET /api/v1/aiops/tools` | 工具列表 |
| `POST /api/v1/aiops/tools/{name}/invoke` | 只读工具调用（含 `ask_kb` / `ask_llm`） |
| `POST /api/v1/aiops/remediation/suggest` | 修复建议（永不执行） |
| `GET /api/v1/aiops/backup/jobs` | 备份任务（fixture + 计划） |
| `POST /api/v1/aiops/retro/draft` | 复盘 Markdown 草稿 |

### 响应形态示例

```json
// POST /api/v1/aiops/ask  —— 模型可用
{
  "mode": "rag_plus_llm",
  "answer": "## CrashLoopBackOff 排查顺序 ...",
  "citations": [{"id": "crashloop", "title": "CrashLoopBackOff 排查清单", "score": 16.94}],
  "llm_used": true,
  "usage": {"model": "deepseek-v4.1-flash-1017", "prompt_tokens": 480,
            "output_tokens": 501, "latency_ms": 24972,
            "finish_reason": "stop", "truncated": false},
  "policy": "回答仅供参考；变更类操作必须人工审批"
}

// 模型不可用 / 未配 key —— 自动降级，HTTP 仍为 200
{
  "mode": "local_rag_fts",
  "answer": "针对「...」的检索摘要：...",
  "llm_used": false,
  "llm_reason": "llm_api_key_not_configured",
  "degraded": true
}
```

`usage.truncated` 为 `true` 表示模型撞到 `max_tokens` 被截断（`finish_reason=length`），
前端应提示「分析未写完」，不要当成完整结论。

## 环境变量

| 变量 | 默认 | 说明 |
|------|------|------|
| `HTTP_ADDR` | `:8080` | 监听地址 |
| `OBSERVE_BASE_URL` | `http://cloudops-observe.cloudops-dev.svc.cluster.local` | 观测服务 |
| `CICD_BASE_URL` | `http://cloudops-cicd.cloudops-dev.svc.cluster.local` | CI/CD 服务 |
| `LLM_BASE_URL` | `https://llm-yrl6i34pe9u3dh60.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1` | 兼容 OpenAI 协议的端点 |
| `LLM_API_KEY` | 空 | **密钥，只从 Secret 注入，禁止入库** |
| `LLM_MODEL` | `deepseek-v4.1-flash-1017` | 模型名 |
| `LLM_TIMEOUT_SECONDS` | `60` | 单次调用超时 |
| `LLM_MAX_TOKENS` | `1024` | 默认输出上限（问答场景） |
| `LLM_TEMPERATURE` | `0.3` | 默认温度 |
| `LLM_DIAGNOSE_MAX_TOKENS` | `2560` | 诊断场景输出上限（结构化长文本需要更多预算） |
| `AI_LLM_ENABLED` | 自动 | `false/0/no/off` 强制关闭；不设时**有 key 即启用** |

### 启用判定逻辑

`AI_LLM_ENABLED` 未设置时，只要 `LLM_API_KEY` 非空就自动启用——部署侧只需注入一个 Secret，
不需要同时改开关。显式设为 `false` 时优先关闭；显式设为 `true` 但没 key 仍然禁用
（否则调用必然 401，不如直接降级）。

## 部署

密钥通过 Secret 注入，**不写进 values、不进 git**：

```bash
kubectl -n cloudops-dev create secret generic cloudops-aiops-llm \
  --from-literal=api-key='<YOUR_KEY>' \
  --dry-run=client -o yaml | kubectl apply -f -
```

Deployment 中引用：

```yaml
env:
  - name: LLM_API_KEY
    valueFrom:
      secretKeyRef:
        name: cloudops-aiops-llm
        key: api-key
```

## 安全约束

1. API Key 只从环境变量读取，不落代码、不落 git、不落日志。
2. 所有上游错误信息在返回/记录前经 `redactSecrets` 处理——部分网关会把 Authorization
   内容回显到 4xx body，不清洗就会随日志泄漏。
3. `/llm/status` 只返回 `前6位***后4位` 的指纹，便于识别的同时不泄漏。
4. 模型提示词显式约束「只提供建议、变更需人工审批」，与接口层不提供执行能力构成双重防线。

## 本地测试

Harbor 上没有 Go 工具链，用 Docker 跑：

```bash
docker run --rm -v "$PWD":/src -w /src \
  -e GOPROXY=https://goproxy.cn,direct \
  harbor-server.jianggan.cn/library/golang:1.23-alpine \
  sh -c "gofmt -l . && go vet ./... && go test ./... -cover"
```

注意：通过 Samba 从 Windows 写入的 `.go` 文件是 CRLF，`gofmt -l` 会全部报红。
提交前先 `sed -i 's/\r$//' *.go` 统一为 LF。
