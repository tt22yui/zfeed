package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// pngOnePixel 是一张 1x1 的透明 PNG，用来测「合法图标能落盘」。
const pngOnePixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8AAAwAB/wF/8gOQAAAAAElFTkSuQmCC"

// icoMinimal 是一个最小 ICO 头（reserved=0 / type=1 / count=1）+ 占位数据。
var icoMinimal = []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x10, 0x10, 0x00, 0x00}

// mustPNG 解出上面那张 PNG。
func mustPNG(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(pngOnePixel)
	if err != nil {
		t.Fatalf("测试用 PNG 解不开: %v", err)
	}
	return data
}

// TestIconMediaType 钉住白名单：只认这几种图片，SVG 与任意文本一律拒绝。
//
// SVG 被拒是硬约束（PLAN §5.3）：同源返回 SVG 等于给自己开一个 XSS 口子。
func TestIconMediaType(t *testing.T) {
	cases := []struct {
		name string
		body []byte
		want string
	}{
		{name: "png", body: mustPNG(t), want: "image/png"},
		{name: "ico", body: icoMinimal, want: "image/x-icon"},
		{name: "jpeg", body: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}, want: "image/jpeg"},
		{name: "gif", body: []byte("GIF89a...."), want: "image/gif"},
		{name: "webp", body: append(append([]byte("RIFF"), 0, 0, 0, 0), []byte("WEBP")...), want: "image/webp"},
		{name: "svg", body: []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), want: ""},
		{name: "html", body: []byte("<html><body>x</body></html>"), want: ""},
		{name: "空", body: nil, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := iconMediaType(tc.body); got != tc.want {
				t.Fatalf("iconMediaType(%s) = %q，期望 %q", tc.name, got, tc.want)
			}
		})
	}
}

// iconServer 造一个只认 pageHTML / icon 两组地址的假 outbound。
//
// iconBody / iconType 用来覆盖「合法 / SVG / 非图片 / 超大」四种候选。
func iconServer(pageHTML string, iconPath string, iconBody []byte, iconType string) *fakeOutbound {
	return &fakeOutbound{respond: func(target *url.URL) (outboundResponse, error) {
		switch target.Path {
		case "/":
			return outboundResponse{
				Body:      []byte(pageHTML),
				MediaType: "text/html",
				FinalURL:  target.String(),
			}, nil
		case iconPath:
			return outboundResponse{
				Body:      iconBody,
				MediaType: iconType,
				FinalURL:  target.String(),
			}, nil
		default:
			return outboundResponse{}, errors.New("假实现：没有这个地址 " + target.Path)
		}
	}}
}

// TestFaviconStoredOnCreateFeed 端到端：加源成功后自动抓 favicon 并落盘，
// 返回值里的 iconUrl 指向本地接口，接口按真实类型返回字节。
func TestFaviconStoredOnCreateFeed(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	upstream := newRSSUpstream(t)
	defer upstream.Close()

	srv.fetch = iconServer(`<html><head>
		<link rel="shortcut icon" href="/assets/i.png">
		</head><body>hi</body></html>`,
		"/assets/i.png", mustPNG(t), "image/png")

	rec := doWrite(t, srv, http.MethodPost, "/api/feeds", `{"url":"`+upstream.URL+`/feed.xml"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("加订阅应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}

	feeds, err := st.ListFeeds(context.Background())
	if err != nil || len(feeds) != 1 {
		t.Fatalf("应只有 1 个源，实际 %d：%v", len(feeds), err)
	}
	f := feeds[0]
	wantURL := "/api/icons/" + itoa(f.ID)
	if f.IconURL != wantURL {
		t.Fatalf("icon_url 应为 %q，实际 %q", wantURL, f.IconURL)
	}
	if !strings.Contains(rec.Body.String(), `"iconUrl":"`+wantURL+`"`) {
		t.Fatalf("建源响应里应带 iconUrl，实际 %s", rec.Body.String())
	}

	// 文件真的落在 {DataDir}/icons/{feedID}。
	data, err := os.ReadFile(srv.iconPath(f.ID))
	if err != nil {
		t.Fatalf("图标文件应已落盘: %v", err)
	}
	if !bytes.Equal(data, mustPNG(t)) {
		t.Fatal("落盘内容与下载内容不一致")
	}

	// 接口按实际类型返回，并带上 7 天缓存。
	iconRec := httptestGet(t, srv, wantURL)
	if iconRec.Code != http.StatusOK {
		t.Fatalf("GET %s 应 200，实际 %d", wantURL, iconRec.Code)
	}
	if ct := iconRec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type 应为 image/png，实际 %q", ct)
	}
	if cc := iconRec.Header().Get("Cache-Control"); cc != "public, max-age=604800" {
		t.Fatalf("Cache-Control 应为 public, max-age=604800，实际 %q", cc)
	}
	if !bytes.Equal(iconRec.Body.Bytes(), mustPNG(t)) {
		t.Fatal("接口返回的字节应与落盘一致")
	}
}

// TestFaviconFallsBackToFaviconIco 首页没有 <link rel=icon> 时回落到 /favicon.ico。
func TestFaviconFallsBackToFaviconIco(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "回落源")

	srv.fetch = &fakeOutbound{respond: func(target *url.URL) (outboundResponse, error) {
		switch target.Path {
		case "/":
			return outboundResponse{Body: []byte("<html><head></head><body>x</body></html>"), MediaType: "text/html", FinalURL: target.String()}, nil
		case "/favicon.ico":
			// 真实的 .ico 常被标成 octet-stream，这条用例同时覆盖「按魔数放行」。
			return outboundResponse{Body: icoMinimal, MediaType: "application/octet-stream", FinalURL: target.String()}, nil
		default:
			return outboundResponse{}, errors.New("unexpected " + target.Path)
		}
	}}

	if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got == "" {
		t.Fatal("/favicon.ico 回落应成功")
	}

	iconRec := httptestGet(t, srv, iconPublicURL(f.ID))
	if iconRec.Code != http.StatusOK {
		t.Fatalf("GET 图标应 200，实际 %d", iconRec.Code)
	}
	if ct := iconRec.Header().Get("Content-Type"); ct != "image/x-icon" {
		t.Fatalf("Content-Type 应为 image/x-icon，实际 %q", ct)
	}
}

// TestFaviconRejectsSVG SVG 必须被拒：不接受就是硬约束，不是「尽量」。
func TestFaviconRejectsSVG(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "SVG 源")

	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	srv.fetch = iconServer(`<html><head><link rel="icon" type="image/svg+xml" href="/i.svg"></head></html>`,
		"/i.svg", svg, "image/svg+xml")

	if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got != "" {
		t.Fatalf("SVG 图标应被拒，实际写入 %q", got)
	}
	if _, err := os.Stat(srv.iconPath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SVG 不该落盘，实际 err=%v", err)
	}

	got, err := st.GetFeed(context.Background(), f.ID)
	if err != nil {
		t.Fatalf("读取源失败: %v", err)
	}
	if got.IconURL != "" {
		t.Fatalf("被拒后 icon_url 应留空，实际 %q", got.IconURL)
	}
}

// TestFaviconRejectsNonImage 非图片 content-type 被拒（内容也不是图片）。
func TestFaviconRejectsNonImage(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "非图片源")

	srv.fetch = iconServer(`<html><head><link rel="icon" href="/i.png"></head></html>`,
		"/i.png", []byte("<html>not an image</html>"), "text/html")

	if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got != "" {
		t.Fatalf("非图片应被拒，实际写入 %q", got)
	}
}

// TestFaviconRejectsOversize 超过 256KB 的「图标」必须被拒。
func TestFaviconRejectsOversize(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "超大源")

	// 造一个 300KB 的假 PNG：魔数对得上，只是体积超标。
	big := make([]byte, 300<<10)
	copy(big, mustPNG(t))

	srv.fetch = iconServer(`<html><head><link rel="icon" href="/big.png"></head></html>`,
		"/big.png", big, "image/png")

	if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got != "" {
		t.Fatalf("超 256KB 的图标应被拒，实际写入 %q", got)
	}
	if _, err := os.Stat(srv.iconPath(f.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("超大图标不该落盘，实际 err=%v", err)
	}
}

// TestFaviconFailureDoesNotBreakCreateFeed 图标抓不到绝不能影响建源结果。
func TestFaviconFailureDoesNotBreakCreateFeed(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	upstream := newRSSUpstream(t)
	defer upstream.Close()

	// 所有出网请求都失败：首页与 /favicon.ico 都拿不到。
	srv.fetch = &fakeOutbound{respond: func(*url.URL) (outboundResponse, error) {
		return outboundResponse{}, errors.New("网络不可达")
	}}

	rec := doWrite(t, srv, http.MethodPost, "/api/feeds", `{"url":"`+upstream.URL+`/feed.xml"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("图标抓取失败不该影响建源，实际 %d：%s", rec.Code, rec.Body.String())
	}

	feeds, err := st.ListFeeds(context.Background())
	if err != nil || len(feeds) != 1 {
		t.Fatalf("源应该建好，实际 %d 个（err=%v）", len(feeds), err)
	}
	if feeds[0].IconURL != "" {
		t.Fatalf("抓不到图标时 icon_url 应留空，实际 %q", feeds[0].IconURL)
	}
}

// TestIconEndpointMissing 没有图标文件时 404，让前端回落到首字母色块。
func TestIconEndpointMissing(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := httptestGet(t, srv, "/api/icons/12345")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的图标应 404，实际 %d", rec.Code)
	}

	bad := httptestGet(t, srv, "/api/icons/abc")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("非法 id 应 400，实际 %d", bad.Code)
	}
}

// TestSafeFetcherEnforcesSSRF 确认 favicon / 全文抓取共用的出网入口
// 仍然受 PLAN §6 的四道约束：协议 + 端口 + 公网 IP。
func TestSafeFetcherEnforcesSSRF(t *testing.T) {
	fetcher := newSafeFetcher("zfeed/test")

	cases := []struct {
		name     string
		raw      string
		wantWord string
	}{
		{name: "回环地址", raw: "http://127.0.0.1/favicon.ico", wantWord: "拒绝访问非公网地址"},
		{name: "内网地址", raw: "http://192.168.1.10/icon.png", wantWord: "拒绝访问非公网地址"},
		{name: "非 80/443 端口", raw: "http://example.com:8080/icon.png", wantWord: "只允许 80 / 443 端口"},
		{name: "非 http 协议", raw: "ftp://example.com/icon.png", wantWord: "只支持 http / https"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatalf("测试地址不合法: %s", tc.raw)
			}
			if _, err := fetcher.Get(context.Background(), target, acceptIcon, iconMaxBytes); err == nil {
				t.Fatalf("%s 应被拒绝", tc.raw)
			} else if !strings.Contains(err.Error(), tc.wantWord) {
				t.Fatalf("%s 的拒绝原因应包含 %q，实际 %v", tc.raw, tc.wantWord, err)
			}
		})
	}
}

// newRSSUpstream 起一个本地 RSS 源，供「加订阅」链路使用。
func newRSSUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = io.WriteString(w, testRSSXML)
	}))
	return upstream
}

// httptestGet 发一个 GET 请求（doWrite 只发 JSON 写请求，读接口用它）。
func httptestGet(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}
