package server

import (
	"context"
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

// TestFolderViewFiltersEntries 盯住「按分组过滤」这条路（PLAN 侧栏分组入口）：
// /?folderId=N 只渲染该组下的文章，标题换成组名，data-folder-id 要带上，
// 因为前端「加载更多」靠它拼同样的查询串。
func TestFolderViewFiltersEntries(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	tech, err := st.CreateFolder(ctx, "技术")
	if err != nil {
		t.Fatalf("创建分组失败: %v", err)
	}
	life, err := st.CreateFolder(ctx, "生活")
	if err != nil {
		t.Fatalf("创建分组失败: %v", err)
	}

	techFeed, _ := mustFeedWithEntries(t, st, "https://tech.example.com/feed", "技术源", []store.Entry{
		mkEntry(0, "t0", "https://tech.example.com/0"),
		mkEntry(1, "t1", "https://tech.example.com/1"),
	})
	mustAttachFeedToFolder(t, st, techFeed.ID, tech.ID)

	lifeFeed, _ := mustFeedWithEntries(t, st, "https://life.example.com/feed", "生活源", []store.Entry{
		mkEntry(0, "l0", "https://life.example.com/0"),
	})
	mustAttachFeedToFolder(t, st, lifeFeed.ID, life.ID)

	rec := httptestGet(t, srv, "/?folderId="+itoa(tech.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("/?folderId=%d 应 200，实际 %d：%s", tech.ID, rec.Code, rec.Body.String())
	}
	html := rec.Body.String()

	if !strings.Contains(html, `data-folder-id="`+itoa(tech.ID)+`"`) {
		t.Fatalf("列表应带 data-folder-id=\"%d\"，实际 HTML：%s", tech.ID, html)
	}
	if !strings.Contains(html, `<h1 class="stream-title">技术</h1>`) {
		t.Fatalf("标题应是组名「技术」，实际 HTML：%s", html)
	}
	// 只渲染本组两篇：别的组的文章既不能进列表，也不能出现在别处。
	if got := strings.Count(html, `<li class="item`); got != 2 {
		t.Fatalf("技术组应有 2 篇，实际 %d 篇", got)
	}
	for _, want := range []string{"文章 t0", "文章 t1"} {
		if !strings.Contains(html, want) {
			t.Fatalf("列表里应出现 %q，实际 HTML：%s", want, html)
		}
	}
	if strings.Contains(html, "文章 l0") {
		t.Fatalf("不该出现别的分组的文章，实际 HTML：%s", html)
	}

	// 过期链接：URL 里带着一个已被删掉的组 id，不能 500。
	// 侧栏把组删掉后浏览器还停在旧地址，这是最常见的场景。
	deleted := httptestGet(t, srv, "/?folderId=424242")
	if deleted.Code != http.StatusOK {
		t.Fatalf("不存在的组 id 应仍然 200，实际 %d：%s", deleted.Code, deleted.Body.String())
	}
	if !strings.Contains(deleted.Body.String(), `<h1 class="stream-title">分组</h1>`) {
		t.Fatalf("找不到组时应退化成「分组」标题，实际 HTML：%s", deleted.Body.String())
	}
}
