package server

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite" // markEntriesRead 直接开第二连接改表，需要驱动

	"github.com/tt22yui/zfeed/internal/config"
	"github.com/tt22yui/zfeed/internal/store"
)

// newSettingsTestServer 在临时目录起一个真库 + 真 handler，
// 不碰仓库里或用户机器上的任何数据。
func newSettingsTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()

	srv, st, _ := newSettingsTestServerWithDB(t)
	return srv, st
}

// newSettingsTestServerWithDB 同上，额外把库文件路径交出来。
// 「构造已读文章」需要直接改表（这一轮还没有标记已读的 store 方法），
// 所以几个用例要拿得到那个文件。
func newSettingsTestServerWithDB(t *testing.T) (*Server, *store.Store, string) {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "zfeed.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	srv, err := New(config.Config{Port: "9080", DataDir: t.TempDir()}, st, logger, "test")
	if err != nil {
		t.Fatalf("构造 server 失败: %v", err)
	}
	return srv, st, dbPath
}

// mustCreateSettingsFeed 造一个订阅源，标题与 url 都用给定值。
func mustCreateSettingsFeed(t *testing.T, st *store.Store, url, title string) store.Feed {
	t.Helper()

	f, err := st.CreateFeed(context.Background(), store.Feed{URL: url, Title: title})
	if err != nil {
		t.Fatalf("创建测试订阅源失败: %v", err)
	}
	return f
}

// getSettings 打一次 /settings，返回状态码与 HTML。
func getSettings(t *testing.T, srv *Server) (int, string) {
	t.Helper()

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	return rec.Code, rec.Body.String()
}

// doWrite 发一个写请求。csrfGuard 要求 Content-Type: application/json，
// 这里显式带上，路径与前端 settings.js 完全一致。
func doWrite(t *testing.T, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// TestSettingsPageEmpty 死守空状态：没有任何订阅源时页面照样 200，
// 但一行 data-feed-id 都不许有（空表格不该渲染出来）。
func TestSettingsPageEmpty(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("空库时 /settings 应 200，实际 %d", code)
	}
	if !strings.Contains(html, "还没有订阅源") {
		t.Fatal("空库时应渲染空状态文案")
	}
	if strings.Contains(html, "data-feed-id=") {
		t.Fatal("没有订阅源时不该渲染任何数据行")
	}
}

// TestSettingsPageListsFeeds 确认两个源都列出来，且每行带可定位的锚点。
func TestSettingsPageListsFeeds(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	first := mustCreateSettingsFeed(t, st, "https://sspai.com/feed", "少数派")
	second := mustCreateSettingsFeed(t, st, "https://www.ruanyifeng.com/blog/atom.xml", "阮一峰的网络日志")

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}

	for _, want := range []string{
		"少数派",
		"阮一峰的网络日志",
		`data-feed-id="` + itoa(first.ID) + `"`,
		`data-feed-id="` + itoa(second.ID) + `"`,
		// 表格的八列都在
		"标题", "地址", "间隔", "上限", "未读", "上次抓取", "状态", "操作",
		// 间隔与上限的输入框要带上下界，前端校验依赖它们
		`min="5" max="1440"`,
		`min="50" max="5000"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("页面里应出现 %q", want)
		}
	}
}

// TestSettingsPageHidesInternalFields 是防泄漏门禁：ETag / LastModified
// 是抓取协商用的内部状态，绝不能跟着 HTML 出去。
func TestSettingsPageHidesInternalFields(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed", "示例源")

	const (
		etag       = `W/"secret-etag-abc123"`
		lastMod    = "Wed, 21 Oct 2015 07:28:00 GMT"
		lastFetch  = "2026-12-09T02:00:00Z"
		nextFetch  = "2026-12-09T02:30:00Z"
		fetchError = "dial tcp: timeout"
	)
	if err := st.SaveFetchState(context.Background(), f.ID, etag, lastMod, lastFetch, nextFetch, 3, fetchError); err != nil {
		t.Fatalf("写入抓取状态失败: %v", err)
	}

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}

	for _, leak := range []string{"secret-etag-abc123", "21 Oct 2015", "ETag", "LastModified"} {
		if strings.Contains(html, leak) {
			t.Fatalf("页面里泄漏了内部字段 %q", leak)
		}
	}

	// 该展示的还是要展示：异常次数与错误原因要能看见。
	for _, want := range []string{"异常 ×3", fetchError} {
		if !strings.Contains(html, want) {
			t.Fatalf("页面里应出现 %q", want)
		}
	}
}

// TestSettingsPageReflectsPatch 确认 PATCH 改完后，页面重新渲染出来的是新值，
// 顺便钉住 PATCH 的响应形状（{feed: {...}}，键是 Go 字段名）。
func TestSettingsPageReflectsPatch(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed", "示例源")

	rec := doWrite(t, srv, http.MethodPatch, "/api/feeds/"+itoa(f.ID), `{"maxEntries":120}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"feed"`, `"maxEntries":120`} {
		if !strings.Contains(body, want) {
			t.Fatalf("PATCH 响应里应出现 %q，实际 %s", want, body)
		}
	}

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}
	if !strings.Contains(html, `value="120"`) {
		t.Fatal("改过上限后页面应显示 120")
	}
	if strings.Contains(html, `value="500"`) {
		t.Fatal("页面不该还留着旧的默认上限 500")
	}
}

// TestSettingsPageAfterDelete 确认删源后页面不再出现这个源，其他源不受影响。
func TestSettingsPageAfterDelete(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	keep := mustCreateSettingsFeed(t, st, "https://keep.example.com/feed", "留着的源")
	drop := mustCreateSettingsFeed(t, st, "https://drop.example.com/feed", "要删掉的源")

	rec := doWrite(t, srv, http.MethodDelete, "/api/feeds/"+itoa(drop.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}
	if strings.Contains(html, "要删掉的源") {
		t.Fatal("已删除的源不该再出现")
	}
	if !strings.Contains(html, `data-feed-id="`+itoa(keep.ID)+`"`) {
		t.Fatal("没删掉的源应继续留在表格里")
	}
}

// testRSSXML 是给「加订阅」用例的本地上游源：两个 item，标题可断言。
const testRSSXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<title>竹简测试源</title>
<link>https://example.com/</link>
<description>test</description>
<item><title>第一篇</title><link>https://example.com/a</link><guid>a</guid>
<description>&lt;p&gt;正文一&lt;/p&gt;</description></item>
<item><title>第二篇</title><link>https://example.com/b</link><guid>b</guid>
<description>&lt;p&gt;正文二&lt;/p&gt;</description></item>
</channel></rss>`

// mustInsertEntries 往源里塞 count 条文章。
//
// InsertEntries 里 is_read 写死为 0（抓下来的新文章一定未读），
// 想造「已读」得再调 markEntriesRead 改表。
func mustInsertEntries(t *testing.T, st *store.Store, feedID int64, count int) {
	t.Helper()

	items := make([]store.Entry, 0, count)
	for i := 0; i < count; i++ {
		items = append(items, store.Entry{
			GUID:        "g" + itoa(int64(i)),
			URL:         "https://example.com/" + itoa(int64(i)),
			Title:       "文章 " + itoa(int64(i)),
			Summary:     "<p>正文</p>",
			PublishedAt: "2026-12-09T02:00:00Z",
			FetchedAt:   "2026-12-09T02:00:00Z",
		})
	}
	if _, err := st.InsertEntries(context.Background(), feedID, items); err != nil {
		t.Fatalf("插入测试文章失败: %v", err)
	}
}

// markEntriesRead 把某个源里最早的 n 篇文章标记为已读。
//
// 直接开第二个连接改表：这一轮既没有「标记已读」的 store 方法也没有对应接口，
// 而聚合 SQL 里「已读不计入未读数」这条必须被测到。写完立刻关连接，
// 不和被测的 *store.Store 抢锁。
func markEntriesRead(t *testing.T, dbPath string, feedID int64, n int) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开测试库（第二连接）失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
		UPDATE entries SET is_read = 1
		WHERE id IN (SELECT id FROM entries WHERE feed_id = ? ORDER BY id LIMIT ?)`, feedID, n)
	if err != nil {
		t.Fatalf("标记测试文章为已读失败: %v", err)
	}
}

// TestCreateFeedResponseUsesCamelCaseKeys 是 json tag 缺失这次修复的防回归断言。
//
// 之前 store.Feed 一个 tag 都没有，API 直接吐出 Go 字段名，app.js 读
// data.feed.title 拿到 undefined，加订阅成功的提示里只能显示 URL。
func TestCreateFeedResponseUsesCamelCaseKeys(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		// 故意给出 ETag / Last-Modified：它们必须被 json:"-" 挡在响应之外。
		w.Header().Set("ETag", `"etag-from-upstream"`)
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
		_, _ = io.WriteString(w, testRSSXML)
	}))
	defer upstream.Close()

	rec := doWrite(t, srv, http.MethodPost, "/api/feeds", `{"url":"`+upstream.URL+`/feed.xml"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("加订阅应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// 小写键必须存在，且 title 是上游站点的标题（不是 URL）。
	for _, want := range []string{
		`"title":"竹简测试源"`,
		`"intervalMin":`,
		`"maxEntries":`,
		`"unreadCount":2`,
		`"entryCount":2`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("响应里应出现 %q，实际 %s", want, body)
		}
	}

	// Go 字段名与条件请求指纹一个都不许漏出去。
	for _, bad := range []string{
		`"Title"`, `"URL"`, `"IntervalMin"`, `"MaxEntries"`, `"UnreadCount"`,
		`"ETag"`, `"LastModified"`, "etag-from-upstream", "21 Oct 2015",
	} {
		if strings.Contains(body, bad) {
			t.Fatalf("响应里泄漏了 %q，实际 %s", bad, body)
		}
	}
}

// TestFeedCountsAreIndependent 盯住两个聚合并存后最常见的错法：
// 把文章总数当成未读数，或多行 join 把计数放大。
func TestFeedCountsAreIndependent(t *testing.T) {
	_, st, dbPath := newSettingsTestServerWithDB(t)
	ctx := context.Background()

	// 源 A：3 篇，1 篇已读 → 总数 3、未读 2
	a := mustCreateSettingsFeed(t, st, "https://a.example.com/feed", "A 源")
	mustInsertEntries(t, st, a.ID, 3)
	markEntriesRead(t, dbPath, a.ID, 1)

	// 源 B：3 篇，2 篇已读 → 总数 3、未读 1
	b := mustCreateSettingsFeed(t, st, "https://b.example.com/feed", "B 源")
	mustInsertEntries(t, st, b.ID, 3)
	markEntriesRead(t, dbPath, b.ID, 2)

	// 源 C：没有文章 → 两个数都是 0（LEFT JOIN 不能变成 1）
	c := mustCreateSettingsFeed(t, st, "https://c.example.com/feed", "C 源")

	want := map[int64][2]int{
		a.ID: {3, 2},
		b.ID: {3, 1},
		c.ID: {0, 0},
	}

	feeds, err := st.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("ListFeeds 失败: %v", err)
	}
	if len(feeds) != len(want) {
		t.Fatalf("应有 %d 个源，实际 %d", len(want), len(feeds))
	}
	for _, f := range feeds {
		got := [2]int{f.EntryCount, f.UnreadCount}
		if got != want[f.ID] {
			t.Fatalf("源 %d 的 (总数, 未读) 应为 %v，实际 %v", f.ID, want[f.ID], got)
		}
	}

	// 单源路径（GetFeed）必须和列表一致，否则 PATCH 响应里的数字会是 0。
	got, err := st.GetFeed(ctx, a.ID)
	if err != nil {
		t.Fatalf("GetFeed 失败: %v", err)
	}
	if got.EntryCount != 3 || got.UnreadCount != 2 {
		t.Fatalf("GetFeed 的 (总数, 未读) 应为 (3, 2)，实际 (%d, %d)", got.EntryCount, got.UnreadCount)
	}
}

// TestSettingsPageShowsEntryCountAndPrompt 确认删除确认里的文章数来自库里的聚合。
func TestSettingsPageShowsEntryCountAndPrompt(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed", "带文章的源")
	mustInsertEntries(t, st, f.ID, 3)
	markEntriesRead(t, dbPath, f.ID, 1)

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}

	if !strings.Contains(html, `data-entry-count="3"`) {
		t.Fatal("行上应带 data-entry-count=\"3\"")
	}
	if !strings.Contains(html, "及其 3 篇文章？此操作不可撤销。") {
		t.Fatal("删除确认文案里应写出「及其 3 篇文章」")
	}
	// 未读是 2（3 篇里 1 篇已读），别被总数污染。
	if !strings.Contains(html, `data-role="unread">2<`) {
		t.Fatal("未读数应仍是 2")
	}
}

// TestSettingsPageDeletePromptWithoutEntries 盯住 0 篇时的措辞：
// 不能出现「及其 0 篇文章」这种怪句。
func TestSettingsPageDeletePromptWithoutEntries(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	mustCreateSettingsFeed(t, st, "https://empty.example.com/feed", "空源")

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}
	if !strings.Contains(html, "目前没有文章，删除后无法恢复。") {
		t.Fatal("0 篇文章时应换成「目前没有文章」的措辞")
	}
	if strings.Contains(html, "0 篇文章") {
		t.Fatal("不该出现「0 篇文章」")
	}
	if !strings.Contains(html, `data-entry-count="0"`) {
		t.Fatal("行上应带 data-entry-count=\"0\"")
	}
}

// TestLastFetchRelText 覆盖「上次抓取」的分档，与 settings.js 的 relText 对齐。
func TestLastFetchRelText(t *testing.T) {

	now := time.Now()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "从未抓取", raw: "", want: "从未"},
		{name: "非法时间", raw: "not-a-time", want: "—"},
		{name: "刚刚", raw: store.FormatTime(now.Add(-10 * time.Second)), want: "刚刚"},
		{name: "分钟", raw: store.FormatTime(now.Add(-12 * time.Minute)), want: "12 分钟前"},
		{name: "小时", raw: store.FormatTime(now.Add(-5 * time.Hour)), want: "5 小时前"},
		{name: "天", raw: store.FormatTime(now.Add(-50 * time.Hour)), want: "2 天前"},
		// 时钟漂移导致的未来时间不能渲染成负数。
		{name: "未来时间", raw: store.FormatTime(now.Add(3 * time.Minute)), want: "刚刚"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lastFetchRelText(tc.raw); got != tc.want {
				t.Fatalf("lastFetchRelText(%q) = %q，期望 %q", tc.raw, got, tc.want)
			}
		})
	}
}

// itoa 把 id 转成字符串，省得测试里到处 strconv。
func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}
