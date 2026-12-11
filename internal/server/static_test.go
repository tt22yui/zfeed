package server

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStaticFaviconServedAsSVG 端到端确认标签页图标这条链路是通的：
// embed 里有文件 → /static 路由能取到 → Content-Type 认得出是 SVG → 内容是合法 XML。
//
// 与 internal/web 的 TestFaviconSVGIsPureSVG 分工不同：那条守文件本身，
// 这条守「发给浏览器的那份字节」。中间任何一环（embed 漏文件、FileServer 的
// Content-Type 嗅探、误加了会改写响应体的中间件）出问题，图标都会静默失效，
// 而页面渲染看起来完全正常。
func TestStaticFaviconServedAsSVG(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/favicon.svg", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/static/favicon.svg 应 200，实际 %d", rec.Code)
	}

	// Content-Type 由扩展名决定；缺了 image/svg+xml 时部分浏览器会拒绝当图标用。
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
		t.Fatalf("Content-Type 应含 image/svg+xml，实际 %q", ct)
	}

	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("读取响应体失败: %v", err)
	}
	svg := strings.TrimSpace(string(body))

	// 第一行必须是 <svg：这个位置一旦出现模板注释，浏览器拿到的是非法 XML。
	firstLine := strings.SplitN(svg, "\n", 2)[0]
	if !strings.HasPrefix(firstLine, "<svg") {
		t.Fatalf("favicon.svg 的响应体第一行必须是 <svg 开始标签，实际 %q", firstLine)
	}
	if strings.Contains(svg, "{{") {
		t.Fatalf("响应体里出现了 {{：模板注释被当成正文发给浏览器了")
	}

	var doc struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("浏览器收到的 favicon.svg 不是合法 XML: %v", err)
	}
	if doc.XMLName.Local != "svg" {
		t.Fatalf("根元素应为 svg，实际 %q", doc.XMLName.Local)
	}
}
