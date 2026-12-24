package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/web"
)

// themePaletteVars 是主题变量清单：浅色（:root）与深色（html[data-theme="dark"]）
// 必须各定义一份。少一个的后果不是报错，而是深色下那块地方留着浅色底——
// 这种"漏白"肉眼要翻几个页面才能发现，所以用一条机械的测试盯住。
var themePaletteVars = []string{
	"--bg", "--bg-raised", "--bg-field", "--bg-code",
	"--ink", "--ink-2", "--ink-3", "--rule",
	"--accent", "--accent-soft", "--on-accent",
	"--toast-bg", "--toast-ink", "--toast-line", "--toast-shadow",
	"--danger",
	"--accent-line", "--ring",
	"--backdrop", "--scrim", "--shadow-sheet",
	"--tone-0-bg", "--tone-0-ink",
	"--tone-1-bg", "--tone-1-ink",
	"--tone-2-bg", "--tone-2-ink",
	"--tone-3-bg", "--tone-3-ink",
	"--tone-4-bg", "--tone-4-ink",
}

// TestThemeBootstrapBeforeStylesheet 守住「刷新不白闪」的实现前提：
// 主题脚本必须在 <head> 里、排在样式表之前、且是同步脚本（没有 defer/async）。
//
// 为什么这条值得一个测试：顺序一旦被后来的改动打乱（比如有人为了不阻塞而加上
// defer），功能看起来完全正常，只有实际打开浏览器才会看到先白后黑的一帧。
func TestThemeBootstrapBeforeStylesheet(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	pages := []struct {
		name string
		path string
	}{
		{name: "首页", path: "/"},
		{name: "设置页", path: "/settings"},
	}

	for _, p := range pages {
		t.Run(p.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p.path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 应 200，实际 %d", p.path, rec.Code)
			}
			html := rec.Body.String()

			scriptAt := strings.Index(html, `src="/static/theme.js"`)
			if scriptAt < 0 {
				t.Fatalf("%s 的 <head> 里没有 theme.js", p.path)
			}
			cssAt := strings.Index(html, `href="/static/app.css"`)
			if cssAt < 0 {
				t.Fatalf("%s 里没有引入 app.css", p.path)
			}
			if scriptAt > cssAt {
				t.Fatalf("theme.js 必须排在 app.css 之前，否则首帧会先按浅色画出来：\n%s",
					html[:min(cssAt+40, len(html))])
			}

			// 同步脚本：带 defer/async 就不再阻塞解析，等于放弃首帧前的保证。
			// 必须取到整个开始标签（到 ">" 为止），只截到 src 之前的话会漏掉
			// 写在 src 后面的 defer —— 反向验证时踩过这个坑。
			start := strings.LastIndex(html[:scriptAt], "<script")
			if start < 0 {
				t.Fatalf("%s 里找不到 theme.js 的 <script 开始标签", p.path)
			}
			end := strings.Index(html[scriptAt:], ">")
			if end < 0 {
				t.Fatalf("%s 里 theme.js 的 <script 标签没有闭合", p.path)
			}
			tag := html[start : scriptAt+end+1]
			if strings.Contains(tag, "defer") || strings.Contains(tag, "async") {
				t.Fatalf("theme.js 不能用 defer/async（会让首帧回落到浅色）：%s", tag)
			}

			// theme.js 会就地改写 meta[theme-color]，所以它必须已经被解析出来。
			metaAt := strings.Index(html, `name="theme-color"`)
			if metaAt < 0 {
				t.Fatalf("%s 里没有 meta[theme-color]", p.path)
			}
			if metaAt > scriptAt {
				t.Fatalf("meta[theme-color] 必须出现在 theme.js 之前，否则脚本改不到它")
			}
		})
	}
}

// TestThemeScriptServed 确认 theme.js 真的被嵌进二进制并挂在 /static 下。
// 漏了它，页面会静默退化成「永远浅色」（脚本 404，浏览器控制台才会报）。
func TestThemeScriptServed(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/theme.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/static/theme.js 应 200，实际 %d", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("读取响应体失败: %v", err)
	}
	js := string(body)
	for _, want := range []string{"zfeed-theme", "prefers-color-scheme", "data-theme", "zfeedTheme"} {
		if !strings.Contains(js, want) {
			t.Fatalf("theme.js 里缺关键片段 %q（存储键、系统监听、dataset 三件套）", want)
		}
	}
	// CSP 是 script-src 'self'：脚本必须是外链文件，不能出现内联执行依赖 elem。
	if strings.Contains(js, "document.write") || strings.Contains(js, "eval(") {
		t.Fatalf("theme.js 里不许出现 document.write / eval（CSP 也会拦）")
	}
}

// TestCSSColorsAreVarialized 守住「深色不漏白」的第二条前提：
// 所有色值都收在 :root 与深色块两个变量块里，正文规则一律用 var()。
//
// 判据：把两个变量块之外的「声明行」（含 : 与 ;、且不是注释）扫一遍，
// 只要出现 #hex / rgb( / hsl( 就失败。这条比人工 review 可靠——
// 新增一条样式时很难想起「这个色值深色下会露白」。
func TestCSSColorsAreVarialized(t *testing.T) {
	raw, err := web.FS.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("读取 app.css 失败: %v", err)
	}

	light, dark := splitPaletteBlocks(t, string(raw))

	for _, name := range themePaletteVars {
		if !strings.Contains(light, name+":") {
			t.Errorf(":root 里缺变量 %s", name)
		}
		if !strings.Contains(dark, name+":") {
			t.Errorf(`深色块里缺变量 %s（浅色有这个值，深色没覆盖就会漏白）`, name)
		}
	}

	// 变量块之外不许有裸色值。
	rest := stripPaletteBlocks(string(raw))
	for i, line := range strings.Split(rest, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
			continue
		}
		// 只查声明行，避免把注释里的色值误判成裸色值。
		if !strings.Contains(trimmed, ":") || !strings.Contains(trimmed, ";") {
			continue
		}
		if hasRawColor(trimmed) {
			t.Errorf("第 %d 行用的是裸色值，深色下会漏白，请改成变量：%s", i+1, trimmed)
		}
	}
}

// splitPaletteBlocks 取出 :root 与深色块的文本，供变量清单比对。
func splitPaletteBlocks(t *testing.T, css string) (light, dark string) {
	t.Helper()

	light, ok := blockAfter(css, ":root {")
	if !ok {
		t.Fatalf("app.css 里找不到 :root 块")
	}
	dark, ok = blockAfter(css, `html[data-theme="dark"] {`)
	if !ok {
		t.Fatalf(`app.css 里找不到 html[data-theme="dark"] 块`)
	}
	return light, dark
}

// blockAfter 返回 selector 之后到第一个顶层 "}" 为止的块内容。
func blockAfter(css, selector string) (string, bool) {
	at := strings.Index(css, selector)
	if at < 0 {
		return "", false
	}
	rest := css[at+len(selector):]
	if end := strings.Index(rest, "\n}"); end >= 0 {
		return rest[:end], true
	}
	return rest, true
}

// stripPaletteBlocks 把两个变量块整段删掉，剩下的才是"正文规则"。
func stripPaletteBlocks(css string) string {
	for _, selector := range []string{":root {", `html[data-theme="dark"] {`} {
		at := strings.Index(css, selector)
		if at < 0 {
			continue
		}
		end := strings.Index(css[at:], "\n}")
		if end < 0 {
			continue
		}
		css = css[:at] + css[at+end+2:]
	}
	return css
}

// hasRawColor 判断一行声明里有没有硬编码色值。
func hasRawColor(line string) bool {
	if strings.Contains(line, "rgba(") || strings.Contains(line, "rgb(") || strings.Contains(line, "hsl(") {
		return true
	}
	// 形如 #faf9f6 / #fff：避免把 #id 选择器误判，色值前面必须是冒号或空格。
	for i := 0; i+1 < len(line); i++ {
		if line[i] != '#' {
			continue
		}
		j := i + 1
		for j < len(line) && isHexDigit(line[j]) {
			j++
		}
		if j-i-1 == 3 || j-i-1 == 4 || j-i-1 == 6 || j-i-1 == 8 {
			return true
		}
	}
	return false
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
