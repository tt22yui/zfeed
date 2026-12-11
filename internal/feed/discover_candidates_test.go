package feed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pageWithAnchors 是一页「没有 link rel=alternate、但导航里有 feed 链接」的首页。
// 正文里刻意混入普通文章链接，验证候选收集不会把它们当成 feed。
const pageWithAnchors = `<!doctype html><html><head><title>只有 a 链接的站点</title></head>
<body>
<nav>
  <a href="/posts/2026/hello">最新一篇</a>
  <a href="/subscribe">订阅</a>
  <a href="/rss.xml">RSS</a>
</nav>
</body></html>`

// pageBare 是一页完全没有任何 feed 线索的首页：只能靠常见路径探测。
const pageBare = `<!doctype html><html><head><title>朴素站点</title></head><body></body></html>`

// TestCandidateURLs 单测「排序 / 去重 / 上限」，不发任何请求。
func TestCandidateURLs(t *testing.T) {
	t.Run("alternate 优先且绝对化", func(t *testing.T) {
		page := `<html><head><title>t</title>
			<link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body>
			<a href="/rss">RSS</a></body></html>`

		got := candidateURLs(page, "https://example.com/", "https://example.com/")
		if len(got) == 0 || got[0] != "https://example.com/feed.xml" {
			t.Fatalf("第一个候选应是 alternate 地址，实际 %v", got)
		}
		for i, href := range got {
			if !strings.HasPrefix(href, "https://example.com/") {
				t.Fatalf("候选 %d 没有绝对化：%q", i, href)
			}
		}
	})

	t.Run("只收 feed 形状的 a 链接", func(t *testing.T) {
		got := candidateURLs(pageWithAnchors, "https://blog.example.com/", "https://blog.example.com/")
		if len(got) == 0 || got[0] != "https://blog.example.com/rss.xml" {
			t.Fatalf("应命中导航里的 /rss.xml，实际 %v", got)
		}
		for _, href := range got {
			if strings.Contains(href, "/posts/") || strings.Contains(href, "/subscribe") {
				t.Fatalf("普通文章链接不该进候选：%q", href)
			}
		}
	})

	t.Run("常见路径兜底", func(t *testing.T) {
		got := candidateURLs(pageBare, "https://sspai.example.com/", "https://sspai.example.com/")
		if len(got) == 0 {
			t.Fatal("没有任何 link/a 时也要给出常见路径候选")
		}
		if got[0] != "https://sspai.example.com/feed" {
			t.Fatalf("首个探测路径应是 /feed，实际 %v", got)
		}
		want := map[string]bool{
			"https://sspai.example.com/rss":       true,
			"https://sspai.example.com/index.xml": true,
		}
		for _, href := range got {
			delete(want, href)
		}
		if len(want) > 0 {
			t.Fatalf("常见路径缺失：%v（实际 %v）", want, got)
		}
	})

	t.Run("去重与上限", func(t *testing.T) {
		// 同一个地址出现四次（link + 三个 a），只能留一个；
		// 再加上常见路径，总数不能超过 maxCandidates。
		page := `<html><head>
			<link rel="alternate" type="application/rss+xml" href="/feed">
			<link rel="alternate" type="application/atom+xml" href="/feed">
			</head><body>
			<a href="/feed">a</a><a href="./feed/">b</a><a href="https://example.com/feed">c</a>
			</body></html>`

		got := candidateURLs(page, "https://example.com/", "https://example.com/")
		if len(got) > maxCandidates {
			t.Fatalf("候选数 %d 超过上限 %d：%v", len(got), maxCandidates, got)
		}
		count := 0
		for _, href := range got {
			if href == "https://example.com/feed" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("/feed 应只出现一次，实际 %d 次：%v", count, got)
		}
	})

	t.Run("非 http 链接被丢弃", func(t *testing.T) {
		got := candidateURLs(`<html><body><a href="mailto:x@y">m</a></body></html>`,
			"https://example.com/", "https://example.com/")
		for _, href := range got {
			if strings.HasPrefix(href, "mailto:") {
				t.Fatalf("mailto 不该进候选：%v", got)
			}
		}
	})

	// 相对锚点必须按页面目录解析。这条曾经是真实缺陷：feedAnchors 在绝对化
	// **之前**就用 looksLikeFeedPath 过滤，导致 /blog/ 页面里的
	// `<a href="feed">` 被当成与基址无关的碎片，/blog/feed 永远发现不了。
	t.Run("相对锚点按页面目录绝对化", func(t *testing.T) {
		page := `<html><body><a href="feed">RSS</a><a href="feed.xml">XML</a></body></html>`
		got := candidateURLs(page, "https://example.com/blog/", "https://example.com/blog/")

		want := map[string]bool{
			"https://example.com/blog/feed":     true,
			"https://example.com/blog/feed.xml": true,
		}
		for _, href := range got {
			delete(want, href)
		}
		if len(want) > 0 {
			t.Fatalf("相对锚点没有按页面目录解析出来：缺 %v（实际 %v）", want, got)
		}
	})

	// 评论 feed 形状与站点 feed 一样，但采纳它等于给用户装了一个只有评论的源。
	t.Run("评论 feed 锚点被跳过", func(t *testing.T) {
		page := `<html><body>
			<a href="/2026/12/hello/comments/feed">评论订阅</a>
			<a href="/Comments/feed">大写也算</a>
			<a href="/feed">站点订阅</a>
			</body></html>`
		got := candidateURLs(page, "https://example.com/", "https://example.com/")
		for _, href := range got {
			if strings.Contains(strings.ToLower(href), "/comments/") {
				t.Fatalf("评论 feed 不该进候选：%v", got)
			}
		}
		if len(got) == 0 || got[0] != "https://example.com/feed" {
			t.Fatalf("跳过评论锚点后首个候选应是 /feed，实际 %v", got)
		}
	})
}

// TestLooksLikeFeedPath 守住「不误收普通文章链接」这条闸门。
func TestLooksLikeFeedPath(t *testing.T) {
	cases := map[string]bool{
		"/feed":                    true,
		"/feed/":                   true,
		"/rss.xml":                 true,
		"/RSS":                     true,
		"/atom.xml":                true,
		"/blog/atom.xml":           true,
		"/comments/feed":           true,
		"/index.rss":               true,
		"/feed.atom":               true,
		"/posts/2026/hello":        false,
		"/subscribe":               false,
		"/":                        false,
		"mailto:someone@example.c": false,
	}
	for href, want := range cases {
		if got := looksLikeFeedPath(href); got != want {
			t.Fatalf("looksLikeFeedPath(%q) = %v，期望 %v", href, got, want)
		}
	}
}

// TestDiscoverByAnchors 覆盖「首页没有 link、导航里有 feed 链接」的站点。
func TestDiscoverByAnchors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageWithAnchors))
	})
	mux.HandleFunc("/rss.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(testRSS))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	got, err := New("test").Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("应从导航链接里发现 feed：%v", err)
	}
	if got.FeedURL != srv.URL+"/rss.xml" {
		t.Fatalf("FeedURL 应为 a 链接命中的地址，实际 %q", got.FeedURL)
	}
	if got.Title != "只有 a 链接的站点" {
		t.Fatalf("标题应取自页面 <title>，实际 %q", got.Title)
	}
}

// TestDiscoverByCommonPaths 覆盖「首页既没有 link 也没有 a 链接」的站点（少数派这类）。
func TestDiscoverByCommonPaths(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			// 其它路径全部软 404（回 HTML 首页），模拟真实站点的行为。
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(pageBare))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageBare))
	})
	// 只有 /rss.xml 是真的 feed：前两个探测路径（/feed、/rss）都会失败，
	// 用来验证「单个候选失败静默继续」。
	mux.HandleFunc("/rss.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(testRSS))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	got, err := New("test").Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("应通过常见路径探测发现 feed：%v", err)
	}
	if got.FeedURL != srv.URL+"/rss.xml" {
		t.Fatalf("FeedURL 应为探测命中的地址，实际 %q", got.FeedURL)
	}
	if got.SiteURL != srv.URL {
		t.Fatalf("SiteURL 应是页面地址本身，实际 %q", got.SiteURL)
	}
}

// TestDiscoverAllCandidatesFail 确认候选全部失败时仍是原来那句中文错误。
func TestDiscoverAllCandidatesFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageBare))
	}))
	t.Cleanup(srv.Close)

	_, err := New("test").Discover(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("所有候选都不是 feed 时应该报错")
	}
	if !strings.Contains(err.Error(), "没找到订阅链接") {
		t.Fatalf("错误文案应保持原样，实际 %q", err.Error())
	}
}

// TestDiscoverRelativeAnchor 复现并守住「相对锚点被丢掉」那条缺陷。
//
// 站点 /blog/ 页面的订阅入口写成 `<a href="feed">`（相对路径，没有前导斜杠），
// 真实地址是 /blog/feed。修之前 feedAnchors 拿原始 href 判形状、再交给
// candidateURLs 绝对化，两者对不上，这类站点一律报「没找到订阅链接」。
func TestDiscoverRelativeAnchor(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/blog/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/blog/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>博客</title></head>
			<body><a href="feed">RSS</a></body></html>`))
	})
	mux.HandleFunc("/blog/feed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(testRSS))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	got, err := New("test").Discover(context.Background(), srv.URL+"/blog/")
	if err != nil {
		t.Fatalf("相对锚点 <a href=\"feed\"> 应能发现 /blog/feed：%v", err)
	}
	if got.FeedURL != srv.URL+"/blog/feed" {
		t.Fatalf("FeedURL 应为 /blog/feed，实际 %q", got.FeedURL)
	}
}

// TestDiscoverSkipsCommentsFeeds 守住「评论 feed 不要占满候选名额」。
//
// 页面里挂满 6 个（正好是 maxCandidates）评论 feed 锚点，真正的站点 feed
// 只存在于常见路径 /feed。没有 /comments/ 过滤时六个名额被评论占完，
// /feed 连试都不会试，结果是发现失败。
func TestDiscoverSkipsCommentsFeeds(t *testing.T) {
	page := `<html><head><title>带评论 feed 的站点</title></head><body>
		<a href="/2026/01/a/comments/feed">评论1</a>
		<a href="/2026/01/b/comments/feed">评论2</a>
		<a href="/2026/01/c/comments/feed">评论3</a>
		<a href="/2026/01/d/comments/feed">评论4</a>
		<a href="/2026/01/e/comments/feed">评论5</a>
		<a href="/2026/01/f/comments/feed">评论6</a>
		</body></html>`

	mux := http.NewServeMux()
	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(testRSS))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	got, err := New("test").Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("评论 feed 不该占满候选名额，应探测到 /feed：%v", err)
	}
	if got.FeedURL != srv.URL+"/feed" {
		t.Fatalf("FeedURL 应为 /feed，实际 %q", got.FeedURL)
	}
}

// TestDiscoverDeadAnchorNotStored 守住「候选必须验证」：
// 导航里有一条 /feed 但它是 404，不能把它当结果存进库。
func TestDiscoverDeadAnchorNotStored(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>死链站点</title></head>
			<body><a href="/feed">订阅</a></body></html>`))
	})
	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	if _, err := New("test").Discover(context.Background(), srv.URL); err == nil {
		t.Fatal("候选是 404 时不该被当成结果")
	}
}
