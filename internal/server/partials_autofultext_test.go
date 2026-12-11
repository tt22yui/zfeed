package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tt22yui/zfeed/internal/sanitize"
	"github.com/tt22yui/zfeed/internal/store"
)

// longParagraph 造一段足够长的纯文本，用来表达「源已经给了正文」。
func longParagraph(runes int) string {
	return strings.Repeat("正", runes)
}

// TestNeedsAutoFullText 盯住「打开文章时自动展开」的判定规则（PLAN §2 #8）。
//
// 判定错两个方向都有代价：多抓一次是白耗原站带宽与一个请求，
// 少抓一次则用户永远只能看到导语。
func TestNeedsAutoFullText(t *testing.T) {
	const url = "https://example.com/post/1"

	cases := []struct {
		name  string
		entry store.Entry
		want  bool
	}{
		{
			name:  "已有正文 → 不抓",
			entry: store.Entry{URL: url, Content: "<p>已经抓过的全文</p>", Summary: "<p>短</p>"},
			want:  false,
		},
		{
			name:  "正文只有空白也算没有",
			entry: store.Entry{URL: url, Content: "  \n\t ", Summary: "<p>短摘要</p>"},
			want:  true,
		},
		{
			name:  "摘要很短 → 抓",
			entry: store.Entry{URL: url, Summary: "<p>一句话导语</p>"},
			want:  true,
		},
		{
			name:  "摘要为空 → 抓",
			entry: store.Entry{URL: url},
			want:  true,
		},
		{
			name:  "摘要长且没有全文入口 → 不抓",
			entry: store.Entry{URL: url, Summary: "<p>" + longParagraph(1200) + "</p>"},
			want:  false,
		},
		{
			name:  "摘要长但写着阅读全文 → 抓",
			entry: store.Entry{URL: url, Summary: "<p>" + longParagraph(1200) + "……阅读全文</p>"},
			want:  true,
		},
		{
			name:  "英文 continue reading 同样算",
			entry: store.Entry{URL: url, Summary: "<p>" + longParagraph(1200) + " Continue Reading</p>"},
			want:  true,
		},
		{
			name:  "原文地址为空 → 不抓（后端只会回 400）",
			entry: store.Entry{Summary: "<p>短摘要</p>"},
			want:  false,
		},
		{
			name:  "地址只有空白也算空",
			entry: store.Entry{URL: "   ", Summary: "<p>短摘要</p>"},
			want:  false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := needsAutoFullText(c.entry); got != c.want {
				t.Fatalf("needsAutoFullText = %v，期望 %v", got, c.want)
			}
		})
	}
}

// TestNeedsAutoFullTextSummaryBoundary 盯住 1000 rune 这个阈值**两边**的边界。
//
// 阈值两侧只差一个字，判定错一边的后果不对称：999 被判成「够长」用户永远看不到正文，
// 1000 被判成「太短」则每打开一篇都白抓一次原站。另外还要钉住「按纯文本计字数」——
// 判定用的是 sanitize.PlainText，源摘要里的 <p>/<br> 不能算进这 1000 个字里。
func TestNeedsAutoFullTextSummaryBoundary(t *testing.T) {
	const url = "https://example.com/post/1"

	cases := []struct {
		name    string
		summary string
		want    bool
	}{
		{
			name:    "纯文本恰 999 rune → 抓（差一个字到阈值）",
			summary: "<p>" + longParagraph(999) + "</p>",
			want:    true,
		},
		{
			name:    "纯文本恰 1000 rune → 不抓（不含全文入口）",
			summary: "<p>" + longParagraph(1000) + "</p>",
			want:    false,
		},
		{
			name:    "1000 rune 且带「阅读全文」→ 抓（长度够但文案说明是导语）",
			summary: "<p>" + longParagraph(1000) + "……阅读全文</p>",
			want:    true,
		},
		{
			// 标签不计入字数：200 个 <p>/</p> 包着 999 个字，仍然是「短摘要」。
			name:    "标签不计入字数（999 字外套 200 个标签仍算短）",
			summary: strings.Repeat("<p>", 100) + longParagraph(999) + strings.Repeat("</p>", 100),
			want:    true,
		},
		{
			// 正文结束语里能合法出现「全文完」这种词，而 fullTextHintRe 里有一条裸
			// 「全文」——这条用例记录的是**当前**行为（会多抓一次），
			// 属于可接受的误报：代价只是打开时多一次请求，失败仍回落摘要。
			// 若以后把裸「全文」从正则里去掉，这条期望值要一起改。
			name:    "现状：长摘要末尾写「全文完」也会触发抓取（已知误报）",
			summary: "<p>" + longParagraph(1000) + "全文完</p>",
			want:    true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := needsAutoFullText(store.Entry{URL: url, Summary: c.summary})
			if got != c.want {
				t.Fatalf("needsAutoFullText(%d rune 纯文本) = %v，期望 %v",
					utf8.RuneCountInString(sanitize.PlainText(c.summary)), got, c.want)
			}
		})
	}
}

// TestNeedsAutoFullTextURLScheme 盯住「原文地址必须是 http(s) 绝对地址」。
//
// 这条曾经只 TrimSpace 判空，注释却写着「有 http(s) 原文地址」—— 非 http(s)
// 的地址（file: / javascript: / 相对路径）会让前端多发一个注定 400
// （entry_url_invalid）的请求。现在实现补齐了 scheme 校验，本用例钉住新行为：
// 非 http(s) 一律不抓，因为它们无论如何都抓不到网页。
func TestNeedsAutoFullTextURLScheme(t *testing.T) {
	cases := map[string]bool{
		"file:///etc/passwd":    false,
		"javascript:alert(1)":   false,
		"ftp://example.com/a":   false,
		"//example.com/a":       false, // 协议相对，没有 scheme
		"/relative/path":        false,
		"http://":               false, // 有 scheme 但没有主机
		"https://example.com/a": true,
		"http://example.com/a":  true,
		"HTTPS://Example.COM/a": true, // scheme 大小写不敏感
		"":                      false,
		"  \t ":                 false,
	}
	for raw, want := range cases {
		entry := store.Entry{URL: raw, Summary: "<p>短</p>"}
		if got := needsAutoFullText(entry); got != want {
			t.Fatalf("URL=%q 时 needsAutoFullText = %v，期望 %v", raw, got, want)
		}
	}
}

// TestNewReaderViewAutoFullText 确认判定结果真的落到了渲染数据上，
// 否则模板里的 data-auto-fulltext 永远不会出现。
func TestNewReaderViewAutoFullText(t *testing.T) {
	short := newReaderView(store.Entry{URL: "https://example.com/a", Summary: "<p>导语</p>"})
	if !short.AutoFullText {
		t.Fatal("摘要很短的源应标记自动抓全文")
	}

	full := newReaderView(store.Entry{
		URL:     "https://example.com/a",
		Content: "<p>" + longParagraph(1200) + "</p>",
	})
	if full.AutoFullText {
		t.Fatal("已有正文时不该再自动抓")
	}
}

// TestReaderFragmentsCarryAutoFullTextAttr 走完整渲染链路，
// 确认 <article> 上真的带出了 data-auto-fulltext（模板与 readerView 没对歪）。
func TestReaderFragmentsCarryAutoFullTextAttr(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	feed := mustCreateSettingsFeed(t, st, "https://example.com/feed", "示例源")
	if _, err := st.InsertEntries(ctx, feed.ID, []store.Entry{{
		GUID:        "g1",
		URL:         "https://example.com/post/1",
		Title:       "只有导语的文章",
		Summary:     "<p>一句话导语</p>",
		PublishedAt: "2026-12-11T02:00:00Z",
		FetchedAt:   "2026-12-11T02:00:00Z",
	}}); err != nil {
		t.Fatalf("插入测试文章失败: %v", err)
	}

	entries, _, err := st.ListEntries(ctx, store.Filter{Limit: 10})
	if err != nil || len(entries) != 1 {
		t.Fatalf("读取测试文章失败: %v（%d 篇）", err, len(entries))
	}
	entryID := entries[0].ID

	readerFragment := func(t *testing.T) string {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/partials/reader/"+itoa(entryID), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("/partials/reader 应 200，实际 %d", rec.Code)
		}
		return rec.Body.String()
	}

	if html := readerFragment(t); !strings.Contains(html, `data-auto-fulltext="1"`) {
		t.Fatalf("摘要很短的阅读区片段应带 data-auto-fulltext=\"1\"：%s", html)
	}

	// 已经有正文的文章不该带这个标记。
	if err := st.SetEntryContent(ctx, entryID, "<p>"+longParagraph(1200)+"</p>"); err != nil {
		t.Fatalf("写入正文失败: %v", err)
	}
	if html := readerFragment(t); strings.Contains(html, "data-auto-fulltext") {
		t.Fatalf("已有正文时不该带 data-auto-fulltext：%s", html)
	}
}
