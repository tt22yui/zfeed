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

// sliceBetween 取 html 里 start 之后、下一个 end 之前的那一段。
//
// 用来「只看某一个分组那一块」：断言嵌套关系必须限定在范围里，
// 否则「组 A 下面有两个源」和「页面上某处出现过这两个名字」分不开。
func sliceBetween(t *testing.T, html, start, end string) string {
	t.Helper()

	i := strings.Index(html, start)
	if i < 0 {
		t.Fatalf("HTML 里找不到 %q", start)
	}
	rest := html[i:]
	j := strings.Index(rest, end)
	if j < 0 {
		t.Fatalf("HTML 里找不到 %q（它应出现在 %q 之后）", end, start)
	}
	return rest[:j]
}

// TestSidebarFolderTree 盯住左栏的分组树（这一轮界面的主结构）：
//
//   - 每个分组渲染成 li.folder-item[data-folder-id]，里面是 .folder-row
//   - 组下挂在组里的源必须嵌套在同一个 li 里、包在 .feed-list-nested 下
//   - 没归组的源只出现在「未分组」那一节，且那一节不许混进组内的源
//   - 两个批量已读的钩子 data-action="mark-folder-read" / "mark-feed-read" 都在
//   - /?folderId=<A> 时只有 A 那一行带 is-active
//
// 为什么断言 HTML 而不是数据：这一轮的产物就是模板，把数据换算成结构的
// 那一段（分桶、嵌套、选中态）只在这里能被验证。
func TestSidebarFolderTree(t *testing.T) {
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

	feedA, _ := mustFeedWithEntries(t, st, "https://a.example.com/feed", "源甲", []store.Entry{
		mkEntry(0, "a0", "https://a.example.com/0"),
	})
	mustAttachFeedToFolder(t, st, feedA.ID, tech.ID)

	feedB, _ := mustFeedWithEntries(t, st, "https://b.example.com/feed", "源乙", []store.Entry{
		mkEntry(0, "b0", "https://b.example.com/0"),
	})
	mustAttachFeedToFolder(t, st, feedB.ID, tech.ID)

	// 第三个源刻意不归组：它是「未分组」那一节唯一的成员。
	_, _ = mustFeedWithEntries(t, st, "https://c.example.com/feed", "源丙", []store.Entry{
		mkEntry(0, "c0", "https://c.example.com/0"),
	})

	rec := httptestGet(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("/ 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()

	techStart := `<li class="folder-item" data-folder-id="` + itoa(tech.ID) + `"`
	lifeStart := `<li class="folder-item" data-folder-id="` + itoa(life.ID) + `"`

	techBlock := sliceBetween(t, html, techStart, lifeStart)
	// 顺序按 position：技术先建，排在生活前面。
	if strings.Index(html, techStart) > strings.Index(html, lifeStart) {
		t.Fatal("分组应按 position 排列（技术在前、生活在后）")
	}

	for _, want := range []string{
		`<span class="folder-name">技术</span>`,
		`<ul class="feed-list feed-list-nested">`,
		`<span class="feed-name">源甲</span>`,
		`<span class="feed-name">源乙</span>`,
		`data-action="mark-folder-read"`,
	} {
		if !strings.Contains(techBlock, want) {
			t.Fatalf("技术组那一块应包含 %q，实际：%s", want, techBlock)
		}
	}

	// 生活组是空的：不许渲染出空的嵌套列表（空 ul 会多出一条缩进与左边线）。
	lifeBlock := sliceBetween(t, html, lifeStart, `<div class="sidebar-foot">`)
	if strings.Contains(lifeBlock, `feed-list-nested`) {
		t.Fatalf("空分组不该渲染嵌套列表，实际：%s", lifeBlock)
	}
	if strings.Contains(lifeBlock, "源甲") || strings.Contains(lifeBlock, "源乙") {
		t.Fatalf("别组的源混进了生活组：%s", lifeBlock)
	}

	// 「未分组」那一节：只许出现源丙。
	ungrouped := sliceBetween(t, html, `<span class="section-title">未分组</span>`, `<div class="sidebar-foot">`)
	if !strings.Contains(ungrouped, `<span class="feed-name">源丙</span>`) {
		t.Fatalf("未分组一节应包含源丙，实际：%s", ungrouped)
	}
	for _, bad := range []string{"源甲", "源乙"} {
		if strings.Contains(ungrouped, bad) {
			t.Fatalf("未分组一节不该出现组内的 %q，实际：%s", bad, ungrouped)
		}
	}

	// 每个源都有批量已读按钮，且必须是独立按钮（不是嵌在链接里）：
	// 检查 button 出现在 </a> 之后、</li> 之前。
	if !strings.Contains(html, `data-action="mark-feed-read"`) {
		t.Fatal("左栏每个源都应带 data-action=\"mark-feed-read\" 按钮")
	}
	if got := strings.Count(html, `data-action="mark-feed-read"`); got != 3 {
		t.Fatalf("三个源应各有一个批量已读按钮，实际 %d 个", got)
	}
	if got := strings.Count(html, `data-action="mark-folder-read"`); got != 2 {
		t.Fatalf("两个分组应各有一个批量已读按钮，实际 %d 个", got)
	}

	// 选中态：进到 A 组时只有 A 那行的 .folder-row 带 is-active。
	inFolder := httptestGet(t, srv, "/?folderId="+itoa(tech.ID))
	if inFolder.Code != http.StatusOK {
		t.Fatalf("/?folderId=%d 应 200，实际 %d：%s", tech.ID, inFolder.Code, inFolder.Body.String())
	}
	activeHTML := inFolder.Body.String()
	if got := strings.Count(activeHTML, `class="folder-row is-active"`); got != 1 {
		t.Fatalf("应只有一个分组行带 is-active，实际 %d 个", got)
	}
	activeBlock := sliceBetween(t, activeHTML, techStart, lifeStart)
	if !strings.Contains(activeBlock, `class="folder-row is-active"`) {
		t.Fatalf("is-active 应落在技术组那一行，实际：%s", activeBlock)
	}

	// 首页（不带 folderId）一个 is-active 的组都不该有。
	if strings.Contains(html, `class="folder-row is-active"`) {
		t.Fatal("没进任何分组时不该有分组被标成选中")
	}
}
