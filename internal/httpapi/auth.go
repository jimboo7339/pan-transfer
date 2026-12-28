package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"pan-transfer/internal/domain"
	"pan-transfer/internal/secret"
)

// Session lifetime and cookie policy.
const (
	sessionTTL = 30 * 24 * time.Hour

	// cookieName is the HttpOnly fallback for browsers. The SPA keeps its own
	// copy of the token in localStorage and sends it via Authorization, because
	// a pure-cookie design cannot be CSRF-proof without an extra token round trip.
	cookieName = "pt_session"

	// loginMaxFailures / loginLockWindow bound password guessing. Four digits of
	// PIN is a realistic choice for a home NAS panel, so brute force must be
	// rate-limited rather than merely "slow".
	loginMaxFailures = 5
	loginLockWindow  = 5 * time.Minute
)

// signSession issues "<expiry>.<hmac>" where the MAC covers the session version
// and expiry. Bumping the version (password change / explicit revoke) invalidates
// every outstanding token, which is what makes logout and credential rotation
// actually take effect.
func (s *Server) signSession(expiry int64) string {
	mac := hmac.New(sha256.New, []byte(s.secretKey()))
	fmt.Fprintf(mac, "session:%d:%s", expiry, s.sessionVersion(sessionCtx))
	return fmt.Sprintf("%d.%s", expiry, hex.EncodeToString(mac.Sum(nil)))
}

// sessionCtx is the context used for signing outside a request (login/logout).
var sessionCtx = context.Background()

func (s *Server) ctxForSigning() context.Context { return sessionCtx }

// sessionVersion reads the generation counter mixed into every token signature.
// Cached by the Server to avoid a DB hit per request; explicitly refreshed by
// bumpSessionVersion after a password change or logout-all.
func (s *Server) sessionVersion(ctx context.Context) string {
	s.versionMu.RLock()
	v := s.sessionVer
	s.versionMu.RUnlock()
	if v != "" {
		return v
	}
	v, _ = s.currentStore().GetSetting(ctx, "session_version")
	if v == "" {
		v = "1"
		_ = s.currentStore().SetSetting(ctx, "session_version", v)
	}
	s.versionMu.Lock()
	s.sessionVer = v
	s.versionMu.Unlock()
	return v
}

// bumpSessionVersion invalidates every issued token (password change, revoke-all).
func (s *Server) bumpSessionVersion(ctx context.Context) {
	next := fmt.Sprintf("%d", time.Now().UnixNano())
	if err := s.currentStore().SetSetting(ctx, "session_version", next); err != nil {
		s.deps.Log.Warn("递增会话版本失败", "err", err)
		return
	}
	s.versionMu.Lock()
	s.sessionVer = next
	s.versionMu.Unlock()
}

// verifySession validates signature, expiry and revocation generation.
func (s *Server) verifySession(ctx context.Context, token string) bool {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return false
	}
	var expiry int64
	if _, err := fmt.Sscanf(parts[0], "%d", &expiry); err != nil {
		return false
	}
	if time.Now().Unix() > expiry {
		return false
	}
	return hmac.Equal([]byte(s.signSession(expiry)), []byte(token))
}

// checkAuth authenticates a request.
//
// Note: the previous version also accepted ?token=..., which leaked session
// tokens into reverse-proxy access logs, shell history and Referer headers. It
// is deliberately gone — the SPA sends Authorization: Bearer, and the browser
// fallback uses the HttpOnly cookie.
//
// Bearer 先于 Origin 校验：SPA 把 token 放在 localStorage 并显式写入
// Authorization 头，第三方页面既读不到它，也无法让浏览器自动附带这个头，
// 因此 Bearer 请求天然免疫 CSRF。反代 + 公网域名场景下后端收到的 Host
// 与浏览器 Origin 不一致，不应误伤 Bearer 请求（用户无需配置白名单）。
// 只有 HttpOnly Cookie 兜底路径才依赖 Origin 校验防 CSRF。
func (s *Server) checkAuth(r *http.Request) error {
	ctx := r.Context()
	if !s.authEnabled(ctx) {
		return nil
	}
	// 显式带了 Bearer 但已失效：直接要求重新登录，不要再走 Origin 校验，
	// 否则用户会看到误导性的「跨站请求被拒绝」而不是「会话已过期」。
	if bearer := bearerToken(r); bearer != "" {
		if s.verifySession(ctx, bearer) {
			return nil
		}
		return domain.Errorf(domain.CodeAuthExpired, "未登录或会话已过期")
	}
	if !s.originAllowed(r) {
		return s.crossOriginError(r)
	}
	token := ""
	if c, err := r.Cookie(cookieName); err == nil {
		token = c.Value
	}
	if token != "" && s.verifySession(ctx, token) {
		return nil
	}
	return domain.Errorf(domain.CodeAuthExpired, "未登录或会话已过期")
}

// bearerToken 提取显式 Authorization: Bearer 会话，没有则返回空串。
func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(auth, "Bearer ")
}

// originAllowed rejects cross-site browser requests (CSRF protection for the
// HttpOnly cookie fallback path).
//
// 浏览器在跨域请求里会自动带 Origin，但 Origin 必须与后端看到的 Host 比对；
// 反代改写 Host（公网域名 → 内网容器地址）时这个比对会误伤同源请求。
// Fetch Metadata 头由浏览器强制设置、页面 JS 无法覆写，且反代不会改写：
// Sec-Fetch-Site: same-origin 是最可靠的同源信号，优先采信。
// 非浏览器 / 旧浏览器（无 Sec-Fetch-Site）继续按 Origin 与白名单判定。
func (s *Server) originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	site := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	// same-origin：浏览器确认请求来自同一站点，不受反代 Host 改写影响。
	// same-site 不放行（同一 eTLD+1 下的不同子域仍可能是不同应用）。
	if site == "same-origin" {
		return true
	}
	// 跨站信号明确时立即拒绝，避免依赖反代后的 Host 比对。
	if site != "" && site != "none" {
		s.deps.Log.Warn("拒绝跨站请求", "origin", origin, "host", r.Host, "site", site, "path", r.URL.Path)
		return false
	}
	if origin == "" {
		return true
	}
	host := r.Host
	// 与 clientKey 一致：X-Forwarded-Host 也是客户端可伪造的头，
	// 只有显式配置可信代理（PAN_TRANSFER_TRUST_PROXY=1）时才采信，
	// 且取最右侧（离本服务最近的一跳，由自己的反代写入）。
	// 早先无条件采信：直接暴露公网时攻击者伪造该头即可让任意 Origin
	// 被判为同源，绕过 CSRF 防护。
	if s.trustProxy() {
		if h := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); h != "" {
			parts := strings.Split(h, ",")
			if v := strings.TrimSpace(parts[len(parts)-1]); v != "" {
				host = v
			}
		}
	}
	if origin == "http://"+host || origin == "https://"+host {
		return true
	}
	// Behind a reverse proxy the browser may see a different public origin than
	// the Host the app received. Honour a configured allowlist in that case.
	if s.originInAllowlist(origin) {
		return true
	}
	s.deps.Log.Warn("拒绝跨站请求", "origin", origin, "host", host, "path", r.URL.Path)
	return false
}

// originInAllowlist 比对 PAN_TRANSFER_ALLOWED_ORIGINS（逗号分隔的完整 Origin，
// 含协议与端口），容忍条目两端空格与末尾斜杠。
func (s *Server) originInAllowlist(origin string) bool {
	for _, o := range strings.Split(s.allowedOrigins(), ",") {
		o = strings.TrimSuffix(strings.TrimSpace(o), "/")
		if o != "" && o == origin {
			return true
		}
	}
	return false
}

// crossOriginError 给出可操作的 403 文案，而不是干巴巴一句"跨站请求被拒绝"。
//
// 反代 + 公网域名场景（PAN_TRANSFER_ALLOWED_ORIGINS 未配）是最高频的误伤：
// 用户能打开页面、能登录，却在每个 POST 上撞 403，看日志才知道 Origin 不匹配。
// 这里只回显浏览器自己发来的 Origin（不含内部 Host/代理拓扑），不泄露服务端信息。
func (s *Server) crossOriginError(r *http.Request) error {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !s.originInAllowlist(origin) {
		return domain.Errorf(domain.CodePermissionDenied,
			"跨站请求被拒绝：Origin %s 不在允许列表中，请设置 PAN_TRANSFER_ALLOWED_ORIGINS=%s 后重启服务",
			origin, origin)
	}
	return domain.Errorf(domain.CodePermissionDenied, "跨站请求被拒绝")
}

// allowedOrigins returns the optional extra-origin allowlist.
func (s *Server) allowedOrigins() string { return s.deps.AllowedOrigins }

// setSessionCookie writes the browser session cookie.
//
// HttpOnly keeps it away from any XSS payload; SameSite=Strict closes the CSRF
// window even if originAllowed is ever loosened; Secure is enabled whenever the
// request arrived over TLS, or when PAN_TRANSFER_SECURE_COOKIE=1 forces it on
// (correct for a TLS-terminating reverse proxy).
func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	secure := strings.EqualFold(strings.TrimSpace(s.deps.ForceSecureCookie), "1") ||
		r.TLS != nil ||
		strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(sessionTTL / time.Second),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// ---------- login rate limiting ----------

type loginAttempt struct {
	count    int
	firstAt  time.Time
	lockedTo time.Time
}

// loginLimiter throttles password guesses per client address.
type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string]*loginAttempt
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{attempts: map[string]*loginAttempt{}}
}

// allow reports whether a login attempt may proceed.
func (l *loginLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.attempts[key]
	if !ok {
		return true
	}
	if now.Before(a.lockedTo) {
		return false
	}
	if now.Sub(a.firstAt) > loginLockWindow {
		delete(l.attempts, key)
	}
	return true
}

// recordFailure counts a failed attempt and locks the key when it exceeds the
// threshold within the window.
func (l *loginLimiter) recordFailure(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.attempts[key]
	if !ok || now.Sub(a.firstAt) > loginLockWindow {
		a = &loginAttempt{firstAt: now}
		l.attempts[key] = a
	}
	a.count++
	if a.count >= loginMaxFailures {
		a.lockedTo = now.Add(loginLockWindow)
		a.count = 0
		a.firstAt = now
	}
	// 顺带清理过期项：allow() 只清理"被查询的那个 key"，
	// 而这里才是不断插入新 key 的地方。不清理的话 attempts 无界增长，
	// 配合伪造 XFF 可以直接把进程内存打爆。
	l.sweepExpiredLocked(now)
}

// sweepExpiredLocked 丢弃已过期且不在锁定期的条目。调用方必须持锁。
func (l *loginLimiter) sweepExpiredLocked(now time.Time) {
	for k, a := range l.attempts {
		if now.Before(a.lockedTo) {
			continue // 还在锁定期，保留
		}
		if now.Sub(a.firstAt) > loginLockWindow {
			delete(l.attempts, k)
		}
	}
}

// reset clears the counter after a successful login.
func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	delete(l.attempts, key)
	l.mu.Unlock()
}

// clientKey 标识一个登录调用方，用于失败计数限流。
//
// 安全要点：默认**只信 r.RemoteAddr**，不解析 X-Forwarded-For / X-Real-Ip。
//
// 原因：这两个头是客户端可以任意伪造的。攻击者每次请求换一个随机
// X-Forwarded-For，loginLimiter 的 key 每次都不同，
// loginMaxFailures=5 的锁定完全失效 → 4 位数字口令可被高速爆破。
//
// 只有在**显式配置了可信代理**（PAN_TRANSFER_TRUST_PROXY=1）时才解析，
// 且取最右侧的值（最右侧是离本服务最近的那一跳，由自己的反代写入）。
// 直接暴露公网时（无反代）保留默认的 RemoteAddr，是最安全的。
func (s *Server) clientKey(r *http.Request) string {
	if !s.trustProxy() {
		return hostOnly(r.RemoteAddr)
	}
	// 可信代理场景：取 XFF 最右侧（最近一跳），而不是最左侧。
	if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); fwd != "" {
		parts := strings.Split(fwd, ",")
		if v := strings.TrimSpace(parts[len(parts)-1]); v != "" {
			return v
		}
	}
	if rip := strings.TrimSpace(r.Header.Get("X-Real-Ip")); rip != "" {
		return rip
	}
	return hostOnly(r.RemoteAddr)
}

// trustProxy 返回是否信任反代写入的客户端地址头。
func (s *Server) trustProxy() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("PAN_TRANSFER_TRUST_PROXY")), "1")
}

// hostOnly 从 "ip:port" 中取出 host。
//
// 用 net.SplitHostPort 而不是 strings.LastIndex(":")：
// 后者对无端口的 IPv6（如 "[::1]" 或 "::1"）会截错，
// 结果是所有 IPv6 客户端共用同一个限流 key。
func hostOnly(addr string) string {
	addr = strings.TrimSpace(addr)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// ---------- password hashing ----------

// hashPassword hashes a new password with Argon2id.
func (s *Server) hashPassword(pwd string) string {
	h, err := secret.HashPassword(pwd)
	if err != nil {
		// Argon2id needs a CSPRNG for the salt; failing closed is correct.
		s.deps.Log.Error("密码哈希失败", "err", err)
		return ""
	}
	return h
}

// verifyPassword checks a candidate password against a stored hash, accepting the
// legacy unstretched SHA-256 format so existing installs can still log in.
func verifyPassword(stored, candidate string) bool {
	return secret.VerifyPassword(stored, candidate)
}
