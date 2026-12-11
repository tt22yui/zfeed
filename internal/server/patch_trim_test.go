package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// mkPatchEntry 造一条待入库文章，index 越小越新。
func mkPatchEntry(index int) store.Entry {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Add(-time.Duration(index) * time.Minute)
	guid := fmt.Sprintf("g%04d", index)
	return store.Entry{
		GUID:        guid,
		URL:         "https://example.com/p/" + guid,
		Title:       "文章 " + guid,
		Summary:     "<p>正文</p>",
		PublishedAt: store.FormatTime(at),
		FetchedAt:   store.FormatTime(at),
	}
}

// countFeedEntries 直接查库统计某源的行数，不走被测接口。
func countFeedEntries(t *testing.T, st *store.Store, feedID int64) int {
	t.Helper()

	counts, err := st.LoadCounts(context.Background())
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	// LoadCounts 是全库计数，这里只有这一个源，等价于该源行数。
	entries, _, err := st.ListEntries(context.Background(), store.Filter{FeedID: feedID, Limit: store.MaxEntryLimit})
	if err != nil {
		t.Fatalf("列文章失败: %v", err)
	}
	if counts.Total < len(entries) {
		t.Fatalf("计数异常：全库 %d 小于单源一页 %d", counts.Total, len(entries))
	}
	return counts.Total
}

// TestPatchMaxEntriesTrimsImmediately 是 QA 那条缺陷的回归：
//
// 用户在设置页把上限从最高档 200 调到最低档 20，不该等下一次抓取（最长 24h）
// 才收敛，磁盘当天就该降下来。PATCH 成功后必须立刻裁到新上限。
//
// 两端都取档位值（200/20）：上限现在只有 20/50/100/200 四档，
// 写 60 这种中间值会被 NormalizeMaxEntries 吸附成 50，断言就测不到「用户设的值」。
func TestPatchMaxEntriesTrimsImmediately(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	f, err := st.CreateFeed(ctx, store.Feed{
		URL:         "https://example.com/patch.xml",
		Title:       "上限可调的源",
		IntervalMin: 30,
		MaxEntries:  200,
	})
	if err != nil {
		t.Fatalf("创建订阅源失败: %v", err)
	}

	const total = 200
	items := make([]store.Entry, total)
	for i := 0; i < total; i++ {
		items[i] = mkPatchEntry(i)
	}
	if _, err := st.InsertEntries(ctx, f.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if got := countFeedEntries(t, st, f.ID); got != total {
		t.Fatalf("前置条件错：应入库 %d 条，实际 %d 条", total, got)
	}

	start := time.Now()
	rec := doWrite(t, srv, http.MethodPatch, fmt.Sprintf("/api/feeds/%d", f.ID), `{"maxEntries":20}`)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应返回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	// 响应体里的 feed 应已带新上限。
	var payload struct {
		Feed store.Feed `json:"feed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, rec.Body.String())
	}
	if payload.Feed.MaxEntries != 20 {
		t.Fatalf("响应里的 maxEntries 应为 20，实际 %d", payload.Feed.MaxEntries)
	}

	// 关键断言：不等抓取，表内立刻 <= 20。
	if got := countFeedEntries(t, st, f.ID); got > 20 {
		t.Fatalf("PATCH 后应立刻裁到 20 条以内，实际 %d 条（要等下一次抓取就是缺陷）", got)
	} else if got != 20 {
		t.Fatalf("应恰好裁到 20 条，实际 %d 条", got)
	}

	t.Logf("PATCH 缩容：%d 条 → 20 条，耗时 %v", total, elapsed)
}

// TestPatchMaxEntriesResponseCountsMatchDB 是 commit e8f8c9e 那条遗留缺陷的回归：
//
// PATCH 里裁旧成功后，响应里的 feed 用的是裁旧**之前**读到的快照，
// 于是出现「库里删了 180 行、响应仍然报 entryCount=200」。前端会拿这个数
// 去弹删除确认（「及其 N 篇文章」），报错的数据比没有数据更糟。
func TestPatchMaxEntriesResponseCountsMatchDB(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	f, err := st.CreateFeed(ctx, store.Feed{
		URL:         "https://example.com/counts.xml",
		Title:       "计数一致性的源",
		IntervalMin: 30,
		MaxEntries:  200,
	})
	if err != nil {
		t.Fatalf("创建订阅源失败: %v", err)
	}

	const total = 200
	items := make([]store.Entry, total)
	for i := 0; i < total; i++ {
		items[i] = mkPatchEntry(i)
	}
	if _, err := st.InsertEntries(ctx, f.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	rec := doWrite(t, srv, http.MethodPatch, fmt.Sprintf("/api/feeds/%d", f.ID), `{"maxEntries":20}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	var payload struct {
		Feed store.Feed `json:"feed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, rec.Body.String())
	}

	if got := countFeedEntries(t, st, f.ID); got != 20 {
		t.Fatalf("前置条件错：库里应是 20 条，实际 %d", got)
	}
	if payload.Feed.EntryCount != 20 {
		t.Fatalf("响应 entryCount 应等于库里的 20，实际 %d（裁旧前的旧快照）", payload.Feed.EntryCount)
	}
	// 20 篇全是未读，未读数必须跟着裁旧一起变。
	if payload.Feed.UnreadCount != 20 {
		t.Fatalf("响应 unreadCount 应为 20，实际 %d", payload.Feed.UnreadCount)
	}
	if payload.Feed.MaxEntries != 20 {
		t.Fatalf("响应 maxEntries 应为 20，实际 %d", payload.Feed.MaxEntries)
	}
}

// TestPatchMaxEntriesGrowDoesNotTrim 保证「调大上限」不会误删：
// 上限变大时不该触发任何裁剪，原有行数保持不变。
func TestPatchMaxEntriesGrowDoesNotTrim(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	f, err := st.CreateFeed(ctx, store.Feed{
		URL:         "https://example.com/grow.xml",
		Title:       "上限调大的源",
		IntervalMin: 30,
		MaxEntries:  20,
	})
	if err != nil {
		t.Fatalf("创建订阅源失败: %v", err)
	}

	items := make([]store.Entry, 20)
	for i := 0; i < 20; i++ {
		items[i] = mkPatchEntry(i)
	}
	if _, err := st.InsertEntries(ctx, f.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	rec := doWrite(t, srv, http.MethodPatch, fmt.Sprintf("/api/feeds/%d", f.ID), `{"maxEntries":100}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应返回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := countFeedEntries(t, st, f.ID); got != 20 {
		t.Fatalf("调大上限不该删任何行，应仍是 20 条，实际 %d 条", got)
	}
}
