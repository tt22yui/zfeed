package ingest

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

func TestItemsNormalize(t *testing.T) {
	published := time.Date(2026, 12, 9, 2, 0, 0, 987654321, time.UTC)
	feed := &gofeed.Feed{
		Title: "示例源",
		Link:  "https://example.com/",
		Items: []*gofeed.Item{
			{
				Title:           "<b>第一篇</b>",
				Link:            "/posts/1",
				Description:     `<p>摘要</p><img src="/img/cover.png" srcset="/img/cover.png 1x, /img/cover@2x.png 2x">`,
				GUID:            "",
				PublishedParsed: &published,
			},
		},
	}

	items := Items(feed, "https://example.com/feed.xml", time.Now())
	if len(items) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(items))
	}
	got := items[0]

	if got.URL != "https://example.com/posts/1" {
		t.Fatalf("链接没有绝对化：%s", got.URL)
	}
	if got.Title != "第一篇" {
		t.Fatalf("标题没有转成纯文本：%q", got.Title)
	}
	if got.PublishedAt != "2026-12-09T02:00:00Z" {
		t.Fatalf("时间格式不是 RFC3339 秒级 UTC：%s", got.PublishedAt)
	}
	if len(got.GUID) != 40 {
		t.Fatalf("无 guid 时应该用 sha1 兜底，实际：%q", got.GUID)
	}
	if !strings.Contains(got.Summary, ProxyPath+"?url=") {
		t.Fatalf("正文图片没有改写成代理地址：%s", got.Summary)
	}
	if !strings.Contains(got.Summary, url.QueryEscape("https://example.com/img/cover@2x.png")) {
		t.Fatalf("srcset 没有处理：%s", got.Summary)
	}
	if got.ThumbURL != ProxyURL("https://example.com/img/cover.png", "https://example.com/posts/1") {
		t.Fatalf("缩略图应回落到正文第一张图：%s", got.ThumbURL)
	}
	if !strings.Contains(got.ThumbURL, "ref="+url.QueryEscape("https://example.com")) {
		t.Fatalf("代理地址应带上文章站点作为 ref：%s", got.ThumbURL)
	}
	if strings.Contains(got.Summary, "<script") {
		t.Fatalf("正文没有经过清洗：%s", got.Summary)
	}
}

func TestItemsThumbPriority(t *testing.T) {
	published := time.Now().UTC()
	feed := &gofeed.Feed{
		Link: "https://example.com/",
		Items: []*gofeed.Item{
			{
				Title:           "有 enclosure",
				Link:            "https://example.com/a",
				Description:     `<img src="/body.png">`,
				GUID:            "a",
				PublishedParsed: &published,
				Enclosures: []*gofeed.Enclosure{
					{URL: "https://cdn.example.com/enclosure.jpg", Type: "image/jpeg"},
					{URL: "https://cdn.example.com/audio.mp3", Type: "audio/mpeg"},
				},
			},
		},
	}

	items := Items(feed, "https://example.com/feed.xml", time.Now())
	if len(items) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(items))
	}
	if items[0].ThumbURL != ProxyURL("https://cdn.example.com/enclosure.jpg", "https://example.com/a") {
		t.Fatalf("enclosure 应优先于正文首图：%s", items[0].ThumbURL)
	}
}

// TestProxyURLCarriesArticleRef 是「防盗链真的能救回来」的关键：
// ref 必须是文章站点，不能是图片 CDN 域名。
func TestProxyURLCarriesArticleRef(t *testing.T) {
	got := ProxyURL("https://mmbiz.qpic.cn/a.png", "https://mp.weixin.qq.com/s/abc?x=1")
	want := ProxyPath + "?url=" + url.QueryEscape("https://mmbiz.qpic.cn/a.png") +
		"&ref=" + url.QueryEscape("https://mp.weixin.qq.com")
	if got != want {
		t.Fatalf("代理地址不对：\n got  %s\n want %s", got, want)
	}

	// 没有文章地址时不带 ref，代理端会回落到图片域名。
	if bare := ProxyURL("https://mmbiz.qpic.cn/a.png", ""); strings.Contains(bare, "ref=") {
		t.Fatalf("空 ref 不应出现 ref 参数：%s", bare)
	}
	// 非 http(s) 的文章地址同样不生成 ref，避免把 file:// / javascript: 传下去。
	if bad := ProxyURL("https://mmbiz.qpic.cn/a.png", "javascript:alert(1)"); strings.Contains(bad, "ref=") {
		t.Fatalf("非法 ref 不应出现 ref 参数：%s", bad)
	}
}

func TestItemsFallbackGUIDIsStable(t *testing.T) {
	published := time.Now().UTC()
	build := func() *gofeed.Feed {
		return &gofeed.Feed{
			Link: "https://example.com/",
			Items: []*gofeed.Item{{
				Title:           "稳定",
				Link:            "https://example.com/stable",
				GUID:            "",
				PublishedParsed: &published,
			}},
		}
	}

	first := Items(build(), "https://example.com/feed.xml", time.Now())
	second := Items(build(), "https://example.com/feed.xml", time.Now())
	if first[0].GUID != second[0].GUID {
		t.Fatalf("兜底 guid 不稳定：%s vs %s", first[0].GUID, second[0].GUID)
	}
}

// TestBodyHTMLInjectsLazyLoading 是「无图模式」的前置条件：
// 正文图片没有 loading 属性，浏览器仍会下视口外的图；这里补上 lazy 才算真正省流量。
func TestBodyHTMLInjectsLazyLoading(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
		bad  []string
	}{
		{
			name: "没有 loading 时补上",
			raw:  `<p>x</p><img src="https://example.com/a.png">`,
			want: `loading="lazy"`,
		},
		{
			name: "大写标签也要补（源站常写成 <IMG>）",
			raw:  `<IMG SRC="https://example.com/a.png">`,
			want: `loading="lazy"`,
		},
		{
			name: "自闭合写法属性要插在 /> 之前",
			raw:  `<img src="https://example.com/a.png" />`,
			want: `loading="lazy"`,
			bad:  []string{`/ loading=`},
		},
		{
			name: "已有 loading 不重复注入",
			raw:  `<img src="https://example.com/a.png" loading="eager">`,
			want: `loading="eager"`,
			bad:  []string{`loading="lazy"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BodyHTML("https://example.com/", tc.raw, "https://example.com/p/1")
			if !strings.Contains(got, tc.want) {
				t.Fatalf("期望含 %q，实际：%s", tc.want, got)
			}
			for _, bad := range tc.bad {
				if strings.Contains(got, bad) {
					t.Fatalf("不该出现 %q，实际：%s", bad, got)
				}
			}
		})
	}
}
