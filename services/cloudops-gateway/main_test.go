package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestRoutes 用一组假上游构造路由表，避免依赖集群 DNS。
func newTestRoutes(t *testing.T, upstreams map[string]string) []*route {
	t.Helper()
	prefixes := make([]string, 0, len(upstreams))
	for p := range upstreams {
		prefixes = append(prefixes, p)
	}
	// 与生产逻辑一致：最长前缀优先
	for i := 0; i < len(prefixes); i++ {
		for j := i + 1; j < len(prefixes); j++ {
			if len(prefixes[j]) > len(prefixes[i]) {
				prefixes[i], prefixes[j] = prefixes[j], prefixes[i]
			}
		}
	}
	out := make([]*route, 0, len(prefixes))
	for _, p := range prefixes {
		target := mustParse(t, upstreams[p])
		out = append(out, &route{
			prefix:  p,
			name:    target.Host,
			target:  target,
			proxy:   newReverseProxy(target, p),
			enabled: true,
		})
	}
	return out
}

func TestSingleJoiningSlash(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{"", "/api", "/api"},
		{"/", "/api", "/api"},
		{"/base", "api", "/base/api"},
		{"/base/", "/api", "/base/api"},
		{"/base", "/api", "/base/api"},
	}
	for _, c := range cases {
		if got := singleJoiningSlash(c.a, c.b); got != c.want {
			t.Errorf("singleJoiningSlash(%q,%q)=%q want %q", c.a, c.b, got, c.want)
		}
	}
}

func TestProxy_RoutesToCorrectUpstream(t *testing.T) {
	var hit string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer backend.Close()

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = "WRONG:" + r.URL.Path
	}))
	defer other.Close()

	routes = newTestRoutes(t, map[string]string{
		"/api/v1/k8s/":  backend.URL,
		"/api/v1/auth/": other.URL,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods", nil)
	rec := httptest.NewRecorder()
	proxyOrNotFound().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if hit != "/api/v1/k8s/pods" {
		t.Fatalf("expected backend to receive /api/v1/k8s/pods, got %q", hit)
	}
	if got := rec.Header().Get("X-Cloudops-Upstream"); got == "" {
		t.Fatal("missing X-Cloudops-Upstream header")
	}
}

func TestProxy_LongestPrefixWins(t *testing.T) {
	var seen string
	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = "short" }))
	defer short.Close()
	long := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = "long" }))
	defer long.Close()

	// /api/v1/authz/ 比 /api/v1/auth/ 长，且两者共享 api/v1/auth 前缀
	routes = newTestRoutes(t, map[string]string{
		"/api/v1/auth/":  short.URL,
		"/api/v1/authz/": long.URL,
	})

	rec := httptest.NewRecorder()
	proxyOrNotFound().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/authz/check", nil))
	if seen != "long" {
		t.Fatalf("expected longest prefix to win, got %q", seen)
	}
}

func TestProxy_PrefixWithoutTrailingSlash(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	routes = newTestRoutes(t, map[string]string{"/api/v1/k8s/": backend.URL})

	rec := httptest.NewRecorder()
	proxyOrNotFound().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/k8s", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("prefix without trailing slash should route, got %d", rec.Code)
	}
}

func TestProxy_UnknownPathReturns404WithPrefixes(t *testing.T) {
	routes = newTestRoutes(t, map[string]string{"/api/v1/k8s/": "http://127.0.0.1:1"})

	rec := httptest.NewRecorder()
	proxyOrNotFound().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "/api/v1/k8s/") {
		t.Fatalf("404 body should list known prefixes, got %s", rec.Body.String())
	}
}

func TestProxy_UpstreamDownReturns502(t *testing.T) {
	// 127.0.0.1:1 基本必然拒绝连接
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := backend.URL
	backend.Close() // 立刻关掉，制造不可达

	routes = newTestRoutes(t, map[string]string{"/api/v1/k8s/": deadURL})

	rec := httptest.NewRecorder()
	proxyOrNotFound().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when upstream is down, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream_unavailable") {
		t.Fatalf("502 body should carry upstream_unavailable, got %s", rec.Body.String())
	}
}

func TestProxy_InjectsGatewayHeaders(t *testing.T) {
	var gotPrefix, gotGateway string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPrefix = r.Header.Get("X-Forwarded-Prefix")
		gotGateway = r.Header.Get("X-Cloudops-Gateway")
	}))
	defer backend.Close()

	routes = newTestRoutes(t, map[string]string{"/api/v1/notify/": backend.URL})
	rec := httptest.NewRecorder()
	proxyOrNotFound().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/notify/send", nil))

	if gotPrefix != "/api/v1/notify/" {
		t.Fatalf("X-Forwarded-Prefix = %q", gotPrefix)
	}
	if gotGateway != appName {
		t.Fatalf("X-Cloudops-Gateway = %q", gotGateway)
	}
}

func TestReadyz_ReportsRouteCount(t *testing.T) {
	routes = newTestRoutes(t, map[string]string{
		"/api/v1/k8s/":  "http://a",
		"/api/v1/auth/": "http://b",
	})
	rec := httptest.NewRecorder()
	readyzHandler(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"active_routes":2`) {
		t.Fatalf("readyz body = %s", rec.Body.String())
	}
}

func TestDefaultUpstreams_HasAllServices(t *testing.T) {
	ups := defaultUpstreams()
	for _, want := range []string{
		"/api/v1/auth/", "/api/v1/authz/", "/api/v1/k8s/",
		"/api/v1/notify/", "/api/v1/worker/",
		"/api/v1/observe/", "/api/v1/cicd/", "/api/v1/aiops/",
	} {
		if _, ok := ups[want]; !ok {
			t.Errorf("missing upstream for %s", want)
		}
	}
}
