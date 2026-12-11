package syncjob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tt22yui/zfeed/internal/feed"
	"github.com/tt22yui/zfeed/internal/store"
)

// testLogger 在 -v 时输出 debug 日志（排查失败用），否则全部丢弃，免得测试刷屏。
func testLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// newTestRunner 建一个独立临时库 + Runner，测试之间互不影响。
func newTestRunner(t *testing.T) (*Runner, *store.Store) {
	t.Helper()

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "zfeed.db"))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	return New(st, feed.New("test"), testLogger()), st
}

// rssDoc 生成一个含 n 条文章的合法 RSS 2.0 文档。
func rssDoc(title string, n int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel>`)
	b.WriteString("<title>" + title + "</title>")
	b.WriteString("<link>https://example.com/</link><description>测试源</description>")
	base := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		pub := base.Add(-time.Duration(i) * time.Minute).Format(time.RFC1123Z)
		fmt.Fprintf(&b, `<item><title>文章 %d</title><link>https://example.com/p/%d</link>`+
			`<guid>g-%d</guid><pubDate>%s</pubDate><description><![CDATA[<p>正文 %d</p>]]></description></item>`,
			i, i, i, pub, i)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

// writeFeed 按 RSS MIME 输出文档。
func writeFeed(w http.ResponseWriter, title string, n int) {
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	_, _ = io.WriteString(w, rssDoc(title, n))
}

// createFeed 在库里建一个源并返回它（带默认值）。
func createFeed(t *testing.T, st *store.Store, url, title string, intervalMin, maxEntries int) store.Feed {
	t.Helper()

	f, err := st.CreateFeed(context.Background(), store.Feed{
		URL:         url,
		Title:       title,
		IntervalMin: intervalMin,
		MaxEntries:  maxEntries,
	})
	if err != nil {
		t.Fatalf("创建测试订阅源失败: %v", err)
	}
	return f
}

// reload 重新读一次源，模拟调度器「每轮都拿最新状态」的行为。
func reload(t *testing.T, st *store.Store, id int64) store.Feed {
	t.Helper()

	f, err := st.GetFeed(context.Background(), id)
	if err != nil {
		t.Fatalf("读取订阅源 %d 失败: %v", id, err)
	}
	return f
}

// nextDelta 返回 next_fetch_at 相对 now 的差值。
func nextDelta(t *testing.T, nextAt string, now time.Time) time.Duration {
	t.Helper()

	next, err := store.ParseTime(nextAt)
	if err != nil {
		t.Fatalf("解析 next_fetch_at=%q 失败: %v", nextAt, err)
	}
	return next.Sub(now)
}

// TestSyncFeedBackoff 覆盖 PLAN §2 #4 的指数退避：
// 连跑 4 次失败的源，error_count 依次 1/2/3/4，next_fetch_at 依次约 +10m/+10m/+30m/+2h。
//
// 源间隔设为最小值 10 分钟（间隔已档位化：10/30/60），这样 next = now + max(间隔, 退避值)
// 里能看到的是「退避值不超过 10 分钟时被间隔盖住」这条真实行为：
// 退避表的前两档（5m / 10m）都不大于 10 分钟，所以前两步都落在 10 分钟上。
// 退避表本身（含 5m 那一档）由 TestNextFailureTable 直接钉住。
func TestSyncFeedBackoff(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/feed.xml", "永远失败的源", 10, 100)

	wantBackoff := []time.Duration{
		10 * time.Minute, // max(间隔 10m, 退避 5m)
		10 * time.Minute, // max(间隔 10m, 退避 10m)
		30 * time.Minute,
		2 * time.Hour,
	}

	for i, want := range wantBackoff {
		cur := reload(t, st, f.ID)
		before := time.Now()

		if _, err := r.SyncFeed(ctx, cur); err == nil {
			t.Fatalf("第 %d 次抓取本应失败，却成功了", i+1)
		}

		got := reload(t, st, f.ID)
		if got.ErrorCount != i+1 {
			t.Fatalf("第 %d 次失败后 error_count 应为 %d，实际 %d", i+1, i+1, got.ErrorCount)
		}
		if got.LastError == "" {
			t.Fatalf("第 %d 次失败后 last_error 不该为空", i+1)
		}

		delta := nextDelta(t, got.NextFetchAt, before)
		// 容差 ±5s：now 取的是 SyncFeed 内部时刻，且时间被截断到秒。
		if diff := delta - want; diff > 5*time.Second || diff < -5*time.Second {
			t.Fatalf("第 %d 次失败后 next_fetch_at 应约 +%v，实际 +%v（偏差 %v）",
				i+1, want, delta.Round(time.Second), diff.Round(time.Second))
		}
		t.Logf("第 %d 次失败：error_count=%d，next_fetch_at 距 now %v", i+1, got.ErrorCount, delta.Round(time.Second))
	}
}

// TestSyncFeedBackoffRespectsInterval 覆盖「退避与刷新间隔取大」：
// 间隔 60 分钟（最高档）的源失败一次，也不能被提前到第一档退避之后就重试。
//
// 原来这里用的是 120 分钟 —— 那已经不是一个合法档位了，库里的 120 会被
// NormalizeInterval 吸附成 60，所以用例改成直接用最高档 60 分钟。
func TestSyncFeedBackoffRespectsInterval(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/slow.xml", "一小时一抓的源", 60, 100)

	before := time.Now()
	if _, err := r.SyncFeed(ctx, f); err == nil {
		t.Fatal("本应失败")
	}
	got := reload(t, st, f.ID)

	delta := nextDelta(t, got.NextFetchAt, before)
	if delta < 59*time.Minute {
		t.Fatalf("间隔 60 分钟的源失败一次后应至少等 60 分钟，实际只等 %v", delta.Round(time.Second))
	}
}

// TestSyncFeedSuccessResetsErrorCount 覆盖「成功一次就把失败计数清零」。
func TestSyncFeedSuccessResetsErrorCount(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		writeFeed(w, "恢复的源", 3)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/recover.xml", "会恢复的源", 30, 100)

	if _, err := r.SyncFeed(ctx, f); err == nil {
		t.Fatal("第一次抓取本应失败")
	}
	failed := reload(t, st, f.ID)
	if failed.ErrorCount != 1 {
		t.Fatalf("失败一次后 error_count 应为 1，实际 %d", failed.ErrorCount)
	}
	if failed.LastError == "" {
		t.Fatal("失败后 last_error 不该为空")
	}

	before := time.Now()
	inserted, err := r.SyncFeed(ctx, failed)
	if err != nil {
		t.Fatalf("第二次抓取应成功: %v", err)
	}
	if inserted != 3 {
		t.Fatalf("应新增 3 篇，实际 %d 篇", inserted)
	}

	ok := reload(t, st, f.ID)
	if ok.ErrorCount != 0 {
		t.Fatalf("成功一次后 error_count 应归 0，实际 %d", ok.ErrorCount)
	}
	if ok.LastError != "" {
		t.Fatalf("成功一次后 last_error 应清空，实际 %q", ok.LastError)
	}
	delta := nextDelta(t, ok.NextFetchAt, before)
	if want := 30 * time.Minute; delta < want-5*time.Second || delta > want+5*time.Second {
		t.Fatalf("成功后 next_fetch_at 应约 +%v，实际 +%v", want, delta.Round(time.Second))
	}
}

// TestSyncFeedTrimAfterInsert 是「抓取 → 入库 → 裁旧」闭环的验收（PLAN §2 #11）：
// 抓一个 200 条的源、上限 60，抓完库里该源只能剩 60 条。
func TestSyncFeedTrimAfterInsert(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeFeed(w, "大源", 200)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/big.xml", "大源", 30, 20)

	inserted, err := r.SyncFeed(ctx, f)
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if inserted != 200 {
		t.Fatalf("应新增 200 篇，实际 %d 篇", inserted)
	}

	counts, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 20 {
		t.Fatalf("上限 20 时该源应只剩 20 条，实际 %d 条", counts.Total)
	}

	// 剩下的必须是最新的 20 篇：源的 pubDate 递减，最新的是「文章 0」。
	entries, _, err := st.ListEntries(ctx, store.Filter{FeedID: f.ID, Limit: 100})
	if err != nil {
		t.Fatalf("列文章失败: %v", err)
	}
	if len(entries) != 20 {
		t.Fatalf("列表应返回 20 条，实际 %d 条", len(entries))
	}
	if entries[0].Title != "文章 0" {
		t.Fatalf("最新一篇应为「文章 0」，实际 %q", entries[0].Title)
	}
	if last := entries[len(entries)-1].Title; last != "文章 19" {
		t.Fatalf("最旧一篇应为「文章 19」，实际 %q", last)
	}

	// 再抓一次，源内容没变（文档里还是那 200 条）。
	//
	// 关键断言：inserted 必须是 0。上一轮被裁掉的 180 条仍然在源文档里，
	// 但入库前先按保留窗口边界过滤掉了（dropBeyondRetention），
	// 所以不会「插了又删」，也不会把 180 这个假数字报给前端
	// （app.js 会拿 inserted 弹「新增 N 篇」，一篇新的都没有就不能说新增）。
	again, err := r.SyncFeed(ctx, reload(t, st, f.ID))
	if err != nil {
		t.Fatalf("二次抓取失败: %v", err)
	}
	if again != 0 {
		t.Fatalf("内容未变时二次抓取应新增 0 篇（窗口外旧文已在入库前过滤），实际 %d 篇", again)
	}
	counts, err = st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 20 {
		t.Fatalf("二次抓取后应仍是 20 条，实际 %d 条", counts.Total)
	}
	t.Logf("二次抓取：inserted=0，被过滤掉 %d 条窗口外旧文，表内仍 %d 行", 200-20, counts.Total)
}

// TestSyncFeedNotModified 覆盖 304：不解析不入库，但错误计数归零、间隔照常推后。
func TestSyncFeedNotModified(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	var full int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// 只要带着客户端记住的 ETag 就回 304，模拟「内容没变」的站点。
		if req.Header.Get("If-None-Match") == `"v1"` {
			atomic.AddInt32(&full, 1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		writeFeed(w, "有 ETag 的源", 5)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/etag.xml", "有 ETag 的源", 30, 100)

	if _, err := r.SyncFeed(ctx, f); err != nil {
		t.Fatalf("首次抓取失败: %v", err)
	}
	first := reload(t, st, f.ID)
	if first.ETag != `"v1"` {
		t.Fatalf("首次抓取后应存下 ETag \"v1\"，实际 %q", first.ETag)
	}

	before := time.Now()
	inserted, err := r.SyncFeed(ctx, first)
	if err != nil {
		t.Fatalf("304 不该报错: %v", err)
	}
	if inserted != 0 {
		t.Fatalf("304 不应入库，实际新增 %d 篇", inserted)
	}
	if atomic.LoadInt32(&full) != 1 {
		t.Fatal("第二次请求应带上 If-None-Match")
	}

	second := reload(t, st, f.ID)
	if second.ErrorCount != 0 {
		t.Fatalf("304 走成功路径，error_count 应为 0，实际 %d", second.ErrorCount)
	}
	if second.ETag != `"v1"` {
		t.Fatalf("304 时不该冲掉已有 ETag，实际 %q", second.ETag)
	}
	delta := nextDelta(t, second.NextFetchAt, before)
	if want := 30 * time.Minute; delta < want-5*time.Second || delta > want+5*time.Second {
		t.Fatalf("304 后 next_fetch_at 应约 +%v，实际 +%v", want, delta.Round(time.Second))
	}

	counts, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 5 {
		t.Fatalf("304 后文章数应仍是 5，实际 %d", counts.Total)
	}
}

// entryAt 造一条带指定发布时间、可入库的文章。
func entryAt(guid string, at time.Time) store.Entry {
	return store.Entry{
		GUID:        guid,
		URL:         "https://example.com/p/" + guid,
		Title:       "文章 " + guid,
		Summary:     "<p>正文</p>",
		PublishedAt: store.FormatTime(at),
		FetchedAt:   store.FormatTime(at),
	}
}

// retentionBase 是构造测试时间戳的基准点，与 rssDoc 的时间无关，只用来看相对顺序。
func retentionBase() time.Time {
	return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
}

// TestDropBeyondRetentionBoundaryAndTies 直接验证过滤规则的边界：
//
//   - published_at **严格新于**边界 → 留
//   - published_at **等于**边界 → 丢。第 3 步回归修正：窗口在边界时间戳上只有
//     一个槽位（边界那一行自己占着），放行 k 条并列的会每轮「插 k-1 条 + 删 k-1 条」
//     永不收敛，所以 >= 必须改成 >。
//   - published_at 早于边界 → 丢
//   - 时间缺失（空串）→ 留，不能当成最旧丢掉
//   - 窗口没满 → 一条都不过滤（历史回填依赖这条）
func TestDropBeyondRetentionBoundaryAndTies(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	base := retentionBase()
	// 库里放 50 条、上限 50：窗口恰好满，边界 = 最旧那条（索引 49）。
	f := createFeed(t, st, "https://example.com/boundary.xml", "边界源", 30, 50)
	stored := make([]store.Entry, 50)
	for i := 0; i < 50; i++ {
		stored[i] = entryAt(fmt.Sprintf("old-%02d", i), base.Add(-time.Duration(i)*time.Minute))
	}
	if _, err := st.InsertEntries(ctx, f.ID, stored); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	boundary, ok, err := st.RetentionBoundary(ctx, f.ID, 50)
	if err != nil {
		t.Fatalf("取边界失败: %v", err)
	}
	if !ok {
		t.Fatal("50 条 == 上限 50，窗口应已满")
	}

	candidates := []store.Entry{
		entryAt("newer", base.Add(-48*time.Minute)),     // 比边界新 → 留
		entryAt("equal", base.Add(-49*time.Minute)),     // 恰好等于边界 → 丢（只有一个槽位）
		entryAt("older", base.Add(-50*time.Minute)),     // 早于边界 → 丢
		entryAt("ancient", base.Add(-1000*time.Minute)), // 远早于边界 → 丢
		{ // 时间缺失的兜底：不能因为空串被当成"最旧"而丢掉
			GUID: "no-time", URL: "https://example.com/p/no-time", Title: "无时间",
			PublishedAt: "", FetchedAt: store.FormatTime(base),
		},
	}

	kept, dropped := r.dropBeyondRetention(ctx, f, candidates)
	if dropped != 3 {
		t.Fatalf("应丢 3 条（equal / older / ancient），实际丢 %d 条", dropped)
	}
	if len(kept) != 2 {
		t.Fatalf("应保留 2 条（newer / no-time），实际 %d 条", len(kept))
	}
	wantKept := []string{"newer", "no-time"}
	for i, want := range wantKept {
		if kept[i].GUID != want {
			t.Fatalf("第 %d 条保留项应为 %q，实际 %q（边界 %s）", i, want, kept[i].GUID, boundary)
		}
	}

	// 窗口没满时一条都不过滤：max_entries 改成 500 后窗口是空的。
	if _, dropped := r.dropBeyondRetention(ctx, store.Feed{ID: f.ID, MaxEntries: 500}, candidates); dropped != 0 {
		t.Fatalf("窗口没满时不该过滤，实际丢了 %d 条", dropped)
	}

	// 空批次是安全的空操作。
	if kept, dropped := r.dropBeyondRetention(ctx, f, nil); dropped != 0 || len(kept) != 0 {
		t.Fatalf("空批次应原样返回，实际保留 %d 条、丢 %d 条", len(kept), dropped)
	}
}

// TestSyncFeedBackfillNotFiltered 是「窗口没满不误杀历史回填」的集成验证：
// 库里只有 10 条、上限 200，来 100 条更旧的也必须全部入库。
//
// fixture 刻意压在硬顶（200）以内：这条用例要验证的是「窗口没满 → 不过滤」，
// 一旦总量超过 200，就会被裁旧顺手裁掉，失败信息会指向「硬顶生效了」，
// 而真正要盯的「回填被误杀」反而被掩盖。
func TestSyncFeedBackfillNotFiltered(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	const fetched = 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeFeed(w, "回填源", fetched)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/backfill.xml", "回填源", 30, 200)

	// 预置 10 条比 fixture 更新的文章，让库里有数据但窗口远没满。
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	existing := make([]store.Entry, 10)
	for i := 0; i < 10; i++ {
		existing[i] = entryAt(fmt.Sprintf("pre-%02d", i), base.Add(-time.Duration(i)*time.Minute))
	}
	if _, err := st.InsertEntries(ctx, f.ID, existing); err != nil {
		t.Fatalf("预置入库失败: %v", err)
	}

	inserted, err := r.SyncFeed(ctx, f)
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if inserted != fetched {
		t.Fatalf("窗口没满时历史回填不该被过滤，应新增 %d 篇，实际 %d 篇", fetched, inserted)
	}

	counts, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 10+fetched {
		t.Fatalf("应有 10 + %d = %d 篇，实际 %d 篇", fetched, 10+fetched, counts.Total)
	}
}

// TestSyncFeedRaiseMaxEntriesHeals 验证「调大上限自愈」：
// 先按 20 条上限抓（旧文被过滤掉），再把上限改成 200 重抓，之前被丢的旧文会回来。
func TestSyncFeedRaiseMaxEntriesHeals(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeFeed(w, "自愈源", 200)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/heal.xml", "自愈源", 30, 20)

	if _, err := r.SyncFeed(ctx, f); err != nil {
		t.Fatalf("首次抓取失败: %v", err)
	}
	counts, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 20 {
		t.Fatalf("上限 20 时应收敛到 20 条，实际 %d 条", counts.Total)
	}

	// 用户把上限调到最高档 200。
	newMax := 200
	if _, err := st.UpdateFeed(ctx, f.ID, store.FeedUpdate{MaxEntries: &newMax}); err != nil {
		t.Fatalf("调大上限失败: %v", err)
	}

	inserted, err := r.SyncFeed(ctx, reload(t, st, f.ID))
	if err != nil {
		t.Fatalf("二次抓取失败: %v", err)
	}
	if inserted != 180 {
		t.Fatalf("上限调大后应把之前丢掉的 180 条补回来，实际新增 %d 篇", inserted)
	}

	counts, err = st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 200 {
		t.Fatalf("上限调大后应有 200 篇，实际 %d 篇", counts.Total)
	}
}

// rssWithPublished 按给定的发布时间生成 RSS 文档，用来精确控制边界并列场景。
func rssWithPublished(title, prefix string, times []time.Time) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel>`)
	b.WriteString("<title>" + title + "</title>")
	b.WriteString("<link>https://example.com/</link><description>并列源</description>")
	for i, at := range times {
		fmt.Fprintf(&b, `<item><title>%s %d</title><link>https://example.com/p/%s-%d</link>`+
			`<guid>%s-%d</guid><pubDate>%s</pubDate><description><![CDATA[<p>正文</p>]]></description></item>`,
			prefix, i, prefix, i, prefix, i, at.Format(time.RFC1123Z))
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

// TestSyncFeedTiesAtBoundaryConverge 是 P1 的回归测试（QA 的复现方式）：
//
// 窗口恰好满（50 行 / 上限 50 / 边界 T），源每轮都送来 3 条 published_at == T
// 加 1 条更旧的。改回 `>=` 的话每轮会插入 3 条并列、紧接着裁掉 3 条，
// inserted 每轮虚高且永不收敛。
//
// 断言 3 轮，每轮：inserted == 0、dropped == 4、表内恒 50 行、removed == 0。
func TestSyncFeedTiesAtBoundaryConverge(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	base := retentionBase()
	tieAt := base.Add(-49 * time.Minute)   // 50 条里最旧那条的时间，正是边界
	olderAt := base.Add(-50 * time.Minute) // 比边界还旧

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = io.WriteString(w, rssWithPublished("并列源", "tie",
			[]time.Time{tieAt, tieAt, tieAt, olderAt}))
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/ties.xml", "并列源", 30, 50)

	// 预置窗口：50 条，最旧一条的时间正好是 tieAt。
	stored := make([]store.Entry, 50)
	for i := 0; i < 50; i++ {
		stored[i] = entryAt(fmt.Sprintf("old-%02d", i), base.Add(-time.Duration(i)*time.Minute))
	}
	if _, err := st.InsertEntries(ctx, f.ID, stored); err != nil {
		t.Fatalf("预置入库失败: %v", err)
	}

	// 源里那 4 条对应的 entry，用于复算 dropped（SyncFeed 不对外暴露这个数）。
	candidates := []store.Entry{
		entryAt("tie-0", tieAt), entryAt("tie-1", tieAt), entryAt("tie-2", tieAt),
		entryAt("older", olderAt),
	}

	for round := 1; round <= 3; round++ {
		inserted, err := r.SyncFeed(ctx, reload(t, st, f.ID))
		if err != nil {
			t.Fatalf("第 %d 轮抓取失败: %v", round, err)
		}
		if inserted != 0 {
			t.Fatalf("第 %d 轮 inserted 应为 0（并列与更旧的都该在入库前丢掉），实际 %d", round, inserted)
		}

		// dropped 用同一个过滤函数、在同样的库状态下复算，等价于本轮实际丢掉的条数。
		if _, dropped := r.dropBeyondRetention(ctx, reload(t, st, f.ID), candidates); dropped != 4 {
			t.Fatalf("第 %d 轮 dropped 应为 4，实际 %d", round, dropped)
		}

		counts, err := st.LoadCounts(ctx)
		if err != nil {
			t.Fatalf("统计失败: %v", err)
		}
		if counts.Total != 50 {
			t.Fatalf("第 %d 轮表内应恒为 50 行，实际 %d", round, counts.Total)
		}

		// 行数正好等于上限，裁旧应无事可做 —— 这就是「没有插了又删」的证据。
		removed, err := st.TrimEntries(ctx, f.ID, 50)
		if err != nil {
			t.Fatalf("第 %d 轮裁旧失败: %v", round, err)
		}
		if removed != 0 {
			t.Fatalf("第 %d 轮 removed 应为 0（没有多插入的行），实际 %d", round, removed)
		}
		t.Logf("第 %d 轮：inserted=0 dropped=4 removed=0 rows=%d", round, counts.Total)
	}
}

// TestSyncFeedStrictlyNewerThanBoundaryInserted 是 P1 的对照组：
// 3 条严格新于边界的文章必须能入库，并把 3 条最旧的挤出去（表内仍 50 行）。
func TestSyncFeedStrictlyNewerThanBoundaryInserted(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	base := retentionBase()
	newer := []time.Time{base.Add(time.Minute), base.Add(2 * time.Minute), base.Add(3 * time.Minute)}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = io.WriteString(w, rssWithPublished("新文章源", "new", newer))
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/newer.xml", "新文章源", 30, 50)

	stored := make([]store.Entry, 50)
	for i := 0; i < 50; i++ {
		stored[i] = entryAt(fmt.Sprintf("old-%02d", i), base.Add(-time.Duration(i)*time.Minute))
	}
	if _, err := st.InsertEntries(ctx, f.ID, stored); err != nil {
		t.Fatalf("预置入库失败: %v", err)
	}

	inserted, err := r.SyncFeed(ctx, f)
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	if inserted != 3 {
		t.Fatalf("严格新于边界的 3 条应全部入库，实际新增 %d 篇", inserted)
	}

	counts, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != 50 {
		t.Fatalf("挤掉 3 条旧文后应仍是 50 行，实际 %d", counts.Total)
	}

	entries, _, err := st.ListEntries(ctx, store.Filter{FeedID: f.ID, Limit: 100})
	if err != nil {
		t.Fatalf("列文章失败: %v", err)
	}
	fresh, survived := 0, 0
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.GUID, "new-"):
			fresh++
		case strings.HasPrefix(e.GUID, "old-"):
			survived++
		}
	}
	if fresh != 3 {
		t.Fatalf("3 条新文章都应留在表里，实际只剩 %d 条", fresh)
	}
	// 预置 50 条里最旧的 3 条被挤掉 → survived = 47，即 removed = 3。
	if survived != 47 {
		t.Fatalf("应裁掉 3 条最旧预置文章（removed=3），实际剩 %d 条", survived)
	}
	t.Logf("对照组：inserted=3、旧文剩 %d 条（净挤掉 %d 条）、rows=%d", survived, 50-survived, counts.Total)
}

// TestSyncFeedNotModifiedStillTrims 覆盖 ③：304 分支也要裁旧。
//
// 场景：用户把上限调小，而源长期返回 304。旧实现里 304 直接 return，
// 裁旧永远不会发生，要等到源真的变了才收敛。
func TestSyncFeedNotModifiedStillTrims(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(&hits, 1)
		if req.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		writeFeed(w, "长期不变的源", 1)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/stale.xml", "长期不变的源", 30, 50)

	// 先正常抓一次，拿到 ETag。
	if _, err := r.SyncFeed(ctx, f); err != nil {
		t.Fatalf("首次抓取失败: %v", err)
	}
	cur := reload(t, st, f.ID)
	if cur.ETag != `"v1"` {
		t.Fatalf("首次抓取后应存下 ETag \"v1\"，实际 %q", cur.ETag)
	}

	// 模拟「上限刚被调小」：手工塞到 61 行，远超上限 50。
	base := retentionBase()
	extra := make([]store.Entry, 60)
	for i := 0; i < 60; i++ {
		extra[i] = entryAt(fmt.Sprintf("stale-%02d", i), base.Add(-time.Duration(i)*time.Minute))
	}
	if _, err := st.InsertEntries(ctx, f.ID, extra); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	before, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if before.Total <= 50 {
		t.Fatalf("前置条件错：应已超过上限，实际 %d 行", before.Total)
	}

	inserted, err := r.SyncFeed(ctx, reload(t, st, f.ID))
	if err != nil {
		t.Fatalf("304 抓取失败: %v", err)
	}
	if inserted != 0 {
		t.Fatalf("304 不该入库，实际新增 %d 篇", inserted)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("应发出 2 次请求（第二次带 If-None-Match 拿到 304），实际 %d 次", hits)
	}

	after, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if after.Total != 50 {
		t.Fatalf("304 分支也必须裁旧，应剩 50 行，实际 %d 行（%d → %d）", after.Total, before.Total, after.Total)
	}
	t.Logf("304 分支裁旧：%d 行 → %d 行", before.Total, after.Total)
}

// TestSyncFeedSameDomainSerialized 是同域限速（PLAN §5「同域最多 1 并发」）的验收：
// 5 个同域源同时抓，服务端观测到的并发峰值必须是 1。
func TestSyncFeedSameDomainSerialized(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	var inFlight, peak int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
				break
			}
		}
		// 留出足够窗口，让「真的并发」一定会被观测到。
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		writeFeed(w, "同域源", 2)
	}))
	defer srv.Close()

	feeds := make([]store.Feed, 5)
	for i := range feeds {
		// 同一个 host 不同路径：hostname 相同 → 必须串行。
		feeds[i] = createFeed(t, st, fmt.Sprintf("%s/feed/%d.xml", srv.URL, i),
			fmt.Sprintf("同域源 %d", i), 30, 100)
	}

	var wg sync.WaitGroup
	errs := make([]error, len(feeds))
	for i, f := range feeds {
		wg.Add(1)
		go func(i int, f store.Feed) {
			defer wg.Done()
			_, errs[i] = r.SyncFeed(ctx, f)
		}(i, f)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("第 %d 个源抓取失败: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("同域并发峰值必须为 1，实际 %d", got)
	}

	counts, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if counts.Total != len(feeds)*2 {
		t.Fatalf("5 个源各 2 篇应共 10 篇，实际 %d 篇", counts.Total)
	}
}

// TestSyncFeedSameHostnameSerialized 是限速语义的补充说明：
// 限速 key 是 hostname，不带端口，所以同一台机器上的两个不同端口也串行，
// 不会被当成两个「域名」而并发打同一台服务器。
func TestSyncFeedSameHostnameSerialized(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	var inFlight, peak int32
	newServer := func() *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				old := atomic.LoadInt32(&peak)
				if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			writeFeed(w, "独立域", 1)
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	feedA := createFeed(t, st, newServer().URL+"/a.xml", "域名 A", 30, 100)
	feedB := createFeed(t, st, newServer().URL+"/b.xml", "域名 B", 30, 100)

	if hostOf(feedA.URL) != hostOf(feedB.URL) {
		t.Fatalf("两个 httptest server 的 hostname 应相同，实际 %q / %q",
			hostOf(feedA.URL), hostOf(feedB.URL))
	}

	var wg sync.WaitGroup
	for _, f := range []store.Feed{feedA, feedB} {
		wg.Add(1)
		go func(f store.Feed) {
			defer wg.Done()
			if _, err := r.SyncFeed(ctx, f); err != nil {
				t.Errorf("抓取失败: %v", err)
			}
		}(f)
	}
	wg.Wait()

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("同 hostname 不同端口也应串行，峰值应为 1，实际 %d", got)
	}
}

// TestHostOf 锁死限速 key 的语义：小写 hostname，不带端口，解析失败返回空串。
func TestHostOf(t *testing.T) {
	cases := map[string]string{
		"https://Example.COM/feed.xml":     "example.com",
		"http://example.com:8080/feed.xml": "example.com",
		"https://example.com:8443/a/b":     "example.com",
		"":                                 "",
		"://broken":                        "",
		"not a url":                        "",
	}
	for input, want := range cases {
		if got := hostOf(input); got != want {
			t.Fatalf("hostOf(%q) 应为 %q，实际 %q", input, want, got)
		}
	}
}

// TestNextFailureTable 把退避表本身钉住：改表必须同步改测试。
//
// 注意间隔参数先过 store.NormalizeInterval 吸附（10 / 30 / 60 三档），
// 所以表里的 5、120、180 实际按 10、60、60 参与 max 比较：
//   - 间隔 5 → 10，退避第一档 5m 与第二档 10m 都被盖住，前两步都是 10m；
//   - 间隔 120 → 60，比 5m 退避大，取 60m；
//   - 间隔 180 → 60，但第 4 次失败的退避是 2h，仍取 2h。
func TestNextFailureTable(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		errCount int
		interval int
		want     time.Duration
	}{
		{1, 5, 10 * time.Minute},
		{2, 5, 10 * time.Minute},
		{3, 5, 30 * time.Minute},
		{4, 5, 2 * time.Hour},
		{9, 5, 2 * time.Hour}, // 超过表长，封顶 2h
		{1, 120, time.Hour},   // 间隔吸附到 60m，比退避大，取间隔
		{4, 180, 2 * time.Hour},
	}
	for _, c := range cases {
		got := nextFailure(now, c.interval, c.errCount).Sub(now)
		if got != c.want {
			t.Fatalf("errCount=%d interval=%d 应为 +%v，实际 +%v", c.errCount, c.interval, c.want, got)
		}
	}
}

// TestTruncate 确认错误信息按 rune 边界裁剪，不会切出半个汉字。
func TestTruncate(t *testing.T) {
	short := "短错误"
	if got := truncate(short, 300); got != short {
		t.Fatalf("未超长时不该改动，实际 %q", got)
	}

	long := strings.Repeat("错", 400)
	got := truncate(long, 10)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("超长时应有省略号，实际 %q", got)
	}
	if !strings.HasPrefix(got, "错") {
		t.Fatalf("不应把汉字切成半个，实际 %q", got)
	}
	// 10 字节 = 3 个完整汉字（9 字节）+ 省略号。
	if want := strings.Repeat("错", 3) + "…"; got != want {
		t.Fatalf("应裁成 %q，实际 %q", want, got)
	}
}

// TestRunSchedulerPicksUpDueFeed 覆盖调度循环本身：
// 一个 next_fetch_at 为空的源必须在第一轮 tick 被抓起并入库，取消 ctx 后 Run 必须返回。
func TestRunSchedulerPicksUpDueFeed(t *testing.T) {
	r, st := newTestRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeFeed(w, "调度测试源", 4)
	}))
	defer srv.Close()

	createFeed(t, st, srv.URL+"/tick.xml", "调度测试源", 30, 100)

	// 把 60s 压到 20ms，否则这个测试要跑一分钟。
	r.SetTick(20 * time.Millisecond)
	if r.Tick() != 20*time.Millisecond {
		t.Fatalf("SetTick 未生效，实际 %v", r.Tick())
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		counts, err := st.LoadCounts(ctx)
		if err != nil {
			t.Fatalf("统计失败: %v", err)
		}
		if counts.Total == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待调度器抓取超时，当前只有 %d 篇", counts.Total)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("取消 ctx 后 Run 未在 5s 内返回")
	}
}

// TestRunSchedulerExitsWhenIdle 确认没有到期源时调度器空转不报错、取消即退出。
func TestRunSchedulerExitsWhenIdle(t *testing.T) {
	r, _ := newTestRunner(t)
	ctx, cancel := context.WithCancel(context.Background())

	r.SetTick(10 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("取消 ctx 后 Run 未在 5s 内返回")
	}
}

// TestTimeoutInvariant 盯住几个写死在常量里的时间关系。
//
// 第 3 步回归抓到的缺陷根源就是这条不变式被破坏了：syncTimeout(15s) <
// domainWaitTimeout(60s)，等锁的 timer 永远不可能先于外层 ctx 触发，
// 于是「同域繁忙」被当成「进程正在关闭」而静默丢弃，源既不抓也不排下一轮。
func TestTimeoutInvariant(t *testing.T) {
	// 1. 等锁上限必须小于「单次抓取上限 - feed 层请求超时」，否则等锁的 timer
	//    不可达：worker 的 ctx 会先到期，acquireDomain 走 ctx.Done() 分支，
	//    拿到的是取消错误而不是 ErrDomainBusy。
	if syncTimeout <= domainWaitTimeout+feed.RequestTimeout {
		t.Fatalf("不变式被破坏：syncTimeout(%v) 必须大于 domainWaitTimeout(%v)+feed.RequestTimeout(%v)",
			syncTimeout, domainWaitTimeout, feed.RequestTimeout)
	}

	// 2. 延后一次不该比「第一次退避」还久，否则「延后重试」失去意义。
	if deferDelay >= backoff[0] {
		t.Fatalf("deferDelay(%v) 不该大于等于第一档退避(%v)", deferDelay, backoff[0])
	}

	// 3. 延后必须明显短于最短刷新间隔（档位化之后是 10 分钟），
	//    否则延后会造成实质重复抓取。
	if minInterval := 10 * time.Minute; deferDelay >= minInterval {
		t.Fatalf("deferDelay(%v) 必须小于最短刷新间隔(%v)", deferDelay, minInterval)
	}

	t.Logf("syncTimeout=%v domainWaitTimeout=%v deferDelay=%v（余量 %v）",
		syncTimeout, domainWaitTimeout, deferDelay, syncTimeout-domainWaitTimeout-feed.RequestTimeout)
}

// TestSyncFeedDomainBusyDefersInsteadOfFailing 是 P2 的核心回归：
//
// 同域信号量等不到时，必须「延后一分钟再排」而不是「记一次失败」——
// 同域拥塞是调度现象，不是源故障。计进 error_count 会把一个完全健康的源
// 推上指数退避（连续几次就 2 小时不许再抓），而它只是排在同域队列后面。
//
// 同时锁死：etag / last_modified 不能被这次延后冲掉（它们是「上次成功那一版」
// 的指纹，丢了会让恢复后的第一次抓取变成全量下载）。
func TestSyncFeedDomainBusyDefersInsteadOfFailing(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", "Tue, 09 Dec 2026 12:00:00 GMT")
		writeFeed(w, "同域繁忙源", 3)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/busy.xml", "同域繁忙源", 30, 100)

	// 先成功抓一次，拿到 ETag / Last-Modified 作为基线。
	if _, err := r.SyncFeed(ctx, f); err != nil {
		t.Fatalf("首次抓取失败: %v", err)
	}
	base := reload(t, st, f.ID)
	if base.ETag != `"v1"` {
		t.Fatalf("首次抓取后应存下 ETag \"v1\"，实际 %q", base.ETag)
	}
	if base.LastModified == "" {
		t.Fatal("首次抓取后应存下 Last-Modified")
	}
	if base.ErrorCount != 0 {
		t.Fatalf("首次抓取成功后 error_count 应为 0，实际 %d", base.ErrorCount)
	}

	// 把 15s 压到 20ms，否则这条测试要真等 15 秒。
	r.SetDomainWait(20 * time.Millisecond)

	// 占住该域的信号量，模拟「同域有另一个源正在抓」。
	sem := r.semaphoreFor(hostOf(f.URL))
	sem <- struct{}{}
	defer func() { <-sem }()

	before := time.Now()
	inserted, err := r.SyncFeed(ctx, base)
	if inserted != 0 {
		t.Fatalf("等锁超时不该入库，实际新增 %d 篇", inserted)
	}
	if !errors.Is(err, ErrDomainBusy) {
		t.Fatalf("等锁超时应返回 ErrDomainBusy 哨兵，实际 %v", err)
	}

	got := reload(t, st, f.ID)
	if got.ErrorCount != 0 {
		t.Fatalf("同域拥塞不该计进 error_count，实际 %d", got.ErrorCount)
	}
	if got.LastError != "" {
		t.Fatalf("同域拥塞不该写 last_error，实际 %q", got.LastError)
	}
	if got.ETag != `"v1"` {
		t.Fatalf("延后不该冲掉 ETag，实际 %q", got.ETag)
	}
	if got.LastModified != base.LastModified {
		t.Fatalf("延后不该冲掉 Last-Modified，实际 %q", got.LastModified)
	}

	delta := nextDelta(t, got.NextFetchAt, before)
	if delta < 55*time.Second || delta > 65*time.Second {
		t.Fatalf("同域繁忙应延后约 %v，实际 %v", deferDelay, delta.Round(time.Second))
	}
	t.Logf("同域繁忙：error_count 仍为 %d，next_fetch_at 距 now %v", got.ErrorCount, delta.Round(time.Second))
}

// TestSyncFeedContextCanceledIsSilent 锁住另一半处置：父 ctx 取消是
// 「进程正在关闭」，既不抓也不写库，更不能被当成同域繁忙去改 next_fetch_at。
//
// 这两条路径用的是同一个 acquireDomain 的返回，靠哨兵区分；混在一起的话，
// 关闭流程会给全库的源刷一遍 next_fetch_at。
func TestSyncFeedContextCanceledIsSilent(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeFeed(w, "关闭中的源", 2)
	}))
	defer srv.Close()

	f := createFeed(t, st, srv.URL+"/closing.xml", "关闭中的源", 30, 100)

	r.SetDomainWait(time.Second)
	sem := r.semaphoreFor(hostOf(f.URL))
	sem <- struct{}{}
	defer func() { <-sem }()

	dead, cancel := context.WithCancel(ctx)
	cancel() // 立刻取消，模拟进程退出

	if _, err := r.SyncFeed(dead, f); err == nil {
		t.Fatal("ctx 已取消时不该报告成功")
	}

	got := reload(t, st, f.ID)
	if got.NextFetchAt != "" {
		t.Fatalf("关闭时不该写 next_fetch_at，实际 %q", got.NextFetchAt)
	}
	if got.ErrorCount != 0 {
		t.Fatalf("关闭时不该累计 error_count，实际 %d", got.ErrorCount)
	}
	if got.LastError != "" {
		t.Fatalf("关闭时不该写 last_error，实际 %q", got.LastError)
	}
}

// TestSafeURL 锁死脱敏规则：只保留 scheme://host/path。
//
// 订阅地址常把私有令牌放在 ?key= / ?token= 里，整条打进日志等于把凭据
// 写进磁盘和 docker logs。日志里一律用 safeURL，别用裸 URL。
func TestSafeURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"https://example.com/feed.xml?key=SECRET&token=abc", "https://example.com/feed.xml"},
		{"https://example.com/feed.xml?key=SECRET#top", "https://example.com/feed.xml"},
		{"https://user:pass@example.com/feed.xml", "https://example.com/feed.xml"},
		{" https://example.com/a/b?x=1 ", "https://example.com/a/b"},
		{"http://example.com:8080/rss", "http://example.com:8080/rss"},
		{"", ""},
		{"   ", ""},
		{"not a url", "<invalid>"},
		{"://broken", "<invalid>"},
	}
	for _, c := range cases {
		got := safeURL(c.in)
		if got != c.want {
			t.Fatalf("safeURL(%q) 应为 %q，实际 %q", c.in, c.want, got)
		}
	}

	// 最关键的一条：脱敏后的串里绝不能出现 query 的值。
	if masked := safeURL("https://example.com/rss?key=TOPSECRET"); strings.Contains(masked, "TOPSECRET") {
		t.Fatalf("脱敏后仍带着凭据: %q", masked)
	}
}

// TestLogDoesNotLeakQueryString 是脱敏的端到端验证：真跑一次抓取，
// 把日志收进 buffer，断言凭据一次都没出现。
func TestLogDoesNotLeakQueryString(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "zfeed.db"))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	r := New(st, feed.New("test"), logger)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeFeed(w, "带令牌的源", 2)
	}))
	defer srv.Close()

	const secret = "TOPSECRETVALUE"
	createFeed(t, st, srv.URL+"/priv.xml?key="+secret, "带令牌的源", 30, 100)
	if _, err := r.SyncFeed(ctx, reload(t, st, 1)); err != nil {
		t.Fatalf("抓取失败: %v", err)
	}

	logs := buf.String()
	if logs == "" {
		t.Fatal("没抓到任何日志，脱敏验证不成立")
	}
	if strings.Contains(logs, secret) {
		t.Fatalf("日志里泄露了订阅凭据，脱敏失效:\n%s", logs)
	}
	if !strings.Contains(logs, "priv.xml") {
		t.Fatalf("日志里应仍能看到路径以便排查，实际:\n%s", logs)
	}
	if !strings.Contains(logs, "抓取完成") {
		t.Fatalf("应记下抓取完成日志，实际:\n%s", logs)
	}
}

// TestEnqueueDueDedupesInflight 是 in-flight 去重的核心回归。
//
// 没有这张表时：上一轮抓取还在飞，它的 next_fetch_at 还没写回未来，
// 下一轮 tick 的 DueFeeds 又把同一个源取出来投一遍（QA 在 20ms tick 下
// 实测 10 秒内同一源被抓 10 次）。
//
// 对照组用「投完立刻撤销登记」模拟修复前的行为，两边的差距就是这张表的价值。
func TestEnqueueDueDedupesInflight(t *testing.T) {
	r, st := newTestRunner(t)
	ctx := context.Background()

	f := createFeed(t, st, "https://example.com/dup.xml", "去重源", 30, 100)
	queue := make(chan store.Feed, 64)

	// —— 对照组：等价于没有 in-flight 表 ——
	for i := 0; i < 10; i++ {
		r.enqueueDue(ctx, queue)
		r.clearInflight(f.ID)
	}
	before := len(queue)
	if before != 10 {
		t.Fatalf("对照组（无去重）10 轮 tick 应排出 10 次，实际 %d 次", before)
	}

	// —— 修复后：清空队列，重新来 10 轮 ——
	for len(queue) > 0 {
		<-queue
	}
	r.clearInflight(f.ID)

	for i := 0; i < 10; i++ {
		r.enqueueDue(ctx, queue)
	}
	after := len(queue)
	if after != 1 {
		t.Fatalf("去重后 10 轮 tick 只该排 1 次，实际 %d 次", after)
	}

	// worker 抓完撤销登记之后，这个源才能重新排队。
	r.clearInflight(f.ID)
	r.enqueueDue(ctx, queue)
	if len(queue) != 2 {
		t.Fatalf("撤销登记后应能再排一次（共 2 条），实际 %d 条", len(queue))
	}

	t.Logf("10 轮 tick 投递次数：修复前 %d 次、修复后 %d 次", before, after)
}

// TestRunSchedulerDoesNotRefetchInflightFeed 是去重的端到端验证：
// 慢源 + 密 tick，同一个源在抓取期间不该被第二个 worker 再抓一遍。
func TestRunSchedulerDoesNotRefetchInflightFeed(t *testing.T) {
	r, st := newTestRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		// 200ms 远大于 tick(10ms)：没有去重的话这段时间里会有几十轮 tick
		// 把同一个源继续往队列里塞。
		time.Sleep(200 * time.Millisecond)
		writeFeed(w, "慢源", 1)
	}))
	defer srv.Close()

	createFeed(t, st, srv.URL+"/slow.xml", "慢源", 30, 100)
	r.SetTick(10 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	// 观察 400ms：足够第一次抓取跑完，也足够旧实现再扑上去两次。
	time.Sleep(400 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("取消 ctx 后 Run 未在 5s 内返回")
	}

	got := atomic.LoadInt32(&hits)
	if got != 1 {
		t.Fatalf("抓取期间同一个源不该被重复排队，400ms 内应只请求 1 次，实际 %d 次", got)
	}
	t.Logf("400ms / tick 10ms / 单次 200ms：实际请求 %d 次", got)
}
