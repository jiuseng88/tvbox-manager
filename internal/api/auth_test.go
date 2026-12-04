package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 登录 → 拿会话 → 会话可访问 → 注销后失效；原始令牌直通保持兼容
func TestLoginSessionFlow(t *testing.T) {
	e := newEnv(t)

	// 错误令牌不给会话
	if code, _ := e.do("POST", "/api/login", "", `{"token":"wrong"}`, "application/json"); code != 401 {
		t.Fatalf("错误令牌应 401，实际 %d", code)
	}
	// 空令牌也不给（已设置令牌时）
	if code, _ := e.do("POST", "/api/login", "", `{"token":""}`, "application/json"); code != 401 {
		t.Fatalf("空令牌应 401，实际 %d", code)
	}

	// 正确令牌换取会话
	code, body := e.do("POST", "/api/login", "", `{"token":"`+e.token+`"}`, "application/json")
	if code != 200 {
		t.Fatalf("登录失败: %d %s", code, body)
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Token     string  `json:"token"`
			ExpiresAt *string `json:"expiresAt"`
			TTLHours  int     `json:"ttlHours"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("响应解析失败: %v %s", err, body)
	}
	sid := resp.Data.Token
	if !strings.HasPrefix(sid, "s_") {
		t.Fatalf("会话 ID 应带 s_ 前缀，实际 %q", sid)
	}
	if resp.Data.ExpiresAt == nil {
		t.Fatal("默认 6 小时会话应返回 expiresAt")
	}
	if resp.Data.TTLHours != 6 {
		t.Fatalf("默认有效期应为 6 小时，实际 %d", resp.Data.TTLHours)
	}

	// 会话可以访问受保护接口
	if code, _ := e.do("GET", "/api/sources", sid, "", ""); code != 200 {
		t.Fatalf("会话应能访问 /api/sources，实际 %d", code)
	}
	// 原始令牌仍可直接用（脚本/自动化老路径）
	if code, _ := e.do("GET", "/api/sources", e.token, "", ""); code != 200 {
		t.Fatalf("原始令牌应仍然可用，实际 %d", code)
	}
	// 伪造的会话 ID 不行
	if code, _ := e.do("GET", "/api/sources", "s_forged", "", ""); code != 401 {
		t.Fatalf("伪造会话应 401，实际 %d", code)
	}

	// 注销后会话立即失效
	if code, _ := e.do("POST", "/api/logout", sid, "", ""); code != 200 {
		t.Fatalf("注销失败: %d", code)
	}
	if code, _ := e.do("GET", "/api/sources", sid, "", ""); code != 401 {
		t.Fatalf("注销后会话应 401，实际 %d", code)
	}
}

// 登录响应要下发 Cookie（/tv 页面靠它），且是 HttpOnly
func TestLoginSetsHttpOnlyCookie(t *testing.T) {
	e := newEnv(t)
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"token":"`+e.token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.api.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("登录失败: %d", rec.Code)
	}
	var found *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == CookieName {
			found = c
		}
	}
	if found == nil {
		t.Fatalf("登录响应应设置 %s Cookie", CookieName)
	}
	if !found.HttpOnly {
		t.Fatal("会话 Cookie 应为 HttpOnly（防 XSS 窃取）")
	}
	if !strings.HasPrefix(found.Value, "s_") {
		t.Fatalf("Cookie 里应是会话 ID，实际 %q", found.Value)
	}
	if found.MaxAge <= 0 || found.MaxAge > 7*24*3600 {
		t.Fatalf("Cookie 寿命应与 6 小时有效期一致，实际 %d", found.MaxAge)
	}

	// Cookie 也能通过鉴权（浏览器打开 /tv 的路径）
	req2 := httptest.NewRequest("GET", "/api/sources", nil)
	req2.AddCookie(&http.Cookie{Name: CookieName, Value: found.Value})
	rec2 := httptest.NewRecorder()
	e.api.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("带会话 Cookie 应 200，实际 %d", rec2.Code)
	}
}

// 有效期配 0 = 永久：不返回过期时间，Cookie 用兜底寿命
func TestLoginPermanentSession(t *testing.T) {
	e := newEnv(t)
	cfg := e.st.Config()
	cfg.SessionTTLHours = 0
	if err := e.st.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	code, body := e.do("POST", "/api/login", "", `{"token":"`+e.token+`"}`, "application/json")
	if code != 200 {
		t.Fatalf("登录失败: %d %s", code, body)
	}
	var resp struct {
		Data struct {
			Token     string  `json:"token"`
			ExpiresAt *string `json:"expiresAt"`
			TTLHours  int     `json:"ttlHours"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &resp)
	if resp.Data.ExpiresAt != nil {
		t.Fatalf("永久会话不应返回 expiresAt，实际 %v", *resp.Data.ExpiresAt)
	}
	if code, _ := e.do("GET", "/api/sources", resp.Data.Token, "", ""); code != 200 {
		t.Fatalf("永久会话应能访问，实际 %d", code)
	}
}

// 改令牌 → 全部会话立即失效（改密码的语义就是踢所有人下线）
func TestChangeTokenClearsSessions(t *testing.T) {
	e := newEnv(t)

	code, body := e.do("POST", "/api/login", "", `{"token":"`+e.token+`"}`, "application/json")
	if code != 200 {
		t.Fatalf("登录失败: %d %s", code, body)
	}
	var resp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &resp)
	sid := resp.Data.Token

	// 用当前令牌改配置（校验通过后才清会话）
	code, putBody := e.doJSON("PUT", "/api/config", map[string]interface{}{
		"token":                "new-token-888",
		"port":                 8080,
		"subPath":              "/sub",
		"checkIntervalMinutes": 360,
		"checkTimeoutSeconds":  10,
		"checkConcurrency":     10,
		"sessionTTLHours":      6,
	})
	if code != 200 {
		t.Fatalf("改令牌失败: %d %v", code, putBody)
	}

	if code, _ := e.do("GET", "/api/sources", sid, "", ""); code != 401 {
		t.Fatalf("改令牌后旧会话应 401，实际 %d", code)
	}
	if code, _ := e.do("GET", "/api/sources", "new-token-888", "", ""); code != 200 {
		t.Fatalf("新令牌应可访问，实际 %d", code)
	}
}

// PUT 配置时缺 sessionTTLHours 不能把它清成 0（0 = 永久，属于危险默认）
func TestConfigPutKeepsSessionTTL(t *testing.T) {
	e := newEnv(t)
	// 先设成 24 小时
	code, body := e.doJSON("PUT", "/api/config", map[string]interface{}{
		"port": 8080, "subPath": "/sub", "checkIntervalMinutes": 360,
		"checkTimeoutSeconds": 10, "checkConcurrency": 10,
		"sessionTTLHours": 24,
	})
	if code != 200 {
		t.Fatalf("保存失败: %d %v", code, body)
	}
	if got := e.st.Config().SessionTTLHours; got != 24 {
		t.Fatalf("应保存为 24，实际 %d", got)
	}

	// 不带该键的 PUT（模拟旧脚本）应保持 24
	code, body = e.doJSON("PUT", "/api/config", map[string]interface{}{
		"port": 8080, "subPath": "/sub", "checkIntervalMinutes": 360,
		"checkTimeoutSeconds": 10, "checkConcurrency": 10,
	})
	if code != 200 {
		t.Fatalf("保存失败: %d %v", code, body)
	}
	if got := e.st.Config().SessionTTLHours; got != 24 {
		t.Fatalf("缺键时应保持 24，实际 %d", got)
	}

	// 显式写 0 = 永久，必须能存下来
	code, body = e.doJSON("PUT", "/api/config", map[string]interface{}{
		"port": 8080, "subPath": "/sub", "checkIntervalMinutes": 360,
		"checkTimeoutSeconds": 10, "checkConcurrency": 10,
		"sessionTTLHours": 0,
	})
	if code != 200 {
		t.Fatalf("保存失败: %d %v", code, body)
	}
	if got := e.st.Config().SessionTTLHours; got != 0 {
		t.Fatalf("应保存为 0（永久），实际 %d", got)
	}

	// 超范围要拒绝
	code, _ = e.doJSON("PUT", "/api/config", map[string]interface{}{
		"port": 8080, "subPath": "/sub", "checkIntervalMinutes": 360,
		"checkTimeoutSeconds": 10, "checkConcurrency": 10,
		"sessionTTLHours": 99999,
	})
	if code != 400 {
		t.Fatalf("超范围应 400，实际 %d", code)
	}
}
