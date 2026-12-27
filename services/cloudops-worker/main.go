// cloudops-worker —— CloudOps 平台异步任务与定时任务执行器
//
// 解决什么问题：
//   - cicd 触发的构建要异步轮询 Jenkins，放在 HTTP 请求里做会超时
//   - 巡检/备份/清理这类周期性任务没有统一调度器
//   - 任务执行历史没有地方看
//
// 设计：
//   - 一个内存任务队列（可多 worker 并发），任务状态机 pending → running → succeeded/failed
//   - 内置任务类型（builtin）：http_call / k8s_abnormal_scan / notify
//   - 定时任务：cron 表达式（5 字段），支持注册/删除/立即触发
//   - 任务历史保留最近 1000 条
//
// 边界（明确不做，避免误导）：
//   - 不做持久化，进程重启后队列与历史清空。要持久化请换 Redis/Postgres 后端。
//   - 不做分布式锁。多副本会各跑一份定时任务；需要单实例语义时用 replicas=1
//     或改用 K8s CronJob。
//
// 零第三方依赖（cron 解析自己写，只支持标准 5 字段）。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const appName = "cloudops-worker"

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
	startedAt = time.Now()
)

type envelope map[string]any

// ------------------------------------------------------------------ 任务模型

type Task struct {
	ID         string            `json:"id"`
	Kind       string            `json:"kind"`   // http_call / k8s_abnormal_scan / notify
	Params     map[string]string `json:"params"`
	Status     string            `json:"status"` // pending / running / succeeded / failed / canceled
	Attempts   int               `json:"attempts"`
	MaxRetries int               `json:"maxRetries"`
	Result     string            `json:"result,omitempty"`
	Error      string            `json:"error,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	StartedAt  *time.Time        `json:"startedAt,omitempty"`
	FinishedAt *time.Time        `json:"finishedAt,omitempty"`
	DurationMs int64             `json:"durationMs"`
	Source     string            `json:"source"` // api / schedule:<id>
}

type Scheduler struct {
	ID       string            `json:"id"`
	Kind     string            `json:"kind"`
	Params   map[string]string `json:"params"`
	Spec     string            `json:"spec"` // 5 字段 cron
	Enabled  bool              `json:"enabled"`
	LastRun  *time.Time        `json:"lastRun,omitempty"`
	NextRun  *time.Time        `json:"nextRun,omitempty"`
	Failures int               `json:"failures"`
	LastErr  string            `json:"lastError,omitempty"`
}

type worker struct {
	queue    chan *Task
	tasks    map[string]*Task
	taskMu   sync.RWMutex
	order    []string // 保留插入顺序，用于裁剪历史

	sched   map[string]*Scheduler
	schedMu sync.Mutex

	httpClient *http.Client
	stopCh     chan struct{}

	// 内置任务之间的依赖地址
	k8sMgrURL string
	notifyURL string
	authURL   string
}

func main() {
	addr := env("HTTP_ADDR", ":8080")
	concurrency := 4
	if v := os.Getenv("WORKER_CONCURRENCY"); v != "" {
		if i, err := strconv.Atoi(v); err == nil && i > 0 && i <= 64 {
			concurrency = i
		}
	}

	w := &worker{
		queue:      make(chan *Task, 1024),
		tasks:      map[string]*Task{},
		sched:      map[string]*Scheduler{},
		httpClient: &http.Client{Timeout: 30 * time.Second},
		stopCh:     make(chan struct{}),
		k8sMgrURL:  strings.TrimRight(env("K8S_MANAGER_URL", "http://cloudops-k8s-manager.cloudops-dev.svc.cluster.local:8080"), "/"),
		notifyURL:  strings.TrimRight(env("NOTIFY_URL", "http://cloudops-notify.cloudops-dev.svc.cluster.local:8080"), "/"),
		authURL:    strings.TrimRight(env("AUTH_URL", "http://cloudops-auth.cloudops-dev.svc.cluster.local:8080"), "/"),
	}

	for i := 0; i < concurrency; i++ {
		go w.runWorker(i)
	}
	go w.scheduleLoop()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/api/healthz", healthzHandler)
	mux.HandleFunc("/api/readyz", readyzHandler)
	mux.HandleFunc("/api/v1/version", versionHandler)
	mux.HandleFunc("/metrics", w.metricsHandler)

	mux.HandleFunc("/api/v1/worker/tasks", w.tasksHandler)          // POST 提交 / GET 列表
	mux.HandleFunc("/api/v1/worker/tasks/", w.taskDetailHandler)    // GET 详情
	mux.HandleFunc("/api/v1/worker/stats", w.statsHandler)
	mux.HandleFunc("/api/v1/worker/schedules", w.schedulesHandler)  // POST 注册 / GET 列表
	mux.HandleFunc("/api/v1/worker/schedules/", w.scheduleDetailHandler)
	mux.HandleFunc("/api/v1/worker/kinds", w.kindsHandler)
	mux.HandleFunc("/api/v1/worker/cron/validate", w.cronValidateHandler)
	mux.HandleFunc("/", notFoundHandler)

	logJSON("info", "service_starting", map[string]any{
		"addr": addr, "version": version, "concurrency": concurrency,
		"k8s_manager": w.k8sMgrURL, "notify": w.notifyURL,
	})
	if err := http.ListenAndServe(addr, requestLogger(mux)); err != nil {
		logJSON("error", "service_stopped", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

// ------------------------------------------------------------------ 执行循环

func (w *worker) runWorker(id int) {
	logJSON("info", "worker_started", map[string]any{"worker": id})
	for {
		select {
		case <-w.stopCh:
			return
		case t := <-w.queue:
			w.execute(t)
		}
	}
}

func (w *worker) execute(t *Task) {
	now := time.Now()
	t.Status = "running"
	t.StartedAt = &now
	t.Attempts++
	w.updateTask(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var err error
	var result string
	for attempt := 1; attempt <= t.MaxRetries; attempt++ {
		result, err = w.runTask(ctx, t)
		if err == nil {
			break
		}
		if attempt < t.MaxRetries {
			logJSON("warn", "task_retry", map[string]any{
				"task": t.ID, "kind": t.Kind, "attempt": attempt, "error": err.Error(),
			})
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
	}

	fin := time.Now()
	t.FinishedAt = &fin
	t.DurationMs = fin.Sub(now).Milliseconds()
	if err != nil {
		t.Status = "failed"
		t.Error = err.Error()
		logJSON("error", "task_failed", map[string]any{
			"task": t.ID, "kind": t.Kind, "duration_ms": t.DurationMs, "error": err.Error(),
		})
	} else {
		t.Status = "succeeded"
		t.Result = truncate(result, 4000)
		t.Error = ""
		logJSON("info", "task_succeeded", map[string]any{
			"task": t.ID, "kind": t.Kind, "duration_ms": t.DurationMs,
		})
	}
	w.updateTask(t)
}

func (w *worker) runTask(ctx context.Context, t *Task) (string, error) {
	switch t.Kind {
	case "http_call":
		return w.doHTTPCall(ctx, t.Params)
	case "k8s_abnormal_scan":
		return w.doAbnormalScan(ctx)
	case "notify":
		return w.doNotify(ctx, t.Params)
	case "noop":
		return "ok", nil
	case "assert_http":
		return w.doAssertHTTP(ctx, t.Params)
	case "k8s_workload_scale":
		return w.doWorkloadScale(ctx, t.Params)
	case "k8s_workload_restart":
		return w.doWorkloadRestart(ctx, t.Params)
	case "k8s_cleanup_completed":
		return w.doCleanupCompleted(ctx, t.Params)
	case "k8s_wait_healthy":
		return w.doWaitHealthy(ctx, t.Params)
	case "http_health_probe_all":
		return w.doHealthProbeAll(ctx)
	default:
		return "", fmt.Errorf("unknown task kind %q (allowed: %s)", t.Kind, strings.Join(knownKinds(), ", "))
	}
}

// doAssertHTTP 对目标做「期望值断言」，适合当巡检/冒烟用例：
// 不只看 HTTP 200，还能校验响应体必须含/不含某些字符串，或 JSON 字段取值。
// params:
//
//	url            必填
//	method         默认 GET
//	body           可选请求体
//	expectStatus   期望状态码，默认 200（可用逗号分隔多个，如 "200,204"）
//	expectContains 响应体必须包含的子串（逗号分隔，全部命中才算通过）
//	expectNotContains 响应体不得包含的子串
//	timeoutSeconds 默认 15
func (w *worker) doAssertHTTP(ctx context.Context, p map[string]string) (string, error) {
	rawURL := strings.TrimSpace(p["url"])
	if rawURL == "" {
		return "", fmt.Errorf("assert_http requires params.url")
	}
	method := strings.ToUpper(defaultIfEmpty(p["method"], http.MethodGet))
	var body io.Reader
	if b := p["body"]; b != "" {
		body = strings.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	allowed := map[int]bool{http.StatusOK: true}
	if spec := strings.TrimSpace(p["expectStatus"]); spec != "" {
		allowed = map[int]bool{}
		for _, part := range strings.Split(spec, ",") {
			if n, convErr := strconv.Atoi(strings.TrimSpace(part)); convErr == nil {
				allowed[n] = true
			}
		}
	}
	if !allowed[resp.StatusCode] {
		return "", fmt.Errorf("status mismatch: got %d, want %v", resp.StatusCode, keysOfInt(allowed))
	}

	text := string(raw)
	if spec := p["expectContains"]; spec != "" {
		for _, want := range splitCSV(spec) {
			if !strings.Contains(text, want) {
				return "", fmt.Errorf("body missing expected substring %q (status %d, %d bytes)", want, resp.StatusCode, len(raw))
			}
		}
	}
	if spec := p["expectNotContains"]; spec != "" {
		for _, bad := range splitCSV(spec) {
			if strings.Contains(text, bad) {
				return "", fmt.Errorf("body contains forbidden substring %q", bad)
			}
		}
	}
	return fmt.Sprintf("assert_http ok: status=%d bytes=%d", resp.StatusCode, len(raw)), nil
}

// doWorkloadScale 通过 cloudops-k8s-manager 调整副本数。
// 注意：这是「变更类」动作，Worker 侧只负责按已审批的参数执行，
// 风险由调用方（人工/审批流）承担。
// params: namespace, kind(deployment|statefulset), name, replicas
func (w *worker) doWorkloadScale(ctx context.Context, p map[string]string) (string, error) {
	ns := strings.TrimSpace(p["namespace"])
	name := strings.TrimSpace(p["name"])
	kind := defaultIfEmpty(strings.ToLower(p["kind"]), "deployment")
	if ns == "" || name == "" {
		return "", fmt.Errorf("k8s_workload_scale requires params.namespace and params.name")
	}
	replicas, err := strconv.Atoi(strings.TrimSpace(p["replicas"]))
	if err != nil || replicas < 0 {
		return "", fmt.Errorf("k8s_workload_scale requires params.replicas as non-negative integer")
	}
	payload, _ := json.Marshal(map[string]any{
		"namespace": ns, "kind": kind, "name": name, "replicas": replicas,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.k8sMgrURL+"/api/v1/k8s/workloads/scale", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("k8s-manager unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("scale http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return fmt.Sprintf("scale %s/%s/%s -> %d replicas (http %d)", kind, ns, name, replicas, resp.StatusCode), nil
}

// doWorkloadRestart 触发滚动重启（等价 kubectl rollout restart）。
// params: namespace, kind, name
func (w *worker) doWorkloadRestart(ctx context.Context, p map[string]string) (string, error) {
	ns := strings.TrimSpace(p["namespace"])
	name := strings.TrimSpace(p["name"])
	kind := defaultIfEmpty(strings.ToLower(p["kind"]), "deployment")
	if ns == "" || name == "" {
		return "", fmt.Errorf("k8s_workload_restart requires params.namespace and params.name")
	}
	payload, _ := json.Marshal(map[string]any{"namespace": ns, "kind": kind, "name": name})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.k8sMgrURL+"/api/v1/k8s/workloads/restart", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("k8s-manager unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("restart http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return fmt.Sprintf("rollout restart %s/%s/%s (http %d)", kind, ns, name, resp.StatusCode), nil
}

// doCleanupCompleted 删除命名空间里处于 Succeeded 的已完成 Pod，
// 用于清理 CronJob/Job 残留，避免 Pod 数持续堆积。
// params: namespace（默认 cloudops-dev）, olderThanMinutes（默认 60）
func (w *worker) doCleanupCompleted(ctx context.Context, p map[string]string) (string, error) {
	ns := defaultIfEmpty(strings.TrimSpace(p["namespace"]), "cloudops-dev")
	olderThan := 60
	if v := strings.TrimSpace(p["olderThanMinutes"]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			olderThan = n
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.k8sMgrURL+"/api/v1/k8s/pods?namespace="+urlQuery(ns), nil)
	if err != nil {
		return "", err
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("k8s-manager unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("list pods http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}

	var parsed struct {
		Items []struct {
			Name     string `json:"name"`
			Phase    string `json:"phase"`
			AgeHours int    `json:"ageHours"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("parse pods: %w", err)
	}
	cutoffHours := olderThan / 60
	deleted := 0
	for _, it := range parsed.Items {
		if it.Phase != "Succeeded" || it.AgeHours < cutoffHours {
			continue
		}
		delPayload, _ := json.Marshal(map[string]any{"namespace": ns, "name": it.Name})
		delReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, w.k8sMgrURL+"/api/v1/k8s/pods/delete", bytes.NewReader(delPayload))
		if reqErr != nil {
			continue
		}
		delReq.Header.Set("Content-Type", "application/json")
		delResp, delErr := w.httpClient.Do(delReq)
		if delErr != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(delResp.Body, 4096))
		_ = delResp.Body.Close()
		if delResp.StatusCode < 400 {
			deleted++
		}
	}
	return fmt.Sprintf("cleanup %s: deleted %d completed pods older than %dmin", ns, deleted, olderThan), nil
}

// doWaitHealthy 轮询等待某个工作负载全部副本就绪，用于发布后验证。
// params: namespace, kind, name, timeoutSeconds(默认120), intervalSeconds(默认5)
func (w *worker) doWaitHealthy(ctx context.Context, p map[string]string) (string, error) {
	ns := strings.TrimSpace(p["namespace"])
	name := strings.TrimSpace(p["name"])
	if ns == "" || name == "" {
		return "", fmt.Errorf("k8s_wait_healthy requires params.namespace and params.name")
	}
	timeout := 120
	if v := strings.TrimSpace(p["timeoutSeconds"]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			timeout = n
		}
	}
	interval := 5
	if v := strings.TrimSpace(p["intervalSeconds"]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			interval = n
		}
	}
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	lastDesc := "no data"
	for {
		desc, ready, err := w.checkDeploymentReady(ctx, ns, name)
		if err == nil {
			lastDesc = desc
			if ready {
				return fmt.Sprintf("healthy: %s", desc), nil
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timeout after %ds waiting for %s/%s: %s", timeout, ns, name, lastDesc)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}
}

// checkDeploymentReady 返回 (描述, 是否全就绪, 错误)
func (w *worker) checkDeploymentReady(ctx context.Context, ns, name string) (string, bool, error) {
	u := w.k8sMgrURL + "/api/v1/k8s/deployments?namespace=" + urlQuery(ns)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", false, err
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return "", false, fmt.Errorf("http %d", resp.StatusCode)
	}
	var parsed struct {
		Items []struct {
			Name      string `json:"name"`
			Ready     string `json:"ready"`
			Available int    `json:"availableReplicas"`
			Replicas  int    `json:"replicas"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", false, err
	}
	for _, it := range parsed.Items {
		if it.Name != name {
			continue
		}
		desc := fmt.Sprintf("replicas=%d available=%d ready=%s", it.Replicas, it.Available, it.Ready)
		return desc, it.Replicas > 0 && it.Available == it.Replicas, nil
	}
	return "deployment not found", false, nil
}

// doHealthProbeAll 巡检 CloudOps 平台所有后端服务的 /healthz，
// 汇总成一个字符串；任一不可用即返回错误，便于当成定时巡检任务。
func (w *worker) doHealthProbeAll(ctx context.Context) (string, error) {
	targets := map[string]string{
		"auth":        w.authURL,
		"k8s-manager": w.k8sMgrURL,
		"notify":      w.notifyURL,
	}
	type res struct {
		name   string
		status int
		err    error
	}
	ch := make(chan res, len(targets))
	for name, base := range targets {
		go func(name, base string) {
			if strings.TrimSpace(base) == "" {
				ch <- res{name: name, err: fmt.Errorf("url not configured")}
				return
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/healthz", nil)
			if err != nil {
				ch <- res{name: name, err: err}
				return
			}
			resp, err := w.httpClient.Do(req)
			if err != nil {
				ch <- res{name: name, err: err}
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			ch <- res{name: name, status: resp.StatusCode}
		}(name, base)
	}
	parts := make([]string, 0, len(targets))
	failed := 0
	for i := 0; i < len(targets); i++ {
		r := <-ch
		if r.err != nil {
			parts = append(parts, fmt.Sprintf("%s=ERR(%s)", r.name, r.err))
			failed++
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", r.name, r.status))
		if r.status != http.StatusOK {
			failed++
		}
	}
	sort.Strings(parts)
	if failed > 0 {
		return "", fmt.Errorf("%d/%d unhealthy: %s", failed, len(targets), strings.Join(parts, " "))
	}
	return "all healthy: " + strings.Join(parts, " "), nil
}

// splitCSV 拆分逗号列表并去掉空项与首尾空格。
func splitCSV(s string) []string {
	out := make([]string, 0, 4)
	for _, part := range strings.Split(s, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func keysOfInt(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}


func (w *worker) doHTTPCall(ctx context.Context, p map[string]string) (string, error) {
	method := strings.ToUpper(p["method"])
	if method == "" {
		method = http.MethodGet
	}
	url := p["url"]
	if url == "" {
		return "", fmt.Errorf("http_call requires params.url")
	}
	var body io.Reader
	if b := p["body"]; b != "" {
		body = strings.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return fmt.Sprintf("http %d, %d bytes", resp.StatusCode, len(raw)), nil
}

func (w *worker) doAbnormalScan(ctx context.Context) (string, error) {
	url := w.k8sMgrURL + "/api/v1/k8s/abnormal"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("k8s-manager unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("k8s-manager http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var parsed struct {
		Status         string         `json:"status"`
		AbnormalPods   int            `json:"abnormal_pods"`
		AbnormalNodes  int            `json:"abnormal_nodes"`
		ReasonBreakdown map[string]int `json:"reason_breakdown"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("parse k8s-manager response: %w", err)
	}
	summary := fmt.Sprintf("status=%s abnormal_pods=%d abnormal_nodes=%d reasons=%v",
		parsed.Status, parsed.AbnormalPods, parsed.AbnormalNodes, parsed.ReasonBreakdown)
	return summary, nil
}

func (w *worker) doNotify(ctx context.Context, p map[string]string) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"channel":  p["channel"],
		"title":    defaultIfEmpty(p["title"], "CloudOps worker 通知"),
		"text":     defaultIfEmpty(p["text"], "定时任务触发"),
		"level":    defaultIfEmpty(p["level"], "info"),
		"dedupKey": p["dedupKey"],
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.notifyURL+"/api/v1/notify/send", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("notify unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("notify http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return fmt.Sprintf("notify http %d", resp.StatusCode), nil
}

// ------------------------------------------------------------------ 定时调度

func (w *worker) scheduleLoop() {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-w.stopCh:
			return
		case now := <-tick.C:
			w.schedMu.Lock()
			due := make([]*Scheduler, 0)
			for _, s := range w.sched {
				if !s.Enabled {
					continue
				}
				if s.NextRun != nil && now.After(*s.NextRun) {
					due = append(due, s)
				}
			}
			for _, s := range due {
				next := nextAfter(s.Spec, now)
				s.NextRun = &next
			}
			w.schedMu.Unlock()

			for _, s := range due {
				t := &Task{
					ID:         newID(),
					Kind:       s.Kind,
					Params:     s.Params,
					Status:     "pending",
					MaxRetries: 2,
					CreatedAt:  time.Now().UTC(),
					Source:     "schedule:" + s.ID,
				}
				w.addTask(t)
				select {
				case w.queue <- t:
				default:
					t.Status = "failed"
					t.Error = "queue full"
					w.updateTask(t)
					logJSON("error", "task_dropped", map[string]any{"task": t.ID, "reason": "queue full"})
				}
			}
		}
	}
}

// nextAfter 计算 cron 表达式的下一次触发时间。
// 只支持标准 5 字段（分 时 日 月 周），支持 * , - / 与数字。
func nextAfter(spec string, from time.Time) time.Time {
	c, err := parseCron(spec)
	if err != nil {
		return from.Add(24 * time.Hour)
	}
	// 逐分钟向前找，最多找 366 天，避免死循环
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := from.Add(366 * 24 * time.Hour)
	for t.Before(limit) {
		if c.match(t) {
			return t
		}
		t = t.Add(time.Minute)
	}
	return limit
}

type cronSpec struct {
	minute, hour, dom, month, dow map[int]bool
}

func (c *cronSpec) match(t time.Time) bool {
	return c.minute[t.Minute()] &&
		c.hour[t.Hour()] &&
		c.dom[t.Day()] &&
		c.month[int(t.Month())] &&
		c.dow[int(t.Weekday())]
}

func parseCron(spec string) (*cronSpec, error) {
	fields := strings.Fields(spec)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron must have 5 fields (min hour dom month dow), got %d", len(fields))
	}
	minute, err := parseField(fields[0], 0, 59)
	if err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	hour, err := parseField(fields[1], 0, 23)
	if err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	dom, err := parseField(fields[2], 1, 31)
	if err != nil {
		return nil, fmt.Errorf("dom: %w", err)
	}
	month, err := parseField(fields[3], 1, 12)
	if err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	dow, err := parseField(fields[4], 0, 6)
	if err != nil {
		return nil, fmt.Errorf("dow: %w", err)
	}
	return &cronSpec{minute: minute, hour: hour, dom: dom, month: month, dow: dow}, nil
}

func parseField(f string, min, max int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, part := range strings.Split(f, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty segment")
		}
		step := 1
		if i := strings.Index(part, "/"); i > 0 {
			s, err := strconv.Atoi(part[i+1:])
			if err != nil || s <= 0 {
				return nil, fmt.Errorf("bad step %q", part)
			}
			step = s
			part = part[:i]
		}
		lo, hi := min, max
		if part != "*" {
			if i := strings.Index(part, "-"); i > 0 {
				a, err1 := strconv.Atoi(part[:i])
				b, err2 := strconv.Atoi(part[i+1:])
				if err1 != nil || err2 != nil {
					return nil, fmt.Errorf("bad range %q", part)
				}
				lo, hi = a, b
			} else {
				v, err := strconv.Atoi(part)
				if err != nil {
					return nil, fmt.Errorf("bad value %q", part)
				}
				lo, hi = v, v
			}
		}
		if lo < min || hi > max || lo > hi {
			return nil, fmt.Errorf("value out of range [%d,%d]: %q", min, max, part)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no values")
	}
	return out, nil
}

// ------------------------------------------------------------------ HTTP 接口

func (w *worker) tasksHandler(rw http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var req struct {
			Kind       string            `json:"kind"`
			Params     map[string]string `json:"params"`
			MaxRetries int               `json:"maxRetries"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(rw, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
			return
		}
		if req.Kind == "" {
			writeJSON(rw, http.StatusBadRequest, envelope{"error": "kind_required", "allowed": knownKinds()})
			return
		}
		if req.MaxRetries <= 0 || req.MaxRetries > 5 {
			req.MaxRetries = 2
		}
		t := &Task{
			ID:         newID(),
			Kind:       req.Kind,
			Params:     req.Params,
			Status:     "pending",
			MaxRetries: req.MaxRetries,
			CreatedAt:  time.Now().UTC(),
			Source:     "api",
		}
		w.addTask(t)
		select {
		case w.queue <- t:
			writeJSON(rw, http.StatusAccepted, envelope{"task": t, "queued": true})
		default:
			t.Status = "failed"
			t.Error = "queue full"
			w.updateTask(t)
			writeJSON(rw, http.StatusServiceUnavailable, envelope{"error": "queue_full", "task": t})
		}

	case http.MethodGet:
		status := r.URL.Query().Get("status")
		kind := r.URL.Query().Get("kind")
		limit := 100
		if v := r.URL.Query().Get("limit"); v != "" {
			if i, err := strconv.Atoi(v); err == nil && i > 0 && i <= 1000 {
				limit = i
			}
		}

		w.taskMu.RLock()
		out := make([]*Task, 0, limit)
		for i := len(w.order) - 1; i >= 0 && len(out) < limit; i-- {
			t := w.tasks[w.order[i]]
			if t == nil {
				continue
			}
			if status != "" && t.Status != status {
				continue
			}
			if kind != "" && t.Kind != kind {
				continue
			}
			cp := *t
			out = append(out, &cp)
		}
		total := len(w.tasks)
		w.taskMu.RUnlock()

		writeJSON(rw, http.StatusOK, envelope{
			"total": total, "returned": len(out), "queue_depth": len(w.queue), "tasks": out,
		})

	default:
		methodNotAllowed(rw, "GET, POST")
	}
}

func (w *worker) taskDetailHandler(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(rw, "GET")
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/worker/tasks/"), "/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(rw, http.StatusBadRequest, envelope{"error": "invalid_task_id"})
		return
	}
	w.taskMu.RLock()
	t, ok := w.tasks[id]
	var cp Task
	if ok {
		cp = *t
	}
	w.taskMu.RUnlock()
	if !ok {
		writeJSON(rw, http.StatusNotFound, envelope{"error": "task_not_found", "id": id})
		return
	}
	writeJSON(rw, http.StatusOK, envelope{"task": cp})
}

func (w *worker) statsHandler(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(rw, "GET")
		return
	}
	w.taskMu.RLock()
	byStatus := map[string]int{}
	byKind := map[string]int{}
	var totalMs int64
	var finished int
	for _, t := range w.tasks {
		byStatus[t.Status]++
		byKind[t.Kind]++
		if t.FinishedAt != nil {
			totalMs += t.DurationMs
			finished++
		}
	}
	w.taskMu.RUnlock()

	avg := int64(0)
	if finished > 0 {
		avg = totalMs / int64(finished)
	}

	w.schedMu.Lock()
	schedTotal, schedEnabled := len(w.sched), 0
	for _, s := range w.sched {
		if s.Enabled {
			schedEnabled++
		}
	}
	w.schedMu.Unlock()

	writeJSON(rw, http.StatusOK, envelope{
		"tasks": map[string]any{
			"byStatus": byStatus, "byKind": byKind,
			"queueDepth": len(w.queue), "avgDurationMs": avg,
		},
		"schedules": map[string]any{"total": schedTotal, "enabled": schedEnabled},
	})
}

func (w *worker) schedulesHandler(rw http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var req struct {
			ID      string            `json:"id"`
			Kind    string            `json:"kind"`
			Params  map[string]string `json:"params"`
			Spec    string            `json:"spec"`
			Enabled *bool             `json:"enabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(rw, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
			return
		}
		if req.Kind == "" || req.Spec == "" {
			writeJSON(rw, http.StatusBadRequest, envelope{"error": "kind_and_spec_required"})
			return
		}
		if _, err := parseCron(req.Spec); err != nil {
			writeJSON(rw, http.StatusBadRequest, envelope{"error": "invalid_cron", "message": err.Error()})
			return
		}
		id := strings.TrimSpace(req.ID)
		if id == "" {
			id = newID()
		}
		next := nextAfter(req.Spec, time.Now())
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		s := &Scheduler{
			ID: id, Kind: req.Kind, Params: req.Params, Spec: req.Spec,
			Enabled: enabled, NextRun: &next,
		}
		w.schedMu.Lock()
		w.sched[id] = s
		w.schedMu.Unlock()
		logJSON("info", "schedule_registered", map[string]any{
			"id": id, "kind": req.Kind, "spec": req.Spec, "next_run": next,
		})
		writeJSON(rw, http.StatusCreated, envelope{"schedule": s})

	case http.MethodGet:
		w.schedMu.Lock()
		out := make([]*Scheduler, 0, len(w.sched))
		for _, s := range w.sched {
			cp := *s
			out = append(out, &cp)
		}
		w.schedMu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		writeJSON(rw, http.StatusOK, envelope{"total": len(out), "schedules": out})

	default:
		methodNotAllowed(rw, "GET, POST")
	}
}

func (w *worker) scheduleDetailHandler(rw http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/worker/schedules/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(rw, http.StatusBadRequest, envelope{"error": "invalid_schedule_id"})
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case r.Method == http.MethodGet && action == "":
		w.schedMu.Lock()
		s, ok := w.sched[id]
		var cp Scheduler
		if ok {
			cp = *s
		}
		w.schedMu.Unlock()
		if !ok {
			writeJSON(rw, http.StatusNotFound, envelope{"error": "schedule_not_found", "id": id})
			return
		}
		writeJSON(rw, http.StatusOK, envelope{"schedule": cp})

	case r.Method == http.MethodDelete && action == "":
		w.schedMu.Lock()
		_, ok := w.sched[id]
		delete(w.sched, id)
		w.schedMu.Unlock()
		if !ok {
			writeJSON(rw, http.StatusNotFound, envelope{"error": "schedule_not_found", "id": id})
			return
		}
		logJSON("warn", "schedule_deleted", map[string]any{"id": id})
		writeJSON(rw, http.StatusOK, envelope{"deleted": id})

	case r.Method == http.MethodPost && action == "trigger":
		w.schedMu.Lock()
		s, ok := w.sched[id]
		var cp Scheduler
		if ok {
			cp = *s
		}
		w.schedMu.Unlock()
		if !ok {
			writeJSON(rw, http.StatusNotFound, envelope{"error": "schedule_not_found", "id": id})
			return
		}
		t := &Task{
			ID: newID(), Kind: cp.Kind, Params: cp.Params, Status: "pending",
			MaxRetries: 2, CreatedAt: time.Now().UTC(), Source: "schedule:" + id,
		}
		w.addTask(t)
		select {
		case w.queue <- t:
			writeJSON(rw, http.StatusAccepted, envelope{"task": t, "triggered": id})
		default:
			writeJSON(rw, http.StatusServiceUnavailable, envelope{"error": "queue_full"})
		}

	case r.Method == http.MethodPost && (action == "enable" || action == "disable" || action == "toggle"):
		w.schedMu.Lock()
		s, ok := w.sched[id]
		if ok {
			if action == "enable" {
				s.Enabled = true
			} else if action == "disable" {
				s.Enabled = false
			} else {
				s.Enabled = !s.Enabled
			}
			nx := nextAfter(s.Spec, time.Now())
			s.NextRun = &nx
		}
		var cp Scheduler
		if ok {
			cp = *s
		}
		w.schedMu.Unlock()
		if !ok {
			writeJSON(rw, http.StatusNotFound, envelope{"error": "schedule_not_found", "id": id})
			return
		}
		writeJSON(rw, http.StatusOK, envelope{"schedule": cp})

	default:
		writeJSON(rw, http.StatusBadRequest, envelope{
			"error": "unsupported",
			"hint":  "GET /schedules/{id}, DELETE /schedules/{id}, POST /schedules/{id}/{trigger|enable|disable|toggle}",
		})
	}
}

func (w *worker) kindsHandler(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(rw, "GET")
		return
	}
	writeJSON(rw, http.StatusOK, envelope{
		"kinds": []envelope{
			{"kind": "http_call", "params": "url, method(默认GET), body", "desc": "调用任意 HTTP 接口（只看状态码）", "mutating": false},
			{"kind": "assert_http", "params": "url, method, body, expectStatus, expectContains, expectNotContains", "desc": "带断言的 HTTP 巡检：校验状态码与响应体内容", "mutating": false},
			{"kind": "k8s_abnormal_scan", "params": "(无)", "desc": "调用 cloudops-k8s-manager 扫描异常 Pod/节点", "mutating": false},
			{"kind": "http_health_probe_all", "params": "(无)", "desc": "并发探测 auth / k8s-manager / notify 的 /healthz", "mutating": false},
			{"kind": "k8s_wait_healthy", "params": "namespace, name, timeoutSeconds, intervalSeconds", "desc": "等待 Deployment 全部副本就绪（发布后验证）", "mutating": false},
			{"kind": "notify", "params": "channel, title, text, level, dedupKey", "desc": "通过 cloudops-notify 发消息", "mutating": false},
			{"kind": "noop", "params": "(无)", "desc": "空任务，用于验证队列与调度", "mutating": false},
			{"kind": "k8s_workload_scale", "params": "namespace, kind, name, replicas", "desc": "调整副本数（变更类，需已审批）", "mutating": true},
			{"kind": "k8s_workload_restart", "params": "namespace, kind, name", "desc": "滚动重启工作负载（变更类，需已审批）", "mutating": true},
			{"kind": "k8s_cleanup_completed", "params": "namespace, olderThanMinutes", "desc": "删除 Succeeded 状态的残留 Pod（变更类）", "mutating": true},
		},
		"policy":     "mutating=true 的任务必须由已审批的调用链触发；Worker 本身不做二次确认",
		"dependency": envelope{"k8s_manager_url": w.k8sMgrURL, "notify_url": w.notifyURL, "auth_url": w.authURL},
	})
}

func (w *worker) cronValidateHandler(rw http.ResponseWriter, r *http.Request) {
	spec := r.URL.Query().Get("spec")
	if spec == "" && r.Method == http.MethodPost {
		var req struct {
			Spec string `json:"spec"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		spec = req.Spec
	}
	if spec == "" {
		writeJSON(rw, http.StatusBadRequest, envelope{"error": "spec_required"})
		return
	}
	if _, err := parseCron(spec); err != nil {
		writeJSON(rw, http.StatusOK, envelope{"valid": false, "spec": spec, "error": err.Error()})
		return
	}
	now := time.Now()
	nexts := make([]string, 0, 5)
	t := now
	for i := 0; i < 5; i++ {
		t = nextAfter(spec, t)
		nexts = append(nexts, t.Format(time.RFC3339))
	}
	writeJSON(rw, http.StatusOK, envelope{"valid": true, "spec": spec, "next_run": nexts[0], "preview": nexts})
}

func (w *worker) metricsHandler(rw http.ResponseWriter, r *http.Request) {
	w.taskMu.RLock()
	byStatus := map[string]int{}
	for _, t := range w.tasks {
		byStatus[t.Status]++
	}
	w.taskMu.RUnlock()

	rw.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(rw, "# HELP cloudops_worker_info Build information.\n# TYPE cloudops_worker_info gauge\n")
	_, _ = fmt.Fprintf(rw, "cloudops_worker_info{version=%q} 1\n", version)
	_, _ = fmt.Fprintf(rw, "# HELP cloudops_worker_tasks_total Tasks by status.\n# TYPE cloudops_worker_tasks_total gauge\n")
	for _, st := range []string{"pending", "running", "succeeded", "failed", "canceled"} {
		_, _ = fmt.Fprintf(rw, "cloudops_worker_tasks_total{status=%q} %d\n", st, byStatus[st])
	}
	_, _ = fmt.Fprintf(rw, "# HELP cloudops_worker_queue_depth Pending items in queue.\n# TYPE cloudops_worker_queue_depth gauge\n")
	_, _ = fmt.Fprintf(rw, "cloudops_worker_queue_depth %d\n", len(w.queue))
	_, _ = fmt.Fprintf(rw, "# HELP cloudops_worker_uptime_seconds Uptime.\n# TYPE cloudops_worker_uptime_seconds gauge\n")
	_, _ = fmt.Fprintf(rw, "cloudops_worker_uptime_seconds %.0f\n", time.Since(startedAt).Seconds())
}

// ------------------------------------------------------------------ 任务簿记

const maxTasks = 1000

func (w *worker) addTask(t *Task) {
	w.taskMu.Lock()
	defer w.taskMu.Unlock()
	w.tasks[t.ID] = t
	w.order = append(w.order, t.ID)
	if len(w.order) > maxTasks {
		drop := len(w.order) - maxTasks
		for _, id := range w.order[:drop] {
			if old := w.tasks[id]; old != nil {
				// 只清理已结束的，正在跑的不动
				if old.Status == "pending" || old.Status == "running" {
					w.order = append(w.order[:0], w.order[drop:]...)
					return
				}
				delete(w.tasks, id)
			}
		}
		w.order = append(w.order[:0], w.order[drop:]...)
	}
}

func (w *worker) updateTask(t *Task) {
	w.taskMu.Lock()
	defer w.taskMu.Unlock()
	w.tasks[t.ID] = t
}

// ------------------------------------------------------------------ helpers

func knownKinds() []string {
	return []string{
		"http_call", "k8s_abnormal_scan", "notify", "noop",
		"assert_http", "k8s_workload_scale", "k8s_workload_restart",
		"k8s_cleanup_completed", "k8s_wait_healthy", "http_health_probe_all",
	}
}

func defaultIfEmpty(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}

// urlQuery 最小化 URL 编码，避免为非 ASCII/特殊字符命名空间引入额外依赖。
func urlQuery(s string) string {
	return url.QueryEscape(s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func notFoundHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, envelope{"error": "not_found", "path": r.URL.Path})
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, envelope{"error": "method_not_allowed", "allowed": allow})
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, envelope{"status": "ok", "service": appName, "time": time.Now().UTC().Format(time.RFC3339)})
}
func readyzHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, envelope{"status": "ready", "service": appName})
}
func versionHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, envelope{
		"service": appName, "version": version, "commit": commit,
		"build_time": buildTime, "uptime_sec": int64(time.Since(startedAt).Seconds()),
	})
}

func writeJSON(w http.ResponseWriter, status int, payload envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		logJSON("error", "write_response_failed", map[string]any{"error": err.Error()})
	}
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
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		switch r.URL.Path {
		case "/healthz", "/readyz", "/api/healthz", "/api/readyz", "/metrics":
			return
		}
		logJSON("info", "http_request", map[string]any{
			"method": r.Method, "path": r.URL.Path, "status": rec.status,
			"duration_ms": time.Since(start).Milliseconds(),
		})
	})
}

func newID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func logJSON(level, msg string, fields map[string]any) {
	payload := map[string]any{
		"level": level, "msg": msg, "app": appName,
		"time": time.Now().UTC().Format(time.RFC3339Nano),
	}
	for k, v := range fields {
		payload[k] = v
	}
	b, err := json.Marshal(payload)
	if err != nil {
		log.Printf(`{"level":"error","msg":"log_marshal_failed","app":%q}`, appName)
		return
	}
	fmt.Fprintln(os.Stdout, string(b))
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
