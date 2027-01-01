package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"
)

const appName = "cloudops-aiops"

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
	startedAt = time.Now()
)

type envelope map[string]any

func main() {
	addr := env("HTTP_ADDR", ":8080")
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("/readyz", readyz)
	mux.HandleFunc("/api/healthz", healthz)
	mux.HandleFunc("/api/readyz", readyz)
	mux.HandleFunc("/api/v1/version", versionHandler)
	mux.HandleFunc("/api/v1/aiops/ask", askHandler)
	mux.HandleFunc("/api/v1/aiops/diagnose", diagnoseHandler)
	mux.HandleFunc("/api/v1/aiops/tools", toolsHandler)
	mux.HandleFunc("/api/v1/aiops/tools/", toolInvokeHandler)
	mux.HandleFunc("/api/v1/aiops/remediation/suggest", remediationSuggestHandler)
	mux.HandleFunc("/api/v1/aiops/backup/jobs", backupJobsHandler)
	mux.HandleFunc("/api/v1/aiops/retro/draft", retroDraftHandler)
	mux.HandleFunc("/api/v1/aiops/llm/status", llmStatusHandler)
	mux.HandleFunc("/api/v1/aiops/llm/chat", llmChatHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/", notFound)

	cfg := loadLLMConfig()
	logJSON("info", "service_starting", map[string]any{
		"addr": addr, "version": version,
		"llm_enabled": cfg.Enabled, "llm_model": cfg.Model,
		"llm_base_url": cfg.BaseURL, "llm_api_key": cfg.MaskedAPIKey(),
	})
	if err := http.ListenAndServe(addr, requestLogger(mux)); err != nil {
		logJSON("error", "service_stopped", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

func healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, envelope{"status": "ok", "service": appName, "time": time.Now().UTC().Format(time.RFC3339)})
}
func readyz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, envelope{"status": "ready", "service": appName})
}
func versionHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, envelope{"service": appName, "version": version, "commit": commit, "build_time": buildTime, "uptime_seconds": int(time.Since(startedAt).Seconds())})
}
func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "# HELP cloudops_aiops_up 1 if process is up\n# TYPE cloudops_aiops_up gauge\ncloudops_aiops_up 1\n")
}
func notFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 404, envelope{"error": "not_found", "path": r.URL.Path})
}

// askHandler 是 AI 助手的主问答入口。
//
// 流程：本地 RAG 召回（永远执行）-> 有模型则让模型基于召回作答 -> 无模型则回退模板摘要。
//
// 为什么先本地召回再交给模型，而不是把问题直接丢给模型：
//   - 检索结果作为【参考资料】注入，模型才不会凭参数量编造集群细节；
//   - 命中为空时我们明确告知模型资料不足，避免它「自信地胡说」；
//   - 检索始终在本地跑，模型挂了问答能力仍在（降级不失效）。
func askHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	var req struct {
		Question string `json:"question"`
		// 允许调用方显式要求只用本地检索（离线排查、对比模型效果时有用）
		LocalOnly bool `json:"local_only"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	q := strings.TrimSpace(req.Question)
	if q == "" {
		writeJSON(w, 400, envelope{"error": "question_required"})
		return
	}

	hits := searchKB(q, 3)

	cfg := loadLLMConfig()
	if !cfg.Enabled || req.LocalOnly {
		writeJSON(w, 200, envelope{
			"service":     appName,
			"mode":        "local_rag_fts",
			"question":    q,
			"answer":      synthesizeAnswer(q, hits),
			"citations":   hits,
			"llm_used":    false,
			"llm_reason":  llmDisabledReason(cfg, req.LocalOnly),
			"prompt_hint": "ADR-010: local keyword/FTS first; LLM optional later",
		})
		return
	}

	res, err := cfg.chat(r.Context(), buildRAGMessages(q, hits))
	if err != nil {
		// 模型失败不返回 5xx：问答是只读能力，降级比报错更有价值。
		// 只把足够脱敏的原因带回前端，便于用户判断是 key 失效还是网络不通。
		logJSON("warn", "llm_call_failed", map[string]any{
			"question_len": len([]rune(q)), "error": err.Error(), "model": cfg.Model,
		})
		writeJSON(w, 200, envelope{
			"service":    appName,
			"mode":       "local_rag_fts",
			"question":   q,
			"answer":     synthesizeAnswer(q, hits),
			"citations":  hits,
			"llm_used":   false,
			"llm_reason": "llm_call_failed: " + err.Error(),
			"degraded":   true,
		})
		return
	}

	answer := res.Content
	if answer == "" {
		answer = synthesizeAnswer(q, hits)
	}
	logJSON("info", "llm_call_ok", map[string]any{
		"model": res.Model, "prompt_tokens": res.PromptTokens,
		"output_tokens": res.OutputTokens, "latency_ms": res.LatencyMs,
		"reasoning_len": res.ReasoningLen, "finish_reason": res.FinishReason,
	})
	writeJSON(w, 200, envelope{
		"service":   appName,
		"mode":      "rag_plus_llm",
		"question":  q,
		"answer":    answer,
		"citations": hits,
		"llm_used":  true,
		"usage": map[string]any{
			"model":         res.Model,
			"prompt_tokens": res.PromptTokens,
			"output_tokens": res.OutputTokens,
			"total_tokens":  res.TotalTokens,
			"latency_ms":    res.LatencyMs,
			"finish_reason": res.FinishReason,
			"truncated":     res.FinishReason == "length",
		},
		"policy": "回答仅供参考；变更类操作必须人工审批",
	})
}

// llmDisabledReason 给出「为什么没用模型」的可读原因，便于前端提示。
func llmDisabledReason(cfg LLMConfig, localOnly bool) string {
	if localOnly {
		return "local_only_requested"
	}
	if cfg.APIKey == "" {
		return "llm_api_key_not_configured"
	}
	return "llm_disabled_by_config"
}

// llmStatusHandler 暴露脱敏后的模型接入状态，运维可以不进容器就判断配置是否生效。
func llmStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	writeJSON(w, 200, envelope{"service": appName, "llm": loadLLMConfig().Status()})
}

// llmChatHandler 是「不挂知识库」的裸对话接口，用于验证模型连通性、调试提示词。
//
// 与 /ask 的区别：不带 RAG 上下文，因此不能用来回答集群事实性问题，
// 只用于连通性自检与提示词迭代。
func llmChatHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	var req struct {
		Message string `json:"message"`
		System  string `json:"system"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		writeJSON(w, 400, envelope{"error": "message_required"})
		return
	}
	cfg := loadLLMConfig()
	if !cfg.Enabled {
		writeJSON(w, 503, envelope{
			"error":  "llm_disabled",
			"reason": llmDisabledReason(cfg, false),
			"hint":   "设置 LLM_API_KEY 环境变量后重启；本地 RAG 问答仍可用 /api/v1/aiops/ask",
		})
		return
	}
	system := strings.TrimSpace(req.System)
	if system == "" {
		system = "你是 CloudOps 运维助手，用简体中文简洁作答。"
	}
	res, err := cfg.chat(r.Context(), []llmMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: msg},
	})
	if err != nil {
		writeJSON(w, 502, envelope{"error": "llm_call_failed", "message": err.Error(), "model": cfg.Model})
		return
	}
	writeJSON(w, 200, envelope{
		"service": appName,
		"reply":   res.Content,
		"usage": map[string]any{
			"model": res.Model, "prompt_tokens": res.PromptTokens,
			"output_tokens": res.OutputTokens, "total_tokens": res.TotalTokens,
			"latency_ms": res.LatencyMs, "finish_reason": res.FinishReason,
		},
	})
}

func diagnoseHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	alertname := r.URL.Query().Get("alertname")
	namespace := firstNonEmpty(r.URL.Query().Get("namespace"), "cloudops-dev")
	pod := r.URL.Query().Get("pod")
	if r.Method == http.MethodPost {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		alertname = firstNonEmpty(body["alertname"], alertname)
		namespace = firstNonEmpty(body["namespace"], namespace)
		pod = firstNonEmpty(body["pod"], pod)
	}
	if alertname == "" {
		alertname = "KubePodCrashLooping"
	}
	observe := strings.TrimRight(env("OBSERVE_BASE_URL", "http://cloudops-observe.cloudops-dev.svc.cluster.local"), "/")
	detailURL := observe + "/api/v1/observe/alerts/detail?alertname=" + urlQuery(alertname) + "&namespace=" + urlQuery(namespace)
	if pod != "" {
		detailURL += "&pod=" + urlQuery(pod)
	}
	detail, err := httpGetJSON(detailURL)
	summary := "基于告警与知识库的启发式诊断（非模型推理）。"
	rootCauses := []string{}
	actions := []map[string]any{}
	switch {
	case strings.Contains(strings.ToLower(alertname), "oom"):
		rootCauses = []string{"容器 memory limit 过小", "内存泄漏", "突发流量"}
		actions = []map[string]any{
			{"risk": "low", "action": "collect_heap_or_rss", "need_approval": false},
			{"risk": "medium", "action": "raise_memory_limit", "need_approval": true},
			{"risk": "high", "action": "restart_pod", "need_approval": true},
		}
	case strings.Contains(strings.ToLower(alertname), "crash"):
		rootCauses = []string{"启动失败/配置错误", "依赖不可达", "探针过严"}
		actions = []map[string]any{
			{"risk": "low", "action": "read_logs_events", "need_approval": false},
			{"risk": "medium", "action": "rollback_image", "need_approval": true},
		}
	default:
		rootCauses = []string{"需结合指标/日志/Event 继续排查"}
		actions = []map[string]any{{"risk": "low", "action": "open_alert_detail", "need_approval": false}}
	}
	kb := searchKB(alertname+" "+namespace+" 诊断", 2)

	// 诊断场景最需要模型：告警名 + 观测数据 + 知识库一起喂给模型，
	// 让它产出根因排序，而不是靠字符串匹配 alertname 猜。
	out := envelope{
		"service":               appName,
		"alertname":             alertname,
		"namespace":             namespace,
		"pod":                   pod,
		"summary":               summary,
		"root_cause_candidates": rootCauses,
		"suggested_actions":     actions,
		"observe_detail":        detail,
		"observe_error":         errString(err),
		"citations":             kb,
		"flow":                  []string{"alert", "metrics", "logs", "events", "runbook", "approval"},
		"llm_used":              false,
	}

	cfg := loadLLMConfig()
	if cfg.Enabled {
		prompt := buildDiagnosePrompt(alertname, namespace, pod, detail, errString(err), kb)
		// 诊断需要输出结构化长文本，单独放宽 token 预算；
		// 温度调低到 0.2，让同一条告警的结论更稳定、可复现。
		res, lerr := cfg.chatWith(r.Context(), prompt, chatOptions{MaxTokens: envInt("LLM_DIAGNOSE_MAX_TOKENS", 2560), Temperature: 0.2})
		if lerr != nil {
			logJSON("warn", "llm_diagnose_failed", map[string]any{"alertname": alertname, "error": lerr.Error()})
			out["llm_reason"] = "llm_call_failed: " + lerr.Error()
		} else if res.Content != "" {
			out["llm_analysis"] = res.Content
			out["llm_used"] = true
			out["llm_usage"] = map[string]any{
				"model": res.Model, "prompt_tokens": res.PromptTokens,
				"output_tokens": res.OutputTokens, "latency_ms": res.LatencyMs,
				"finish_reason": res.FinishReason,
				// finish_reason=length 表示撞到 max_tokens 被截断，
				// 前端应提示「分析未写完」，而不是当成完整结论。
				"truncated": res.FinishReason == "length",
			}
			logJSON("info", "llm_diagnose_ok", map[string]any{
				"alertname": alertname, "latency_ms": res.LatencyMs,
				"total_tokens": res.TotalTokens, "finish_reason": res.FinishReason,
			})
		}
	} else {
		out["llm_reason"] = llmDisabledReason(cfg, false)
	}

	writeJSON(w, 200, out)
}

// buildDiagnosePrompt 组装诊断提示词。
//
// 观测数据的 JSON 可能很大（日志/事件全量），这里先做字节截断再注入，
// 既控制 token 成本，也避免超长上下文把真正有用的指标挤掉。
func buildDiagnosePrompt(alertname, namespace, pod string, detail any, detailErr string, kb []kbDoc) []llmMessage {
	var refs strings.Builder
	for i, h := range kb {
		fmt.Fprintf(&refs, "[%d] %s\n%s\n\n", i+1, h.Title, truncateRunes(h.Body, 600))
	}
	if refs.Len() == 0 {
		refs.WriteString("（知识库未命中相关条目）")
	}

	observe := "（未取到观测数据）"
	if detail != nil {
		if b, jerr := json.Marshal(detail); jerr == nil {
			observe = truncate(string(b), 3000)
		}
	} else if detailErr != "" {
		observe = "（获取失败：" + detailErr + "）"
	}

	user := fmt.Sprintf(`【告警】%s
【命名空间】%s
【Pod】%s

【观测数据（来自 cloudops-observe）】
%s

【知识库参考资料】
%s

请按以下格式作答：
1. 最可能的根因（按可能性从高到低排序，每条给出判断依据）
2. 建议的下一步排查动作（只读动作优先，写明具体命令或接口）
3. 如需变更操作，单独列出并标注风险等级与「需人工审批」`,
		alertname, namespace, firstNonEmpty(pod, "（未指定）"), observe, strings.TrimSpace(refs.String()))

	return []llmMessage{
		{Role: "system", Content: aiopsSystemPrompt},
		{Role: "user", Content: user},
	}
}

type toolDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Mutating    bool   `json:"mutating"`
}

func toolsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	writeJSON(w, 200, envelope{
		"service": appName,
		"policy":  "query_only_by_default; mutating requires approval",
		"tools": []toolDef{
			{Name: "observe_logs", Description: "Query VictoriaLogs via cloudops-observe", Mutating: false},
			{Name: "observe_alerts", Description: "List Alertmanager alerts", Mutating: false},
			{Name: "observe_resources", Description: "FinOps resource waste list", Mutating: false},
			{Name: "cicd_apps", Description: "List Argo/Harbor app status via cicd", Mutating: false},
			{Name: "cicd_builds", Description: "List Jenkins build history", Mutating: false},
			{Name: "ask_kb", Description: "RAG ask over local KB", Mutating: false},
			{Name: "ask_llm", Description: "RAG + LLM ask (falls back to local KB when model unavailable)", Mutating: false},
		},
	})
}

func toolInvokeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/aiops/tools/"), "/")
	name = strings.TrimSuffix(name, "/invoke")
	var args map[string]any
	_ = json.NewDecoder(r.Body).Decode(&args)
	observe := strings.TrimRight(env("OBSERVE_BASE_URL", "http://cloudops-observe.cloudops-dev.svc.cluster.local"), "/")
	cicd := strings.TrimRight(env("CICD_BASE_URL", "http://cloudops-cicd.cloudops-dev.svc.cluster.local"), "/")
	var (
		data any
		err  error
		url  string
	)
	switch name {
	case "observe_logs":
		url = observe + "/api/v1/observe/logs?namespace=" + urlQuery(strArg(args, "namespace", "cloudops-dev")) + "&limit=20"
		data, err = httpGetJSON(url)
	case "observe_alerts":
		url = observe + "/api/v1/observe/alerts"
		data, err = httpGetJSON(url)
	case "observe_resources":
		url = observe + "/api/v1/observe/resources?namespace=" + urlQuery(strArg(args, "namespace", "cloudops-dev"))
		data, err = httpGetJSON(url)
	case "cicd_apps":
		url = cicd + "/api/v1/cicd/apps"
		data, err = httpGetJSON(url)
	case "cicd_builds":
		url = cicd + "/api/v1/cicd/builds?limit=10"
		data, err = httpGetJSON(url)
	case "ask_kb":
		q := strArg(args, "question", "CloudOps 如何回滚")
		hits := searchKB(q, 3)
		data = envelope{"answer": synthesizeAnswer(q, hits), "citations": hits}
	case "ask_llm":
		q := strArg(args, "question", "CloudOps 如何回滚")
		hits := searchKB(q, 3)
		cfg := loadLLMConfig()
		if !cfg.Enabled {
			data = envelope{
				"answer": synthesizeAnswer(q, hits), "citations": hits,
				"llm_used": false, "llm_reason": llmDisabledReason(cfg, false),
			}
			break
		}
		res, lerr := cfg.chat(r.Context(), buildRAGMessages(q, hits))
		if lerr != nil {
			err = lerr
			break
		}
		data = envelope{
			"answer": res.Content, "citations": hits, "llm_used": true,
			"usage": envelope{"model": res.Model, "total_tokens": res.TotalTokens, "latency_ms": res.LatencyMs},
		}
	default:
		writeJSON(w, 404, envelope{"error": "unknown_tool", "name": name})
		return
	}
	if err != nil {
		writeJSON(w, 502, envelope{"error": "tool_failed", "tool": name, "message": err.Error(), "url": url})
		return
	}
	writeJSON(w, 200, envelope{"tool": name, "mutating": false, "result": data})
}

func remediationSuggestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	var req struct {
		Symptom   string `json:"symptom"`
		Namespace string `json:"namespace"`
		Workload  string `json:"workload"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	sym := strings.ToLower(firstNonEmpty(req.Symptom, "crashloop"))
	suggestions := []map[string]any{}
	switch {
	case strings.Contains(sym, "oom"):
		suggestions = append(suggestions,
			map[string]any{"action": "restart_pod", "risk": "medium", "executable": false, "reason": "临时恢复；需审批"},
			map[string]any{"action": "scale_replicas", "risk": "low", "executable": false, "reason": "缓解压力；建议人工确认"},
		)
	case strings.Contains(sym, "rollback") || strings.Contains(sym, "500"):
		suggestions = append(suggestions,
			map[string]any{"action": "rollback_image", "risk": "high", "executable": false, "reason": "高风险；必须人工确认"},
		)
	default:
		suggestions = append(suggestions,
			map[string]any{"action": "collect_diagnostics", "risk": "low", "executable": false, "reason": "只读采集"},
		)
	}
	writeJSON(w, 200, envelope{
		"service":     appName,
		"policy":      "suggest_only_never_execute",
		"namespace":   firstNonEmpty(req.Namespace, "cloudops-dev"),
		"workload":    req.Workload,
		"suggestions": suggestions,
		"note":        "Week21/22: Operator 执行面延期；见 deferred-week15-22-runtime-followups.md",
	})
}

func backupJobsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	writeJSON(w, 200, envelope{
		"service": appName,
		"source":  "fixture+longhorn_plan",
		"items": []map[string]any{
			{"id": "longhorn-pvc-cloudops-cicd-pg", "type": "longhorn", "status": "Available", "scope": "PVC", "note": "inventory Longhorn backup"},
			{"id": "velero-cloudops-dev-plan", "type": "velero", "status": "planned", "scope": "Namespace/cloudops-dev", "note": "install deferred"},
			{"id": "etcd-snapshot-sop", "type": "etcd", "status": "sop_only", "scope": "control-plane", "note": "see day113-etcd-backup-sop.md"},
		},
	})
}

func retroDraftHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, envelope{"error": "method_not_allowed"})
		return
	}
	var req struct {
		Incident string `json:"incident"`
		Impact   string `json:"impact"`
		Timeline string `json:"timeline"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	draft := fmt.Sprintf(`# 故障复盘草稿（AI 生成）

## 概要
- 事件：%s
- 影响：%s

## 时间线
%s

## 根因候选
- 待人工确认（本服务仅生成草稿）

## 改进项
1. 补齐告警到 Runbook 链接
2. 低风险动作走审批审计
3. 高风险动作禁止自动执行

（模板来源：day90-release-risk-and-retro-templates.md）
`, firstNonEmpty(req.Incident, "未命名事件"), firstNonEmpty(req.Impact, "待填写"), firstNonEmpty(req.Timeline, "- T0 发现\n- T1 定位\n- T2 恢复"))
	writeJSON(w, 200, envelope{"service": appName, "draft_markdown": draft})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
func strArg(args map[string]any, key, def string) string {
	if args == nil {
		return def
	}
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return def
}
func urlQuery(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, " ", "%20"), `"`, "")
}
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
func httpGetJSON(u string) (any, error) {
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status=%d body=%s", resp.StatusCode, string(body))
	}
	var out any
	if err := json.Unmarshal(body, &out); err != nil {
		return string(body), nil
	}
	return out, nil
}
func logJSON(level, msg string, fields map[string]any) {
	payload := map[string]any{"level": level, "msg": msg, "service": appName, "time": time.Now().UTC().Format(time.RFC3339)}
	for k, v := range fields {
		payload[k] = v
	}
	b, _ := json.Marshal(payload)
	log.Println(string(b))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		id := newID()
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/metrics" {
			return
		}
		logJSON("info", "http_request", map[string]any{
			"method": r.Method, "path": r.URL.Path, "status": rec.status,
			"latency_ms": time.Since(start).Milliseconds(), "request_id": id,
		})
	})
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- local RAG ---

type kbDoc struct {
	ID    string  `json:"id"`
	Title string  `json:"title"`
	Body  string  `json:"body"`
	Score float64 `json:"score,omitempty"`
}

func kbCorpus() []kbDoc {
	return []kbDoc{
		{
			ID:    "day62",
			Title: "Incident SOP 告警排查流程",
			Body:  "收到告警后的标准排查顺序：先打开 Alertmanager 看清告警详情与影响面，再查 Prometheus 指标确认趋势与基线，接着用 VictoriaLogs 查应用的错误日志，然后看 K8s Event 判断是否有调度/探针/OOM 事件，最后对照 Runbook 执行处置。整个过程禁止未审批的变更操作。排查时优先确认「是不是最近发布引起的」，用 Argo CD 对比 Git 与集群实际状态的差异。",
		},
		{
			ID:    "day69",
			Title: "AI Operator 边界与审批策略",
			Body:  "AI 默认只读，不允许直接改集群。低风险动作（采集诊断、查询日志、读取指标）可以直接自动执行，但要留审计记录。高风险动作包括重启 Pod、扩容副本数、回滚镜像、删除资源、修改配置，必须先由人工审批。Operator 的执行面受 CRD 策略约束，任何 mutating 操作都要走审批链路。",
		},
		{
			ID:    "day90",
			Title: "发布风险与复盘模板",
			Body:  "发布前要产出风险表：影响面、回滚点、灰度指标、观察窗口。发布后如出问题，复盘文档应包含时间线（T0 发现、T1 定位、T2 恢复）、根因分析（技术根因 + 流程根因）、改进项（可执行、有负责人、有截止时间）。复盘不要只写「加强监控」这种空话。",
		},
		{
			ID:    "day113",
			Title: "etcd 备份与恢复 SOP",
			Body:  "etcd 需要定期做 snapshot 备份，备份文件要校验完整性并异地保存。恢复 etcd 属于控制面最高风险操作，会导致 apiserver 短暂不可用，必须在维护窗口内、由两人复核后执行。演练恢复流程时先在非生产环境验证，禁止直接在生产集群上试。",
		},
		{
			ID:    "day54",
			Title: "网络故障实验与排查",
			Body:  "网络类故障排查顺序：先确认 DNS 解析是否正常，再看 Service 的 Endpoints 是否为空，然后检查 NetworkPolicy 是否误拦截，最后用 Hubble 看流量走向。DNS 拒绝、Service Endpoint 破坏、NetPol deny 这三类实验可用于验证监控告警是否灵敏。",
		},
		{
			ID:    "day61",
			Title: "故障演练与 OOM 处置",
			Body:  "已具备 OOM、接口 500、依赖不可达三类演练脚本。遇到 OOMKilled 告警时的排查路径：确认容器 memory limit 与 request 设置是否合理，观察 RSS 增长趋势判断是否内存泄漏，检查是否有突发流量，查看是否有大对象缓存未释放。处置手段包括临时提高 limit（需审批）、重启 Pod（需审批）、修复泄漏代码后重新发布。",
		},
		{
			ID:    "adr004",
			Title: "Istio 引入范围 ADR",
			Body:  "第一阶段只引入南北向流量网关，东西向 sidecar 注入与 STRICT mTLS 延期。理由是东西向 sidecar 会显著增加资源开销与运维复杂度，在团队还没跑熟南北向之前不引入。",
		},
		{
			ID:    "adr006",
			Title: "Jenkins Harbor Argo 职责分离",
			Body:  "CI/CD 链路职责分离：Jenkins 负责构建与单元测试产出制品，Harbor 负责镜像存储与漏洞扫描，Argo CD 负责声明式发布到集群。三者不互相越界，Jenkins 不直接 kubectl apply，Argo 不自己构建镜像。",
		},
		{
			ID:    "finops",
			Title: "资源浪费与容量治理",
			Body:  "requests 远高于实际 usage 视为资源浪费，会压低集群可调度容量。治理手段：用 VPA 的推荐值校准 requests，对无状态服务开启 HPA 按 CPU/内存弹性伸缩，清理长期 Pending 或闲置的工作负载。注意 HPA 默认关闭，需要按业务逐个开启，避免指标抖动导致频繁扩缩。",
		},
		{
			ID:    "rag",
			Title: "RAG 检索选型",
			Body:  "先用本地关键词与全文检索覆盖运维文档，验证召回效果后再考虑引入向量库（Chroma）与外部大模型。理由是本地检索无外部依赖、响应快、可离线，且运维问答多数是精确术语匹配，向量检索的收益在语料规模上来之后才明显。",
		},
		{
			ID:    "crashloop",
			Title: "CrashLoopBackOff 排查清单",
			Body:  "Pod 反复崩溃重启时的排查顺序：先用 kubectl logs --previous 看上一次崩溃的日志，再 describe pod 看 Events 里的退出码与原因，然后检查启动依赖（数据库/配置中心/密钥）是否可达，最后核对探针配置是否过严（initialDelaySeconds 太短会导致启动慢的应用被误杀）。常见根因是配置文件缺失、环境变量拼错、依赖服务未就绪。",
		},
		{
			ID:    "pending",
			Title: "Pod Pending 调度失败排查",
			Body:  "Pod 一直 Pending 时先 describe 看 Events 里的调度失败原因。常见原因：节点资源不足（requests 超过可分配量）、节点亲和性与污点不匹配、PVC 未绑定、镜像拉取密钥缺失。用 kubectl describe node 看 Allocated resources 判断剩余容量，用 kubectl get pvc 确认存储是否已 Bound。",
		},
		{
			ID:    "imagepull",
			Title: "镜像拉取失败 ImagePullBackOff",
			Body:  "镜像拉不下来时检查三件事：镜像地址与 tag 是否拼写正确且存在、imagePullSecret 是否配置在正确的命名空间与 ServiceAccount 上、Harbor 是否可从节点网络访问。私有仓库还要确认 robot 账号权限是否覆盖该 project。注意禁止使用 latest tag，CI 必须打不可变 tag。",
		},
		{
			ID:    "longhorn",
			Title: "Longhorn 存储故障处理",
			Body:  "Longhorn 卷异常时先看 Volume 的 Robustness 状态（healthy/degraded/faulted），再看 Replica 分布在哪些节点。RWX 卷依赖 share-manager Pod，如果多个节点要同时读写必须先确认 share-manager 处于 Running。节点下线会导致副本重建，重建期间 IO 性能下降属于正常现象。",
		},
		{
			ID:    "gateway502",
			Title: "网关 502 与上游不可达",
			Body:  "访问入口返回 502 说明网关到上游的连接失败。排查顺序：确认上游 Service 的 Endpoints 是否有就绪的 Pod、检查上游 Pod 的 readinessProbe 是否通过（Pod Ready=false 会被摘出 Endpoints）、确认网关配置的上游地址与端口是否正确、查看上游服务自身日志是否有 panic 或启动失败。",
		},
		{
			ID:    "jenkins",
			Title: "Jenkins 构建卡住不调度",
			Body:  "构建一直显示 Waiting for next available executor 时，常见原因是动态 agent Pod 创建失败。检查方向：Jenkins 到 apiserver 的网络是否被代理拦截、准入控制器（Kyverno）是否因缺少 resources/探针而拒绝 Pod、命名空间配额是否已满、agent 镜像是否能从 Harbor 拉取。特别注意 jnlp 容器是主动外连 controller，不能用 tcpSocket 探针检测。",
		},
		{
			ID:    "kyverno",
			Title: "Kyverno 准入策略拦截",
			Body:  "Pod 创建被拒绝且报 validate.kyverno.svc-fail 时，说明命中了 Enforce 模式的 ClusterPolicy。常见策略：require-resources 要求所有容器声明 requests/limits，require-probes 要求声明探针，restrict-image-registries 要求镜像来自指定仓库，disallow-latest-tag 禁止 latest 标签。修复方式是补齐资源字段与探针，而不是把策略改成 Audit。",
		},
		{
			ID:    "argo",
			Title: "Argo CD 应用不同步与回滚",
			Body:  "应用显示 OutOfSync 时先看 Diff 详情确认差异字段，再判断是 Git 侧配置错误还是集群侧被手工改动。Health 为 Degraded 说明工作负载本身不健康，要看 Pod 状态。回滚用 Argo CD 的历史版本回退，或在 Git 里 revert 对应 commit 后让 Argo 自动同步，不要直接 kubectl 改集群。",
		},
		{
			ID:    "cert",
			Title: "证书过期与续期",
			Body:  "证书类告警要第一时间确认剩余有效期，用 openssl x509 -enddate 查看。自动续期依赖 cert-manager 的 Certificate 资源与 Ingress 注解，如果续期失败先看 Certificate 的 Events 与 Order/Challenge 状态。续期后需要 reload Nginx 或重启对应 Pod 才能生效。",
		},
		{
			ID:    "backup",
			Title: "备份与恢复验证",
			Body:  "备份只有经过恢复验证才算有效。备份类型包括 Longhorn 卷快照、Velero 命名空间级备份、etcd snapshot。每月至少做一次恢复演练，验证 RTO/RPO 是否达标。演练要在隔离命名空间或独立集群进行，避免污染生产数据。",
		},
		{
			ID:    "scale",
			Title: "扩容缩容与 HPA 配置",
			Body:  "手工扩容用 kubectl scale 或调用平台的工作负载扩缩容接口，副本数调整后要观察新 Pod 是否正常就绪。HPA 自动扩缩需要设置合理的 minReplicas 与目标利用率，避免在低负载时缩到 0 导致冷启动。缩容期间要注意优雅退出时间要覆盖在途请求的处理时长。",
		},
		{
			ID:    "restart",
			Title: "滚动重启与可用性保障",
			Body:  "重启工作负载用 rollout restart 触发滚动更新，而不是逐个删 Pod。前提是要配置 PodDisruptionBudget 保证最小可用副本数，否则滚动期间可能出现全量不可用。重启后用 rollout status 确认是否完成，并观察重启期间错误率与延迟是否抖动。",
		},
	}
}

// tokenize 把查询切成检索用 token。
//
// 关键：中文没有空格分词，若整句当成一个 token（旧实现），
// 「告警之后怎么排查」会变成单个 token，只有文档里出现这一整串才算命中，
// 实际上几乎永远命中不到。这里对 CJK 采用 bigram（二元组）切分：
// 「告警之后怎么排查」-> 告警/警之/之后/后怎/怎么/么排/排查，
// 只要知识库覆盖其中任意几个二元组就能被打分，召回率显著提升。
//
// 中英混排（如「排查oom」）按字符类别切段后再分别处理，
// 否则整串既不是纯 CJK 也不是纯 ASCII，两边规则都用不上。
func tokenize(s string) []string {
	s = strings.ToLower(strings.TrimSpace(s))
	out := make([]string, 0, 32)
	seen := make(map[string]bool, 32)
	add := func(tok string) {
		if tok == "" || seen[tok] {
			return
		}
		seen[tok] = true
		out = append(out, tok)
	}

	for _, seg := range splitByScript(s) {
		if !isCJKString(seg) {
			if len(seg) > 1 {
				add(seg)
			}
			continue
		}
		runes := []rune(seg)
		if len(runes) == 1 {
			add(string(runes))
			continue
		}
		for i := 0; i+1 < len(runes); i++ {
			add(string(runes[i : i+2]))
		}
	}
	return out
}

// splitByScript 把字符串按「CJK 段」与「其余字符段」切开，
// 非字母数字字符（空白/标点）视为分隔符直接丢弃。
func splitByScript(s string) []string {
	out := make([]string, 0, 8)
	var buf []rune
	var bufCJK bool

	flush := func() {
		if len(buf) > 0 {
			out = append(out, string(buf))
			buf = buf[:0]
		}
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		isCJK := isCJKRune(r)
		if len(buf) > 0 && isCJK != bufCJK {
			flush()
		}
		buf = append(buf, r)
		bufCJK = isCJK
	}
	flush()
	return out
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// isCJKString 判断该串是否含 CJK 字符（分段后每段要么纯 CJK 要么纯 ASCII）。
func isCJKString(s string) bool {
	for _, r := range s {
		if isCJKRune(r) {
			return true
		}
	}
	return false
}

// searchKB 对本地知识库做关键词检索。
//
// 打分策略（无外部模型，纯本地）：
//   - 标题命中的权重是正文的 3 倍：标题是人工提炼的语义标签，信息密度更高。
//   - 每个 token 对一个文档最多计一次，避免长文因反复出现同一词而虚高。
//   - IDF 近似：命中 doc 数量越多的 token 权重越低，
//     这样「的/是/告」这类高频字不会压过「OOM/etcd」这类判别性强的词。
func searchKB(q string, limit int) []kbDoc {
	tokens := tokenize(q)
	if len(tokens) == 0 {
		return nil
	}
	corpus := kbCorpus()

	// 统计每个 token 的文档频率
	df := make(map[string]int, len(tokens))
	for _, t := range tokens {
		for _, doc := range corpus {
			text := strings.ToLower(doc.Title + " " + doc.Body)
			if strings.Contains(text, t) {
				df[t]++
			}
		}
	}
	n := float64(len(corpus))

	// 相关性门槛：既要能召回正常中文长句，又要压掉偶然命中的噪声。
	//
	// 判断放在每个文档内部（依赖该文档实际命中的 token 数 hits）：
	//   - 强命中：hits >= 2，多个二元组同时出现，基本可确认主题相关
	//   - 高覆盖：仅命中 1 个 token 时，要求它覆盖查询 token 的 >= 40%
	//     （极短查询如「备份」1/1=100% 通过；「不存在词」1/4=25% 被拒）

	type scored struct {
		doc   kbDoc
		score float64
		hits  int // 命中的判别性 token 数
	}
	all := make([]scored, 0, len(corpus))
	for _, doc := range corpus {
		title := strings.ToLower(doc.Title)
		body := strings.ToLower(doc.Body)
		score := 0.0
		hits := 0
		for _, t := range tokens {
			if df[t] == 0 || df[t] == len(corpus) {
				// 出现在所有文档里的 token 没有区分力，直接跳过
				continue
			}
			idf := math.Log(1 + n/float64(df[t]))
			if strings.Contains(title, t) {
				score += 3.0 * idf
				hits++
			} else if strings.Contains(body, t) {
				score += 1.0 * idf
				hits++
			}
		}
		if score <= 0 {
			continue
		}
		coverage := float64(hits) / float64(len(tokens))
		if hits < 2 && coverage < 0.4 {
			continue // 弱匹配：单个偶然命中的二元组不算相关
		}
		d := doc
		d.Score = math.Round(score*100) / 100
		all = append(all, scored{doc: d, score: score, hits: hits})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		return all[i].doc.ID < all[j].doc.ID // 稳定排序，便于测试
	})
	if limit <= 0 {
		limit = 3
	}
	out := make([]kbDoc, 0, limit)
	for i := 0; i < len(all) && i < limit; i++ {
		out = append(out, all[i].doc)
	}
	if len(out) == 0 {
		// 完全没命中时不硬塞一篇无关文档，交给上层提示补语料
		return nil
	}
	return out
}

func synthesizeAnswer(q string, hits []kbDoc) string {
	if len(hits) == 0 {
		return "知识库暂无命中。请补充 SOP/ADR 语料后再问。"
	}
	parts := []string{fmt.Sprintf("针对「%s」的检索摘要：", q)}
	for i, h := range hits {
		parts = append(parts, fmt.Sprintf("%d. [%s] %s", i+1, h.Title, h.Body))
	}
	parts = append(parts, "说明：当前为本地 RAG（无外部模型调用）；变更类操作仍需人工审批。")
	return strings.Join(parts, "\n")
}
