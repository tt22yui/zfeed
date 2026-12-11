package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// mkSizedEntries 造 n 条文章，索引越小越新：
// 索引 0 是 2026-12-09T12:00:00Z，之后每条往前推 1 分钟。
//
// 用「索引越大越旧」的约定，断言里可以直接用下标表达「第 N 旧」。
func mkSizedEntries(n int) []Entry {
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	items := make([]Entry, n)
	for i := 0; i < n; i++ {
		items[i] = mkEntry(fmt.Sprintf("g%05d", i), FormatTime(base.Add(-time.Duration(i)*time.Minute)))
	}
	return items
}

// publishedAtOf 返回第 idx 条（0 最新）文章应有的 published_at。
func publishedAtOf(idx int) string {
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	return FormatTime(base.Add(-time.Duration(idx) * time.Minute))
}

// starIndexes 把第 0 新的 idx 条文章标成星标，返回被标记的 id 列表。
//
// 按 published_at DESC, id DESC 取，与列表页/裁旧的排序键保持一致，
// 这样「第 idx 条」在测试里的含义和 SQL 里的含义是同一个。
func starIndexes(t *testing.T, st *Store, feedID int64, idxs ...int) []int64 {
	t.Helper()

	ids := make([]int64, 0, len(idxs))
	for _, idx := range idxs {
		var id int64
		err := st.db.QueryRow(`
			SELECT id FROM entries WHERE feed_id = ?
			ORDER BY published_at DESC, id DESC
			LIMIT 1 OFFSET ?`, feedID, idx).Scan(&id)
		if err != nil {
			t.Fatalf("取第 %d 新文章的 id 失败: %v", idx, err)
		}
		if _, err := st.db.Exec(`UPDATE entries SET is_starred = 1 WHERE id = ?`, id); err != nil {
			t.Fatalf("标记星标失败: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// countStarred 数该源还剩多少条星标文章。
func countStarred(t *testing.T, st *Store, feedID int64) int {
	t.Helper()

	var n int
	if err := st.db.QueryRow(
		`SELECT COUNT(*) FROM entries WHERE feed_id = ? AND is_starred = 1`, feedID).Scan(&n); err != nil {
		t.Fatalf("统计星标数失败: %v", err)
	}
	return n
}

// countUnread 数该源还剩多少条未读文章。
func countUnread(t *testing.T, st *Store, feedID int64) int {
	t.Helper()

	var n int
	if err := st.db.QueryRow(
		`SELECT COUNT(*) FROM entries WHERE feed_id = ? AND is_read = 0`, feedID).Scan(&n); err != nil {
		t.Fatalf("统计未读数失败: %v", err)
	}
	return n
}

// TestRetentionBoundary 锁死保留窗口边界的语义。
//
// 这里最容易写错的是「恰好等于上限」：行数 == maxEntries 时窗口是满的，
// 边界是存在的（最旧那条），只有 total < maxEntries 才该 ok=false。
func TestRetentionBoundary(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	empty := mustCreateFeed(t, st, "https://empty.example/feed.xml")
	if _, ok, err := st.RetentionBoundary(ctx, empty.ID, 50); err != nil {
		t.Fatalf("空源不该报错: %v", err)
	} else if ok {
		t.Fatal("空源的窗口必然是空的，ok 应为 false")
	}

	small := mustCreateFeed(t, st, "https://small.example/feed.xml")
	if _, err := st.InsertEntries(ctx, small.ID, mkSizedEntries(10)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if _, ok, err := st.RetentionBoundary(ctx, small.ID, 50); err != nil {
		t.Fatalf("查询失败: %v", err)
	} else if ok {
		t.Fatal("10 条 < 上限 50，窗口没满，ok 应为 false")
	}

	// 恰好 50 条 == 上限：窗口满，边界是最旧那条。
	exact := mustCreateFeed(t, st, "https://exact.example/feed.xml")
	if _, err := st.InsertEntries(ctx, exact.ID, mkSizedEntries(50)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	boundary, ok, err := st.RetentionBoundary(ctx, exact.ID, 50)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if !ok {
		t.Fatal("50 条 == 上限 50，窗口已满，ok 应为 true")
	}
	if want := publishedAtOf(49); boundary != want {
		t.Fatalf("恰好满窗口时边界应为最旧那条 %s，实际 %s", want, boundary)
	}

	// 60 条 > 上限 50：边界是倒序第 50 条（索引 49），不是第 51 条也不是最旧的第 60 条。
	over := mustCreateFeed(t, st, "https://over.example/feed.xml")
	if _, err := st.InsertEntries(ctx, over.ID, mkSizedEntries(60)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	boundary, ok, err = st.RetentionBoundary(ctx, over.ID, 50)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if !ok {
		t.Fatal("60 条 > 上限 50，ok 应为 true")
	}
	if want := publishedAtOf(49); boundary != want {
		t.Fatalf("边界应为倒序第 50 条 %s，实际 %s", want, boundary)
	}
	for _, wrong := range []string{publishedAtOf(48), publishedAtOf(50), publishedAtOf(59)} {
		if boundary == wrong {
			t.Fatalf("边界算错了，取到了 %s（应是倒序第 50 条 %s）", wrong, publishedAtOf(49))
		}
	}

	// 非法 feedID 与 TrimEntries 的入口防御保持一致：空操作、不报错。
	for _, id := range []int64{0, -1} {
		if _, ok, err := st.RetentionBoundary(ctx, id, 50); err != nil {
			t.Fatalf("feedID=%d 不该报错: %v", id, err)
		} else if ok {
			t.Fatalf("feedID=%d 应返回 ok=false", id)
		}
	}
}

// TestTrimEntriesStarredExempt 是 PLAN §9「裁旧误删」那条风险的直接验收：
// 星标文章一条都不能少，哪怕它们是最旧的。
//
// 100 条里把最旧的 5 条标星，maxEntries=50：
// 应删掉 45 条（第 51~95 新），留下「最新 50 条 + 5 条星标」= 55 条。
// 5 条星标仍然占用保留窗口的位置，所以结果不是 50 条而是 55 条 —— 这是原设计。
func TestTrimEntriesStarredExempt(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	f := mustCreateFeed(t, st, "https://example.com/starred.xml")

	if _, err := st.InsertEntries(ctx, f.ID, mkSizedEntries(100)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	// 最旧的 5 条：索引 95~99。
	starredIDs := starIndexes(t, st, f.ID, 95, 96, 97, 98, 99)

	removed, err := st.TrimEntries(ctx, f.ID, 50)
	if err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}
	if removed != 45 {
		t.Fatalf("应删除 45 条非星标旧文章，实际删除 %d 条", removed)
	}
	if got := countEntries(t, st, f.ID); got != 55 {
		t.Fatalf("应剩 55 条（最新 50 + 星标 5），实际 %d 条", got)
	}
	if got := countStarred(t, st, f.ID); got != 5 {
		t.Fatalf("星标文章一条都不该被删，实际剩 %d 条", got)
	}
	for _, id := range starredIDs {
		var one int
		err := st.db.QueryRow(`SELECT 1 FROM entries WHERE id = ?`, id).Scan(&one)
		if err != nil {
			t.Fatalf("星标文章 %d 被误删了: %v", id, err)
		}
	}

	// 留下的非星标必须恰好是最新的 50 条：最旧的幸存者应是索引 49 那篇。
	var oldest string
	if err := st.db.QueryRow(`SELECT MIN(published_at) FROM entries
		WHERE feed_id = ? AND is_starred = 0`, f.ID).Scan(&oldest); err != nil {
		t.Fatalf("查最旧幸存文章失败: %v", err)
	}
	if want := publishedAtOf(49); oldest != want {
		t.Fatalf("最旧的幸存非星标文章应为 %s，实际 %s", want, oldest)
	}

	// 再裁一次：已经不超上限（55 > 50 但超出的全是星标），应一条都删不掉。
	again, err := st.TrimEntries(ctx, f.ID, 50)
	if err != nil {
		t.Fatalf("二次裁旧失败: %v", err)
	}
	if again != 0 {
		t.Fatalf("超出的只有星标时不该再删任何行，实际删了 %d 条", again)
	}
}

// TestTrimEntriesUnreadNotExempt 锁死 PLAN §2 #11 的取舍：未读不豁免。
func TestTrimEntriesUnreadNotExempt(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	f := mustCreateFeed(t, st, "https://example.com/unread.xml")

	if _, err := st.InsertEntries(ctx, f.ID, mkSizedEntries(100)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if got := countUnread(t, st, f.ID); got != 100 {
		t.Fatalf("入库后应全部未读，实际 %d 条", got)
	}
	if got := countStarred(t, st, f.ID); got != 0 {
		t.Fatalf("前置条件错：不该有星标文章，实际 %d 条", got)
	}

	removed, err := st.TrimEntries(ctx, f.ID, 50)
	if err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}
	if removed != 50 {
		t.Fatalf("未读不豁免，应删除 50 条，实际 %d 条", removed)
	}
	if got := countEntries(t, st, f.ID); got != 50 {
		t.Fatalf("应剩 50 条，实际 %d 条", got)
	}
	// 删掉的都是最旧的，剩下的必须全部未读（未读状态本来就没被改动过）。
	if got := countUnread(t, st, f.ID); got != 50 {
		t.Fatalf("剩余文章应仍是未读，实际 %d 条", got)
	}
}

// TestTrimEntriesEarlyReturn 覆盖「先 COUNT 提前返回」这层优化：
// 没超上限时必须返回 0 且一行不动，也不能因为 COUNT 逻辑写错而误删。
func TestTrimEntriesEarlyReturn(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	f := mustCreateFeed(t, st, "https://example.com/early.xml")

	if _, err := st.InsertEntries(ctx, f.ID, mkSizedEntries(50)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	// 恰好等于上限。
	removed, err := st.TrimEntries(ctx, f.ID, 50)
	if err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("行数等于上限时不该删除，实际删了 %d 条", removed)
	}
	if got := countEntries(t, st, f.ID); got != 50 {
		t.Fatalf("不应有行被删，实际剩 %d 条", got)
	}

	// 小于上限：10 条、上限 20，窗口远没满。
	small := mustCreateFeed(t, st, "https://example.com/small.xml")
	if _, err := st.InsertEntries(ctx, small.ID, mkSizedEntries(10)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	removed, err = st.TrimEntries(ctx, small.ID, 20)
	if err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("行数小于上限时不该删除，实际删了 %d 条", removed)
	}

	// 非法上限走 NormalizeMaxEntries：传 10 会被吸附到 20，
	// 而 small 里只有 10 条，所以一行不删。
	//
	// 这里刻意用「10 条库 + 传 10」而不是「50 条库 + 传 10」：
	// 前者才是提前返回的真场景（COUNT 已经能判定不必删），
	// 后者会把用例变成「吸附值算错了才失败」，测的东西跑偏。
	removed, err = st.TrimEntries(ctx, small.ID, 10)
	if err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("maxEntries=10 应被吸附到 20（10 条 < 20），不该删除，实际删了 %d 条", removed)
	}
	if got := countEntries(t, st, small.ID); got != 10 {
		t.Fatalf("吸附后仍不该删行，实际剩 %d 条", got)
	}

	// 非法 feedID 是空操作，不报错也不删任何东西。
	removed, err = st.TrimEntries(ctx, 0, 50)
	if err != nil {
		t.Fatalf("feedID=0 不应报错: %v", err)
	}
	if removed != 0 {
		t.Fatalf("feedID=0 应返回 0，实际 %d", removed)
	}
}

// TestTrimEntriesBatched 验证分批删除真的在循环。
//
// 单条 DELETE 被 trimBatchSize(500) 限死，所以「3000 条删掉 2950 条」这件事
// 本身只有循环 6 次才可能做到：不循环的实现最多删 500 条，测试会立刻失败。
func TestTrimEntriesBatched(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	f := mustCreateFeed(t, st, "https://example.com/batched.xml")

	const total = 3000
	if _, err := st.InsertEntries(ctx, f.ID, mkSizedEntries(total)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	start := time.Now()
	removed, err := st.TrimEntries(ctx, f.ID, 50)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}

	wantRemoved := int64(total - 50)
	if removed != wantRemoved {
		t.Fatalf("应删除 %d 条，实际 %d 条", wantRemoved, removed)
	}
	if removed <= trimBatchSize {
		t.Fatalf("删除量 %d 未超过单批上限 %d，说明没有分批循环", removed, trimBatchSize)
	}
	if got := countEntries(t, st, f.ID); got != 50 {
		t.Fatalf("应剩 50 条，实际 %d 条", got)
	}

	// 剩下的必须是最新的 50 条。
	var oldest string
	if err := st.db.QueryRow(`SELECT MIN(published_at) FROM entries WHERE feed_id = ?`, f.ID).Scan(&oldest); err != nil {
		t.Fatalf("查最旧幸存文章失败: %v", err)
	}
	if want := publishedAtOf(49); oldest != want {
		t.Fatalf("最旧的幸存文章应为 %s，实际 %s", want, oldest)
	}

	t.Logf("3000 条裁到 50：删除 %d 条，耗时 %v，批次数 ≈ %d",
		removed, elapsed, (removed+trimBatchSize-1)/trimBatchSize)
}

// TestTrimEntriesDoesNotTouchOtherFeeds 确保裁旧是"按源"的，不越界删别人的文章。
func TestTrimEntriesDoesNotTouchOtherFeeds(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	big := mustCreateFeed(t, st, "https://big.example/feed.xml")
	keep := mustCreateFeed(t, st, "https://keep.example/feed.xml")

	if _, err := st.InsertEntries(ctx, big.ID, mkSizedEntries(200)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if _, err := st.InsertEntries(ctx, keep.ID, mkSizedEntries(10)); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	if _, err := st.TrimEntries(ctx, big.ID, 50); err != nil {
		t.Fatalf("裁旧失败: %v", err)
	}
	if got := countEntries(t, st, big.ID); got != 50 {
		t.Fatalf("大源应剩 50 条，实际 %d 条", got)
	}
	if got := countEntries(t, st, keep.ID); got != 10 {
		t.Fatalf("不该动其它源的文章，实际剩 %d 条", got)
	}
}

// TestDueFeeds 覆盖调度的取源规则：从未抓过的必须出现、未来时间的不出现、
// 排序按 next_fetch_at 升序、limit 生效并被夹取。
func TestDueFeeds(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	now := "2026-12-09T12:00:00Z"

	never := mustCreateFeed(t, st, "https://never.example/feed.xml") // next_fetch_at 保持空串
	later := mustCreateFeed(t, st, "https://later.example/feed.xml")
	earlier := mustCreateFeed(t, st, "https://earlier.example/feed.xml")
	future := mustCreateFeed(t, st, "https://future.example/feed.xml")

	setDue := func(f Feed, next string) {
		t.Helper()
		if err := st.SaveFetchState(ctx, f.ID, "", "", "2026-12-09T09:00:00Z", next, 0, ""); err != nil {
			t.Fatalf("写入调度状态失败: %v", err)
		}
	}
	setDue(later, "2026-12-09T11:00:00Z")
	setDue(earlier, "2026-12-09T10:00:00Z")
	setDue(future, "2026-12-09T13:00:00Z")

	due, err := st.DueFeeds(ctx, now, 200)
	if err != nil {
		t.Fatalf("查询待抓取源失败: %v", err)
	}
	gotIDs := make([]int64, len(due))
	for i, f := range due {
		gotIDs[i] = f.ID
	}
	want := []int64{never.ID, earlier.ID, later.ID} // 空串 → 10:00 → 11:00
	if len(gotIDs) != len(want) {
		t.Fatalf("应有 %d 个源到期，实际 %d 个：%v", len(want), len(gotIDs), gotIDs)
	}
	for i := range want {
		if gotIDs[i] != want[i] {
			t.Fatalf("第 %d 个到期源应为 %d，实际 %d（完整顺序 %v）", i, want[i], gotIDs[i], gotIDs)
		}
	}
	for _, f := range due {
		if f.ID == future.ID {
			t.Fatal("next_fetch_at 在未来的源不该出现在到期列表里")
		}
	}

	// limit 生效。
	one, err := st.DueFeeds(ctx, now, 1)
	if err != nil {
		t.Fatalf("带 limit 查询失败: %v", err)
	}
	if len(one) != 1 || one[0].ID != never.ID {
		t.Fatalf("limit=1 应只返回最先到期的源 %d，实际 %+v", never.ID, one)
	}

	// limit 防御：<=0 用默认值（不报错、不返回空），>上限被截断也就是不报错。
	for _, limit := range []int{0, -5, 5000} {
		got, err := st.DueFeeds(ctx, now, limit)
		if err != nil {
			t.Fatalf("limit=%d 不应报错: %v", limit, err)
		}
		if len(got) != 3 {
			t.Fatalf("limit=%d 应返回全部 3 个到期源，实际 %d 个", limit, len(got))
		}
	}

	// 到期字段要能原样读回来（DueFeeds 复用 scanFeed，列顺序错了这里会炸）。
	if due[1].IntervalMin <= 0 || due[1].MaxEntries <= 0 {
		t.Fatalf("读回的源字段异常：间隔 %d、上限 %d", due[1].IntervalMin, due[1].MaxEntries)
	}
}
