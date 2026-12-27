// cloudops-gateway —— CloudOps 平台统一入口
//
// 职责：
//  1. 反向代理：把 /api/v1/{auth,authz,k8s,notify,worker,observe,cicd,aiops}
//     转发到对应后端服务，前端只需要认识一个域名。
//  2. 平台自检：/api/v1/platform/services 聚合各后端 /healthz，给出可用性看板。
//  3. 统一注入 trace_id / request_id，并输出 JSON 访问日志（进 VictoriaLogs）。
//  4. 统一鉴权：AUTH_ENFORCE=true 时，除白名单外的所有 /api/v1/* 请求都必须带有效
//     Bearer token，并把 subject/role 透传给后端（X-Auth-Subject / X-Auth-Role）。
//     网关只做「有没有通过认证」，细粒度授权仍由各业务服务向 /api/v1/authz/check 询问。
//
// 设计取舍：零第三方依赖，只用 net/http/httputil。实验室 harbor 到公网 Go module
// 代理不稳定，引入 gorilla/chi 之类会让镜像构建在离线环境失败。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const appName = "cloudops-gateway"

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
	startedAt = time.Now()
)

type envelope map[string]any

// route 描述一条前缀转发规则。
type route struct {
	prefix  string
	name    string
	target  *url.URL
	proxy   *httputil.ReverseProxy
	enabled bool
}

var (
	routesMu sync.RWMutex
	routes   []*route
)

func main() {
	addr := env("HTTP_ADDR", ":8080")

	routes = buildRoutes()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/api/healthz", healthzHandler)
	mux.HandleFunc("/api/readyz", readyzHandler)
	mux.HandleFunc("/api/v1/version", versionHandler)
	mux.HandleFunc("/api/v1/platform/services", platformServicesHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.Handle("/", proxyOrNotFound())

	server := &http.Server{
		Addr:              addr,
		Handler:           requestLogger(authMiddleware(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	names := make([]string, 0, len(routes))
	for _, r := range routes {
		names = append(names, r.prefix+" -> "+r.name)
	}
	logJSON("info", "service_starting", map[string]any{
		"addr":    addr,
		"version": version,
		"commit":  commit,
		"routes":  names,
	})
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logJSON("error", "service_stopped", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

// ---------------------------------------------------------------- 路由构建

// 默认后端地址按集群内 Service DNS 给出，可被环境变量覆盖。
func defaultUpstreams() map[string]string {
	return map[string]string{
		"/api/v1/auth/":    env("AUTH_URL", "http://cloudops-auth.cloudops-dev.svc.cluster.local"),
		"/api/v1/authz/":   env("AUTH_URL", "http://cloudops-auth.cloudops-dev.svc.cluster.local"),
		"/api/v1/k8s/":     env("K8S_MANAGER_URL", "http://cloudops-k8s-manager.cloudops-dev.svc.cluster.local"),
		"/api/v1/notify/":  env("NOTIFY_URL", "http://cloudops-notify.cloudops-dev.svc.cluster.local"),
		"/api/v1/worker/":  env("WORKER_URL", "http://cloudops-worker.cloudops-dev.svc.cluster.local"),
		"/api/v1/observe/": env("OBSERVE_URL", "http://cloudops-observe.cloudops-dev.svc.cluster.local"),
		"/api/v1/cicd/":    env("CICD_URL", "http://cloudops-cicd.cloudops-dev.svc.cluster.local"),
		"/api/v1/aiops/":   env("AIOPS_URL", "http://cloudops-aiops.cloudops-dev.svc.cluster.local"),
	}
}

// 前缀必须按长度降序匹配，否则 "/api/v1/auth/" 会被更短的前缀抢先。
func buildRoutes() []*route {
	upstreams := defaultUpstreams()

	// /api/v1/auth 与 /api/v1/authz 共用同一个服务，但前缀不同
	prefixes := make([]string, 0, len(upstreams))
	for p := range upstreams {
		prefixes = append(prefixes, p)
	}
	sort.Slice(prefixes, func(i, j int) bool { return len(prefixes[i]) > len(prefixes[j]) })

	out := make([]*route, 0, len(prefixes))
	for _, prefix := range prefixes {
		raw := strings.TrimSpace(upstreams[prefix])
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			logJSON("warn", "route_disabled", map[string]any{"prefix": prefix, "upstream": raw, "error": "invalid_url"})
			continue
		}
		r := &route{prefix: prefix, name: u.Host, target: u, enabled: true}
		r.proxy = newReverseProxy(u, prefix)
		out = append(out, r)
	}
	return out
}

func newReverseProxy(target *url.URL, prefix string) *httputil.ReverseProxy {
	rp := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			// 后端服务自己也是以 /api/v1/... 为根注册的，路径原样透传。
			req.URL.Path = singleJoiningSlash(target.Path, req.URL.Path)
			req.Host = target.Host
			// 让后端能区分「来自网关」
			req.Header.Set("X-Forwarded-Prefix", prefix)
			req.Header.Set("X-Cloudops-Gateway", appName)
		},
		Transport: &http.Transport{
			Proxy:                 nil, // 集群内直连，绝不走系统代理
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   20,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		},
		FlushInterval: 100 * time.Millisecond,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logJSON("warn", "upstream_failed", map[string]any{
				"prefix": prefix,
				"target": target.Host,
				"path":   r.URL.Path,
				"error":  err.Error(),
			})
			writeJSON(w, http.StatusBadGateway, envelope{
				"error":    "upstream_unavailable",
				"message":  "后端服务不可达: " + target.Host,
				"path":     r.URL.Path,
				"upstream": target.Host,
			})
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set("X-Cloudops-Upstream", target.Host)
			return nil
		},
	}
	return rp
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

// proxyOrNotFound 按最长前缀匹配转发；没有命中就返回 404 JSON。
func proxyOrNotFound() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routesMu.RLock()
		defer routesMu.RUnlock()

		for _, rt := range routes {
			if !rt.enabled {
				continue
			}
			// 前缀本身（不带结尾斜杠）也要能命中，例如 /api/v1/k8s
			if strings.HasPrefix(r.URL.Path, rt.prefix) ||
				r.URL.Path == strings.TrimSuffix(rt.prefix, "/") {
				rt.proxy.ServeHTTP(w, r)
				return
			}
		}
		notFoundHandler(w, r)
	})
}

// ---------------------------------------------------------------- 平台自检

// platformServicesHandler 聚合各后端的 /healthz，给前端一个平台健康看板。
func platformServicesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	routesMu.RLock()
	snapshot := make([]*route, len(routes))
	copy(snapshot, routes)
	routesMu.RUnlock()

	type svcStatus struct {
		Prefix    string `json:"prefix"`
		Name      string `json:"name"`
		Upstream  string `json:"upstream"`
		OK        bool   `json:"ok"`
		Status    int    `json:"status,omitempty"`
		LatencyMS int64  `json:"latencyMs"`
		Error     string `json:"error,omitempty"`
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	results := make([]svcStatus, len(snapshot))
	var wg sync.WaitGroup
	for i, rt := range snapshot {
		wg.Add(1)
		go func(i int, rt *route) {
			defer wg.Done()
			item := svcStatus{Prefix: rt.prefix, Upstream: rt.target.Host}
			if !rt.enabled {
				item.Name = rt.target.Host
				item.Error = "disabled"
				results[i] = item
				return
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.target.String()+"/healthz", nil)
			if err != nil {
				item.Error = err.Error()
				results[i] = item
				return
			}
			start := time.Now()
			resp, err := http.DefaultClient.Do(req)
			item.LatencyMS = time.Since(start).Milliseconds()
			if err != nil {
				item.Error = truncate(err.Error(), 160)
				results[i] = item
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			item.OK = resp.StatusCode == http.StatusOK
			item.Status = resp.StatusCode
			results[i] = item
		}(i, rt)
	}
	wg.Wait()

	up := 0
	for _, s := range results {
		if s.OK {
			up++
		}
	}
	writeJSON(w, http.StatusOK, envelope{
		"gateway":  appName,
		"version":  version,
		"total":    len(results),
		"up":       up,
		"down":     len(results) - up,
		"services": results,
	})
}

// ---------------------------------------------------------------- 基础 handler

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	writeJSON(w, http.StatusOK, envelope{
		"status":  "ok",
		"service": appName,
		"time":    time.Now().UTC().Format(time.RFC3339),
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	routesMu.RLock()
	n := 0
	for _, rt := range routes {
		if rt.enabled {
			n++
		}
	}
	routesMu.RUnlock()

	writeJSON(w, http.StatusOK, envelope{
		"status":        "ready",
		"service":       appName,
		"active_routes": n,
	})
}

func versionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	writeJSON(w, http.StatusOK, envelope{
		"service":    appName,
		"version":    version,
		"commit":     commit,
		"build_time": buildTime,
		"uptime_sec": int64(time.Since(startedAt).Seconds()),
	})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	uptime := time.Since(startedAt).Seconds()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, "# HELP cloudops_gateway_info Build information for cloudops-gateway.\n")
	_, _ = fmt.Fprintf(w, "# TYPE cloudops_gateway_info gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_gateway_info{version=%s,commit=%s} 1\n", label(version), label(commit))
	_, _ = fmt.Fprintf(w, "# HELP cloudops_gateway_uptime_seconds Uptime of cloudops-gateway in seconds.\n")
	_, _ = fmt.Fprintf(w, "# TYPE cloudops_gateway_uptime_seconds gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_gateway_uptime_seconds %.0f\n", uptime)
	_, _ = fmt.Fprintf(w, "# HELP cloudops_gateway_routes_active Number of active proxy routes.\n")
	_, _ = fmt.Fprintf(w, "# TYPE cloudops_gateway_routes_active gauge\n")
	routesMu.RLock()
	n := 0
	for _, rt := range routes {
		if rt.enabled {
			n++
		}
	}
	routesMu.RUnlock()
	_, _ = fmt.Fprintf(w, "cloudops_gateway_routes_active %d\n", n)
}

func notFoundHandler(w http.ResponseWriter, r *http.Request) {
	routesMu.RLock()
	known := make([]string, 0, len(routes))
	for _, rt := range routes {
		known = append(known, rt.prefix+"*")
	}
	routesMu.RUnlock()

	writeJSON(w, http.StatusNotFound, envelope{
		"error":          "not_found",
		"message":        "route not found",
		"path":           r.URL.Path,
		"known_prefixes": known,
	})
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	writeJSON(w, http.StatusMethodNotAllowed, envelope{
		"error":   "method_not_allowed",
		"message": "supported methods: " + allow,
		"allowed": allow,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		logJSON("error", "write_response_failed", map[string]any{"error": err.Error()})
	}
}

// ---------------------------------------------------------------- 日志与工具

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// ---------------------------------------------------------------- 鉴权

// authMiddleware 在网关层统一做「认证」。
//
// 设计取舍：
//   - 只做认证（token 是否有效），不做细粒度授权；授权由各业务服务按
//     /api/v1/authz/check 判定，避免网关与业务规则双份实现导致漂移。
//   - AUTH_ENFORCE 默认 false，先观察再打开，避免上线即把现有前端全拦死。
//   - 白名单：健康检查、版本、平台自检、登录、verify。这些必须匿名可访问。
//   - 校验结果走 cloudops-auth 的 /api/v1/auth/verify，网关不自己解析 JWT，
//     这样密钥只有 auth 服务持有。
func authMiddleware(next http.Handler) http.Handler {
	enforce := env("AUTH_ENFORCE", "false") == "true"
	authURL := strings.TrimRight(env("AUTH_URL", "http://cloudops-auth.cloudops-dev.svc.cluster.local"), "/")
	var anon = map[string]bool{
		"/healthz":                  true,
		"/readyz":                   true,
		"/api/healthz":              true,
		"/api/readyz":               true,
		"/metrics":                  true,
		"/api/v1/version":           true,
		"/api/v1/platform/services": true,
		"/api/v1/auth/login":        true,
		"/api/v1/auth/verify":       true,
	}
	logJSON("info", "auth_middleware", map[string]any{"enforce": enforce, "auth_url": authURL})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enforce || anon[r.URL.Path] || requestHasNoAuthNeed(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		token := bearerToken(r)
		if token == "" {
			writeJSON(w, http.StatusUnauthorized, envelope{
				"error":   "unauthorized",
				"message": "缺少 Bearer token，请先 POST /api/v1/auth/login",
			})
			return
		}
		claims, err := verifyToken(authURL, token)
		if err != nil {
			logJSON("warn", "auth_rejected", map[string]any{
				"path": r.URL.Path, "remote": r.RemoteAddr, "error": err.Error(),
			})
			writeJSON(w, http.StatusUnauthorized, envelope{
				"error":   "invalid_token",
				"message": err.Error(),
			})
			return
		}
		// 把身份透传给后端，后端不必再解 token
		r.Header.Set("X-Auth-Subject", claims.Subject)
		r.Header.Set("X-Auth-Role", claims.Role)
		if len(claims.Namespaces) > 0 {
			r.Header.Set("X-Auth-Namespaces", strings.Join(claims.Namespaces, ","))
		}
		next.ServeHTTP(w, r)
	})
}

// requestHasNoAuthNeed：探针类、静态资源不需要 token。
func requestHasNoAuthNeed(path string) bool {
	if isProbePath(path) {
		return true
	}
	// web 控制台本体是静态资源，不能要求先有 token 才能加载
	if path == "/" || !strings.HasPrefix(path, "/api/") {
		return true
	}
	return false
}

type tokenClaims struct {
	Subject    string   `json:"subject"`
	Role       string   `json:"role"`
	Namespaces []string `json:"namespaces"`
}

func bearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	// 方便浏览器 EventSource / <a download> 这类不能设 header 的场景
	if t := strings.TrimSpace(r.URL.Query().Get("access_token")); t != "" {
		return t
	}
	return ""
}

func verifyToken(authURL, token string) (*tokenClaims, error) {
	client := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequest(http.MethodGet, authURL+"/api/v1/auth/verify", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth service unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token rejected (status %d)", resp.StatusCode)
	}
	var out struct {
		Valid      bool     `json:"valid"`
		Subject    string   `json:"subject"`
		Role       string   `json:"role"`
		Namespaces []string `json:"namespaces"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("auth response unparsable")
	}
	if !out.Valid {
		return nil, fmt.Errorf("token invalid")
	}
	return &tokenClaims{Subject: out.Subject, Role: out.Role, Namespaces: out.Namespaces}, nil
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		traceID, requestID := resolveTraceIDs(r)

		// 把 trace 头透传给后端，便于在 VictoriaLogs 里串起来
		r.Header.Set("X-Request-Id", requestID)
		r.Header.Set("X-Trace-Id", traceID)

		w.Header().Set("X-Request-Id", requestID)
		w.Header().Set("X-Trace-Id", traceID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// 探针噪声不打日志
		if isProbePath(r.URL.Path) {
			return
		}

		logJSON("info", "http_request", map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"remote":      r.RemoteAddr,
			"status":      rec.status,
			"duration_ms": time.Since(start).Milliseconds(),
			"trace_id":    traceID,
			"request_id":  requestID,
		})
	})
}

func isProbePath(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/api/healthz", "/api/readyz", "/metrics":
		return true
	default:
		return false
	}
}

func resolveTraceIDs(r *http.Request) (traceID, requestID string) {
	requestID = firstNonEmpty(
		r.Header.Get("X-Request-Id"),
		r.Header.Get("X-Request-ID"),
	)
	traceID = firstNonEmpty(
		r.Header.Get("X-Trace-Id"),
		r.Header.Get("X-Trace-ID"),
		traceIDFromTraceparent(r.Header.Get("traceparent")),
	)
	if requestID == "" {
		requestID = newID()
	}
	if traceID == "" {
		traceID = requestID
	}
	return traceID, requestID
}

func traceIDFromTraceparent(value string) string {
	parts := strings.Split(strings.TrimSpace(value), "-")
	if len(parts) >= 2 && len(parts[1]) == 32 {
		return parts[1]
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func logJSON(level, msg string, fields map[string]any) {
	payload := map[string]any{
		"level": level,
		"msg":   msg,
		"app":   appName,
		"time":  time.Now().UTC().Format(time.RFC3339Nano),
	}
	for k, v := range fields {
		payload[k] = v
	}
	b, err := json.Marshal(payload)
	if err != nil {
		log.Printf(`{"level":"error","msg":"log_marshal_failed","app":%q,"error":%q}`, appName, err.Error())
		return
	}
	fmt.Fprintln(os.Stdout, string(b))
}

func env(key, fallback string) string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	return value
}

func label(value string) string {
	return strconv.Quote(value)
}
