// cloudops-notify —— CloudOps 平台统一通知分发服务
//
// 解决什么问题：现在 cicd / aiops / observe 各自拼 webhook 消息，
// 格式不一、重试逻辑不一、也没有去重与限流。告警风暴时会刷爆群。
//
// 本服务提供一层：
//
//	POST /api/v1/notify/send    统一发消息（支持 webhook / 通用 JSON）
//	统一去重（相同 dedup_key 在静默窗口内只发一次）
//	统一限流（每通道每分钟最多 N 条）
//	统一重试（指数退避）
//	投递记录（内存环形缓冲，最近 500 条，可查询）
//
// 通道配置通过环境变量声明，例如：
//
//	NOTIFY_CHANNELS=dingtalk:https://oapi.dingtalk.com/robot/send?access_token=xxx,wecom:https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=yyy
//
// 零第三方依赖。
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
	"strings"
	"sync"
	"time"
)

const appName = "cloudops-notify"

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
	startedAt = time.Now()
)

type envelope map[string]any

// ------------------------------------------------------------------ 通道模型

type channel struct {
	Name string // 逻辑名，如 dingtalk-ops
	Kind string // dingtalk / wecom / slack / generic
	URL  string
	mu   sync.Mutex
	sent []time.Time // 用于每分钟限流
}

type notifier struct {
	mu       sync.RWMutex
	channels map[string]*channel
	client   *http.Client

	// 去重：dedupKey → 上次发送时间
	dedupMu  sync.Mutex
	dedup    map[string]time.Time
	dedupTTL time.Duration

	// 投递记录（环形）
	histMu  sync.Mutex
	history []delivery

	perMinute int
}

type delivery struct {
	ID       string    `json:"id"`
	Channel  string    `json:"channel"`
	Kind     string    `json:"kind"`
	Status   string    `json:"status"` // sent / failed / skipped_dedup / rate_limited
	Title    string    `json:"title"`
	Level    string    `json:"level"`
	DedupKey string    `json:"dedupKey,omitempty"`
	Attempts int       `json:"attempts"`
	HTTPCode int       `json:"httpCode,omitempty"`
	Error    string    `json:"error,omitempty"`
	At       time.Time `json:"at"`
}

func main() {
	addr := env("HTTP_ADDR", ":8080")

	n := &notifier{
		channels:  map[string]*channel{},
		client:    &http.Client{Timeout: 10 * time.Second},
		dedup:     map[string]time.Time{},
		dedupTTL:  15 * time.Minute,
		perMinute: 20,
	}
	if v := os.Getenv("NOTIFY_DEDUP_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			n.dedupTTL = d
		}
	}
	if v := os.Getenv("NOTIFY_RATE_PER_MINUTE"); v != "" {
		if i, err := parseInt(v); err == nil && i > 0 {
			n.perMinute = i
		}
	}
	n.loadChannels()

	go n.gcLoop()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/api/healthz", healthzHandler)
	mux.HandleFunc("/api/readyz", readyzHandler)
	mux.HandleFunc("/api/v1/version", versionHandler)
	mux.HandleFunc("/metrics", n.metricsHandler)
	mux.HandleFunc("/api/v1/notify/channels", n.channelsHandler)
	mux.HandleFunc("/api/v1/notify/send", n.sendHandler)
	mux.HandleFunc("/api/v1/notify/test", n.testHandler)
	mux.HandleFunc("/api/v1/notify/history", n.historyHandler)
	mux.HandleFunc("/api/v1/notify/alert", n.alertHandler) // Alertmanager webhook 入口
	mux.HandleFunc("/api/v1/notify/echo", n.echoHandler)   // 自检/联调用的接收端
	mux.HandleFunc("/", notFoundHandler)

	logJSON("info", "service_starting", map[string]any{
		"addr": addr, "version": version,
		"channels": len(n.channels), "rate_per_minute": n.perMinute,
	})
	if err := http.ListenAndServe(addr, requestLogger(mux)); err != nil {
		logJSON("error", "service_stopped", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

// loadChannels 解析 NOTIFY_CHANNELS / channels 文件。
//
// 支持两种格式，按行或 `;` 分隔（兼容历史数据，避免一次切换把现有通道读丢）：
//
//	新格式：name=url         例 generic=https://example.com/hook
//	旧格式：kind|name|url|enabled  例 generic|lab-webhook|https://example.com/hook|true
//
// 为什么做双格式：Secret `cloudops-notify-channels` 里存的是旧管道格式，
// 早先的解析器按 `=` 切，整行被当成 `name=`，结果生成了一个名字里带
// URL 和换行符的假通道（name 里出现 "generic|lab-webhook|http..."）。
// 这会让 /api/v1/notify/channels 输出不可读，也让 channel 精确匹配失效。
func (n *notifier) loadChannels() {
	raw := strings.TrimSpace(os.Getenv("NOTIFY_CHANNELS"))
	if raw == "" {
		logJSON("warn", "no_channels_configured", map[string]any{
			"hint": "设置 NOTIFY_CHANNELS，例如 dingtalk=https://oapi.dingtalk.com/robot/send?access_token=x",
		})
		return
	}
	// 行分隔 + 分号分隔都支持
	entries := []string{}
	for _, line := range strings.Split(raw, "\n") {
		for _, e := range strings.Split(line, ";") {
			if s := strings.TrimSpace(e); s != "" && !strings.HasPrefix(s, "#") {
				entries = append(entries, s)
			}
		}
	}
	for _, entry := range entries {
		name, urlStr := "", ""
		if strings.Count(entry, "|") >= 2 {
			// 旧格式：kind|name|url|enabled
			parts := strings.Split(entry, "|")
			if len(parts) >= 3 {
				if len(parts) >= 4 && !strings.EqualFold(strings.TrimSpace(parts[3]), "true") {
					logJSON("info", "channel_disabled", map[string]any{"entry": parts[1]})
					continue
				}
				name = strings.TrimSpace(parts[1])
				urlStr = strings.TrimSpace(parts[2])
			}
		} else if i := strings.Index(entry, "="); i > 0 {
			name = strings.TrimSpace(entry[:i])
			urlStr = strings.TrimSpace(entry[i+1:])
		} else {
			urlStr = entry
		}
		if urlStr == "" {
			continue
		}
		kind := inferKind(urlStr)
		if name == "" {
			name = kind
		}
		n.channels[name] = &channel{Name: name, Kind: kind, URL: urlStr}
	}
	logJSON("info", "channels_loaded", map[string]any{"count": len(n.channels), "names": n.channelNames()})
}

// inferKind 从 URL 推断通道类型，推断不出就当 generic。
func inferKind(raw string) string {
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "oapi.dingtalk.com"):
		return "dingtalk"
	case strings.Contains(lower, "qyapi.weixin.qq.com"):
		return "wecom"
	case strings.Contains(lower, "hooks.slack.com"):
		return "slack"
	case strings.Contains(lower, "open.feishu.cn"):
		return "feishu"
	default:
		return "generic"
	}
}

func (n *notifier) channelNames() []string {
	names := make([]string, 0, len(n.channels))
	for k := range n.channels {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// ------------------------------------------------------------------ 发送主流程

type sendRequest struct {
	Channel  string            `json:"channel"` // 空则发到所有通道
	Title    string            `json:"title"`
	Text     string            `json:"text"`
	Level    string            `json:"level"`    // info / warning / critical
	DedupKey string            `json:"dedupKey"` // 非空则做静默去重
	Extra    map[string]string `json:"extra"`
}

func (n *notifier) sendHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req sendRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.Title == "" && req.Text == "" {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "title_or_text_required"})
		return
	}
	if req.Level == "" {
		req.Level = "info"
	}

	targets := n.resolveTargets(req.Channel)
	if len(targets) == 0 {
		writeJSON(w, http.StatusNotFound, envelope{
			"error":     "channel_not_found",
			"channel":   req.Channel,
			"available": n.channelNames(),
		})
		return
	}

	results := n.deliverAll(r.Context(), targets, req, r.RemoteAddr)
	writeJSON(w, http.StatusOK, envelope{"results": results, "total": len(results)})
}

func (n *notifier) resolveTargets(name string) []*channel {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if name != "" {
		if c, ok := n.channels[name]; ok {
			return []*channel{c}
		}
		return nil
	}
	out := make([]*channel, 0, len(n.channels))
	for _, c := range n.channels {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// resolveTargetsExcludingSelf 返回所有通道，但剔除指向 notify 自身的通道。
//
// 判据：URL host 是本服务自己的 Service DNS 或 localhost。
// 目的：/api/v1/notify/alert（Alertmanager / Argo 的入口）默认广播时，
// 不能把消息再发回 notify 自己的 /send，否则形成自环。
func (n *notifier) resolveTargetsExcludingSelf() []*channel {
	selfHosts := []string{
		"cloudops-notify", "cloudops-notify.cloudops-dev", "cloudops-notify.cloudops-dev.svc",
		"cloudops-notify.cloudops-dev.svc.cluster.local", "127.0.0.1", "localhost",
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	out := make([]*channel, 0, len(n.channels))
	for _, c := range n.channels {
		if isSelfURL(c.URL, selfHosts) {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if len(out) == 0 {
		logJSON("warn", "all_channels_are_self", map[string]any{
			"hint": "所有通道都指向 notify 自身，alert 入口不转发以避免自环；请在 NOTIFY_CHANNELS 里配置真实外部通道",
		})
	}
	return out
}

func isSelfURL(raw string, selfHosts []string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	for _, s := range selfHosts {
		if strings.EqualFold(host, s) {
			return true
		}
	}
	return false
}

func (n *notifier) deliverAll(ctx context.Context, targets []*channel, req sendRequest, remote string) []delivery {
	out := make([]delivery, 0, len(targets))
	for _, c := range targets {
		d := n.deliverOne(ctx, c, req)
		d.ID = newID()
		d.At = time.Now().UTC()
		out = append(out, d)
		n.record(d)
		fields := map[string]any{
			"channel": c.Name, "kind": c.Kind, "status": d.Status,
			"level": req.Level, "attempts": d.Attempts, "remote": remote,
		}
		if d.Error != "" {
			fields["error"] = d.Error
		}
		switch d.Status {
		case "sent":
			logJSON("info", "notify_sent", fields)
		case "skipped_dedup", "rate_limited":
			logJSON("info", "notify_"+d.Status, fields)
		default:
			logJSON("error", "notify_failed", fields)
		}
	}
	return out
}

func (n *notifier) deliverOne(ctx context.Context, c *channel, req sendRequest) delivery {
	d := delivery{Channel: c.Name, Kind: c.Kind, Title: req.Title, Level: req.Level, DedupKey: req.DedupKey}

	// 1) 去重
	if req.DedupKey != "" && n.isDuplicate(req.DedupKey) {
		d.Status = "skipped_dedup"
		return d
	}

	// 2) 限流
	if !c.allow(n.perMinute) {
		d.Status = "rate_limited"
		return d
	}

	// 3) 组装 payload
	payload, err := buildPayload(c.Kind, req)
	if err != nil {
		d.Status = "failed"
		d.Error = err.Error()
		return d
	}

	// 4) 指数退避重试
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		d.Attempts = attempt
		code, err := n.post(ctx, c.URL, payload)
		d.HTTPCode = code
		if err == nil && code >= 200 && code < 300 {
			d.Status = "sent"
			d.Error = ""
			n.markSent(req.DedupKey)
			return d
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("http %d", code)
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				d.Status = "failed"
				d.Error = "context canceled"
				return d
			case <-time.After(time.Duration(attempt*attempt) * 300 * time.Millisecond):
			}
		}
	}
	d.Status = "failed"
	if lastErr != nil {
		d.Error = lastErr.Error()
	}
	return d
}

func (n *notifier) post(ctx context.Context, url string, payload []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	// 读掉 body 以便复用连接；同时把非 2xx 的响应体带回错误里
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	// 钉钉/企微返回 200 但 errcode != 0 也算失败
	if msg := checkBizError(body); msg != "" {
		return resp.StatusCode, fmt.Errorf("biz error: %s", msg)
	}
	return resp.StatusCode, nil
}

// checkBizError 检查钉钉/企微那种「HTTP 200 但业务失败」的响应。
func checkBizError(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	for _, key := range []string{"errcode", "code", "StatusCode"} {
		if v, ok := m[key]; ok {
			if f, ok := toFloat(v); ok && f != 0 {
				return fmt.Sprintf("%s=%v msg=%v", key, v, m["errmsg"])
			}
		}
	}
	if ok, exist := m["ok"]; exist {
		if b, isBool := ok.(bool); isBool && !b {
			return fmt.Sprintf("ok=false error=%v", m["error"])
		}
	}
	return ""
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case string:
		var f float64
		if _, err := fmt.Sscanf(t, "%f", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

// buildPayload 按通道类型组装消息体。
func buildPayload(kind string, req sendRequest) ([]byte, error) {
	level := req.Level
	emoji := map[string]string{"info": "ℹ️", "warning": "⚠️", "critical": "🚨"}[level]
	if emoji == "" {
		emoji = "•"
	}
	title := req.Title
	if title == "" {
		title = "CloudOps 通知"
	}
	text := req.Text
	if text == "" {
		text = title
	}

	switch kind {
	case "dingtalk":
		// 钉钉 markdown
		md := fmt.Sprintf("### %s %s\n\n%s", emoji, title, text)
		if len(req.Extra) > 0 {
			md += "\n\n"
			keys := make([]string, 0, len(req.Extra))
			for k := range req.Extra {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				md += fmt.Sprintf("- **%s**: %s\n", k, req.Extra[k])
			}
		}
		return json.Marshal(map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"title": title, "text": md},
		})

	case "wecom":
		md := fmt.Sprintf("### %s %s\n%s", emoji, title, text)
		return json.Marshal(map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"content": md},
		})

	case "feishu":
		return json.Marshal(map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": fmt.Sprintf("%s %s\n%s", emoji, title, text)},
		})

	case "slack":
		return json.Marshal(map[string]any{
			"text": fmt.Sprintf("%s *%s*\n%s", emoji, title, text),
		})

	default: // generic
		return json.Marshal(map[string]any{
			"title": title, "text": text, "level": level, "extra": req.Extra,
		})
	}
}

// -------------------------------------------------------------- 去重与限流

func (n *notifier) isDuplicate(key string) bool {
	n.dedupMu.Lock()
	defer n.dedupMu.Unlock()
	if t, ok := n.dedup[key]; ok && time.Since(t) < n.dedupTTL {
		return true
	}
	return false
}

func (n *notifier) markSent(key string) {
	if key == "" {
		return
	}
	n.dedupMu.Lock()
	n.dedup[key] = time.Now()
	n.dedupMu.Unlock()
}

func (c *channel) allow(perMinute int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cutoff := time.Now().Add(-time.Minute)
	kept := c.sent[:0]
	for _, t := range c.sent {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	c.sent = kept
	if len(c.sent) >= perMinute {
		return false
	}
	c.sent = append(c.sent, time.Now())
	return true
}

func (n *notifier) gcLoop() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for range t.C {
		n.dedupMu.Lock()
		cutoff := time.Now().Add(-n.dedupTTL)
		for k, v := range n.dedup {
			if v.Before(cutoff) {
				delete(n.dedup, k)
			}
		}
		n.dedupMu.Unlock()
	}
}

// -------------------------------------------------------------- 记录与查询

func (n *notifier) record(d delivery) {
	n.histMu.Lock()
	defer n.histMu.Unlock()
	n.history = append(n.history, d)
	if len(n.history) > 500 {
		n.history = n.history[len(n.history)-500:]
	}
}

func (n *notifier) historyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if i, err := parseInt(v); err == nil && i > 0 && i <= 500 {
			limit = i
		}
	}
	filterStatus := r.URL.Query().Get("status")

	n.histMu.Lock()
	items := make([]delivery, 0, limit)
	for i := len(n.history) - 1; i >= 0 && len(items) < limit; i-- {
		if filterStatus != "" && n.history[i].Status != filterStatus {
			continue
		}
		items = append(items, n.history[i])
	}
	n.histMu.Unlock()

	writeJSON(w, http.StatusOK, envelope{
		"total":      len(items),
		"items":      items,
		"deliveries": items,
	})
}

func (n *notifier) channelsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	n.mu.RLock()
	out := make([]envelope, 0, len(n.channels))
	names := n.channelNames()
	for _, name := range names {
		c := n.channels[name]
		// URL 里有 access_token / key，只暴露 host 与路径前缀，避免泄露
		out = append(out, envelope{
			"name":                  c.Name,
			"kind":                  c.Kind,
			"url_host":              redactURL(c.URL),
			"rate_limit_per_minute": n.perMinute,
		})
	}
	n.mu.RUnlock()
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "channels": out})
}

func (n *notifier) testHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Channel string `json:"channel"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)

	targets := n.resolveTargets(req.Channel)
	if len(targets) == 0 {
		writeJSON(w, http.StatusNotFound, envelope{"error": "channel_not_found", "available": n.channelNames()})
		return
	}
	sr := sendRequest{
		Title: "CloudOps 通知连通性测试",
		Text:  fmt.Sprintf("这是来自 cloudops-notify 的测试消息，时间 %s", time.Now().Format(time.RFC3339)),
		Level: "info",
	}
	// 测试消息不走去重，避免被静默窗口吞掉
	results := n.deliverAll(r.Context(), targets, sr, r.RemoteAddr)
	writeJSON(w, http.StatusOK, envelope{"results": results})
}

// ------------------------------------------------------- Alertmanager 接入

// alertHandler 接收 Alertmanager 的标准 webhook payload，
// 把每个 alert 转成一条通知，并按 fingerprint 做去重。
func (n *notifier) alertHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var payload struct {
		Status string `json:"status"`
		Alerts []struct {
			Status      string            `json:"status"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
			StartsAt    string            `json:"startsAt"`
			EndsAt      string            `json:"endsAt"`
			Fingerprint string            `json:"fingerprint"`
		} `json:"alerts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}

	// 通道选择：请求体里显式指定 channel 就只发那一个，否则排除内部回环通道。
	//
	// 为什么要排除：cloudops-notify 自己也可以作为 Alertmanager → notify 的接收端，
	// 同时 Argo CD 又会把通知发到 notify 的某个通道。如果 alert 入口再无条件
	// 广播到「所有」通道，任何指向 notify 自身的通道（比如 argocd）就会形成
	// 自环：一条消息进来 → 发给自己 → 再进来一次 → 无限放大。
	channelHint := strings.TrimSpace(r.URL.Query().Get("channel"))
	var targets []*channel
	if channelHint != "" {
		targets = n.resolveTargets(channelHint)
	} else {
		targets = n.resolveTargetsExcludingSelf()
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusServiceUnavailable, envelope{"error": "no_channels_configured"})
		return
	}

	all := make([]delivery, 0)
	for _, a := range payload.Alerts {
		level := "warning"
		if a.Labels["severity"] == "critical" {
			level = "critical"
		} else if a.Labels["severity"] == "info" {
			level = "info"
		}
		title := a.Annotations["summary"]
		if title == "" {
			title = a.Labels["alertname"]
		}
		if title == "" {
			title = "未命名告警"
		}
		text := a.Annotations["description"]
		if text == "" {
			text = fmt.Sprintf("状态: %s", a.Status)
		}
		extra := map[string]string{}
		for _, k := range []string{"alertname", "namespace", "pod", "node", "severity", "job"} {
			if v, ok := a.Labels[k]; ok {
				extra[k] = v
			}
		}
		extra["status"] = a.Status
		if a.StartsAt != "" {
			extra["startsAt"] = a.StartsAt
		}

		sr := sendRequest{
			Title:    title,
			Text:     text,
			Level:    level,
			DedupKey: "alert:" + a.Fingerprint + ":" + a.Status,
		}
		all = append(all, n.deliverAll(r.Context(), targets, sr, r.RemoteAddr)...)
	}

	sent, failed := 0, 0
	for _, d := range all {
		switch d.Status {
		case "sent":
			sent++
		case "skipped_dedup", "rate_limited":
		default:
			failed++
		}
	}
	writeJSON(w, http.StatusOK, envelope{
		"alerts": len(payload.Alerts), "deliveries": len(all),
		"sent": sent, "failed": failed,
	})
}

// ------------------------------------------------------------------ 自检接收端

// echoHandler 是一个「黑洞 + 回执」端点，专门给联调和内环测试用。
//
// 用途：把某个通道指向 /api/v1/notify/echo，就能在不接入真实 IM 的前提下
// 验证「发送 → HTTP → 记录历史」整条链路是否通。之前 lab-webhook 指向
// cloudops-gateway 的 /healthz，那个端点只允许 GET，POST 会拿到 405，
// 于是通知永远显示 failed，看着像 notify 坏了，实际是目标选错。
//
// 返回 200 并回显收到的时间与字节数，不落盘，避免日志重复。
func (n *notifier) echoHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))

	var title, text, level string
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil {
		title, _ = parsed["title"].(string)
		text, _ = parsed["text"].(string)
		level, _ = parsed["level"].(string)
	}
	logJSON("info", "notify_echo", map[string]any{
		"bytes": len(body), "title": title, "level": level, "remote": r.RemoteAddr,
	})
	writeJSON(w, http.StatusOK, envelope{
		"ok":      true,
		"echo":    true,
		"bytes":   len(body),
		"title":   title,
		"text":    truncateText(text, 200),
		"level":   level,
		"at":      time.Now().UTC().Format(time.RFC3339),
		"service": appName,
	})
}

// truncateText 按 rune 截断，避免把多字节字符切坏。
func truncateText(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// ------------------------------------------------------------------ helpers

func (n *notifier) metricsHandler(w http.ResponseWriter, r *http.Request) {
	n.histMu.Lock()
	sent, failed := 0, 0
	for _, d := range n.history {
		switch d.Status {
		case "sent":
			sent++
		case "failed":
			failed++
		}
	}
	total := len(n.history)
	n.histMu.Unlock()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, "# HELP cloudops_notify_info Build information.\n# TYPE cloudops_notify_info gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_notify_info{version=%q} 1\n", version)
	_, _ = fmt.Fprintf(w, "# HELP cloudops_notify_channels Number of configured channels.\n# TYPE cloudops_notify_channels gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_notify_channels %d\n", len(n.channels))
	_, _ = fmt.Fprintf(w, "# HELP cloudops_notify_deliveries_total Deliveries in the retained history.\n# TYPE cloudops_notify_deliveries_total gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_notify_deliveries_total{status=\"sent\"} %d\n", sent)
	_, _ = fmt.Fprintf(w, "cloudops_notify_deliveries_total{status=\"failed\"} %d\n", failed)
	_, _ = fmt.Fprintf(w, "cloudops_notify_deliveries_retained %d\n", total)
}

// redactURL 只保留 scheme://host，路径与 query 全部抹掉。
//
// 为什么连 path 也要抹：Slack 的 webhook 密钥放在 path 里
// （hooks.slack.com/services/T00/B00/XXXXX），只去掉 query 会泄露。
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<invalid-url>"
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "https"
	}
	out := scheme + "://" + u.Host
	if u.Path != "" && u.Path != "/" {
		out += "/<redacted>"
	}
	if u.RawQuery != "" {
		out += "?<redacted>"
	}
	return out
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

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func parseInt(s string) (int, error) {
	var i int
	_, err := fmt.Sscanf(s, "%d", &i)
	return i, err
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
