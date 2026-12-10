package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCSRFGuard 逐条覆盖 PLAN §6 的 CSRF 中间件三道门：
// Content-Type 必须是 JSON、Origin 缺失或同源、Sec-Fetch-Site 不能是跨站。
// 没有登录态不等于没有 CSRF，这三条是唯一的防线。
func TestCSRFGuard(t *testing.T) {
	const host = "192.168.1.10:9080"

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	guarded := csrfGuard(okHandler)

	cases := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		want    int
	}{
		// —— 读请求不受影响 ——
		{"GET 无需校验", http.MethodGet, "/api/proxy", nil, http.StatusNoContent},
		{"GET /api/feeds 无需校验", http.MethodGet, "/api/feeds", nil, http.StatusNoContent},
		// 非 /api/ 路径不归它管
		{"非 api 路径放行", http.MethodPost, "/partials/entries", nil, http.StatusNoContent},

		// —— 第一道门：Content-Type ——
		{"缺 Content-Type", http.MethodPost, "/api/feeds", nil, http.StatusForbidden},
		{"text/plain", http.MethodPost, "/api/feeds",
			map[string]string{"Content-Type": "text/plain"}, http.StatusForbidden},
		{"表单类型", http.MethodPost, "/api/feeds",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, http.StatusForbidden},
		{"multipart", http.MethodPost, "/api/feeds",
			map[string]string{"Content-Type": "multipart/form-data; boundary=x"}, http.StatusForbidden},

		// —— 第二道门：Origin ——
		{"跨站 Origin", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type": "application/json",
			"Origin":       "http://evil.example",
		}, http.StatusForbidden},
		{"同主机不同端口", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type": "application/json",
			"Origin":       "http://192.168.1.10:9999",
		}, http.StatusForbidden},
		{"null Origin", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type": "application/json",
			"Origin":       "null",
		}, http.StatusForbidden},
		{"Origin 同源", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type": "application/json",
			"Origin":       "http://" + host,
		}, http.StatusNoContent},
		{"无 Origin（curl/脚本）", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type": "application/json",
		}, http.StatusNoContent},

		// —— 第三道门：Sec-Fetch-Site ——
		{"cross-site", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type":   "application/json",
			"Sec-Fetch-Site": "cross-site",
		}, http.StatusForbidden},
		{"same-site（子域跳转）", http.MethodDelete, "/api/feeds/1", map[string]string{
			"Content-Type":   "application/json",
			"Sec-Fetch-Site": "same-site",
		}, http.StatusForbidden},
		{"same-origin", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type":   "application/json",
			"Sec-Fetch-Site": "same-origin",
		}, http.StatusNoContent},
		{"none", http.MethodPost, "/api/feeds", map[string]string{
			"Content-Type":   "application/json",
			"Sec-Fetch-Site": "none",
		}, http.StatusNoContent},

		// —— 三种写方法都要管 ——
		{"PATCH 缺类型", http.MethodPatch, "/api/feeds/1", nil, http.StatusForbidden},
		{"DELETE 缺类型", http.MethodDelete, "/api/feeds/1", nil, http.StatusForbidden},
		{"PUT 缺类型", http.MethodPut, "/api/feeds/1", nil, http.StatusForbidden},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(c.method, "http://"+host+c.path, nil)
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			// httptest.NewRequest 默认把 Host 设成 example.com，这里对齐真实 Host。
			req.Host = host

			rec := httptest.NewRecorder()
			guarded.ServeHTTP(rec, req)

			if rec.Code != c.want {
				t.Fatalf("%s %s 期望 %d，实际 %d（body=%q）",
					c.method, c.path, c.want, rec.Code, rec.Body.String())
			}
			if c.want == http.StatusForbidden {
				if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
					t.Fatalf("拒绝时应返回 JSON 错误体，实际 Content-Type=%q", ct)
				}
			}
		})
	}
}

// TestSameOrigin 单测同源比较的边界：大小写、端口、非法值。
func TestSameOrigin(t *testing.T) {
	cases := []struct {
		origin string
		host   string
		want   bool
	}{
		{"http://192.168.1.10:9080", "192.168.1.10:9080", true},
		{"http://192.168.1.10:9080", "192.168.1.10:9081", false},
		{"http://LOCALHOST:9080", "localhost:9080", true},
		{"", "localhost:9080", false},
		{"not-a-url", "localhost:9080", false},
		{"http://", "localhost:9080", false},
	}
	for _, c := range cases {
		if got := sameOrigin(c.origin, c.host); got != c.want {
			t.Fatalf("sameOrigin(%q, %q) = %v，期望 %v", c.origin, c.host, got, c.want)
		}
	}
}

// TestSecurityHeaders 确认安全响应头没被后来的改动漏掉。
func TestSecurityHeaders(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	rec := httptest.NewRecorder()
	securityHeaders(okHandler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	headers := []string{
		"X-Content-Type-Options",
		"X-Frame-Options",
		"Referrer-Policy",
		"Content-Security-Policy",
	}
	for _, h := range headers {
		if rec.Header().Get(h) == "" {
			t.Fatalf("缺少安全响应头 %s", h)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP 应限制脚本为同源，实际 %q", csp)
	}
}
