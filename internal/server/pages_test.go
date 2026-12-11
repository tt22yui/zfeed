package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// TestUnreadViewFilter 盯住左栏「未读」入口：它链到 ?view=unread，
// 而 handleIndex 当初用 isTruthy 解析 view，isTruthy 只认 1/true/on/yes，
// 于是 view=unread 恒假 —— 点「未读」渲染出来的是全部文章、标题还是「全部文章」。
//
// 这条测试同时锁住三件事：
//  1. ?view=unread 真的只返回未读（侧栏与 PLAN 里的既有写法）；
//  2. ?unread=1 这个通用开关同样成立（filterFromRequest 支持）；
//  3. 其他取值（含空）退化成全部文章，不能被误判成未读视图。
func TestUnreadViewFilter(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	_, ids := mustFeedWithEntries(t, st, "https://example.com/unread.xml", "未读源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
	})

	// 把最老的一篇标成已读：未读视图里就只剩两篇。
	if rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[2]), `{"isRead":true}`); rec.Code != http.StatusOK {
		t.Fatalf("标记已读失败: %d %s", rec.Code, rec.Body.String())
	}

	cases := []struct {
		name       string
		path       string
		wantUnread bool
		wantTitle  string
	}{
		{name: "view=unread 进未读视图", path: "/?view=unread", wantUnread: true, wantTitle: "未读"},
		// 大小写与首尾空格都不该影响判断（EqualFold + TrimSpace）。
		{name: "view=UNREAD 带空格", path: "/?view=%20UNREAD%20", wantUnread: true, wantTitle: "未读"},
		{name: "unread=1 通用开关", path: "/?unread=1", wantUnread: true, wantTitle: "未读"},
		{name: "view=bogus 退化成全部", path: "/?view=bogus", wantUnread: false, wantTitle: "全部文章"},
		{name: "不带参数默认全部", path: "/", wantUnread: false, wantTitle: "全部文章"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptestGet(t, srv, tc.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 应 200，实际 %d：%s", tc.path, rec.Code, rec.Body.String())
			}
			html := rec.Body.String()

			// 列表把当前筛选条件写进 data-unread，前端「加载更多」与
			// 「标已读后把这一项摘掉」都读它，所以这个属性和标题一起断言。
			wantAttr := `data-unread=""`
			wantItems := 3
			if tc.wantUnread {
				wantAttr = `data-unread="1"`
				wantItems = 2
			}
			if !strings.Contains(html, wantAttr) {
				t.Fatalf("%s 的列表应带 %s，实际 HTML：%s", tc.path, wantAttr, html)
			}
			if got := strings.Count(html, `<li class="item`); got != wantItems {
				t.Fatalf("%s 的列表应有 %d 篇，实际 %d 篇", tc.path, wantItems, got)
			}
			if !strings.Contains(html, `<h1 class="stream-title">`+tc.wantTitle+`</h1>`) {
				t.Fatalf("%s 的标题应为「%s」，实际 HTML：%s", tc.path, tc.wantTitle, html)
			}
		})
	}
}
