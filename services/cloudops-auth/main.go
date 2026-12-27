// cloudops-auth —— CloudOps 平台统一认证与鉴权服务
//
// 目标：把"谁在操作、能操作什么"从各业务服务里抽出来，集中一层。
//
// 三重能力：
//  1. 登录发放 Bearer token（HMAC-SHA256 签名，无状态，不引第三方库）
//  2. 校验 token 并解出主体（subject / role / namespaces）
//  3. 简单 RBAC：按 role → 允许的 action 集合判定；业务服务通过 /api/v1/authz/check 查询
//
// 用户来源三选一，按优先级：
//   - AUTH_USERS 环境变量：`user:passhash:role:nss` 逗号分隔（passhash 为 sha256 hex）
//   - AUTH_USERS_FILE：同格式，每行一条
//   - 都没有 → 从 AUTH_BOOTSTRAP_USER/AUTH_BOOTSTRAP_PASSWORD 建一个 admin（仅便于首次启动）
//
// 零第三方依赖：HMAC + sha256 + base64 全在标准库。
package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const appName = "cloudops-auth"

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
	startedAt = time.Now()
)

type envelope map[string]any

// 角色 → 允许的 action 集合。action 用 `verb:resource` 形式，
// 例如 `read:pods`、`write:deployments`、`read:alerts`。
var rolePermissions = map[string]map[string]bool{
	"admin": {
		"read:*": true, "write:*": true, "admin:*": true,
	},
	"operator": {
		"read:*":            true,
		"write:pods":        true,
		"write:deployments": true,
		"write:builds":      true,
		"write:release":     true,
	},
	"developer": {
		"read:pods":         true,
		"read:deployments":  true,
		"read:pipelines":    true,
		"read:alerts":       true,
		"read:logs":         true,
		"write:builds":      true,
	},
	"viewer": {
		"read:*": true,
	},
}

type user struct {
	Name       string
	PassHash   string // sha256 hex of password
	Role       string
	Namespaces []string // 空表示全部
}

type server struct {
	mu     sync.RWMutex
	users  map[string]*user
	secret []byte
	ttl    time.Duration
	issuer string

	// revoked 是无状态 token 的吊销表：token 指纹 → 到期时刻。
	//
	// 为什么需要它：HMAC token 是自包含的，服务端不存会话，
	// 因此「登出」在纯无状态模型下无法生效 —— 只要 token 没过期就一直有效。
	// 不做吊销而让 /logout 返回 200，等于骗调用方（前端会以为已登出，
	// 实际 token 还能用 8 小时）。所以这里维护一个最小吊销表。
	//
	// 只存指纹不存原文：拿到内存快照也无法还原 token。
	// 记录到期时刻是为了能安全清理 —— 过期条目留着没有意义，
	// 因为 verify() 本身就会拒绝过期 token。
	//
	// 已知边界：进程重启后吊销表清空（内存态）。这是有意的取舍 ——
	// 落盘需要持久化依赖，而本服务刻意零第三方依赖。
	// 补偿手段是 token TTL 有限（默认 8h）。如需重启后仍生效，
	// 应换 AUTH_SECRET（会让所有 token 失效）。
	revoked map[string]time.Time
}

func main() {
	addr := env("HTTP_ADDR", ":8080")

	secret := strings.TrimSpace(os.Getenv("AUTH_SECRET"))
	if secret == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			logJSON("error", "secret_gen_failed", map[string]any{"error": err.Error()})
			os.Exit(1)
		}
		secret = hex.EncodeToString(b)
		logJSON("warn", "auth_secret_generated", map[string]any{
			"note": "AUTH_SECRET 未设置，本次启动随机生成；进程重启后所有旧 token 失效。生产请显式设置。",
		})
	}

	ttl := 8 * time.Hour
	if v := os.Getenv("AUTH_TOKEN_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			ttl = d
		}
	}

	s := &server{
		users:   map[string]*user{},
		secret:  []byte(secret),
		ttl:     ttl,
		issuer:  env("AUTH_ISSUER", "cloudops"),
		revoked: map[string]time.Time{},
	}
	s.loadUsers()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/api/healthz", healthzHandler)
	mux.HandleFunc("/api/readyz", readyzHandler)
	mux.HandleFunc("/api/v1/version", versionHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/api/v1/auth/login", s.loginHandler)
	mux.HandleFunc("/api/v1/auth/verify", s.verifyHandler)
	mux.HandleFunc("/api/v1/auth/me", s.meHandler)
	mux.HandleFunc("/api/v1/auth/users", s.usersHandler)
	mux.HandleFunc("/api/v1/auth/logout", s.logoutHandler)
	mux.HandleFunc("/api/v1/auth/tokens", s.tokensHandler)
	mux.HandleFunc("/api/v1/authz/check", s.authzCheckHandler)
	mux.HandleFunc("/api/v1/authz/roles", s.rolesHandler)
	mux.HandleFunc("/api/v1/authz/permissions", s.permissionsHandler)
	mux.HandleFunc("/", notFoundHandler)

	logJSON("info", "service_starting", map[string]any{
		"addr": addr, "version": version, "users": len(s.users), "token_ttl": ttl.String(),
	})

	// 吊销表 GC：每 10 分钟清理一次已过期条目。
	// 没有它，每次 logout 都会留一条永不释放的记录，
	// 长时间运行的服务会缓慢泄漏内存。
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for range t.C {
			s.gcRevoked()
		}
	}()

	if err := http.ListenAndServe(addr, requestLogger(mux)); err != nil {
		logJSON("error", "service_stopped", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

// loadUsers 支持三种配置来源，按优先级依次尝试。
func (s *server) loadUsers() {
	add := func(line string) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			return
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			logJSON("warn", "user_line_invalid", map[string]any{"line": parts[0]})
			return
		}
		name, passHash, role := parts[0], parts[1], parts[2]
		var nss []string
		if len(parts) >= 4 && parts[3] != "" {
			for _, n := range strings.Split(parts[3], "|") {
				if v := strings.TrimSpace(n); v != "" {
					nss = append(nss, v)
				}
			}
		}
		if _, ok := rolePermissions[role]; !ok {
			logJSON("warn", "user_role_unknown", map[string]any{"user": name, "role": role})
			return
		}
		s.users[name] = &user{Name: name, PassHash: passHash, Role: role, Namespaces: nss}
	}

	inline := strings.TrimSpace(os.Getenv("AUTH_USERS"))
	if inline != "" {
		// 允许用 `;` 或换行分隔，避免与密码里的 `:` 冲突
		for _, line := range strings.FieldsFunc(inline, func(r rune) bool { return r == ';' || r == '\n' }) {
			add(line)
		}
	}

	if file := strings.TrimSpace(os.Getenv("AUTH_USERS_FILE")); file != "" {
		if b, err := os.ReadFile(file); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				add(line)
			}
		} else {
			logJSON("warn", "users_file_unreadable", map[string]any{"file": file, "error": err.Error()})
		}
	}

	if len(s.users) == 0 {
		bootUser := env("AUTH_BOOTSTRAP_USER", "admin")
		bootPass := env("AUTH_BOOTSTRAP_PASSWORD", "")
		if bootPass == "" {
			logJSON("warn", "no_users_configured", map[string]any{
				"hint": "设置 AUTH_USERS 或 AUTH_USERS_FILE；否则服务启动后无法登录",
			})
			return
		}
		s.users[bootUser] = &user{
			Name:     bootUser,
			PassHash: sha256Hex(bootPass),
			Role:     "admin",
		}
		logJSON("warn", "bootstrap_admin_created", map[string]any{"user": bootUser})
	}
}

// ------------------------------------------------------------------ 登录/校验

func (s *server) loginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "username_and_password_required"})
		return
	}

	s.mu.RLock()
	u, ok := s.users[req.Username]
	s.mu.RUnlock()

	// 无论用户是否存在都做一次常数时间比较，避免用响应时间枚举用户名
	got := sha256Hex(req.Password)
	want := "0000000000000000000000000000000000000000000000000000000000000000"
	if ok {
		want = u.PassHash
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 || !ok {
		logJSON("warn", "login_failed", map[string]any{"user": req.Username, "remote": r.RemoteAddr})
		writeJSON(w, http.StatusUnauthorized, envelope{"error": "invalid_credentials"})
		return
	}

	exp := time.Now().Add(s.ttl)
	token, err := s.sign(u.Name, u.Role, u.Namespaces, exp)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, envelope{"error": "token_sign_failed"})
		return
	}
	logJSON("info", "login_ok", map[string]any{"user": u.Name, "role": u.Role, "remote": r.RemoteAddr})
	writeJSON(w, http.StatusOK, envelope{
		"token":      token,
		"token_type": "Bearer",
		"expires_at": exp.UTC().Format(time.RFC3339),
		"expires_in": int64(s.ttl.Seconds()),
		"user":       s.userView(u),
		"permissions": permissionsOf(u.Role),
	})
}

func (s *server) verifyHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		// 支持 body 里带 token，便于业务服务转发校验
		var req struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err == nil && req.Token != "" {
			s.doVerify(w, req.Token)
			return
		}
		s.doVerify(w, bearerToken(r))
	case http.MethodGet:
		s.doVerify(w, bearerToken(r))
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (s *server) doVerify(w http.ResponseWriter, token string) {
	claims, err := s.verify(token)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, envelope{"valid": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, envelope{
		"valid":       true,
		"subject":     claims.Sub,
		"role":        claims.Role,
		"namespaces":  claims.NSS,
		"expires_at":  time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339),
		"permissions": permissionsOf(claims.Role),
	})
}

func (s *server) meHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	claims, err := s.verify(bearerToken(r))
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, envelope{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, envelope{
		"subject":     claims.Sub,
		"role":        claims.Role,
		"namespaces":  claims.NSS,
		"expires_at":  time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339),
		"permissions": permissionsOf(claims.Role),
	})
}

// usersHandler 只返回用户名与角色，绝不返回密码哈希。
func (s *server) usersHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	s.mu.RLock()
	names := make([]string, 0, len(s.users))
	for n := range s.users {
		names = append(names, n)
	}
	sort.Strings(names)
	views := make([]envelope, 0, len(names))
	for _, n := range names {
		views = append(views, s.userView(s.users[n]))
	}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, envelope{"total": len(views), "users": views})
}

// ---------------------------------------------------------------- 吊销与登出

// tokenFingerprint 取 token 的 sha256 前 16 字节十六进制。
//
// 为什么不直接存 token：内存快照 / 日志泄漏时，指纹无法反推出可用 token。
// 为什么不存完整 sha256：16 字节（128 bit）对本场景的碰撞风险已经足够，
// 且吊销表条目更小。token 本身是 HMAC 签名过的，攻击者无法构造
// 「相同指纹但不同内容」的 token。
func tokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// isRevoked 判断 token 是否在吊销表中尚未过期。
func (s *server) isRevoked(token string) bool {
	fp := tokenFingerprint(token)
	s.mu.RLock()
	exp, ok := s.revoked[fp]
	s.mu.RUnlock()
	if !ok {
		return false
	}
	// 条目已过期：token 本就会因 exp 被拒，这里顺手清掉避免表无限增长
	if time.Now().After(exp) {
		s.mu.Lock()
		delete(s.revoked, fp)
		s.mu.Unlock()
		return false
	}
	return true
}

// revoke 把 token 加入吊销表，保留到它原本的到期时刻。
func (s *server) revoke(token string, exp time.Time) {
	fp := tokenFingerprint(token)
	s.mu.Lock()
	// 正常启动路径已在 main 里初始化，这里兜底是为了
	// 让直接构造 server 的调用方（测试、将来可能的嵌入用法）不会 panic。
	if s.revoked == nil {
		s.revoked = map[string]time.Time{}
	}
	s.revoked[fp] = exp
	s.mu.Unlock()
}

// gcRevoked 清理已过期条目。吊销表只在内存，长时间运行必须主动回收，
// 否则每次登出都会留一条永不释放的记录。
func (s *server) gcRevoked() {
	now := time.Now()
	s.mu.Lock()
	for fp, exp := range s.revoked {
		if now.After(exp) {
			delete(s.revoked, fp)
		}
	}
	s.mu.Unlock()
}

// logoutHandler 实现真正的登出：把当前 token 加入吊销表。
//
// 语义说明：无状态 token 的登出只能做到「服务端不再接受这个 token」，
// 无法回收已经泄漏到别处的副本。调用方仍应主动丢弃本地 token。
func (s *server) logoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	token := bearerToken(r)
	if token == "" {
		writeJSON(w, http.StatusUnauthorized, envelope{"error": "missing token"})
		return
	}
	claims, err := s.verify(token)
	if err != nil {
		// 已经无效的 token 再登出一次不算错误，幂等返回成功，
		// 避免前端重复点击登出时报错。
		writeJSON(w, http.StatusOK, envelope{
			"revoked": false,
			"reason":  "token already invalid: " + err.Error(),
		})
		return
	}
	exp := time.Unix(claims.Exp, 0)
	s.revoke(token, exp)
	writeJSON(w, http.StatusOK, envelope{
		"revoked":     true,
		"subject":     claims.Sub,
		"revoked_until": exp.UTC().Format(time.RFC3339),
		"note":        "该 token 在到期前不再被接受；请同时丢弃本地副本",
	})
}

// tokensHandler 展示当前 token 的元信息与吊销表概况。
//
// 刻意不返回 token 原文或签名，只给指纹前缀，便于运维核对
// 「某个 token 是否已登出」而不泄露凭证。
func (s *server) tokensHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	token := bearerToken(r)

	var current envelope
	if token != "" {
		if claims, err := s.verify(token); err == nil {
			fp := tokenFingerprint(token)
			current = envelope{
				"fingerprint": fp[:16],
				"subject":     claims.Sub,
				"role":        claims.Role,
				"namespaces":  claims.NSS,
				"issued_at":   time.Unix(claims.Iat, 0).UTC().Format(time.RFC3339),
				"expires_at":  time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339),
				"issuer":      claims.Iss,
			}
		} else {
			current = envelope{"valid": false, "error": err.Error()}
		}
	}

	// 吊销表概况：只给数量与最近到期时间，不列全部指纹
	s.mu.RLock()
	n := len(s.revoked)
	var latest time.Time
	for _, exp := range s.revoked {
		if exp.After(latest) {
			latest = exp
		}
	}
	s.mu.RUnlock()

	revokedInfo := envelope{"count": n}
	if n > 0 {
		revokedInfo["latest_expiry"] = latest.UTC().Format(time.RFC3339)
	}

	writeJSON(w, http.StatusOK, envelope{
		"current":         current,
		"revoked":         revokedInfo,
		"ttl_seconds":     int64(s.ttl.Seconds()),
		"issuer":          s.issuer,
		"note":            "无状态 token；logout 通过吊销表生效，进程重启后吊销表清空",
	})
}

// ---------------------------------------------------------------- 鉴权判定

func (s *server) authzCheckHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Token     string `json:"token"`
		Action    string `json:"action"`    // 如 read:pods
		Namespace string `json:"namespace"` // 可空
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.Token == "" {
		req.Token = bearerToken(r)
	}
	claims, err := s.verify(req.Token)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, envelope{"allowed": false, "error": err.Error()})
		return
	}
	allowed, reason := allow(claims.Role, claims.NSS, req.Action, req.Namespace)
	status := http.StatusOK
	if !allowed {
		status = http.StatusForbidden
	}
	writeJSON(w, status, envelope{
		"allowed":   allowed,
		"subject":   claims.Sub,
		"role":      claims.Role,
		"action":    req.Action,
		"namespace": req.Namespace,
		"reason":    reason,
	})
}

func (s *server) rolesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	names := make([]string, 0, len(rolePermissions))
	for n := range rolePermissions {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]envelope, 0, len(names))
	for _, n := range names {
		out = append(out, envelope{"role": n, "permissions": permissionsOf(n)})
	}
	writeJSON(w, http.StatusOK, envelope{"roles": out})
}

// permissionsHandler 返回完整的「角色 → 权限」矩阵。
//
// 与 /authz/roles 的区别：roles 是逐角色列表（适合前端下拉），
// permissions 是按 action 反查「哪些角色能做这件事」（适合排查
// 「为什么这个用户点不了删除」）。两者数据同源，视图不同。
func (s *server) permissionsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	// action -> 拥有它的角色列表
	byAction := map[string][]string{}
	for role, perms := range rolePermissions {
		for p := range perms {
			byAction[p] = append(byAction[p], role)
		}
	}
	actions := make([]string, 0, len(byAction))
	for a := range byAction {
		actions = append(actions, a)
	}
	sort.Strings(actions)

	items := make([]envelope, 0, len(actions))
	for _, a := range actions {
		roles := byAction[a]
		sort.Strings(roles)
		items = append(items, envelope{"action": a, "roles": roles})
	}

	roles := make([]string, 0, len(rolePermissions))
	for n := range rolePermissions {
		roles = append(roles, n)
	}
	sort.Strings(roles)

	writeJSON(w, http.StatusOK, envelope{
		"roles":       roles,
		"total_actions": len(items),
		"actions":     items,
	})
}

// allow 实现「角色权限 + 命名空间边界」两段判定。
func allow(role string, nss []string, action, namespace string) (bool, string) {
	perms, ok := rolePermissions[role]
	if !ok {
		return false, "unknown role: " + role
	}
	verb := action
	if i := strings.Index(action, ":"); i > 0 {
		verb = action[:i]
	}
	// 命名空间边界：用户被限定在若干 ns 时，跨 ns 的请求一律拒绝
	if namespace != "" && len(nss) > 0 {
		found := false
		for _, n := range nss {
			if n == namespace {
				found = true
				break
			}
		}
		if !found {
			return false, "namespace " + namespace + " not in allowed list"
		}
	}
	if perms["admin:*"] {
		return true, "role admin has admin:*"
	}
	if perms[action] {
		return true, "exact match " + action
	}
	if perms[verb+":*"] {
		return true, "wildcard match " + verb + ":*"
	}
	return false, "role " + role + " lacks " + action
}

// ------------------------------------------------------------------ token 实现

type claims struct {
	Sub  string   `json:"sub"`
	Role string   `json:"role"`
	NSS  []string `json:"nss,omitempty"`
	Exp  int64    `json:"exp"`
	Iat  int64    `json:"iat"`
	Iss  string   `json:"iss"`
	// Jti 是每个 token 的唯一标识。
	//
	// 为什么必须有：签名是确定性的（同一密钥 + 同一 payload → 同一 token）。
	// 没有随机成分时，同一秒内为同一用户重新登录会签出与原 token
	// 逐字节相同的字符串。而吊销表按 token 指纹记账，于是「登出后马上
	// 重新登录」会拿到一个仍在吊销表里的 token，表现为登录成功但立刻
	// 401 —— 这个 bug 正是单元测试抓出来的。
	//
	// 加一个随机 jti 后，每次签发的 token 都不相同，重新登录必然拿到
	// 未被吊销的新 token；吊销也只影响被登出的那一个。
	Jti string `json:"jti,omitempty"`
}

// sign 生成 `base64url(payload).base64url(hmac)` 形式 token。
func (s *server) sign(sub, role string, nss []string, exp time.Time) (string, error) {
	c := claims{
		Sub: sub, Role: role, NSS: nss,
		Exp: exp.Unix(), Iat: time.Now().Unix(), Iss: s.issuer,
		Jti: randomID(),
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return body + "." + sig, nil
}

// randomID 生成 128 bit 随机标识，用作 token 的 jti。
//
// 取随机失败时退化为时间戳计数：宁可 token 唯一性略降，
// 也不能让登录直接失败（登录链路不该被一个随机源问题打死）。
var idCounter uint64

func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t%d-%d", time.Now().UnixNano(), atomic.AddUint64(&idCounter, 1))
	}
	return hex.EncodeToString(b[:])
}

func (s *server) verify(token string) (*claims, error) {
	token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
	if token == "" {
		return nil, fmt.Errorf("missing token")
	}

	// 先查吊销表。放在解析之前，吊销的 token 不必再做 HMAC 校验，
	// 也避免「已登出的 token 仍能通过签名校验」这种令人困惑的中间状态。
	if s.isRevoked(token) {
		return nil, fmt.Errorf("token revoked")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed token")
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(parts[0]))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[1])) != 1 {
		return nil, fmt.Errorf("bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("bad payload")
	}
	var c claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("bad claims")
	}
	if c.Exp > 0 && time.Now().Unix() > c.Exp {
		return nil, fmt.Errorf("token expired")
	}
	return &c, nil
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return r.Header.Get("X-Auth-Token")
	}
	return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
}

// ------------------------------------------------------------------ helpers

func (s *server) userView(u *user) envelope {
	return envelope{
		"username":   u.Name,
		"role":       u.Role,
		"namespaces": u.Namespaces,
	}
}

func permissionsOf(role string) []string {
	perms, ok := rolePermissions[role]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(perms))
	for p := range perms {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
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
		"service":    appName,
		"version":    version,
		"commit":     commit,
		"build_time": buildTime,
		"uptime_sec": int64(time.Since(startedAt).Seconds()),
	})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, "# HELP cloudops_auth_info Build information.\n# TYPE cloudops_auth_info gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_auth_info{version=%q} 1\n", version)
	_, _ = fmt.Fprintf(w, "# HELP cloudops_auth_uptime_seconds Uptime in seconds.\n# TYPE cloudops_auth_uptime_seconds gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_auth_uptime_seconds %.0f\n", time.Since(startedAt).Seconds())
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
			"method":      r.Method,
			"path":        r.URL.Path,
			"status":      rec.status,
			"duration_ms": time.Since(start).Milliseconds(),
		})
	})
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
	_ = strconv.Itoa
	return fallback
}
