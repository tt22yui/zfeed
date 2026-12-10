package feed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// brokenXML 是一段 XML 语法就坏掉的内容：用户粘的确实是 feed 地址，
// 但文档本身有问题，提示不能再说「试试粘贴 feed 地址」。
const brokenXML = `<?xml version="1.0"?><rss version="2.0"><channel><title>坏源`

// xhtmlWithAlternate 是老式 XHTML 页面：以 <?xml 开头，但它是网页。
// 用来守住「先扫 alternate 再判内容类型」的顺序，否则会被误判成坏 feed。
const xhtmlWithAlternate = `<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Strict//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-strict.dtd">
<html xmlns="http://www.w3.org/1999/xhtml"><head>
<title>XHTML 站点</title>
<link rel="alternate" type="application/rss+xml" href="/feed.xml" />
</head><body></body></html>`

// newErrorFixture 只提供与错误提示相关的几种响应。
func newErrorFixture(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/broken.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(brokenXML))
	})
	mux.HandleFunc("/broken-mislabeled", func(w http.ResponseWriter, r *http.Request) {
		// 不少站点把 feed 错标成 text/html，此时只能靠正文开头判断。
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(brokenXML))
	})
	mux.HandleFunc("/empty.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/xhtml.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xhtml+xml")
		_, _ = w.Write([]byte(xhtmlWithAlternate))
	})
	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(testRSS))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestDiscoverBrokenFeedMessage 覆盖 QA 报的第 3 个问题：
// 内容是坏 XML 时，错误提示不能自相矛盾地让用户「再粘一次 feed 地址」。
func TestDiscoverBrokenFeedMessage(t *testing.T) {
	srv := newErrorFixture(t)
	client := New("test")
	ctx := context.Background()

	for _, path := range []string{"/broken.xml", "/broken-mislabeled"} {
		t.Run(path, func(t *testing.T) {
			_, err := client.Discover(ctx, srv.URL+path)
			if err == nil {
				t.Fatal("坏 feed 应该报错")
			}
			msg := err.Error()
			if !strings.Contains(msg, "不是合法的 feed") {
				t.Fatalf("应说明内容不是合法 feed，实际 %q", msg)
			}
			if strings.Contains(msg, "没找到订阅链接") {
				t.Fatalf("提示不应自相矛盾，实际 %q", msg)
			}
		})
	}

	t.Run("空内容", func(t *testing.T) {
		_, err := client.Discover(ctx, srv.URL+"/empty.xml")
		if err == nil {
			t.Fatal("空内容应该报错")
		}
		if !strings.Contains(err.Error(), "空内容") {
			t.Fatalf("应说明返回了空内容，实际 %q", err.Error())
		}
	})
}

// TestDiscoverXHTMLStillScanned 守住判定顺序：
// 以 <?xml 开头的 XHTML 页面必须仍然走 <link rel="alternate"> 这条路径。
func TestDiscoverXHTMLStillScanned(t *testing.T) {
	srv := newErrorFixture(t)

	got, err := New("test").Discover(context.Background(), srv.URL+"/xhtml.html")
	if err != nil {
		t.Fatalf("XHTML 页面不该被判成坏 feed: %v", err)
	}
	if got.FeedURL != srv.URL+"/feed.xml" {
		t.Fatalf("应从 XHTML 页面里发现 feed，实际 %q", got.FeedURL)
	}
	if got.Title != "XHTML 站点" {
		t.Fatalf("标题应取自 <title>，实际 %q", got.Title)
	}
}

// TestLooksLikeFeed 单测内容嗅探的边界，避免以后调整判定顺序时误判。
func TestLooksLikeFeed(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		contentType string
		want        bool
	}{
		{"rss 声明", `<?xml version="1.0"?><rss version="2.0">`, "text/plain", true},
		{"atom", `<feed xmlns="http://www.w3.org/2005/Atom">`, "text/plain", true},
		{"rdf", `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">`, "", true},
		{"opml", `<opml version="2.0">`, "", true},
		{"带 BOM", "\xef\xbb\xbf<?xml version=\"1.0\"?><rss>", "", true},
		{"JSON Feed 按 MIME", `{"version":"https://jsonfeed.org/version/1"}`, "application/feed+json", true},
		{"JSON 按正文", `{"items":[]}`, "application/json", true},

		{"普通 HTML", `<!doctype html><html><head></head></html>`, "text/html", false},
		{"HTML 被标成 xml", `<!doctype html><html></html>`, "application/xml", false},
		{"纯文本", "this is not a feed", "text/plain", false},
		{"空内容", "", "application/rss+xml", true}, // MIME 已明说是 feed，由空内容分支单独提示
		{"空内容无 MIME", "", "", false},
		{"JSON 但 MIME 是 html", `{"items":[]}`, "text/html", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := looksLikeFeed([]byte(c.body), c.contentType); got != c.want {
				t.Fatalf("looksLikeFeed(%q, %q) = %v，期望 %v", c.body, c.contentType, got, c.want)
			}
		})
	}
}
