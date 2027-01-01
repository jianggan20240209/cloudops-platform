package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- 配置解析

func TestLoadLLMConfig_DisabledWhenNoKey(t *testing.T) {
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("AI_LLM_ENABLED", "")
	cfg := loadLLMConfig()
	if cfg.Enabled {
		t.Error("没有 API Key 时必须降级为禁用状态")
	}
}

func TestLoadLLMConfig_EnabledByKeyPresence(t *testing.T) {
	t.Setenv("LLM_API_KEY", "sk-test-1234567890abcdef")
	t.Setenv("AI_LLM_ENABLED", "")
	cfg := loadLLMConfig()
	if !cfg.Enabled {
		t.Error("只注入 key 就应自动启用，避免部署时漏改开关")
	}
}

func TestLoadLLMConfig_ExplicitDisableWins(t *testing.T) {
	t.Setenv("LLM_API_KEY", "sk-test-1234567890abcdef")
	t.Setenv("AI_LLM_ENABLED", "false")
	if loadLLMConfig().Enabled {
		t.Error("显式 AI_LLM_ENABLED=false 必须优先于 key 存在")
	}
}

func TestLoadLLMConfig_ExplicitEnableStillRequiresKey(t *testing.T) {
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("AI_LLM_ENABLED", "true")
	if loadLLMConfig().Enabled {
		t.Error("没有 key 时即便显式打开也应禁用，否则调用必然 401")
	}
}

func TestLoadLLMConfig_Defaults(t *testing.T) {
	t.Setenv("LLM_API_KEY", "sk-x")
	t.Setenv("LLM_BASE_URL", "")
	t.Setenv("LLM_MODEL", "")
	t.Setenv("LLM_TIMEOUT_SECONDS", "")
	t.Setenv("LLM_MAX_TOKENS", "")
	cfg := loadLLMConfig()
	if cfg.Model != defaultLLMModel {
		t.Errorf("默认模型 = %q, 期望 %q", cfg.Model, defaultLLMModel)
	}
	if strings.HasSuffix(cfg.BaseURL, "/") {
		t.Errorf("BaseURL 不应以 / 结尾: %q", cfg.BaseURL)
	}
	if cfg.Timeout != 60*time.Second {
		t.Errorf("默认超时 = %v, 期望 60s", cfg.Timeout)
	}
}

func TestLoadLLMConfig_TrimsTrailingSlash(t *testing.T) {
	t.Setenv("LLM_BASE_URL", "https://example.com/v1///")
	want := "https://example.com/v1"
	if got := loadLLMConfig().BaseURL; got != want {
		t.Errorf("BaseURL = %q, 期望 %q", got, want)
	}
}

func TestLoadLLMConfig_InvalidNumbersFallBackToDefaults(t *testing.T) {
	t.Setenv("LLM_TIMEOUT_SECONDS", "abc")
	t.Setenv("LLM_MAX_TOKENS", "xyz")
	t.Setenv("LLM_TEMPERATURE", "not-a-number")
	cfg := loadLLMConfig()
	if cfg.Timeout != 60*time.Second {
		t.Errorf("非法超时应回退默认 60s, 实际 %v", cfg.Timeout)
	}
	if cfg.MaxTokens != 1024 {
		t.Errorf("非法 max_tokens 应回退 1024, 实际 %d", cfg.MaxTokens)
	}
	if cfg.Temperature != 0.3 {
		t.Errorf("非法 temperature 应回退 0.3, 实际 %v", cfg.Temperature)
	}
}

// ---------------------------------------------------------------- 密钥脱敏

func TestMaskedAPIKey_HidesMiddle(t *testing.T) {
	cfg := LLMConfig{APIKey: "sk-ws-H.DIDPRLE.OEtZ.MEUCIAaHrtnd7MIIbmV7kXNC7Tvl9a8yiYlSQEXgj1UjgmY0"}
	m := cfg.MaskedAPIKey()
	if strings.Contains(m, "MEUCIAaHrtnd7") {
		t.Errorf("脱敏后仍含完整中段: %s", m)
	}
	if !strings.HasPrefix(m, "sk-ws-") {
		t.Errorf("应保留前 6 位便于识别: %s", m)
	}
	if !strings.Contains(m, "***") {
		t.Errorf("应含 *** 掩码: %s", m)
	}
}

func TestMaskedAPIKey_Empty(t *testing.T) {
	if got := (LLMConfig{}).MaskedAPIKey(); got != "" {
		t.Errorf("无 key 应返回空串, 实际 %q", got)
	}
}

func TestMaskedAPIKey_ShortKeyFullyMasked(t *testing.T) {
	cfg := LLMConfig{APIKey: "shortkey"}
	if got := cfg.MaskedAPIKey(); got != "***" {
		t.Errorf("短 key 应整体掩码, 实际 %q", got)
	}
}

func TestRedactSecrets_RemovesKey(t *testing.T) {
	secret := "sk-very-secret-value"
	in := `{"error":{"message":"Invalid token: sk-very-secret-value"}}`
	out := redactSecrets(in, secret)
	if strings.Contains(out, secret) {
		t.Errorf("密钥未被清除: %s", out)
	}
	if !strings.Contains(out, "***REDACTED***") {
		t.Errorf("应替换为 REDACTED 标记: %s", out)
	}
}

func TestRedactSecrets_EmptySecretIsNoop(t *testing.T) {
	in := "plain text"
	if got := redactSecrets(in, ""); got != in {
		t.Errorf("空密钥不应改字符串: %q", got)
	}
}

func TestLLMStatus_DoesNotLeakKey(t *testing.T) {
	cfg := LLMConfig{APIKey: "sk-leak-test-1234567890", BaseURL: "https://x/v1", Model: "m", Enabled: true}
	b, _ := json.Marshal(cfg.Status())
	if strings.Contains(string(b), "sk-leak-test-1234567890") {
		t.Errorf("状态接口泄漏完整密钥: %s", b)
	}
}

// ---------------------------------------------------------------- 提示词构建

func TestBuildRAGMessages_IncludesCitations(t *testing.T) {
	hits := []kbDoc{{ID: "d1", Title: "CrashLoop 排查", Body: "先看 logs --previous"}}
	msgs := buildRAGMessages("Pod 一直重启怎么办", hits)
	if len(msgs) != 2 {
		t.Fatalf("应为 system + user 两条, 实际 %d", len(msgs))
	}
	if msgs[0].Role != "system" {
		t.Errorf("首条应为 system, 实际 %q", msgs[0].Role)
	}
	if !strings.Contains(msgs[1].Content, "CrashLoop 排查") {
		t.Errorf("参考资料未注入: %s", msgs[1].Content)
	}
	if !strings.Contains(msgs[1].Content, "Pod 一直重启怎么办") {
		t.Errorf("问题未注入: %s", msgs[1].Content)
	}
}

func TestBuildRAGMessages_EmptyHitsTellsModelNoData(t *testing.T) {
	msgs := buildRAGMessages("未知问题", nil)
	if !strings.Contains(msgs[1].Content, "未命中") {
		t.Errorf("无命中时应明确告知资料不足, 避免模型编造: %s", msgs[1].Content)
	}
}

func TestBuildRAGMessages_TruncatesLongBody(t *testing.T) {
	long := strings.Repeat("长", 2000)
	msgs := buildRAGMessages("问", []kbDoc{{ID: "d", Title: "T", Body: long}})
	if len([]rune(msgs[1].Content)) > 1500 {
		t.Errorf("长正文未截断, 长度 %d", len([]rune(msgs[1].Content)))
	}
}

func TestSystemPrompt_ForbidsExecution(t *testing.T) {
	// 提示词是「模型不会建议直接改集群」的第二道防线，必须显式存在。
	for _, want := range []string{"人工审批", "不要编造", "只提供建议"} {
		if !strings.Contains(aiopsSystemPrompt, want) {
			t.Errorf("系统提示词缺少约束 %q", want)
		}
	}
}

func TestBuildDiagnosePrompt_ContainsAlertAndObserve(t *testing.T) {
	detail := map[string]any{"alerts": []string{"OOMKilled"}}
	msgs := buildDiagnosePrompt("KubePodOOMKilled", "cloudops-dev", "web-1", detail, "", nil)
	body := msgs[1].Content
	for _, want := range []string{"KubePodOOMKilled", "cloudops-dev", "web-1", "OOMKilled", "未命中"} {
		if !strings.Contains(body, want) {
			t.Errorf("诊断提示词缺少 %q", want)
		}
	}
}

func TestBuildDiagnosePrompt_ObserveFailureIsVisible(t *testing.T) {
	msgs := buildDiagnosePrompt("A", "ns", "", nil, "connection refused", nil)
	if !strings.Contains(msgs[1].Content, "connection refused") {
		t.Error("观测数据获取失败时应把原因写进提示词，让模型知道数据缺失")
	}
}

// ---------------------------------------------------------------- 真实调用（用假上游）

func TestChat_SuccessParsesResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q", got)
		}
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			t.Errorf("请求路径 = %q", r.URL.Path)
		}
		var body llmRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "test-model" {
			t.Errorf("model = %q", body.Model)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "req-1",
			"model": "test-model",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "回答内容", "reasoning_content": "思考"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer srv.Close()

	cfg := LLMConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "test-model", Timeout: 5 * time.Second, MaxTokens: 100, Temperature: 0.3, Enabled: true}
	res, err := cfg.chat(context.Background(), []llmMessage{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if res.Content != "回答内容" {
		t.Errorf("content = %q", res.Content)
	}
	if res.TotalTokens != 15 {
		t.Errorf("total_tokens = %d", res.TotalTokens)
	}
	if res.ReasoningLen == 0 {
		t.Error("应记录 reasoning_content 长度用于调试")
	}
}

func TestChat_UpstreamErrorSurfacesMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": "Invalid API key", "type": "auth"},
		})
	}))
	defer srv.Close()

	cfg := LLMConfig{BaseURL: srv.URL, APIKey: "sk-bad", Model: "m", Timeout: 5 * time.Second, Enabled: true}
	_, err := cfg.chat(context.Background(), []llmMessage{{Role: "user", Content: "hi"}})
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if !strings.Contains(err.Error(), "Invalid API key") {
		t.Errorf("错误应包含上游信息: %v", err)
	}
}

func TestChat_RedactsKeyFromErrorBody(t *testing.T) {
	const secret = "sk-should-not-leak-123456"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		// 模拟上游把 token 回显在 body 里
		_, _ = w.Write([]byte(`{"error":{"message":"bad token ` + secret + `"}}`))
	}))
	defer srv.Close()

	cfg := LLMConfig{BaseURL: srv.URL, APIKey: secret, Model: "m", Timeout: 5 * time.Second, Enabled: true}
	_, err := cfg.chat(context.Background(), []llmMessage{{Role: "user", Content: "hi"}})
	if err == nil {
		t.Fatal("应返回错误")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("错误信息泄漏密钥: %v", err)
	}
}

func TestChat_DisabledReturnsError(t *testing.T) {
	_, err := (LLMConfig{Enabled: false}).chat(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "llm_disabled") {
		t.Errorf("禁用时应返回 llm_disabled, 实际 %v", err)
	}
}

// ---------------------------------------------------------------- 单次参数覆盖

func TestChatWith_OverridesMaxTokensAndTemperature(t *testing.T) {
	var got llmRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "m",
			"choices": []map[string]any{{"message": map[string]any{"content": "ok"}, "finish_reason": "length"}},
		})
	}))
	defer srv.Close()

	cfg := LLMConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: 5 * time.Second, MaxTokens: 100, Temperature: 0.3, Enabled: true}
	res, err := cfg.chatWith(context.Background(), []llmMessage{{Role: "user", Content: "hi"}},
		chatOptions{MaxTokens: 2560, Temperature: 0.2})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if got.MaxTokens != 2560 {
		t.Errorf("max_tokens 未覆盖, 实际 %d", got.MaxTokens)
	}
	if got.Temperature != 0.2 {
		t.Errorf("temperature 未覆盖, 实际 %v", got.Temperature)
	}
	// finish_reason=length 必须能被上层识别为截断，否则用户会把半句话当结论。
	if res.FinishReason != "length" {
		t.Errorf("finish_reason = %q, 期望 length", res.FinishReason)
	}
}

func TestChatWith_ZeroOptionsKeepsDefaults(t *testing.T) {
	var got llmRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "ok"}}},
		})
	}))
	defer srv.Close()

	cfg := LLMConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: 5 * time.Second, MaxTokens: 100, Temperature: 0.3, Enabled: true}
	_, _ = cfg.chatWith(context.Background(), []llmMessage{{Role: "user", Content: "hi"}}, chatOptions{})
	if got.MaxTokens != 100 || got.Temperature != 0.3 {
		t.Errorf("未指定覆盖时应沿用默认, 实际 max=%d temp=%v", got.MaxTokens, got.Temperature)
	}
}

func TestChat_NoChoicesIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{}})
	}))
	defer srv.Close()
	cfg := LLMConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: 5 * time.Second, Enabled: true}
	if _, err := cfg.chat(context.Background(), []llmMessage{{Role: "user", Content: "hi"}}); err == nil {
		t.Error("空 choices 应视为错误")
	}
}

func TestChat_ContextCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cfg := LLMConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: 30 * time.Second, Enabled: true}
	if _, err := cfg.chat(ctx, []llmMessage{{Role: "user", Content: "hi"}}); err == nil {
		t.Error("客户端取消后应返回错误，避免白烧 token")
	}
}

// ---------------------------------------------------------------- 降级行为

func TestAskHandler_DegradesWhenNoKey(t *testing.T) {
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("AI_LLM_ENABLED", "")
	body := strings.NewReader(`{"question":"CrashLoop 怎么排查"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/ask", body)
	rec := httptest.NewRecorder()
	askHandler(rec, req)

	if rec.Code != 200 {
		t.Fatalf("降级不应报错, status=%d", rec.Code)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["llm_used"] != false {
		t.Errorf("无 key 时 llm_used 应为 false, 实际 %v", out["llm_used"])
	}
	if out["mode"] != "local_rag_fts" {
		t.Errorf("mode 应为 local_rag_fts, 实际 %v", out["mode"])
	}
	if out["llm_reason"] != "llm_api_key_not_configured" {
		t.Errorf("应给出未配置原因, 实际 %v", out["llm_reason"])
	}
	if s, _ := out["answer"].(string); s == "" {
		t.Error("降级后仍应返回本地检索摘要")
	}
}

func TestAskHandler_LocalOnlyBypassesModel(t *testing.T) {
	t.Setenv("LLM_API_KEY", "sk-test")
	body := strings.NewReader(`{"question":"备份怎么做","local_only":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/ask", body)
	rec := httptest.NewRecorder()
	askHandler(rec, req)

	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["llm_used"] != false {
		t.Error("local_only 时不应调用模型")
	}
	if out["llm_reason"] != "local_only_requested" {
		t.Errorf("原因应为 local_only_requested, 实际 %v", out["llm_reason"])
	}
}

func TestAskHandler_LLMFailureStillAnswers(t *testing.T) {
	// 指向一个必然失败的地址，验证不抛 5xx 而是降级
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	t.Setenv("LLM_API_KEY", "sk-test")
	t.Setenv("LLM_BASE_URL", srv.URL)

	body := strings.NewReader(`{"question":"CrashLoop 排查"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/ask", body)
	rec := httptest.NewRecorder()
	askHandler(rec, req)

	if rec.Code != 200 {
		t.Fatalf("模型失败应降级而非 5xx, status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["llm_used"] != false {
		t.Error("失败时 llm_used 应为 false")
	}
	if out["degraded"] != true {
		t.Error("应标记 degraded=true")
	}
}

func TestLLMStatusHandler_MasksKey(t *testing.T) {
	t.Setenv("LLM_API_KEY", "sk-secret-value-1234567890")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/aiops/llm/status", nil)
	rec := httptest.NewRecorder()
	llmStatusHandler(rec, req)

	if strings.Contains(rec.Body.String(), "sk-secret-value-1234567890") {
		t.Errorf("状态接口泄漏密钥: %s", rec.Body.String())
	}
	if rec.Code != 200 {
		t.Errorf("status = %d", rec.Code)
	}
}

func TestLLMChatHandler_503WhenDisabled(t *testing.T) {
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("AI_LLM_ENABLED", "false")
	body := strings.NewReader(`{"message":"ping"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/llm/chat", body)
	rec := httptest.NewRecorder()
	llmChatHandler(rec, req)

	if rec.Code != 503 {
		t.Errorf("未启用时应返回 503, 实际 %d", rec.Code)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != "llm_disabled" {
		t.Errorf("error = %v", out["error"])
	}
}

func TestLLMChatHandler_RequiresMessage(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/llm/chat", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	llmChatHandler(rec, req)
	if rec.Code != 400 {
		t.Errorf("空消息应返回 400, 实际 %d", rec.Code)
	}
}

func TestToolsHandler_AdvertisesAskLLM(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/aiops/tools", nil)
	rec := httptest.NewRecorder()
	toolsHandler(rec, req)
	if !strings.Contains(rec.Body.String(), "ask_llm") {
		t.Errorf("工具列表应包含 ask_llm: %s", rec.Body.String())
	}
}

// ---------------------------------------------------------------- 辅助函数

func TestTruncate_ByRunes(t *testing.T) {
	// 按 rune 而非 byte 截断，否则中文会被切成乱码
	got := truncate("中文中文中文", 2)
	if !strings.HasPrefix(got, "中文") {
		t.Errorf("中文截断错误: %q", got)
	}
}

func TestTruncateRunes_AddsEllipsis(t *testing.T) {
	got := truncateRunes("abcdefgh", 3)
	if got != "abc…" {
		t.Errorf("got %q", got)
	}
}

func TestEnvIntAndFloat_FallBack(t *testing.T) {
	t.Setenv("X_INT", "")
	if envInt("X_INT", 7) != 7 {
		t.Error("空值应回退默认")
	}
	t.Setenv("X_FLOAT", "")
	if envFloat("X_FLOAT", 1.5) != 1.5 {
		t.Error("空值应回退默认")
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
