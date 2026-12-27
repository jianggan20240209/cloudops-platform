package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSignAndVerify_RoundTrip(t *testing.T) {
	s := &server{secret: []byte("test-secret"), issuer: "cloudops", ttl: time.Hour}
	tok, err := s.sign("alice", "developer", []string{"cloudops-dev"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	c, err := s.verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Sub != "alice" || c.Role != "developer" {
		t.Fatalf("claims mismatch: %+v", c)
	}
	if len(c.NSS) != 1 || c.NSS[0] != "cloudops-dev" {
		t.Fatalf("namespaces mismatch: %v", c.NSS)
	}
}

func TestVerify_BadSignature(t *testing.T) {
	s := &server{secret: []byte("test-secret"), issuer: "cloudops", ttl: time.Hour}
	tok, _ := s.sign("alice", "viewer", nil, time.Now().Add(time.Hour))
	parts := strings.Split(tok, ".")
	tampered := parts[0] + "." + "AAAA" + parts[1][4:]
	if _, err := s.verify(tampered); err == nil {
		t.Fatal("tampered signature must fail")
	}
}

func TestVerify_Expired(t *testing.T) {
	s := &server{secret: []byte("test-secret"), issuer: "cloudops", ttl: time.Hour}
	tok, _ := s.sign("alice", "viewer", nil, time.Now().Add(-time.Minute))
	if _, err := s.verify(tok); err == nil {
		t.Fatal("expired token must fail")
	}
}

func TestVerify_EmptyAndMalformed(t *testing.T) {
	s := &server{secret: []byte("x"), issuer: "i", ttl: time.Hour}
	for _, in := range []string{"", "abc", "a.b.c", "!!!"} {
		if _, err := s.verify(in); err == nil {
			t.Errorf("verify(%q) should fail", in)
		}
	}
}

func TestVerify_SecretMismatch(t *testing.T) {
	a := &server{secret: []byte("secret-a"), issuer: "i", ttl: time.Hour}
	b := &server{secret: []byte("secret-b"), issuer: "i", ttl: time.Hour}
	tok, _ := a.sign("u", "admin", nil, time.Now().Add(time.Hour))
	if _, err := b.verify(tok); err == nil {
		t.Fatal("token signed with another secret must fail")
	}
}

func TestVerify_StripsBearerPrefix(t *testing.T) {
	s := &server{secret: []byte("k"), issuer: "i", ttl: time.Hour}
	tok, _ := s.sign("u", "viewer", nil, time.Now().Add(time.Hour))
	if _, err := s.verify("Bearer " + tok); err != nil {
		t.Fatalf("should accept Bearer prefix: %v", err)
	}
}

func TestAllow_NamespaceBoundary(t *testing.T) {
	// 限定在 cloudops-dev 的 developer 不能读 monitoring
	if ok, _ := allow("developer", []string{"cloudops-dev"}, "read:pods", "monitoring"); ok {
		t.Fatal("namespace boundary must block")
	}
	if ok, _ := allow("developer", []string{"cloudops-dev"}, "read:pods", "cloudops-dev"); !ok {
		t.Fatal("namespace boundary must allow same ns")
	}
	// 不限定命名空间（nss 为空）时不受边界约束
	if ok, _ := allow("viewer", nil, "read:pods", "monitoring"); !ok {
		t.Fatal("empty namespace list should not restrict")
	}
}

func TestAllow_Wildcards(t *testing.T) {
	if ok, _ := allow("admin", nil, "admin:anything", ""); !ok {
		t.Fatal("admin:* must match")
	}
	if ok, _ := allow("operator", nil, "read:whatever", ""); !ok {
		t.Fatal("read:* must match")
	}
	if ok, _ := allow("viewer", nil, "write:pods", ""); ok {
		t.Fatal("viewer must not write")
	}
	if ok, _ := allow("ghost", nil, "read:pods", ""); ok {
		t.Fatal("unknown role must be denied")
	}
}

func TestSha256Hex_Deterministic(t *testing.T) {
	if sha256Hex("abc") != sha256Hex("abc") {
		t.Fatal("hash must be deterministic")
	}
	if sha256Hex("abc") == sha256Hex("abd") {
		t.Fatal("different input must differ")
	}
	// known value: sha256("abc")
	if got := sha256Hex("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("unexpected sha256: %s", got)
	}
}

// ---------------------------------------------------------------- 吊销与登出

// newTestServer 构造一个最小可用 server，带好吊销表。
func newTestServer(users ...*user) *server {
	s := &server{
		users:   map[string]*user{},
		secret:  []byte("test-secret"),
		ttl:     time.Hour,
		issuer:  "cloudops",
		revoked: map[string]time.Time{},
	}
	for _, u := range users {
		s.users[u.Name] = u
	}
	return s
}

func TestTokenFingerprint_StableAndTruncated(t *testing.T) {
	fp := tokenFingerprint("some-token")
	if fp != tokenFingerprint("some-token") {
		t.Fatal("fingerprint must be deterministic")
	}
	// 16 字节 → 32 个十六进制字符
	if len(fp) != 32 {
		t.Fatalf("fingerprint must be 32 hex chars, got %d: %s", len(fp), fp)
	}
	if fp == "some-token" {
		t.Fatal("fingerprint must not be the raw token")
	}
	if tokenFingerprint("a") == tokenFingerprint("b") {
		t.Fatal("different tokens must differ")
	}
}

// 核心语义：登出之后，同一个 token 不再被接受。
//
// 注意这里断言的是「verify 直接拒绝」，而不是「签名仍合法但被另判吊销」——
// verify() 里吊销检查放在 HMAC 校验之前，已登出的 token 根本不会走到
// 签名验证那一步。这样对外表现才是干净的：一个被登出的 token 在任何
// 校验入口都返回错误，不存在「签名对但业务该拒绝」的模糊中间态。
func TestLogout_RevokedTokenRejectedByVerify(t *testing.T) {
	s := newTestServer()
	tok, err := s.sign("alice", "developer", []string{"cloudops-dev"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	// 登出前：可用
	if s.isRevoked(tok) {
		t.Fatal("fresh token must not be revoked")
	}
	claims, err := s.verify(tok)
	if err != nil {
		t.Fatalf("verify before logout: %v", err)
	}

	s.revoke(tok, time.Unix(claims.Exp, 0))

	// 登出后：不再可用，且错误信息明确指向吊销而非签名
	if !s.isRevoked(tok) {
		t.Fatal("token must be revoked after logout")
	}
	if _, err := s.verify(tok); err == nil {
		t.Fatal("verify must reject a revoked token")
	} else if !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("error should mention revocation, got: %v", err)
	}

	// 吊销不影响 token 本身的结构正确性：同一个人重新登录拿到的新 token 可用
	fresh, _ := s.sign("alice", "developer", []string{"cloudops-dev"}, time.Now().Add(time.Hour))
	if _, err := s.verify(fresh); err != nil {
		t.Fatalf("a newly issued token must work: %v", err)
	}
}

// 不同 token 之间互不影响 —— 登出 A 不能顺手登出 B。
func TestRevoke_DoesNotAffectOtherTokens(t *testing.T) {
	s := newTestServer()
	exp := time.Now().Add(time.Hour)
	a, _ := s.sign("alice", "developer", nil, exp)
	b, _ := s.sign("bob", "viewer", nil, exp)

	s.revoke(a, exp)
	if !s.isRevoked(a) {
		t.Fatal("a must be revoked")
	}
	if s.isRevoked(b) {
		t.Fatal("b must NOT be revoked")
	}
}

// 过期条目视为未吊销（verify 本身会拒绝过期 token），
// 并顺手清理，避免表无限增长。
func TestIsRevoked_ExpiredEntryTreatedAsNotRevoked(t *testing.T) {
	s := newTestServer()
	tok, _ := s.sign("alice", "viewer", nil, time.Now().Add(time.Hour))

	s.revoke(tok, time.Now().Add(-time.Minute))
	if s.isRevoked(tok) {
		t.Fatal("expired revocation entry must not block")
	}
	if _, ok := s.revoked[tokenFingerprint(tok)]; ok {
		t.Fatal("expired entry should be cleaned up on read")
	}
}

func TestGcRevoked_RemovesOnlyExpired(t *testing.T) {
	s := newTestServer()
	exp := time.Now().Add(time.Hour)
	live, _ := s.sign("alice", "viewer", nil, exp)
	dead, _ := s.sign("bob", "viewer", nil, exp)

	s.revoke(live, exp)
	s.revoke(dead, time.Now().Add(-time.Minute))

	s.gcRevoked()

	if !s.isRevoked(live) {
		t.Fatal("live entry must survive gc")
	}
	if _, ok := s.revoked[tokenFingerprint(dead)]; ok {
		t.Fatal("expired entry must be removed by gc")
	}
}

// 空 server（revoked 为 nil map）不能 panic。
// 真实启动路径会初始化，但 handler 直接构造 server 的测试路径要安全。
func TestRevoke_NilMapInitialised(t *testing.T) {
	s := &server{secret: []byte("k"), issuer: "cloudops", ttl: time.Hour}
	tok, _ := s.sign("alice", "viewer", nil, time.Now().Add(time.Hour))

	s.revoke(tok, time.Now().Add(time.Hour))
	if !s.isRevoked(tok) {
		t.Fatal("revoke must initialise map and record entry")
	}
}

// ---------------------------------------------------------------- 权限矩阵

// 回归测试：登出后重新登录，必须拿到可用的新 token。
//
// 这条抓的是一个真实缺陷：签名是确定性的，没有 jti 时同一秒内
// 为同一用户重签会得到逐字节相同的 token —— 而那个 token 刚被登出，
// 于是「重新登录」等于把自己又锁在门外。修复方式是签发时注入随机 jti。
func TestSign_TokensAreUniqueAndReloginWorksAfterLogout(t *testing.T) {
	s := newTestServer()
	exp := time.Now().Add(time.Hour)

	t1, err := s.sign("alice", "developer", nil, exp)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	t2, _ := s.sign("alice", "developer", nil, exp)

	if t1 == t2 {
		t.Fatal("two signings of the same claims must not produce identical tokens (needs jti)")
	}

	// 登出 t1 后，t2 必须仍然可用
	c1, _ := s.verify(t1)
	s.revoke(t1, time.Unix(c1.Exp, 0))

	if _, err := s.verify(t1); err == nil {
		t.Fatal("revoked token must be rejected")
	}
	if _, err := s.verify(t2); err != nil {
		t.Fatalf("the other token must stay valid, got: %v", err)
	}
}

func TestRandomID_UniqueAndHex(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id := randomID()
		if len(id) != 32 {
			t.Fatalf("id should be 32 hex chars, got %d: %s", len(id), id)
		}
		if seen[id] {
			t.Fatalf("duplicate id generated: %s", id)
		}
		seen[id] = true
	}
}

func TestPermissionsHandler_ActionToRolesMapping(t *testing.T) {
	s := newTestServer()
	rec := httptest.NewRecorder()
	s.permissionsHandler(rec, httptest.NewRequest(http.MethodGet, "/api/v1/authz/permissions", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body struct {
		Roles        []string `json:"roles"`
		TotalActions int      `json:"total_actions"`
		Actions      []struct {
			Action string   `json:"action"`
			Roles  []string `json:"roles"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Roles) == 0 {
		t.Fatal("roles must not be empty")
	}
	if body.TotalActions != len(body.Actions) {
		t.Fatalf("total_actions %d != len(actions) %d", body.TotalActions, len(body.Actions))
	}
	// 反查矩阵必须与 rolePermissions 同源：每个 action 的 roles 都要真的拥有它
	for _, item := range body.Actions {
		if len(item.Roles) == 0 {
			t.Fatalf("action %q has no roles", item.Action)
		}
		for _, r := range item.Roles {
			if !rolePermissions[r][item.Action] {
				t.Fatalf("action %q claims role %q but rolePermissions disagrees", item.Action, r)
			}
		}
	}
}

func TestPermissionsHandler_RejectsNonGet(t *testing.T) {
	s := newTestServer()
	rec := httptest.NewRecorder()
	s.permissionsHandler(rec, httptest.NewRequest(http.MethodPost, "/api/v1/authz/permissions", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

// ---------------------------------------------------------------- logout / tokens HTTP

func TestLogoutHandler_RevokesAndIsIdempotent(t *testing.T) {
	s := newTestServer()
	tok, _ := s.sign("alice", "developer", []string{"cloudops-dev"}, time.Now().Add(time.Hour))

	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.logoutHandler(rec, req)
		return rec
	}

	first := do()
	if first.Code != http.StatusOK {
		t.Fatalf("first logout status = %d, body=%s", first.Code, first.Body.String())
	}
	if !s.isRevoked(tok) {
		t.Fatal("token must be revoked after logout")
	}

	// 重复登出：幂等成功，不报错
	second := do()
	if second.Code != http.StatusOK {
		t.Fatalf("second logout status = %d, want idempotent 200, body=%s", second.Code, second.Body.String())
	}
}

func TestLogoutHandler_MissingToken(t *testing.T) {
	s := newTestServer()
	rec := httptest.NewRecorder()
	s.logoutHandler(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestLogoutHandler_RejectsNonPost(t *testing.T) {
	s := newTestServer()
	rec := httptest.NewRecorder()
	s.logoutHandler(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/logout", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

// tokens 接口不能泄漏 token 原文。
func TestTokensHandler_DoesNotLeakRawToken(t *testing.T) {
	s := newTestServer()
	tok, _ := s.sign("alice", "developer", []string{"cloudops-dev"}, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/tokens", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.tokensHandler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, tok) {
		t.Fatal("response must not contain the raw token")
	}
	// 但要能标识当前 token
	if !strings.Contains(body, tokenFingerprint(tok)[:16]) {
		t.Fatalf("response should expose fingerprint prefix, got: %s", body)
	}
	if !strings.Contains(body, "alice") {
		t.Fatalf("response should include subject, got: %s", body)
	}
}
