package server

import (
	"context"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// TestEmptyStateCopy 钉住「空态文案按视图选」这条规则本身（纯函数层）。
//
// 背景：以前所有视图都写死「还没有订阅源 / 粘贴站点首页」，于是「清空全部」之后
// 左栏明明有一排源，中间栏却说「还没有订阅源」—— 把用户引向一个刚做完的动作。
// 这里逐个视图钉住标题与副文案的**配对**：两者必须讲同一件事，
// 不许出现「还没有文章」配「粘贴站点首页」这种拼错的组合。
func TestEmptyStateCopy(t *testing.T) {
	cases := []struct {
		name     string
		view     string
		hasFeeds bool
		wantT    string
		wantText string
	}{
		{
			name:     "all 有源 → 缺的是文章，不是订阅",
			view:     "all",
			hasFeeds: true,
			wantT:    "还没有文章",
			wantText: "点左栏顶部的刷新按钮抓一次，或换个视图看看。",
		},
		{
			name:     "all 无源 → 保持原来的引导文案",
			view:     "all",
			hasFeeds: false,
			wantT:    "还没有订阅源",
			wantText: "粘贴站点首页或 feed 地址，竹简会自己找出订阅入口。",
		},
		{
			name:     "starred",
			view:     "starred",
			hasFeeds: true,
			wantT:    "还没有星标文章",
			wantText: "在文章里点一下星标，之后就会出现在这里。",
		},
		{
			name:     "unread",
			view:     "unread",
			hasFeeds: true,
			wantT:    "没有未读文章",
			wantText: "全部读完了。新文章抓到后会出现在这里。",
		},
		{
			name:     "feed",
			view:     "feed",
			hasFeeds: true,
			wantT:    "这个订阅源还没有文章",
			wantText: "点左栏顶部的刷新按钮抓一次，新文章会出现在这里。",
		},
		{
			name:     "folder",
			view:     "folder",
			hasFeeds: true,
			wantT:    "这个分组还没有文章",
			wantText: "点左栏顶部的刷新按钮抓一次，新文章会出现在这里。",
		},
		{
			// 视图取值与「有没有源」无关：星标为空只是还没收藏，不该劝人去加源。
			name:     "starred 无源也不改口",
			view:     "starred",
			hasFeeds: false,
			wantT:    "还没有星标文章",
			wantText: "在文章里点一下星标，之后就会出现在这里。",
		},
		{
			// 设置页也走 baseData（view="settings"），那一页不渲染空态，
			// 落进默认分支即可 —— 这里钉住它不会 panic、也不会给出空串。
			name:     "未知视图落进默认分支",
			view:     "settings",
			hasFeeds: true,
			wantT:    "还没有文章",
			wantText: "点左栏顶部的刷新按钮抓一次，或换个视图看看。",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotT, gotText := emptyCopy(c.view, c.hasFeeds)
			if gotT != c.wantT {
				t.Fatalf("emptyCopy(%q, %v) 标题 = %q，期望 %q", c.view, c.hasFeeds, gotT, c.wantT)
			}
			if gotText != c.wantText {
				t.Fatalf("emptyCopy(%q, %v) 副文案 = %q，期望 %q", c.view, c.hasFeeds, gotText, c.wantText)
			}
		})
	}
}

// TestEmptyStateCopyRendered 走完整渲染链路，确认空态真的按视图落到页面上。
//
// 单元层断言的是函数返回值，这层断言的是「pageData 那两个字段确实被它填了」——
// 两者之间断一次，页面上就还是旧文案。
func TestEmptyStateCopyRendered(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	// 场景一：空库。左栏一个源都没有，文案该劝人去添加订阅。
	if html := httptestGet(t, srv, "/").Body.String(); !strings.Contains(html, "还没有订阅源") {
		t.Fatalf("空库的首页应显示「还没有订阅源」：%s", html)
	}

	// 建一个源但不放文章：这是「有源但 0 篇」，也是「清空全部」之后的真实状态。
	feed := mustCreateSettingsFeed(t, st, "https://example.com/feed", "示例源")

	html := httptestGet(t, srv, "/").Body.String()
	if !strings.Contains(html, "还没有文章") {
		t.Fatalf("有源但 0 篇时应显示「还没有文章」：%s", html)
	}
	if strings.Contains(html, "还没有订阅源") {
		t.Fatalf("有源时不该再说「还没有订阅源」（这正是本次修的缺陷）：%s", html)
	}
	// 空态块在模板里一直存在，没有文章时才会去掉 hidden —— 所以真正要断言的是
	// 它「可见」这件事，不能只搜文案（隐藏的块里也带着文案）。
	if !strings.Contains(html, `id="stream-empty">`) {
		t.Fatalf("有源但 0 篇时空态块应可见（不带 hidden）：%s", html)
	}
	// 「添加订阅」按钮的条件是 and (eq .View "all") (not .Feeds)，有源时不该出现。
	// 只认空态里那颗（btn-primary），左栏那颗 icon-btn 是一直都有的。
	if strings.Contains(html, `class="btn-primary" type="button" data-action="add-feed"`) {
		t.Fatalf("有源时空态不该出现「添加订阅」按钮：%s", html)
	}

	// 该源的视图：文案要说「这个订阅源」，而不是笼统的「还没有文章」。
	feedHTML := httptestGet(t, srv, "/?feedId="+itoa(feed.ID)).Body.String()
	if !strings.Contains(feedHTML, "这个订阅源还没有文章") {
		t.Fatalf("feed 视图应显示「这个订阅源还没有文章」：%s", feedHTML)
	}

	// 分组视图：先把源放进一个新建的组，再看组视图。
	folder, err := st.CreateFolder(ctx, "技术")
	if err != nil {
		t.Fatalf("创建分组失败: %v", err)
	}
	mustAttachFeedToFolder(t, st, feed.ID, folder.ID)
	folderHTML := httptestGet(t, srv, "/?folderId="+itoa(folder.ID)).Body.String()
	if !strings.Contains(folderHTML, "这个分组还没有文章") {
		t.Fatalf("folder 视图应显示「这个分组还没有文章」：%s", folderHTML)
	}

	// 未读视图：一篇都没有未读时（这里库里本来就没文章）说的是「没有未读文章」。
	unreadHTML := httptestGet(t, srv, "/?view=unread").Body.String()
	if !strings.Contains(unreadHTML, "没有未读文章") {
		t.Fatalf("未读视图应显示「没有未读文章」：%s", unreadHTML)
	}

	// 星标视图。
	starredHTML := httptestGet(t, srv, "/starred").Body.String()
	if !strings.Contains(starredHTML, "还没有星标文章") {
		t.Fatalf("星标视图应显示「还没有星标文章」：%s", starredHTML)
	}

	// 反向兜底：每种视图都只有自己那一句，别串味。
	pairs := []struct {
		name  string
		html  string
		own   string
		wrong []string
	}{
		{
			name:  "feed 视图不该带分组文案",
			html:  feedHTML,
			own:   "这个订阅源还没有文章",
			wrong: []string{"这个分组还没有文章", "还没有订阅源", "没有未读文章"},
		},
		{
			name:  "folder 视图不该带源文案",
			html:  folderHTML,
			own:   "这个分组还没有文章",
			wrong: []string{"这个订阅源还没有文章", "还没有订阅源"},
		},
		{
			name:  "星标视图不该带总库文案",
			html:  starredHTML,
			own:   "还没有星标文章",
			wrong: []string{"还没有订阅源", "还没有文章"},
		},
	}
	for _, p := range pairs {
		if !strings.Contains(p.html, p.own) {
			t.Fatalf("%s：缺少自己的文案 %q", p.name, p.own)
		}
		for _, w := range p.wrong {
			if strings.Contains(p.html, w) {
				t.Fatalf("%s：不该出现 %q", p.name, w)
			}
		}
	}

	// 清空全部之后再回首页：源还在、文章没了 —— 这正是 QA 复现的路径。
	// 先塞两篇，确认列表非空（此时模板给空态块加 hidden，文案仍在 HTML 里）；
	// 再 purge，确认空态重新可见、且说的是「还没有文章」而不是「还没有订阅源」。
	if _, err := st.InsertEntries(ctx, feed.ID, []store.Entry{
		mkEntry(0, "p0", "https://example.com/0"),
		mkEntry(1, "p1", "https://example.com/1"),
	}); err != nil {
		t.Fatalf("插入文章失败: %v", err)
	}
	if html := httptestGet(t, srv, "/").Body.String(); !strings.Contains(html, `id="stream-empty" hidden`) {
		t.Fatalf("有文章时空态块应带 hidden：%s", html)
	}
	if _, err := st.PurgeEntries(ctx, store.PurgeAll); err != nil {
		t.Fatalf("清空文章失败: %v", err)
	}
	purgedHTML := httptestGet(t, srv, "/").Body.String()
	if !strings.Contains(purgedHTML, `id="stream-empty">`) {
		t.Fatalf("清空全部后空态块应可见：%s", purgedHTML)
	}
	if !strings.Contains(purgedHTML, "还没有文章") || strings.Contains(purgedHTML, "还没有订阅源") {
		t.Fatalf("清空全部后应说「还没有文章」（源还在），实际：%s", purgedHTML)
	}
}
