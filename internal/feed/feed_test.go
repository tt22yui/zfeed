package feed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testRSS = `<?xml version="1.0"?>
<rss version="2.0"><channel>
  <title>测试源</title>
  <link>https://example.com/</link>
  <description>d</description>
  <item><title>条目一</title><link>https://example.com/1</link><guid>1</guid></item>
</channel></rss>`

const testHTMLWithAlternate = `<!doctype html><html><head>
<title>站点标题</title>
<link rel="alternate" type="application/rss+xml" href="/feed.xml">
</head><body></body></html>`

const testHTMLWithBase = `<!doctype html><html><head>
<base href="/sub/">
<title>Base 站点</title>
<link rel="alternate" type="application/atom+xml" href="feed.xml">
</head><body></body></html>`

const testHTMLNoAlternate = `<!doctype html><html><head><title>没有订阅链接</title></head><body></body></html>`

// newFixture 起一个本地站点，模拟真实站点的几种响应。
func newFixture(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(testRSS))
	})
	mux.HandleFunc("/index.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(testHTMLWithAlternate))
	})
	mux.HandleFunc("/base.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(testHTMLWithBase))
	})
	mux.HandleFunc("/sub/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(testRSS))
	})
	mux.HandleFunc("/plain.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(testHTMLNoAlternate))
	})
	mux.HandleFunc("/gone", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	})
	mux.HandleFunc("/boom", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("/huge", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		chunk := strings.Repeat("x", 64<<10)
		for i := 0; i < 90; i++ { // 5.6MB，超过 5MB 上限
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/notfeed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("this is not a feed"))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestDiscover 覆盖 PLAN §2 #1：直链能识别、首页能自动发现、都没有要给出可读错误。
func TestDiscover(t *testing.T) {
	srv := newFixture(t)
	client := New("test")
	ctx := context.Background()

	t.Run("feed 直链", func(t *testing.T) {
		got, err := client.Discover(ctx, srv.URL+"/feed.xml")
		if err != nil {
			t.Fatalf("直链识别失败: %v", err)
		}
		if got.FeedURL != srv.URL+"/feed.xml" {
			t.Fatalf("FeedURL 应为输入地址，实际 %s", got.FeedURL)
		}
		if got.Title != "测试源" {
			t.Fatalf("标题应取自 feed，实际 %q", got.Title)
		}
		if got.SiteURL != "https://example.com/" {
			t.Fatalf("SiteURL 应取自 feed 的 link，实际 %q", got.SiteURL)
		}
	})

	t.Run("HTML 首页发现 alternate", func(t *testing.T) {
		got, err := client.Discover(ctx, srv.URL+"/index.html")
		if err != nil {
			t.Fatalf("首页发现失败: %v", err)
		}
		if got.FeedURL != srv.URL+"/feed.xml" {
			t.Fatalf("相对 href 没有绝对化，实际 %s", got.FeedURL)
		}
		if got.SiteURL != srv.URL+"/index.html" {
			t.Fatalf("SiteURL 应是页面地址本身，实际 %q", got.SiteURL)
		}
		if got.Title != "站点标题" {
			t.Fatalf("标题应取自 <title>，实际 %q", got.Title)
		}
	})

	t.Run("<base href> 下的相对 alternate", func(t *testing.T) {
		got, err := client.Discover(ctx, srv.URL+"/base.html")
		if err != nil {
			t.Fatalf("base 发现失败: %v", err)
		}
		if got.FeedURL != srv.URL+"/sub/feed.xml" {
			t.Fatalf("应按 <base> 补全，实际 %s", got.FeedURL)
		}
	})

	t.Run("没有 alternate", func(t *testing.T) {
		// 这里必须另起一个「什么 feed 都没有」的站点，不能复用 newFixture：
		// 它顺带提供了 /feed.xml，而第 3 步现在会去探测常见路径并按内容验证，
		// 在 newFixture 上必然会命中那条 /feed.xml —— 那正是新行为要达到的效果，
		// 但会让「全都没有」这个用例失去意义。
		// 这个站点对任何路径都只回同一页 HTML，探测自然全部失败。
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(testHTMLNoAlternate))
		}))
		defer plain.Close()

		_, err := client.Discover(ctx, plain.URL+"/plain.html")
		if err == nil {
			t.Fatal("没有订阅链接时应该报错")
		}
		if !strings.Contains(err.Error(), "没找到订阅链接") {
			t.Fatalf("错误提示应可读，实际 %v", err)
		}
	})

	t.Run("404 与 500", func(t *testing.T) {
		for _, path := range []string{"/gone", "/boom"} {
			if _, err := client.Discover(ctx, srv.URL+path); err == nil {
				t.Fatalf("%s 应返回错误", path)
			} else if !strings.Contains(err.Error(), "HTTP") {
				t.Fatalf("%s 的错误应带上状态码，实际 %v", path, err)
			}
		}
	})

	t.Run("非法输入", func(t *testing.T) {
		cases := []string{"", "   ", "file:///etc/passwd", "ftp://example.com/a", "http://"}
		for _, raw := range cases {
			if _, err := client.Discover(ctx, raw); err == nil {
				t.Fatalf("%q 应该报错", raw)
			}
		}
	})
}

// TestFetch 覆盖 PLAN §5 第 1、2 步：条件请求走 304 不解析，异常响应要有明确错误。
func TestFetch(t *testing.T) {
	srv := newFixture(t)
	client := New("test")
	ctx := context.Background()

	t.Run("首次抓取", func(t *testing.T) {
		res, err := client.Fetch(ctx, srv.URL+"/feed.xml", "", "")
		if err != nil {
			t.Fatalf("抓取失败: %v", err)
		}
		if res.NotModified || res.Feed == nil {
			t.Fatal("首次抓取应解析出 feed")
		}
		if len(res.Feed.Items) != 1 {
			t.Fatalf("应有 1 个条目，实际 %d", len(res.Feed.Items))
		}
		if res.ETag != `"v1"` {
			t.Fatalf("ETag 应回传，实际 %q", res.ETag)
		}
	})

	t.Run("带 ETag 走 304", func(t *testing.T) {
		res, err := client.Fetch(ctx, srv.URL+"/feed.xml", `"v1"`, "")
		if err != nil {
			t.Fatalf("条件请求失败: %v", err)
		}
		if !res.NotModified {
			t.Fatal("应命中 304")
		}
		if res.Feed != nil {
			t.Fatal("304 时不应解析 feed")
		}
	})

	t.Run("响应超 5MB", func(t *testing.T) {
		_, err := client.Fetch(ctx, srv.URL+"/huge", "", "")
		if err == nil {
			t.Fatal("超过 5MB 应该报错")
		}
		if !strings.Contains(err.Error(), "5MB") {
			t.Fatalf("错误信息应说明大小超限，实际 %v", err)
		}
	})

	t.Run("不是 feed", func(t *testing.T) {
		if _, err := client.Fetch(ctx, srv.URL+"/notfeed", "", ""); err == nil {
			t.Fatal("非 feed 内容应该报错")
		}
	})

	t.Run("非 2xx", func(t *testing.T) {
		for _, path := range []string{"/gone", "/boom"} {
			if _, err := client.Fetch(ctx, srv.URL+path, "", ""); err == nil {
				t.Fatalf("%s 应该报错", path)
			}
		}
	})
}

// TestUserAgent 固定 UA 是站点白名单与日志排查的基础，不能被随手改掉。
func TestUserAgent(t *testing.T) {
	if got := New("1.2.3").UserAgent(); !strings.HasPrefix(got, "zfeed/1.2.3") {
		t.Fatalf("UA 前缀不对: %s", got)
	}
	if got := New("").UserAgent(); !strings.HasPrefix(got, "zfeed/dev") {
		t.Fatalf("空版本应回落 dev: %s", got)
	}
}

// TestNormalizeURL 裸域名补 https、非 http(s) 一律拒绝。
func TestNormalizeURL(t *testing.T) {
	ok := map[string]string{
		"example.com":             "https://example.com",
		"example.com/feed":        "https://example.com/feed",
		"//example.com/feed":      "https://example.com/feed",
		"http://example.com/a":    "http://example.com/a",
		"https://example.com/a#x": "https://example.com/a",
	}
	for raw, want := range ok {
		got, err := normalizeURL(raw)
		if err != nil {
			t.Fatalf("%q 不应报错: %v", raw, err)
		}
		if got != want {
			t.Fatalf("%q 规范化结果应为 %q，实际 %q", raw, want, got)
		}
	}

	for _, raw := range []string{"", "  ", "file:///etc/passwd", "ftp://x/y", "http://"} {
		if got, err := normalizeURL(raw); err == nil {
			t.Fatalf("%q 应该被拒绝，实际得到 %q", raw, got)
		}
	}
}

// TestDisplayHost 错误信息里只允许出现域名，不能带完整路径（避免把内网路径写进 UI）。
func TestDisplayHost(t *testing.T) {
	if got := displayHost("https://example.com/a/b?c=d"); got != "example.com" {
		t.Fatalf("应只回传域名，实际 %q", got)
	}
	if got := displayHost("not a url"); got == "" {
		t.Fatal("解析失败时也要有可读输出")
	}
}
