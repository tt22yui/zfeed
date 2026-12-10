package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/feed"
)

// TestRefererFor 覆盖「ref 只决定 Referer，不影响目标」这条规则：
// 合法的文章地址 → 用文章站点；垃圾 / 非 http(s) / 内网字面量 IP → 回落图片域名。
func TestRefererFor(t *testing.T) {
	target, err := url.Parse("https://mmbiz.qpic.cn/a.png")
	if err != nil {
		t.Fatalf("构造测试目标失败: %v", err)
	}
	fallback := "https://mmbiz.qpic.cn/"

	cases := []struct {
		name string
		ref  string
		want string
	}{
		{"文章站点生效", "https://mp.weixin.qq.com", "https://mp.weixin.qq.com/"},
		{"带路径也只取源站", "https://mp.weixin.qq.com/s/abc?x=1", "https://mp.weixin.qq.com/"},
		{"http 也接受", "http://zhuanlan.zhihu.com/p/1", "http://zhuanlan.zhihu.com/"},
		{"空 ref 回落", "", fallback},
		{"垃圾 ref 回落", "not a url", fallback},
		{"只有域名没有 scheme 回落", "mp.weixin.qq.com", fallback},
		{"非 http(s) 回落", "javascript:alert(1)", fallback},
		{"file 协议回落", "file:///etc/passwd", fallback},
		{"内网字面量 IP 回落", "http://192.168.1.10/", fallback},
		{"回环 IP 回落", "http://127.0.0.1:9080/", fallback},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := refererFor(target, c.ref); got != c.want {
				t.Fatalf("refererFor(%q) = %q，期望 %q", c.ref, got, c.want)
			}
		})
	}

	if got := refererFor(nil, "https://mp.weixin.qq.com"); got != "/" {
		t.Fatalf("target 为 nil 时应返回空 Referer，实际 %q", got)
	}
}

// TestHandleProxyRefCannotRedirectTarget 是安全底线：
// 传一个看起来合法的 ref，绝不能把请求目标从内网地址换成别的地址。
// 目标仍要过 checkProxyURL + 公网 IP 校验，最终只能是 400/502。
func TestHandleProxyRefCannotRedirectTarget(t *testing.T) {
	s := &Server{
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		feeds: feed.New("test"),
	}

	// 目标故意指向回环地址（端口合法，能过第一道 URL 校验，必须被 DialContext 拦住）；
	// ref 是一个完全正常的公网文章页。
	req := httptest.NewRequest(http.MethodGet,
		"/api/proxy?url="+url.QueryEscape("http://127.0.0.1/x.png")+
			"&ref="+url.QueryEscape("https://mp.weixin.qq.com/s/abc"), nil)
	rec := httptest.NewRecorder()

	s.handleProxy(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("内网目标应被拒绝（502），实际 %d body=%q", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "拉取图片失败") {
		t.Fatalf("错误信息应说明拉取失败，实际 %q", body)
	}
}

// TestHandleProxyRejectsBadTargetEvenWithRef 确认 ref 缺省时行为不变。
func TestHandleProxyRejectsBadTargetEvenWithRef(t *testing.T) {
	s := &Server{
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		feeds: feed.New("test"),
	}

	req := httptest.NewRequest(http.MethodGet,
		"/api/proxy?url="+url.QueryEscape("ftp://example.com/a.png")+
			"&ref="+url.QueryEscape("https://mp.weixin.qq.com"), nil)
	rec := httptest.NewRecorder()

	s.handleProxy(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ftp 目标应返回 400，实际 %d", rec.Code)
	}
}
