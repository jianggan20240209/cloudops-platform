package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------------------------------------------------------------- tokenize

func TestTokenize_EnglishSplitsAndLowercases(t *testing.T) {
	got := tokenize("Check OOM Crash")
	set := map[string]bool{}
	for _, t := range got {
		set[t] = true
	}
	for _, want := range []string{"check", "oom", "crash"} {
		if !set[want] {
			t.Errorf("缺少 token %q, 实际 %v", want, got)
		}
	}
}

func TestTokenize_ChineseUsesBigrams(t *testing.T) {
	got := tokenize("告警排查")
	// 二元组应为 告警/警排/排查
	want := []string{"告警", "警排", "排查"}
	if len(got) != len(want) {
		t.Fatalf("中文二元组数量 = %d, 期望 %d, 实际 %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("索引 %d: got %q want %q", i, got[i], want[i])
		}
	}
}

func TestTokenize_MixedChineseAndEnglish(t *testing.T) {
	got := tokenize("排查 OOM 问题")
	set := map[string]bool{}
	for _, t := range got {
		set[t] = true
	}
	if !set["oom"] {
		t.Errorf("英文 token 丢失: %v", got)
	}
	if !set["排查"] {
		t.Errorf("中文二元组丢失: %v", got)
	}
}

func TestTokenize_SingleCharKept(t *testing.T) {
	got := tokenize("云")
	if len(got) != 1 || got[0] != "云" {
		t.Errorf("单字应保留，实际 %v", got)
	}
}

func TestTokenize_Deduplicates(t *testing.T) {
	got := tokenize("告警 告警 OOM OOM")
	count := map[string]int{}
	for _, t := range got {
		count[t]++
	}
	for tok, n := range count {
		if n > 1 {
			t.Errorf("token %q 重复 %d 次，应去重", tok, n)
		}
	}
}

func TestTokenize_EmptyAndPunctuation(t *testing.T) {
	for _, in := range []string{"", "   ", "!!!", "///"} {
		if got := tokenize(in); len(got) != 0 {
			t.Errorf("输入 %q 应产生 0 个 token, 实际 %v", in, got)
		}
	}
}

func TestIsCJKString(t *testing.T) {
	cases := map[string]bool{
		"告警":    true,
		"oom":   false,
		"排查":    true, // splitByScript 后每段要么纯 CJK 要么纯 ASCII
		"a":     false,
		"":      false,
		"排查oom": true, // 整串含 CJK 即 true；实际调用前已按 script 分段
	}
	for in, want := range cases {
		if got := isCJKString(in); got != want {
			t.Errorf("isCJKString(%q) = %v, 期望 %v", in, got, want)
		}
	}
}

func TestSplitByScript_SeparatesMixedScripts(t *testing.T) {
	got := splitByScript("排查oom问题")
	want := []string{"排查", "oom", "问题"}
	if len(got) != len(want) {
		t.Fatalf("分段数 = %d, 期望 %d, 实际 %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("索引 %d: got %q want %q", i, got[i], want[i])
		}
	}
}

// ---------------------------------------------------------------- searchKB

func TestSearchKB_EnglishHit(t *testing.T) {
	// corpus 里 day69 有「Operator」，day62 有 SOP；用真实存在的英文词验证
	hits := searchKB("operator", 3)
	if len(hits) == 0 {
		t.Fatal("operator 应命中至少一篇")
	}
	if hits[0].ID != "day69" {
		t.Errorf("Top1 应为 day69(AI Operator 边界)，实际 %v", ids(hits))
	}
}

func TestSearchKB_ChineseQueryHits(t *testing.T) {
	// 旧实现在这里会完全失败（整句当一个 token）
	hits := searchKB("告警排查", 3)
	if len(hits) == 0 {
		t.Fatal("中文查询应能命中知识库")
	}
	// day62 是 Incident SOP，与「告警排查」最相关
	if hits[0].ID != "day62" {
		t.Errorf("Top1 应为 day62(Incident SOP)，实际 %v", ids(hits))
	}
}

func TestSearchKB_LongChineseSentencesRecalls(t *testing.T) {
	// 真实用户会问长句；只要核心词命中就应该能召回，
	// 而不是因为 bigram 噪声导致覆盖率不足被全部丢弃。
	cases := []struct {
		query string
		want  string
	}{
		{"告警之后应该怎么排查处理", "day62"},
		{"etcd 备份怎么恢复", "day113"},
		{"资源浪费 requests 太高怎么办", "finops"},
	}
	for _, c := range cases {
		hits := searchKB(c.query, 3)
		if len(hits) == 0 {
			t.Errorf("查询 %q 应至少召回一篇", c.query)
			continue
		}
		found := false
		for _, h := range hits {
			if h.ID == c.want {
				found = true
			}
		}
		if !found {
			t.Errorf("查询 %q 未召回预期 %s，实际 %v", c.query, c.want, ids(hits))
		}
	}
}

func TestSearchKB_TitleWeightedHigher(t *testing.T) {
	// "备份" 出现在 day113 的标题和正文里，应排在前列
	hits := searchKB("etcd 备份", 3)
	if len(hits) == 0 {
		t.Fatal("应命中")
	}
	if hits[0].ID != "day113" {
		t.Errorf("Top1 应为 day113(etcd 备份)，实际 %v", ids(hits))
	}
}

func TestSearchKB_NoHitReturnsNil(t *testing.T) {
	hits := searchKB("zzzzzz 不存在词", 3)
	if len(hits) != 0 {
		t.Errorf("无命中应返回空，实际 %v", ids(hits))
	}
}

func TestSearchKB_RespectsLimit(t *testing.T) {
	for _, limit := range []int{1, 2, 3} {
		hits := searchKB("告警 排查 备份 发布", limit)
		if len(hits) > limit {
			t.Errorf("limit=%d 但返回 %d 篇", limit, len(hits))
		}
	}
}

func TestSearchKB_ScoresDescending(t *testing.T) {
	hits := searchKB("告警 排查 OOM", 5)
	for i := 1; i < len(hits); i++ {
		if hits[i-1].Score < hits[i].Score {
			t.Errorf("结果未按分数降序: %v", scores(hits))
		}
	}
}

func TestSearchKB_DeterministicOrder(t *testing.T) {
	a := searchKB("告警 排查", 5)
	b := searchKB("告警 排查", 5)
	if len(a) != len(b) {
		t.Fatalf("两次调用长度不同: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			t.Errorf("索引 %d 顺序不稳定: %s vs %s", i, a[i].ID, b[i].ID)
		}
	}
}

func TestSearchKB_EmptyQuery(t *testing.T) {
	if hits := searchKB("", 3); len(hits) != 0 {
		t.Errorf("空查询应返回空，实际 %v", ids(hits))
	}
}

// ---------------------------------------------------------------- synthesizeAnswer

func TestSynthesizeAnswer_NoHits(t *testing.T) {
	got := synthesizeAnswer("任意问题", nil)
	if !strings.Contains(got, "暂无命中") {
		t.Errorf("无命中应提示补语料，实际: %s", got)
	}
}

func TestSynthesizeAnswer_ListsCitations(t *testing.T) {
	hits := []kbDoc{{ID: "d1", Title: "T1", Body: "B1"}, {ID: "d2", Title: "T2", Body: "B2"}}
	got := synthesizeAnswer("问题", hits)
	for _, want := range []string{"[T1]", "[T2]", "1.", "2.", "本地 RAG"} {
		if !strings.Contains(got, want) {
			t.Errorf("答案缺少 %q: %s", want, got)
		}
	}
}

// ---------------------------------------------------------------- handlers

func TestAskHandler_RequiresQuestion(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/ask", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	askHandler(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, 期望 400", w.Code)
	}
}

func TestAskHandler_ReturnsCitations(t *testing.T) {
	body := `{"question":"告警排查"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/ask", strings.NewReader(body))
	w := httptest.NewRecorder()
	askHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, 期望 200", w.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	cites, ok := out["citations"].([]any)
	if !ok || len(cites) == 0 {
		t.Errorf("应返回 non-empty citations, 实际 %v", out["citations"])
	}
	if out["mode"] != "local_rag_fts" {
		t.Errorf("mode = %v", out["mode"])
	}
}

func TestAskHandler_RejectsGet(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/aiops/ask", nil)
	w := httptest.NewRecorder()
	askHandler(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, 期望 405", w.Code)
	}
}

func TestToolsHandler_ListsPolicies(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/aiops/tools", nil)
	w := httptest.NewRecorder()
	toolsHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var out struct {
		Policy string    `json:"policy"`
		Tools  []toolDef `json:"tools"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	if !strings.Contains(out.Policy, "approval") {
		t.Errorf("policy 应说明审批要求: %s", out.Policy)
	}
	if len(out.Tools) < 4 {
		t.Errorf("工具数 = %d, 期望 >=4", len(out.Tools))
	}
	for _, tl := range out.Tools {
		if tl.Name == "" || tl.Description == "" {
			t.Errorf("工具定义不完整: %+v", tl)
		}
		if tl.Mutating {
			t.Errorf("默认工具集应全部只读，%q 却是 mutating", tl.Name)
		}
	}
}

func TestRemediationSuggest_OOMNeverExecutable(t *testing.T) {
	body := `{"symptom":"OOM killed","namespace":"cloudops-dev"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/remediation/suggest", strings.NewReader(body))
	w := httptest.NewRecorder()
	remediationSuggestHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var out struct {
		Policy      string           `json:"policy"`
		Suggestions []map[string]any `json:"suggestions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	if out.Policy != "suggest_only_never_execute" {
		t.Errorf("policy = %q", out.Policy)
	}
	if len(out.Suggestions) == 0 {
		t.Fatal("应给出建议")
	}
	for _, s := range out.Suggestions {
		if exec, _ := s["executable"].(bool); exec {
			t.Errorf("建议必须是不可执行的: %v", s)
		}
		if _, ok := s["risk"]; !ok {
			t.Errorf("建议必须标注风险: %v", s)
		}
	}
}

func TestRemediationSuggest_RollbackIsHighRisk(t *testing.T) {
	body := `{"symptom":"接口 500 需要 rollback"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/remediation/suggest", strings.NewReader(body))
	w := httptest.NewRecorder()
	remediationSuggestHandler(w, req)
	var out struct {
		Suggestions []map[string]any `json:"suggestions"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Suggestions) == 0 {
		t.Fatal("应给出建议")
	}
	if out.Suggestions[0]["risk"] != "high" {
		t.Errorf("rollback 应标为 high risk, 实际 %v", out.Suggestions[0]["risk"])
	}
}

func TestRetroDraft_ProducesMarkdown(t *testing.T) {
	body := `{"incident":"网关 502","impact":"前端不可用","timeline":"- T0 发现"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/aiops/retro/draft", strings.NewReader(body))
	w := httptest.NewRecorder()
	retroDraftHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var out struct {
		Draft string `json:"draft_markdown"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	for _, want := range []string{"网关 502", "前端不可用", "时间线", "根因候选", "改进项"} {
		if !strings.Contains(out.Draft, want) {
			t.Errorf("草稿缺少 %q:\n%s", want, out.Draft)
		}
	}
}

func TestBackupJobs_IncludesAllThreeTypes(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/aiops/backup/jobs", nil)
	w := httptest.NewRecorder()
	backupJobsHandler(w, req)
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	types := map[string]bool{}
	for _, it := range out.Items {
		if tp, ok := it["type"].(string); ok {
			types[tp] = true
		}
	}
	for _, want := range []string{"longhorn", "velero", "etcd"} {
		if !types[want] {
			t.Errorf("备份清单缺少 %q", want)
		}
	}
}

func TestDiagnoseHandler_OOMSuggestsApproval(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/aiops/diagnose?alertname=KubePodOOMKilled&namespace=cloudops-dev", nil)
	w := httptest.NewRecorder()
	diagnoseHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var out struct {
		RootCauses []string         `json:"root_cause_candidates"`
		Actions    []map[string]any `json:"suggested_actions"`
		Flow       []string         `json:"flow"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("JSON 解析失败: %v", err)
	}
	if len(out.RootCauses) == 0 {
		t.Error("应给出根因候选")
	}
	hasApproval := false
	for _, a := range out.Actions {
		if need, _ := a["need_approval"].(bool); need {
			hasApproval = true
		}
	}
	if !hasApproval {
		t.Error("OOM 场景应包含需审批的动作")
	}
	if len(out.Flow) == 0 || out.Flow[0] != "alert" {
		t.Errorf("flow 应从 alert 开始: %v", out.Flow)
	}
}

func TestNotFound_Returns404JSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/nope", nil)
	w := httptest.NewRecorder()
	notFound(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "not_found") {
		t.Errorf("body = %s", w.Body.String())
	}
}

func TestURLQuery_EncodesSpaces(t *testing.T) {
	if got := urlQuery("a b"); strings.Contains(got, " ") {
		t.Errorf("空格应被编码: %q", got)
	}
}

// ---------------------------------------------------------------- helpers

func ids(docs []kbDoc) []string {
	out := make([]string, len(docs))
	for i, d := range docs {
		out[i] = d.ID
	}
	return out
}

func scores(docs []kbDoc) []float64 {
	out := make([]float64, len(docs))
	for i, d := range docs {
		out[i] = d.Score
	}
	return out
}
