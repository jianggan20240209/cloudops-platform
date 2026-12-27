package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestWorker 构造一个只依赖 httptest 服务端的 worker，便于离线验证各任务类型。
func newTestWorker(t *testing.T, k8sURL, notifyURL, authURL string) *worker {
	t.Helper()
	w := &worker{
		queue:      make(chan *Task, 16),
		tasks:      map[string]*Task{},
		sched:      map[string]*Scheduler{},
		httpClient: &http.Client{Timeout: 5 * time.Second},
		stopCh:     make(chan struct{}),
		k8sMgrURL:  k8sURL,
		notifyURL:  notifyURL,
		authURL:    authURL,
	}
	t.Cleanup(func() { close(w.stopCh) })
	return w
}

func TestKnownKinds_ContainsNewKinds(t *testing.T) {
	got := map[string]bool{}
	for _, k := range knownKinds() {
		got[k] = true
	}
	for _, want := range []string{
		"http_call", "k8s_abnormal_scan", "notify", "noop",
		"assert_http", "k8s_workload_scale", "k8s_workload_restart",
		"k8s_cleanup_completed", "k8s_wait_healthy", "http_health_probe_all",
	} {
		if !got[want] {
			t.Errorf("knownKinds() 缺少 %q", want)
		}
	}
	if len(knownKinds()) != 10 {
		t.Errorf("knownKinds() 数量 = %d, 期望 10", len(knownKinds()))
	}
}

func TestRunTask_UnknownKindListsAllowed(t *testing.T) {
	w := newTestWorker(t, "http://unused", "http://unused", "http://unused")
	_, err := w.runTask(context.Background(), &Task{Kind: "does_not_exist"})
	if err == nil {
		t.Fatal("未知 kind 应返回错误")
	}
	if !strings.Contains(err.Error(), "assert_http") {
		t.Errorf("错误信息应列出允许的 kind，实际: %v", err)
	}
}

func TestAssertHTTP_StatusAndSubstring(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(200)
		_, _ = rw.Write([]byte(`{"status":"ok","items":["a","b"]}`))
	}))
	defer srv.Close()

	w := newTestWorker(t, "", "", "")
	out, err := w.runTask(context.Background(), &Task{Kind: "assert_http", Params: map[string]string{
		"url":            srv.URL,
		"expectContains": "ok," + "items",
	}})
	if err != nil {
		t.Fatalf("断言应通过，实际错误: %v", err)
	}
	if !strings.Contains(out, "status=200") {
		t.Errorf("结果应包含状态码，实际: %s", out)
	}
}

func TestAssertHTTP_MissingSubstringFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(`{"status":"degraded"}`))
	}))
	defer srv.Close()

	w := newTestWorker(t, "", "", "")
	_, err := w.runTask(context.Background(), &Task{Kind: "assert_http", Params: map[string]string{
		"url":            srv.URL,
		"expectContains": "healthy",
	}})
	if err == nil {
		t.Fatal("期望子串缺失时应失败")
	}
	if !strings.Contains(err.Error(), "missing expected substring") {
		t.Errorf("错误信息不符: %v", err)
	}
}

func TestAssertHTTP_ForbiddenSubstringFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()

	w := newTestWorker(t, "", "", "")
	_, err := w.runTask(context.Background(), &Task{Kind: "assert_http", Params: map[string]string{
		"url":               srv.URL,
		"expectNotContains": "boom",
	}})
	if err == nil || !strings.Contains(err.Error(), "forbidden substring") {
		t.Fatalf("禁用子串出现时应失败，实际: %v", err)
	}
}

func TestAssertHTTP_StatusMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(500)
	}))
	defer srv.Close()

	w := newTestWorker(t, "", "", "")
	_, err := w.runTask(context.Background(), &Task{Kind: "assert_http", Params: map[string]string{
		"url":          srv.URL,
		"expectStatus": "200,204",
	}})
	if err == nil || !strings.Contains(err.Error(), "status mismatch") {
		t.Fatalf("状态码不符应失败，实际: %v", err)
	}
}

func TestAssertHTTP_AcceptsMultipleStatuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(204)
	}))
	defer srv.Close()

	w := newTestWorker(t, "", "", "")
	if _, err := w.runTask(context.Background(), &Task{Kind: "assert_http", Params: map[string]string{
		"url":          srv.URL,
		"expectStatus": "200,204",
	}}); err != nil {
		t.Fatalf("204 在允许列表内不应失败: %v", err)
	}
}

func TestAssertHTTP_RequiresURL(t *testing.T) {
	w := newTestWorker(t, "", "", "")
	if _, err := w.runTask(context.Background(), &Task{Kind: "assert_http"}); err == nil {
		t.Fatal("缺少 url 应报错")
	}
}

func TestWorkloadScale_PostsCorrectPayload(t *testing.T) {
	var got map[string]any
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		rw.WriteHeader(200)
		_, _ = rw.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	w := newTestWorker(t, srv.URL, "", "")
	out, err := w.runTask(context.Background(), &Task{Kind: "k8s_workload_scale", Params: map[string]string{
		"namespace": "cloudops-dev", "kind": "deployment", "name": "cloudops-web", "replicas": "3",
	}})
	if err != nil {
		t.Fatalf("scale 应成功: %v", err)
	}
	if gotPath != "/api/v1/k8s/workloads/scale" {
		t.Errorf("请求路径错误: %s", gotPath)
	}
	if got["replicas"] != float64(3) {
		t.Errorf("replicas 未正确传递: %v", got["replicas"])
	}
	if got["name"] != "cloudops-web" {
		t.Errorf("name 未正确传递: %v", got["name"])
	}
	if !strings.Contains(out, "3 replicas") {
		t.Errorf("输出应含目标副本数: %s", out)
	}
}

func TestWorkloadScale_RejectsBadReplicas(t *testing.T) {
	w := newTestWorker(t, "http://unused", "", "")
	for _, bad := range []string{"", "-1", "abc"} {
		_, err := w.runTask(context.Background(), &Task{Kind: "k8s_workload_scale", Params: map[string]string{
			"namespace": "ns", "name": "n", "replicas": bad,
		}})
		if err == nil {
			t.Errorf("replicas=%q 应被拒绝", bad)
		}
	}
}

func TestWorkloadScale_RequiresNamespaceAndName(t *testing.T) {
	w := newTestWorker(t, "http://unused", "", "")
	if _, err := w.runTask(context.Background(), &Task{Kind: "k8s_workload_scale", Params: map[string]string{
		"replicas": "1",
	}}); err == nil {
		t.Fatal("缺少 namespace/name 应报错")
	}
}

func TestWorkloadRestart_PostsToRestart(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		rw.WriteHeader(200)
	}))
	defer srv.Close()

	w := newTestWorker(t, srv.URL, "", "")
	if _, err := w.runTask(context.Background(), &Task{Kind: "k8s_workload_restart", Params: map[string]string{
		"namespace": "ns", "name": "app",
	}}); err != nil {
		t.Fatalf("restart 应成功: %v", err)
	}
	if gotPath != "/api/v1/k8s/workloads/restart" {
		t.Errorf("路径错误: %s", gotPath)
	}
}

func TestCleanupCompleted_OnlyDeletesSucceededAndOld(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/k8s/pods":
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "old-done", "phase": "Succeeded", "ageHours": 3},
					{"name": "new-done", "phase": "Succeeded", "ageHours": 0},
					{"name": "running", "phase": "Running", "ageHours": 10},
				},
			})
		case "/api/v1/k8s/pods/delete":
			var p map[string]any
			_ = json.NewDecoder(r.Body).Decode(&p)
			deleted = append(deleted, p["name"].(string))
			rw.WriteHeader(200)
		default:
			rw.WriteHeader(404)
		}
	}))
	defer srv.Close()

	w := newTestWorker(t, srv.URL, "", "")
	out, err := w.runTask(context.Background(), &Task{Kind: "k8s_cleanup_completed", Params: map[string]string{
		"namespace": "cloudops-dev", "olderThanMinutes": "60",
	}})
	if err != nil {
		t.Fatalf("cleanup 应成功: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "old-done" {
		t.Errorf("只应删除 old-done，实际: %v", deleted)
	}
	if !strings.Contains(out, "deleted 1") {
		t.Errorf("输出应报告删除数: %s", out)
	}
}

func TestWaitHealthy_ReturnsWhenReady(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"items": []map[string]any{
				{"name": "app", "replicas": 2, "availableReplicas": 2, "ready": "2/2"},
			},
		})
	}))
	defer srv.Close()

	w := newTestWorker(t, srv.URL, "", "")
	out, err := w.runTask(context.Background(), &Task{Kind: "k8s_wait_healthy", Params: map[string]string{
		"namespace": "ns", "name": "app", "timeoutSeconds": "5", "intervalSeconds": "1",
	}})
	if err != nil {
		t.Fatalf("应判定为就绪: %v", err)
	}
	if !strings.Contains(out, "healthy") {
		t.Errorf("输出应含 healthy: %s", out)
	}
	if calls != 1 {
		t.Errorf("首次就绪应立即返回，实际调用 %d 次", calls)
	}
}

func TestWaitHealthy_TimesOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"items": []map[string]any{
				{"name": "app", "replicas": 2, "availableReplicas": 0, "ready": "0/2"},
			},
		})
	}))
	defer srv.Close()

	w := newTestWorker(t, srv.URL, "", "")
	_, err := w.runTask(context.Background(), &Task{Kind: "k8s_wait_healthy", Params: map[string]string{
		"namespace": "ns", "name": "app", "timeoutSeconds": "2", "intervalSeconds": "1",
	}})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("未就绪应超时失败，实际: %v", err)
	}
}

func TestWaitHealthy_DeploymentNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"items": []map[string]any{}})
	}))
	defer srv.Close()

	w := newTestWorker(t, srv.URL, "", "")
	_, err := w.runTask(context.Background(), &Task{Kind: "k8s_wait_healthy", Params: map[string]string{
		"namespace": "ns", "name": "ghost", "timeoutSeconds": "2", "intervalSeconds": "1",
	}})
	if err == nil {
		t.Fatal("不存在的 deployment 应超时失败")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("错误应提示 not found: %v", err)
	}
}

func TestHealthProbeAll_AllHealthy(t *testing.T) {
	ok := func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			rw.WriteHeader(404)
			return
		}
		_, _ = rw.Write([]byte(`{"status":"ok"}`))
	}
	a := httptest.NewServer(http.HandlerFunc(ok))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(ok))
	defer b.Close()
	c := httptest.NewServer(http.HandlerFunc(ok))
	defer c.Close()

	w := newTestWorker(t, b.URL, c.URL, a.URL)
	out, err := w.runTask(context.Background(), &Task{Kind: "http_health_probe_all"})
	if err != nil {
		t.Fatalf("全部健康时应成功: %v", err)
	}
	for _, name := range []string{"auth", "k8s-manager", "notify"} {
		if !strings.Contains(out, name) {
			t.Errorf("输出应含 %s: %s", name, out)
		}
	}
}

func TestHealthProbeAll_OneDown(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(`ok`))
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(500)
	}))
	defer bad.Close()

	w := newTestWorker(t, bad.URL, good.URL, good.URL)
	_, err := w.runTask(context.Background(), &Task{Kind: "http_health_probe_all"})
	if err == nil {
		t.Fatal("有服务不健康时应失败")
	}
	if !strings.Contains(err.Error(), "unhealthy") {
		t.Errorf("错误应提示 unhealthy: %v", err)
	}
}

func TestSplitCSV_TrimsAndDropsEmpty(t *testing.T) {
	got := splitCSV(" a, b ,,c ")
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("长度不符: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("索引 %d: got %q want %q", i, got[i], want[i])
		}
	}
	if len(splitCSV("")) != 0 {
		t.Error("空串应返回空切片")
	}
}

func TestKeysOfInt_Sorted(t *testing.T) {
	got := keysOfInt(map[int]bool{500: true, 200: true, 404: true})
	want := []int{200, 404, 500}
	if len(got) != len(want) {
		t.Fatalf("长度不符: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("索引 %d: got %d want %d", i, got[i], want[i])
		}
	}
}

func TestURLQuery_EscapesSpecialChars(t *testing.T) {
	if got := urlQuery("a b&c"); got == "a b&c" {
		t.Errorf("特殊字符应被转义，实际: %s", got)
	}
	if got := urlQuery("cloudops-dev"); got != "cloudops-dev" {
		t.Errorf("普通名称不应被改动，实际: %s", got)
	}
}
