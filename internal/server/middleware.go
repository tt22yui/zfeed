package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"
)

// recoverer 拦住单个请求的 panic，避免整个进程退出。
func recoverer(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Error("请求 panic",
					"path", r.URL.Path,
					"panic", rec,
					"stack", string(debug.Stack()),
				)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// statusWriter 记录真实写出的状态码，供日志使用。
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func requestLogger(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)

		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		level := slog.LevelInfo
		if status >= 500 {
			level = slog.LevelError
		} else if status >= 400 {
			level = slog.LevelWarn
		}
		log.Log(r.Context(), level, "http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", sw.bytes,
			"dur", time.Since(start).Round(time.Millisecond).String(),
		)
	})
}

// securityHeaders 是全局基线。CSP 只放行同源资源：
// 所有样式、脚本、图片都由本服务提供（正文图片走 /api/proxy）。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; "+
				"form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		next.ServeHTTP(w, r)
	})
}

// gateCookieName 是令牌通过后种下的会话 cookie 名。
const gateCookieName = "zfeed_gate"

// gateCookieMaxAge 一年。局域网自托管场景下没人愿意隔几天重输一次令牌。
const gateCookieMaxAge = 365 * 24 * 3600

// tokenGate 实现 PLAN §6 的可选访问令牌（ZFEED_ACCESS_TOKEN）。
//
// 设计要点：
//   - token 为空 → 直接放行。默认不设令牌、完全开放是产品基调，不能改。
//   - /healthz 永远豁免：容器 HEALTHCHECK 调用 `zfeed -healthcheck` 打这个
//     接口，一旦被令牌挡住，容器会永远 unhealthy。
//   - cookie 里存的是 sha256(token) 的十六进制，不放明文；比较一律走
//     subtle.ConstantTimeCompare，避免按字节短路泄露前缀。
//   - 浏览器首次带 ?token= 访问任意页面即种下 cookie，之后 /static、/api、
//     /partials 都会自动带上，前端不需要改一行代码（同源请求默认带 cookie）。
//   - 种完 cookie 立刻 303 跳回去掉 token 的地址：令牌不该留在浏览器历史、
//     书签和 Referer 里。
func tokenGate(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := tokenHash(token)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		if c, err := r.Cookie(gateCookieName); err == nil && secureEqual(c.Value, want) {
			next.ServeHTTP(w, r)
			return
		}

		if raw := r.URL.Query().Get("token"); raw != "" && secureEqual(tokenHash(raw), want) {
			http.SetCookie(w, &http.Cookie{
				Name:     gateCookieName,
				Value:    want,
				Path:     "/",
				MaxAge:   gateCookieMaxAge,
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
			})
			http.Redirect(w, r, tokenlessURL(r.URL), http.StatusSeeOther)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "需要访问令牌")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, "需要访问令牌：请在地址末尾加上 ?token=…（取值见 ZFEED_ACCESS_TOKEN）")
	})
}

// tokenHash 把令牌折叠成固定长度的十六进制摘要。
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// secureEqual 是常量时间字符串比较。两侧都是等长摘要，不存在长度泄露。
func secureEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// tokenlessURL 去掉 query 里的 token 参数，其余参数原样保留。
func tokenlessURL(u *url.URL) string {
	if u == nil {
		return "/"
	}
	q := u.Query()
	if q.Get("token") == "" {
		return u.RequestURI()
	}
	q.Del("token")
	out := *u
	out.RawQuery = q.Encode()
	if out.RawQuery == "" {
		out.ForceQuery = false
	}
	return out.RequestURI()
}

// csrfGuard 保护 /api/ 下的写操作（PLAN §6「CSRF 中间件」）。
//
// 没有登录态不等于没有 CSRF：你浏览的外网页面照样能让浏览器向
// http://192.168.x.x:9080 发请求删源、批量已读。三条同时成立才放行：
//  1. Content-Type 必须是 application/json（跨站表单发不出这个类型）
//  2. Origin 缺失或与 Host 同源
//  3. Sec-Fetch-Site 为 same-origin / none / 空
func csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWriteMethod(r.Method) || !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}

		if mediaType := requestMediaType(r); mediaType != "application/json" {
			writeAPIError(w, http.StatusForbidden, "csrf_content_type",
				"写操作必须使用 Content-Type: application/json")
			return
		}

		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !sameOrigin(origin, r.Host) {
			writeAPIError(w, http.StatusForbidden, "csrf_origin", "请求来源不合法")
			return
		}

		switch site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site {
		case "", "same-origin", "none":
			// 放行：同源请求，或不是浏览器发起的请求（curl / 脚本）。
		default:
			writeAPIError(w, http.StatusForbidden, "csrf_site", "跨站请求被拒绝")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// isWriteMethod 判断方法是否需要 CSRF 防护。
func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodPut:
		return true
	default:
		return false
	}
}

// requestMediaType 取出 Content-Type 的 media type（忽略 charset 等参数）。
func requestMediaType(r *http.Request) string {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil {
		return ""
	}
	return strings.ToLower(mt)
}

// sameOrigin 比较 Origin 与请求的 Host 是否同源（含端口）。
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, host)
}
