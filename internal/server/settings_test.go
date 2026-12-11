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
		// 表格的六列都在（分组、未读、上次抓取三列已随功能一起删掉）。
		"标题", "地址", "间隔", "上限", "状态", "操作",
		// 间隔也改成了三档 select：这里钉住「只有 10/30/60 三个 option」，
		// 多一档或少一档都要在这里暴露（后端 NormalizeInterval 只认这三档）。
		`<select class="feeds-input feeds-select" id="feed-interval-` + itoa(first.ID) + `" data-field="intervalMin">`,
		`<option value="10"`,
		`<option value="30"`,
		`<option value="60"`,
		// 上限改成了四档 select：这里钉住「只有 20/50/100/200 四个 option」，
		// 多一档或少一档都要在这里暴露（后端 NormalizeMaxEntries 只认这四档）。
		`<select class="feeds-input feeds-select" id="feed-max-` + itoa(first.ID) + `" data-field="maxEntries">`,
		`<option value="20"`,
		`<option value="50"`,
		`<option value="100"`,
		`<option value="200"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("页面里应出现 %q", want)
		}
	}

	// 已删的列与旧的数字输入框不许复活。
	//
	// `type="number"` 这条现在是「整张表里一个数字输入框都没有」的通行断言：
	// 间隔与上限都是档位下拉，任何一列退回自由输入都会在这里失败。
	for _, gone := range []string{
		"上次抓取", ">未读<", `type="number"`, `min="50" max="5000"`, `min="5" max="1440"`,
	} {
		if strings.Contains(html, gone) {
			t.Fatalf("页面里不该再出现 %q（分组/未读/上次抓取三列与旧数字输入框已删）", gone)
		}
	}

	// 每个源的上限 select 必须恰好 4 个 option、间隔 select 恰好 3 个。
	// 两个源合计 2*(3+4)=14 个 option。
	if got := strings.Count(html, `<option value=`); got != (3+4)*2 {
		t.Fatalf("两个源应共有 14 个 option（每源 3 档间隔 + 4 档上限），实际 %d 个", got)
	}
}

// TestSettingsPageOPMLFileButton 钉住「选择文件」那一行的结构。
//
// 原生 file input 的按钮外观在不同浏览器/系统上完全无法统一，所以它被打扮成
// .btn 描边按钮（label）+ 一行文件名。这里守三件事，任何一件退回去都是真实缺陷：
//  1. input 必须用 visually-hidden，**不能** display:none —— 后者会让它退出
//     可聚焦树，Tab 停不上去、键盘 Enter 按不下去、读屏也读不到；
//  2. label 必须带 for 指向那个 input，否则点了没反应；
//  3. 文件名用 span 承载并在 JS 里用 textContent 填 —— 文件名来自用户磁盘，
//     可以包含任何字符，拼进 innerHTML 就是注入点。
func TestSettingsPageOPMLFileButton(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}

	for _, want := range []string{
		`class="visually-hidden" id="opml-file"`,
		`type="file"`,
		`accept=".opml,.xml,text/xml,application/xml"`,
		`<label class="btn btn-outline" for="opml-file">选择文件</label>`,
		`<span class="opml-file-name" id="opml-file-name">未选择文件</span>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("OPML 一行里应出现 %q", want)
		}
	}

	// 旧的裸 file input（带 .feeds-input 皮肤）与它那个同名 label 都不许复活：
	// 两个 label 指向同一个 input 会让「选择文件」出现两次。
	for _, gone := range []string{`feeds-input opml-file`, `选择 OPML 文件`} {
		if strings.Contains(html, gone) {
			t.Fatalf("页面里不该再出现 %q", gone)
		}
	}

	// CSS：旧的原生输入框规则必须删掉，新规则要能截断长文件名。
	css := getStaticFile(t, srv, "/static/app.css")
	if strings.Contains(css, ".opml-file {") {
		t.Fatal("app.css 里不该再有 .opml-file 这条规则（原生输入框已换成 .btn 按钮）")
	}
	for _, want := range []string{".opml-file-name {", "text-overflow: ellipsis"} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css 里应出现 %q", want)
		}
	}

	// JS：文件名必须用 textContent 写入。
	js := getStaticFile(t, srv, "/static/settings.js")
	for _, want := range []string{
		`getElementById("opml-file-name")`,
		`opmlFileName.textContent`,
		`未选择文件`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("settings.js 里应出现 %q", want)
		}
	}
	if strings.Contains(js, "opmlFileName.innerHTML") {
		t.Fatal("文件名必须用 textContent 写入，innerHTML 会把文件名当 HTML 解析")
	}
}

// getStaticFile 取一个 /static/* 的响应体（CSS / JS 也走同一条 embed + FileServer 链路，
// 所以断言的是「浏览器真正拿到的那份字节」）。
func getStaticFile(t *testing.T, srv *Server, path string) string {
	t.Helper()

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s 应 200，实际 %d", path, rec.Code)
	}
	return rec.Body.String()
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
// 顺便钉住 PATCH 的响应形状（{feed: {...}}）。
//
// 上限值取合法档位 100（旧用例写的是 120 —— 那个值现在会被 NormalizeMaxEntries
// 吸附成 100，用它断言等于在测「吸附」而不是「保存生效」）。
func TestSettingsPageReflectsPatch(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed", "示例源")

	rec := doWrite(t, srv, http.MethodPatch, "/api/feeds/"+itoa(f.ID), `{"maxEntries":100}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"feed"`, `"maxEntries":100`} {
		if !strings.Contains(body, want) {
			t.Fatalf("PATCH 响应里应出现 %q，实际 %s", want, body)
		}
	}

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}
	// 上限是 select：新值体现为「哪一档带 selected」，而不是 input 的 value 属性。
	if !strings.Contains(html, `<option value="100" selected>`) {
		t.Fatal("改过上限后 100 那一档应是选中的")
	}
	if strings.Contains(html, `<option value="50" selected>`) {
		t.Fatal("页面不该还停在旧的默认档位 50")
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
//
// 未读列已随分组一起删掉，所以这里改为钉住两个**真正被前端 JS 依赖**的属性：
// `data-entry-count`（settings.js 拿它在改上限后判断要不要重取）与
// `data-delete-prompt`（弹确认框时直接读它，避免前端自己拼文案）。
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
	// 总数是 3（其中 1 篇已读），data-entry-count 不能被未读数污染成 2。
	if strings.Contains(html, `data-entry-count="2"`) {
		t.Fatal("data-entry-count 应报总数 3，不该被未读数污染")
	}
	if !strings.Contains(html, `data-delete-prompt="删除「带文章的源」及其 3 篇文章？此操作不可撤销。"`) {
		t.Fatalf("data-delete-prompt 应拼好完整确认文案，实际 HTML 片段里没有")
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

// itoa 把 id 转成字符串，省得测试里到处 strconv。
func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}

func feedRowSlice(t *testing.T, html string, feedID int64) string {
	t.Helper()

	marker := `data-feed-id="` + itoa(feedID) + `"`
	i := strings.Index(html, marker)
	if i < 0 {
		t.Fatalf("设置页里找不到源 %d 的行", feedID)
	}
	rest := html[i+len(marker):]

	next := strings.Index(rest, `data-feed-id="`)
	end := strings.Index(rest, `id="feed-delete-dialog"`)
	switch {
	case next >= 0 && (end < 0 || next < end):
		return rest[:next]
	case end >= 0:
		return rest[:end]
	default:
		return rest
	}
}
