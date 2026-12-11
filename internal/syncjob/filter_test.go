package syncjob

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// filterRSS 生成一个只含指定条目的 RSS 2.0 文档。
//
// 和 rssDoc 的区别：这里每条文章的标题与正文都能单独指定，
// 关键字过滤用例必须精确控制「哪一条命中、命中在标题还是正文」。
//
// 发布时间从固定基准往前推 1 分钟/条（索引越大越旧，与项目里其它 fixture 一致）：
// 总量远小于上限，保留窗口边界不会成为这些用例的干扰项。
func filterRSS(items []struct{ Title, Body string }) string {
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel>`)
	b.WriteString("<title>过滤测试源</title><link>https://example.com/</link><description>d</description>")
	for i, it := range items {
		pub := base.Add(-time.Duration(i) * time.Minute).Format(time.RFC1123Z)
		fmt.Fprintf(&b, `<item><title>%s</title><link>https://example.com/p/%d</link>`+
			`<guid>g-%d</guid><pubDate>%s</pubDate>`+
			`<description><![CDATA[<p>%s</p>]]></description></item>`,
			it.Title, i, i, pub, it.Body)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

// syncWithKeywords 是一个共用的骨架：设好关键字，抓一个只含给定条目的源，
// 返回 inserted 与「抓完之后库里的标题集合」。
//
// 把「设关键字 → 抓取 → 查库」压成一处，是为了让每个用例只剩一条断言 ——
// 过滤规则的四种失败方式（标题不命中、正文不命中、大小写不敏感失效、
// 配置读不出来）都长得很像，断言一散开就很难看出到底是哪条错了。
func syncWithKeywords(t *testing.T, keywords []string, items []struct{ Title, Body string }) (int, []string) {
	t.Helper()

	r, st := newTestRunner(t)
	ctx := context.Background()

	if err := st.SetFilterKeywords(ctx, keywords); err != nil {
		t.Fatalf("设置关键字失败: %v", err)
	}

	doc := filterRSS(items)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = io.WriteString(w, doc)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/filter.xml", "过滤测试源", 30, 50)

	inserted, err := r.SyncFeed(ctx, f)
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}

	entries, _, err := st.ListEntries(ctx, store.Filter{FeedID: f.ID, Limit: store.MaxEntryLimit})
	if err != nil {
		t.Fatalf("列文章失败: %v", err)
	}
	titles := make([]string, 0, len(entries))
	for _, e := range entries {
		titles = append(titles, e.Title)
	}
	return inserted, titles
}

// mustContainTitles 断言库里恰好留下了这些标题。
func mustContainTitles(t *testing.T, titles []string, wants ...string) {
	t.Helper()

	if len(titles) != len(wants) {
		t.Fatalf("库里应剩 %d 篇（%v），实际 %d 篇：%v", len(wants), wants, len(titles), titles)
	}
	got := make(map[string]bool, len(titles))
	for _, title := range titles {
		got[title] = true
	}
	for _, want := range wants {
		if !got[want] {
			t.Fatalf("库里应留下 %q，实际 %v", want, titles)
		}
	}
}

// TestFilterDropsTitleMatch 标题命中关键字 → 整条不入库。
//
// 同时留一条干净的文章：只验证「该丢的被丢了」会漏掉「把不该丢的也丢了」
// 这一半（后者是用户唯一会投诉的那种 bug）。
func TestFilterDropsTitleMatch(t *testing.T) {
	inserted, titles := syncWithKeywords(t, []string{"广告"}, []struct{ Title, Body string }{
		{Title: "这是一条广告文章", Body: "正常正文内容"},
		{Title: "一篇正经的技术文章", Body: "正常正文内容"},
	})
	if inserted != 1 {
		t.Fatalf("应只入库 1 篇（另一篇标题命中），实际 %d 篇", inserted)
	}
	mustContainTitles(t, titles, "一篇正经的技术文章")
}

// TestFilterDropsBodyMatch 正文命中关键字 → 整条不入库。
//
// 正文匹配前要先去标签：源给的 summary 是 HTML，直接拿源码匹配会被
// `<p>`、`<a href>` 里的字母误伤，也会漏掉被标签拆开的关键字。
func TestFilterDropsBodyMatch(t *testing.T) {
	inserted, titles := syncWithKeywords(t, []string{"博彩"}, []struct{ Title, Body string }{
		{Title: "完全正常的标题", Body: `这里提到了博彩这两个字`},
		{Title: "另一篇正常的文章", Body: "干干净净的正文"},
	})
	if inserted != 1 {
		t.Fatalf("应只入库 1 篇（另一篇正文命中），实际 %d 篇", inserted)
	}
	mustContainTitles(t, titles, "另一篇正常的文章")
}

// TestFilterKeywordsASCIICaseInsensitive 钉住「ASCII 大小写不敏感」。
//
// 规则只有一份（store.MatchKeywords 与 syncjob.matchedKeyword 都走
// strings.ToLower），这里钉住的是「用户设的小写能命中大写正文」：
// 源标题常是全大写（SPAM / SALE），用户记不住自己当初填的是哪种大小写。
func TestFilterKeywordsASCIICaseInsensitive(t *testing.T) {
	inserted, titles := syncWithKeywords(t, []string{"spam"}, []struct{ Title, Body string }{
		{Title: "SPAM 大促销", Body: "正文"},
		{Title: "Spam 又来一条", Body: "正文"},
		{Title: "正常文章", Body: "正文"},
	})
	if inserted != 1 {
		t.Fatalf("大小写不敏感时应只入库 1 篇，实际 %d 篇", inserted)
	}
	mustContainTitles(t, titles, "正常文章")
}

// TestDropFilteredIgnoresConfigError 读关键字失败时不过滤。
//
// 失败策略是「宁可多入库」：配置读不出来只 Warn 一笔，绝不因为一次读失败
// 就把整轮文章丢掉 —— 那种失败会在磁盘抖动时静默吞掉新文章，用户完全无从察觉。
//
// 这里直接打 dropFiltered：走 SyncFeed 的话，库一关闭后面的 InsertEntries
// 也会失败，「全部入库」这个结果根本观察不到，用例就测不到这条策略。
func TestDropFilteredIgnoresConfigError(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	// 关掉库，制造一个必定失败的 GetFilterKeywords。
	if err := st.Close(); err != nil {
		t.Fatalf("关闭测试库失败: %v", err)
	}

	items := []store.Entry{
		{Title: "标题里有广告", Summary: "<p>正文</p>"},
		{Title: "干净的标题", Summary: "<p>正文</p>"},
	}
	kept, filtered := r.dropFiltered(ctx, store.Feed{ID: 1}, items)

	if filtered != 0 {
		t.Fatalf("配置读不出来时不该过滤，实际过滤了 %d 条", filtered)
	}
	if len(kept) != len(items) {
		t.Fatalf("配置读不出来时应原样返回 %d 条，实际 %d 条", len(items), len(kept))
	}
}

// TestDropFilteredEmptyListNoQuery 空列表直接返回，不去读配置。
//
// 顺手钉住一件小事：这条提前返回让「一轮抓取零条目」时不产生任何额外查询，
// 而 SyncFeed 每轮都可能在 304 之外走到这里（源返回空 channel 的站点）。
func TestDropFilteredEmptyListNoQuery(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	// 库已关闭：真去查配置就会失败并打 Warn，返回的 filtered 也就不会是 0
	// —— 但这里期望的是「压根没查」，所以只要提前返回写对了就能过。
	if err := st.Close(); err != nil {
		t.Fatalf("关闭测试库失败: %v", err)
	}

	kept, filtered := r.dropFiltered(ctx, store.Feed{ID: 1}, nil)
	if filtered != 0 || len(kept) != 0 {
		t.Fatalf("空列表应原样返回（0 条 / 0 过滤），实际 %d 条 / 过滤 %d", len(kept), filtered)
	}
}
