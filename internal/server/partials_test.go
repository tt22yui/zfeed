package server

import (
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// TestNewReaderView 盯住全站唯一绕过自动转义的地方（PLAN §9）：
// Body 必须来自 sanitize.HTML，危险标记一个都不许漏。
func TestNewReaderView(t *testing.T) {
	t.Run("没有正文时 HasBody 为假", func(t *testing.T) {
		v := newReaderView(store.Entry{})
		if v.HasBody {
			t.Fatal("空正文时 HasBody 应为 false")
		}
		if strings.TrimSpace(string(v.Body)) != "" {
			t.Fatalf("空正文时 Body 应为空，实际 %q", v.Body)
		}
	})

	t.Run("只有脚本的正文等同没有正文", func(t *testing.T) {
		v := newReaderView(store.Entry{Summary: `<script>alert(1)</script>`})
		if v.HasBody {
			t.Fatalf("清洗后为空时 HasBody 应为 false，实际 Body=%q", v.Body)
		}
	})

	t.Run("正文优先于摘要", func(t *testing.T) {
		v := newReaderView(store.Entry{Content: "<p>全文</p>", Summary: "<p>摘要</p>"})
		if !strings.Contains(string(v.Body), "全文") {
			t.Fatalf("应优先用 Content，实际 %q", v.Body)
		}
		if strings.Contains(string(v.Body), "摘要") {
			t.Fatalf("不该混入 Summary，实际 %q", v.Body)
		}
	})

	t.Run("危险标记被清除", func(t *testing.T) {
		raw := `<p>ok</p><script>alert(1)</script><iframe src="x"></iframe>` +
			`<a href="javascript:alert(1)">a</a><img src=x onerror=alert(1)><style>b{}</style>`
		v := newReaderView(store.Entry{Summary: raw})
		body := strings.ToLower(string(v.Body))
		for _, bad := range []string{"<script", "<iframe", "javascript:", "onerror", "<style"} {
			if strings.Contains(body, bad) {
				t.Fatalf("正文里残留了 %q：%s", bad, v.Body)
			}
		}
		if !strings.Contains(body, "<p>ok</p>") {
			t.Fatalf("正常段落应保留，实际 %s", v.Body)
		}
	})
}
