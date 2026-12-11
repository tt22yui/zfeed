package sanitize

import (
	"strings"
	"testing"
)

// TestHTMLStripsDangerousMarkup 是防回归测试：铁律要求
// script / style / iframe / object / embed / form / on* / style 属性全部剥掉。
func TestHTMLStripsDangerousMarkup(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		wanted    []string
	}{
		{
			name:      "script",
			input:     `<p>前</p><script>alert('x')</script><p>后</p>`,
			forbidden: []string{"<script", "alert", "</script"},
			wanted:    []string{"<p>前</p>", "<p>后</p>"},
		},
		{
			name:      "style 标签与属性",
			input:     `<style>p{color:red}</style><p style="color:red">文字</p>`,
			forbidden: []string{"<style", "color:red", "style="},
			wanted:    []string{"文字"},
		},
		{
			name:      "iframe 与 object",
			input:     `<iframe src="https://evil.test"></iframe><object data="x"></object><p>正文</p>`,
			forbidden: []string{"<iframe", "<object"},
			wanted:    []string{"正文"},
		},
		{
			name:      "event handlers",
			input:     `<img src="/a.png" onerror="alert(1)" onload="x()"><a href="/b" onclick="y()">链接</a>`,
			forbidden: []string{"onerror", "onload", "onclick"},
			wanted:    []string{`src="/a.png"`, "链接"},
		},
		{
			name:      "javascript 伪协议",
			input:     `<a href="javascript:alert(1)">点我</a>`,
			forbidden: []string{"javascript:"},
			wanted:    []string{"点我"},
		},
		{
			name:      "form 与输入控件",
			input:     `<form action="/x"><input name="q"><button>提交</button></form><p>保留</p>`,
			forbidden: []string{"<form", "<input", "<button"},
			wanted:    []string{"保留"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := HTML(tc.input)
			lower := strings.ToLower(got)
			for _, bad := range tc.forbidden {
				if strings.Contains(lower, strings.ToLower(bad)) {
					t.Fatalf("输出里仍含危险片段 %q：%s", bad, got)
				}
			}
			for _, want := range tc.wanted {
				if !strings.Contains(got, want) {
					t.Fatalf("期望保留 %q，实际：%s", want, got)
				}
			}
		})
	}
}

// TestHTMLKeepsReadingMarkup 确认正文需要的标签与属性没被误杀。
func TestHTMLKeepsReadingMarkup(t *testing.T) {
	input := `<figure><img src="/api/proxy?url=https%3A%2F%2Fa.test%2Fb.png" alt="图" width="640" height="360">` +
		`<figcaption>说明</figcaption></figure><h2>小标题</h2><table><tr><th>a</th></tr></table>` +
		`<pre><code>x := 1</code></pre><blockquote>引用</blockquote><hr>`

	got := HTML(input)
	for _, want := range []string{"<figure>", "<figcaption>", "<img", "<h2>", "<table>", "<th>", "<pre>", "<code>", "<blockquote>", "<hr"} {
		if !strings.Contains(strings.ToLower(got), want) {
			t.Fatalf("正文标签 %q 被误删：%s", want, got)
		}
	}
}

// TestHTMLHardensAnchors 确认所有链接都补了 rel 与 target。
func TestHTMLHardensAnchors(t *testing.T) {
	got := HTML(`<a href="https://example.com" rel="nofollow" target="_self">外链</a>`)
	if !strings.Contains(got, `rel="noopener noreferrer"`) {
		t.Fatalf("缺少 rel=noopener noreferrer：%s", got)
	}
	if !strings.Contains(got, `target="_blank"`) {
		t.Fatalf("缺少 target=_blank：%s", got)
	}
	if strings.Contains(got, `target="_self"`) {
		t.Fatalf("旧的 target 没有被替换：%s", got)
	}
}

// TestHTMLLoadingAttr 是「无图模式」的防线：ingest 注入的 loading="lazy"
// 必须能穿过白名单，否则 CSS 藏图之后图片照样会被下载。
// 同时确认非法取值被剥掉——属性值也是可被滥用的位置。
func TestHTMLLoadingAttr(t *testing.T) {
	kept := HTML(`<img src="/api/proxy?url=x" loading="lazy">`)
	if !strings.Contains(kept, `loading="lazy"`) {
		t.Fatalf("loading=\"lazy\" 应被保留，实际：%s", kept)
	}

	stripped := HTML(`<img src="/api/proxy?url=x" loading="evil">`)
	if strings.Contains(strings.ToLower(stripped), "loading") {
		t.Fatalf("loading=\"evil\" 应被剥掉，实际：%s", stripped)
	}
	if !strings.Contains(stripped, "<img") {
		t.Fatalf("只该剥属性，不该连图片一起丢：%s", stripped)
	}
}

// TestPlainText 确认标题里的零散标签与实体会被清成纯文本。
func TestPlainText(t *testing.T) {
	if got := PlainText(" <b>标题</b> &amp; 副题 "); got != "标题 & 副题" {
		t.Fatalf("PlainText 结果不对：%q", got)
	}
}
