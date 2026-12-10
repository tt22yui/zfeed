package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/config"
)

// gateCookieHash 是测试用的令牌摘要（sha256("secret") 的十六进制）。
func gateCookieHash() string { return tokenHash("secret") }

// TestTokenGateDisabled 确认不设令牌时行为完全不变（产品基调：默认开放）。
func TestTokenGateDisabled(t *testing.T) {
	hit := false
	h := tokenGate("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusNoContent)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if !hit || rec.Code != http.StatusNoContent {
		t.Fatalf("不设令牌时应直接放行，实际 %d", rec.Code)
	}
}

// TestTokenGateHealthzAlwaysOpen 是容器健康的生命线：
// HEALTHCHECK 打 /healthz 不能需要令牌，否则容器永远 unhealthy。
func TestTokenGateHealthzAlwaysOpen(t *testing.T) {
	h := tokenGate("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz 必须豁免，实际 %d", rec.Code)
	}
}

// TestTokenGateUnauthorized 覆盖两种拒绝形态：/api/ 回 JSON，其他回纯文本。
func TestTokenGateUnauthorized(t *testing.T) {
	h := tokenGate("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("不该走到下游")
	}))

	t.Run("api 返回 JSON", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/feeds", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("应 401，实际 %d", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("api 应返回 JSON，实际 %q", ct)
		}
		if !strings.Contains(rec.Body.String(), "unauthorized") {
			t.Fatalf("错误码应为 unauthorized，实际 %q", rec.Body.String())
		}
	})

	t.Run("页面返回纯文本", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("应 401，实际 %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "需要访问令牌") {
			t.Fatalf("应给出中文提示，实际 %q", rec.Body.String())
		}
	})

	t.Run("错的 token", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?token=wrong", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("错令牌应 401，实际 %d", rec.Code)
		}
	})
}

// TestTokenGateQuerySetsCookieAndRedirects 覆盖首次访问的完整流程：
// ?token=正确 → 种 cookie + 303 跳回不带 token 的地址。
func TestTokenGateQuerySetsCookieAndRedirects(t *testing.T) {
	h := tokenGate("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("命中令牌后应重定向，不该直接进业务")
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/starred?token=secret&view=unread", nil))

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("应 303 重定向，实际 %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/starred?view=unread" {
		t.Fatalf("重定向地址应去掉 token 且保留其他参数，实际 %q", loc)
	}

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("应种下 1 个 cookie，实际 %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != gateCookieName {
		t.Fatalf("cookie 名应为 %s，实际 %s", gateCookieName, c.Name)
	}
	if c.Value != gateCookieHash() {
		t.Fatalf("cookie 应放 sha256 摘要，实际 %q", c.Value)
	}
	if strings.Contains(c.Value, "secret") {
		t.Fatal("cookie 里不能出现明文令牌")
	}
	if !c.HttpOnly {
		t.Fatal("cookie 必须是 HttpOnly")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie 应为 SameSite=Lax，实际 %v", c.SameSite)
	}
	if c.Path != "/" {
		t.Fatalf("cookie 的 Path 应为 /，实际 %q", c.Path)
	}
	if c.MaxAge != gateCookieMaxAge {
		t.Fatalf("cookie 有效期应为 %d，实际 %d", gateCookieMaxAge, c.MaxAge)
	}
}

// TestTokenGateCookiePasses 确认次次访问靠 cookie 免输令牌。
func TestTokenGateCookiePasses(t *testing.T) {
	h := tokenGate("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: gateCookieName, Value: gateCookieHash()})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("带正确 cookie 应放行，实际 %d", rec.Code)
	}
}

// TestTokenGateWrongCookie 确认篡改 cookie 不放行。
func TestTokenGateWrongCookie(t *testing.T) {
	h := tokenGate("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("错误的 cookie 不该放行")
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: gateCookieName, Value: tokenHash("other")})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("篡改 cookie 应 401，实际 %d", rec.Code)
	}
}

// TestTokenlessURL 单测去掉 token 的几种形态。
func TestTokenlessURL(t *testing.T) {
	cases := map[string]string{
		"/?token=abc":             "/",
		"/?token=abc&view=unread": "/?view=unread",
		"/?view=unread":           "/?view=unread",
		"/starred":                "/starred",
	}
	for raw, want := range cases {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("解析 %q 失败: %v", raw, err)
		}
		if got := tokenlessURL(parsed); got != want {
			t.Fatalf("tokenlessURL(%q) = %q，期望 %q", raw, got, want)
		}
	}
}

// TestConfigTokenState 确认启动日志里 token 只有 on/off，不泄露取值。
func TestConfigTokenState(t *testing.T) {
	off := config.Config{Port: "9080", DataDir: "/data"}
	if got := off.TokenState(); got != "off" {
		t.Fatalf("未设令牌应为 off，实际 %q", got)
	}
	if strings.Contains(off.String(), "secret") {
		t.Fatal("日志不能包含令牌")
	}

	on := config.Config{Port: "9080", DataDir: "/data", AccessToken: "secret"}
	if got := on.TokenState(); got != "on" {
		t.Fatalf("设了令牌应为 on，实际 %q", got)
	}
	s := on.String()
	if !strings.Contains(s, "token=on") {
		t.Fatalf("启动日志应显示 token=on，实际 %q", s)
	}
	if strings.Contains(s, "secret") {
		t.Fatalf("启动日志不能包含令牌明文：%q", s)
	}
}
