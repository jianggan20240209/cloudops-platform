package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeAuth 起一个只认 token="good" 的 auth 服务。
func fakeAuth(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/verify" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tok := bearerToken(r)
		w.Header().Set("Content-Type", "application/json")
		if tok != "good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"valid":false,"error":"bad token"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"valid": true, "subject": "alice", "role": "operator",
			"namespaces": []string{"cloudops-dev"},
		})
	}))
}

func TestAuthMiddleware_EnforceRejectsMissingToken(t *testing.T) {
	auth := fakeAuth(t)
	defer auth.Close()
	t.Setenv("AUTH_ENFORCE", "true")
	t.Setenv("AUTH_URL", auth.URL)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("reached"))
	})
	rec := httptest.NewRecorder()
	authMiddleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/k8s/nodes", nil))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAuthMiddleware_EnforceAcceptsValidTokenAndForwardsIdentity(t *testing.T) {
	auth := fakeAuth(t)
	defer auth.Close()
	t.Setenv("AUTH_ENFORCE", "true")
	t.Setenv("AUTH_URL", auth.URL)

	var gotSubject, gotRole, gotNS string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSubject = r.Header.Get("X-Auth-Subject")
		gotRole = r.Header.Get("X-Auth-Role")
		gotNS = r.Header.Get("X-Auth-Namespaces")
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/nodes", nil)
	req.Header.Set("Authorization", "Bearer good")
	rec := httptest.NewRecorder()
	authMiddleware(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d body=%s", rec.Code, rec.Body.String())
	}
	if gotSubject != "alice" || gotRole != "operator" || gotNS != "cloudops-dev" {
		t.Fatalf("identity headers = %q/%q/%q", gotSubject, gotRole, gotNS)
	}
}

func TestAuthMiddleware_RejectsBadToken(t *testing.T) {
	auth := fakeAuth(t)
	defer auth.Close()
	t.Setenv("AUTH_ENFORCE", "true")
	t.Setenv("AUTH_URL", auth.URL)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/nodes", nil)
	req.Header.Set("Authorization", "Bearer bad")
	rec := httptest.NewRecorder()
	authMiddleware(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got %d", rec.Code)
	}
}

func TestAuthMiddleware_AllowlistAnonymous(t *testing.T) {
	auth := fakeAuth(t)
	defer auth.Close()
	t.Setenv("AUTH_ENFORCE", "true")
	t.Setenv("AUTH_URL", auth.URL)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, p := range []string{
		"/healthz", "/readyz", "/metrics", "/api/v1/version",
		"/api/v1/platform/services", "/api/v1/auth/login", "/", "/index.html", "/static/app.js",
	} {
		rec := httptest.NewRecorder()
		authMiddleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s should be anonymous, got %d", p, rec.Code)
		}
	}
}

func TestAuthMiddleware_DisabledByDefault(t *testing.T) {
	t.Setenv("AUTH_ENFORCE", "false")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	rec := httptest.NewRecorder()
	authMiddleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/k8s/nodes", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("AUTH_ENFORCE=false should pass through, got %d", rec.Code)
	}
}

func TestAuthMiddleware_AcceptsQueryToken(t *testing.T) {
	auth := fakeAuth(t)
	defer auth.Close()
	t.Setenv("AUTH_ENFORCE", "true")
	t.Setenv("AUTH_URL", auth.URL)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	rec := httptest.NewRecorder()
	authMiddleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/observe/logs?access_token=good", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("query token should be accepted, got %d", rec.Code)
	}
}

func TestAuthMiddleware_AuthServiceDownFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()
	t.Setenv("AUTH_ENFORCE", "true")
	t.Setenv("AUTH_URL", deadURL)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/nodes", nil)
	req.Header.Set("Authorization", "Bearer good")
	rec := httptest.NewRecorder()
	authMiddleware(next).ServeHTTP(rec, req)

	// 认证服务不可达时必须 fail-closed，不能放行
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected fail-closed 401, got %d", rec.Code)
	}
}

func TestBearerToken(t *testing.T) {
	cases := []struct{ header, query, want string }{
		{"Bearer abc", "", "abc"},
		{"bearer abc", "", "abc"},
		{"Token abc", "", ""},
		{"", "xyz", "xyz"},
		{"Bearer abc", "xyz", "abc"},
		{"", "", ""},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, "/x?access_token="+c.query, nil)
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		if got := bearerToken(req); got != c.want {
			t.Errorf("bearerToken(header=%q,query=%q)=%q want %q", c.header, c.query, got, c.want)
		}
	}
}
