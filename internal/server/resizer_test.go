package server

import (
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/web"
)

// TestResizableColumnsContract 守住三栏拖拽调宽的接线：
// 模板里要有两条可聚焦的分隔线、CSS 里要有独立轨道与窄屏隐藏、
// theme.js 要暴露 zfeedLayout 并持久化 zfeed.layout、app.js 要接指针/键盘事件。
// 任何一环丢了，竖线看起来还在但拖了没反应（或者刷新就回默认），
// 浏览器里很难一眼看出是哪一层断的。
func TestResizableColumnsContract(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		b, err := web.FS.ReadFile(path)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", path, err)
		}
		return string(b)
	}

	layout := read("templates/layout.html")
	for _, want := range []string{
		`class="splitter"`,
		`data-resizer="sidebar"`,
		`data-resizer="stream"`,
		`role="separator"`,
		`tabindex="0"`,
	} {
		if !strings.Contains(layout, want) {
			t.Errorf("layout.html 里缺少 %q（两条分栏竖线必须都可拖且可键盘聚焦）", want)
		}
	}

	css := read("static/app.css")
	for _, want := range []string{
		`grid-template-columns: var(--sidebar-w) 1px var(--stream-w) 1px minmax(0, 1fr)`,
		`cursor: col-resize`,
		`touch-action: none`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css 里缺少 %q", want)
		}
	}

	theme := read("static/theme.js")
	for _, want := range []string{"zfeed.layout", "zfeedLayout", "--sidebar-w", "--stream-w", "fitLayout"} {
		if !strings.Contains(theme, want) {
			t.Errorf("theme.js 里缺少 %q（首帧套用与持久化都靠这里）", want)
		}
	}

	js := read("static/app.js")
	for _, want := range []string{"initResizers", "zfeedLayout", "pointerdown", "pointermove", "dblclick", "ArrowLeft", "ArrowRight"} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js 里缺少 %q（拖拽/键盘交互未接线）", want)
		}
	}
}
