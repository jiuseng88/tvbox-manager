package api

import (
	"net"
	"net/http"
	"strings"
	"time"

	"tvbox-manager/internal/model"
	"tvbox-manager/internal/store"
)

// 登录与会话。
//
// 旧行为：前端把「访问令牌」原样存进 localStorage 与 Cookie，服务端每次直接比字符串，
// 令牌不变就永远有效，没有过期概念。
//
// 新行为：登录时用令牌换一个会话 ID（s_ 前缀），服务端记录过期时间；
// 之后浏览器只持有会话 ID。有效期由配置 sessionTTLHours 决定（0 = 永久）。
//
// 兼容性：原始令牌仍然可以直接当 X-Token / ?token= 用（脚本、自动化、/sub/all），
// 这条路径不设过期——能拿到原始令牌就等于掌握最高权限，靠它控过期没有意义。

const maxUserAgentLen = 200

// handleLogin POST /api/login —— 用访问令牌换取会话。
func (a *API) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	cfg := a.st.Config()
	token := strings.TrimSpace(req.Token)

	// 未设令牌（无鉴权模式）时不再校验：此时没有任何秘密可验，
	// 但照样签发会话，让 /tv 的 Cookie 路径与后台保持一致。
	if cfg.Token != "" && !tokenMatch(token, cfg.Token) {
		writeErr(w, http.StatusUnauthorized, 401, "访问令牌不正确")
		return
	}

	ttl := time.Duration(cfg.SessionTTLHours) * time.Hour // <=0 表示永久
	sess, err := a.st.CreateSession(ttl, clientIP(r), truncateUA(r.UserAgent()))
	if err != nil {
		serverError(w, err)
		return
	}
	setSessionCookie(w, sess.ID, ttl)
	ok(w, map[string]interface{}{
		"token":     sess.ID,
		"expiresAt": sess.ExpiresAt, // null = 永久
		"ttlHours":  cfg.SessionTTLHours,
	})
}

// handleLogout POST /api/logout —— 注销当前会话（不需要鉴权：已经失效的会话也该能"退出"）。
func (a *API) handleLogout(w http.ResponseWriter, r *http.Request) {
	if id := tokenFromRequest(r); strings.HasPrefix(id, store.SessionPrefix) {
		_ = a.st.DeleteSession(id)
	}
	clearSessionCookie(w)
	ok(w, map[string]string{"msg": "已退出登录"})
}

// tokenOK 判定请求携带的凭据是否有效。raw 来自 X-Token / Bearer / ?token= / Cookie。
func (a *API) tokenOK(raw string, cfg model.Config) bool {
	if raw == "" {
		return false
	}
	// 无鉴权模式：没设令牌，一切放行
	if cfg.Token == "" {
		return true
	}
	// 会话 ID：查表 + 判过期（过期的顺手删掉）
	if strings.HasPrefix(raw, store.SessionPrefix) {
		return a.st.SessionValid(raw)
	}
	// 原始令牌：自动化脚本与外部调用的老路径，不设过期
	return tokenMatch(raw, cfg.Token)
}

// setSessionCookie 下发登录 Cookie。
// HttpOnly：这个 Cookie 只给浏览器导航与 /tv/ 静态资源带，前端后台用的是 X-Token，
// 不需要 JS 读它——设成 HttpOnly 可以挡掉 XSS 直接偷会话。
func setSessionCookie(w http.ResponseWriter, id string, ttl time.Duration) {
	maxAge := store.MaxCookieAge
	if ttl > 0 {
		maxAge = int(ttl / time.Second)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    id,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// clientIP 取对端地址（X-Forwarded-For 可伪造，仅作会话展示用，不参与鉴权）。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func truncateUA(ua string) string {
	if len(ua) > maxUserAgentLen {
		return ua[:maxUserAgentLen]
	}
	return ua
}
