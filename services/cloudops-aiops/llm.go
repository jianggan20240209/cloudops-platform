package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// LLM 接入层。
//
// 设计取舍：只依赖「OpenAI Chat Completions 兼容协议」，不引入任何厂商 SDK。
// 理由（对齐 ADR-010「模型层可替换」）：
//   - 换供应商只需改 LLM_BASE_URL + LLM_MODEL 两个环境变量，不动业务代码；
//   - 不把某家 SDK 焊死进镜像，镜像体积和 CVE 面都可控；
//   - 离线环境可以先不配 key，服务照常用本地 RAG 跑（Enabled=false 降级）。
//
// 安全约束：
//   - API Key 只从环境变量读，绝不落进代码、git、日志；
//   - 所有错误信息在返回前经过 redactSecrets，防止上游把 key 回显到 body 里被我们记录。

const (
	defaultLLMBaseURL = "https://llm-yrl6i34pe9u3dh60.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"
	defaultLLMModel   = "deepseek-v4.1-flash-1017"
)

// LLMConfig 是大模型接入配置。
type LLMConfig struct {
	BaseURL     string
	APIKey      string
	Model       string
	Timeout     time.Duration
	MaxTokens   int
	Temperature float64
	Enabled     bool
}

// loadLLMConfig 从环境变量组装配置。
//
// Enabled 的判定逻辑：显式开关优先；没显式关闭时，只要配了 API Key 就启用。
// 这样部署侧只需要注入一个 Secret 就能打开能力，不需要同时改两个变量。
func loadLLMConfig() LLMConfig {
	cfg := LLMConfig{
		BaseURL:     strings.TrimRight(env("LLM_BASE_URL", defaultLLMBaseURL), "/"),
		APIKey:      strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		Model:       env("LLM_MODEL", defaultLLMModel),
		Timeout:     time.Duration(envInt("LLM_TIMEOUT_SECONDS", 60)) * time.Second,
		MaxTokens:   envInt("LLM_MAX_TOKENS", 1024),
		Temperature: envFloat("LLM_TEMPERATURE", 0.3),
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AI_LLM_ENABLED"))) {
	case "false", "0", "no", "off":
		cfg.Enabled = false
	case "true", "1", "yes", "on":
		// 显式打开但仍要求有 key，否则调用必然 401，不如直接降级。
		cfg.Enabled = cfg.APIKey != ""
	default:
		cfg.Enabled = cfg.APIKey != ""
	}
	return cfg
}

// MaskedAPIKey 返回可安全写进日志/接口响应的 key 指纹：只留前 6 位与后 4 位。
func (c LLMConfig) MaskedAPIKey() string {
	k := c.APIKey
	if k == "" {
		return ""
	}
	if len(k) <= 12 {
		return "***"
	}
	return k[:6] + "***" + k[len(k)-4:]
}

// Status 是给 /llm/status 用的脱敏视图。
func (c LLMConfig) Status() map[string]any {
	return map[string]any{
		"enabled":       c.Enabled,
		"provider":      "openai-compatible",
		"base_url":      c.BaseURL,
		"model":         c.Model,
		"api_key":       c.MaskedAPIKey(),
		"timeout_sec":   int(c.Timeout.Seconds()),
		"max_tokens":    c.MaxTokens,
		"temperature":   c.Temperature,
		"degraded_mode": "local_rag_fts",
	}
}

// ---------------------------------------------------------------- 协议结构

type llmMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type llmRequest struct {
	Model       string       `json:"model"`
	Messages    []llmMessage `json:"messages"`
	MaxTokens   int          `json:"max_tokens,omitempty"`
	Temperature float64      `json:"temperature,omitempty"`
	Stream      bool         `json:"stream"`
}

type llmChoice struct {
	Index   int `json:"index"`
	Message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
		// 推理类模型（如 deepseek 系列）会额外返回思维链，
		// 我们只在调试时记录长度，不把它当作回答内容拼给用户。
		ReasoningContent string `json:"reasoning_content"`
	} `json:"message"`
	FinishReason string `json:"finish_reason"`
}

type llmUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type llmResponse struct {
	ID      string      `json:"id"`
	Model   string      `json:"model"`
	Choices []llmChoice `json:"choices"`
	Usage   llmUsage    `json:"usage"`
	Error   *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

// llmResult 是对一次成功调用的归一化结果。
type llmResult struct {
	Content       string
	ReasoningLen  int
	Model         string
	PromptTokens  int
	OutputTokens  int
	TotalTokens   int
	FinishReason  string
	LatencyMs     int64
	RequestIDOrID string
}

// chatOptions 允许单次调用覆盖默认参数。
//
// 为什么需要：不同场景的输出长度差很多。问答 500 token 足够，
// 而告警诊断要输出「根因排序 + 排查步骤 + 变更提示」的结构化分析，
// 1024 会被硬截断（finish_reason=length），导致回答半句话收尾。
type chatOptions struct {
	MaxTokens   int
	Temperature float64
}

// chat 调用兼容协议的一次补全。
//
// ctx 用调用方的，这样 HTTP 客户端断开时上游请求也会被取消，避免白烧 token。
func (c LLMConfig) chat(ctx context.Context, messages []llmMessage) (*llmResult, error) {
	return c.chatWith(ctx, messages, chatOptions{})
}

// chatWith 是 chat 的带参版本。
func (c LLMConfig) chatWith(ctx context.Context, messages []llmMessage, opt chatOptions) (*llmResult, error) {
	if !c.Enabled {
		return nil, fmt.Errorf("llm_disabled")
	}
	if c.APIKey == "" {
		return nil, fmt.Errorf("llm_api_key_missing")
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("llm_messages_empty")
	}

	maxTokens := c.MaxTokens
	if opt.MaxTokens > 0 {
		maxTokens = opt.MaxTokens
	}
	temperature := c.Temperature
	if opt.Temperature > 0 {
		temperature = opt.Temperature
	}

	payload := llmRequest{
		Model:       c.Model,
		Messages:    messages,
		MaxTokens:   maxTokens,
		Temperature: temperature,
		Stream:      false,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("llm_encode_failed: %w", err)
	}

	url := c.BaseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("llm_request_build_failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	client := &http.Client{Timeout: c.Timeout}
	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		// 网络错误信息可能带完整 URL，但不含 key（key 在 header 里），可原样返回。
		return nil, fmt.Errorf("llm_transport_error: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	var parsed llmResponse
	if jerr := json.Unmarshal(raw, &parsed); jerr != nil {
		// 上游返回非 JSON（常见于网关 5xx HTML 页），截断后带上状态码便于排障。
		return nil, fmt.Errorf("llm_bad_response: status=%d body=%s", resp.StatusCode, redactSecrets(truncate(string(raw), 300), c.APIKey))
	}

	if resp.StatusCode >= 300 || parsed.Error != nil {
		msg := ""
		if parsed.Error != nil {
			msg = parsed.Error.Message
		}
		return nil, fmt.Errorf("llm_http_error: status=%d message=%s", resp.StatusCode, redactSecrets(msg, c.APIKey))
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("llm_no_choices: status=%d", resp.StatusCode)
	}

	ch := parsed.Choices[0]
	return &llmResult{
		Content:       strings.TrimSpace(ch.Message.Content),
		ReasoningLen:  len(ch.Message.ReasoningContent),
		Model:         parsed.Model,
		PromptTokens:  parsed.Usage.PromptTokens,
		OutputTokens:  parsed.Usage.CompletionTokens,
		TotalTokens:   parsed.Usage.TotalTokens,
		FinishReason:  ch.FinishReason,
		LatencyMs:     latency,
		RequestIDOrID: parsed.ID,
	}, nil
}

// ---------------------------------------------------------------- 提示词构建

// 系统提示词：把「AI 只读、变更必须审批」这条边界写死在模型层面，
// 而不是只靠接口不给出执行能力。两条防线都要有。
const aiopsSystemPrompt = `你是 CloudOps 平台的运维助手，服务对象是 SRE 与运维工程师。

回答规则：
1. 只依据【参考资料】中的内容作答；资料没覆盖的部分，明确说「资料未覆盖，需人工确认」，
   不要编造命令、配置项、指标阈值或产品行为。
2. 涉及变更集群状态的操作（重启/扩缩容/回滚/删除/改配置）时，必须标注风险等级
   并说明需要人工审批；你只提供建议，不具有执行权限。
3. 优先给出可验证的排查顺序：先看什么、用什么命令或接口、判断依据是什么。
4. 使用简体中文，结构清晰，避免空话（如「加强监控」）。控制在 500 字以内。`

// buildRAGMessages 组装检索增强的对话消息。
//
// 上下文预算：知识库条目正文较长，全量拼接会超 token。这里按 rune 截断，
// 并给每条标编号，方便模型在回答里引用，也方便前端把引用与原文对上。
func buildRAGMessages(question string, hits []kbDoc) []llmMessage {
	var sb strings.Builder
	if len(hits) == 0 {
		sb.WriteString("（本次检索未命中任何知识库条目，请如实说明资料不足。）")
	} else {
		for i, h := range hits {
			fmt.Fprintf(&sb, "[%d] %s\n%s\n\n", i+1, h.Title, truncateRunes(h.Body, 800))
		}
	}
	return []llmMessage{
		{Role: "system", Content: aiopsSystemPrompt},
		{Role: "user", Content: "【参考资料】\n" + strings.TrimSpace(sb.String()) + "\n【问题】\n" + question},
	}
}

// ---------------------------------------------------------------- 工具函数

// redactSecrets 把可能出现在字符串里的密钥替换掉。
// 上游 4xx 响应体偶尔会回显 Authorization 内容，落日志前必须过一遍。
func redactSecrets(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "***REDACTED***")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "...(truncated)"
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func envInt(k string, def int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envFloat(k string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}
