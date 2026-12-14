package store

import (
	"context"
	"testing"
)

// mustMark 把一篇文章的已读 / 星标状态写进库（走 store 自己的写入口）。
func mustMark(t *testing.T, st *Store, id int64, isRead, isStarred bool) {
	t.Helper()

	read, starred := isRead, isStarred
	if _, err := st.UpdateEntryFlags(context.Background(), id, &read, &starred); err != nil {
		t.Fatalf("设置文章 %d 状态失败: %v", id, err)
	}
}

// totalEntries 直接查表统计全库文章数。
func totalEntries(t *testing.T, st *Store) int {
	t.Helper()

	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM entries`).Scan(&n); err != nil {
		t.Fatalf("统计文章总数失败: %v", err)
	}
	return n
}

// seedPurgeFixture 造一个源 + 四篇文章：两篇已读（其中一篇星标）、两篇未读（其中一篇星标）。
// 返回 id 顺序：已读、已读+星标、未读、未读+星标。
//
// 这四种状态刚好把「清空」的判定口径夹住：已读与未读都该被删，
// 星标（无论读写）都该留下。
func seedPurgeFixture(t *testing.T, st *Store) []int64 {
	t.Helper()

	ctx := context.Background()
	f := mustCreateFeed(t, st, "https://example.com/purge.xml")
	if _, err := st.InsertEntries(ctx, f.ID, []Entry{
		mkEntry("read", "2026-12-09T04:00:00Z"),
		mkEntry("read-star", "2026-12-09T03:00:00Z"),
		mkEntry("unread", "2026-12-09T02:00:00Z"),
		mkEntry("unread-star", "2026-12-09T01:00:00Z"),
	}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	items, _, err := st.ListEntries(ctx, Filter{FeedID: f.ID, Limit: MaxEntryLimit})
	if err != nil {
		t.Fatalf("读取文章列表失败: %v", err)
	}
	byGUID := make(map[string]int64, len(items))
	for _, e := range items {
		byGUID[e.GUID] = e.ID
	}
	ids := []int64{byGUID["read"], byGUID["read-star"], byGUID["unread"], byGUID["unread-star"]}
	for i, id := range ids {
		if id == 0 {
			t.Fatalf("第 %d 篇没有拿到 id", i)
		}
	}

	mustMark(t, st, ids[0], true, false)  // 已读、未星标 → 会被清空
	mustMark(t, st, ids[1], true, true)   // 已读但星标 → 保留
	mustMark(t, st, ids[2], false, false) // 未读、未星标 → 会被清空
	mustMark(t, st, ids[3], false, true)  // 未读 + 星标 → 保留
	return ids
}

// TestPurgeEntriesUnstarredKeepsStarred 钉住「清空」的核心口径：
// 删所有未星标的（已读与未读都删），星标一行都不能少。
func TestPurgeEntriesUnstarredKeepsStarred(t *testing.T) {
	st := newTestStore(t)
	ids := seedPurgeFixture(t, st)

	deleted, err := st.PurgeEntries(context.Background(), PurgeUnstarred)
	if err != nil {
		t.Fatalf("清空文章失败: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("应删 2 篇（已读未星标 + 未读未星标），实际 %d", deleted)
	}
	if got := totalEntries(t, st); got != 2 {
		t.Fatalf("只剩 2 篇星标文章，实际 %d", got)
	}

	// 两篇未星标的读不到了 —— 未读那篇也在其中（这是「清空」与旧「清理已读」
	// 最大的区别：未读不豁免）。
	for _, id := range []int64{ids[0], ids[2]} {
		if _, err := st.GetEntry(context.Background(), id); err == nil {
			t.Fatalf("未星标文章 %d 应被删除", id)
		}
	}
	// 星标的两篇必须还在（含那一篇已读的）。
	for _, id := range []int64{ids[1], ids[3]} {
		e, err := st.GetEntry(context.Background(), id)
		if err != nil {
			t.Fatalf("星标文章 %d 必须保留: %v", id, err)
		}
		if !e.IsStarred {
			t.Fatalf("文章 %d 的星标状态被改坏了", id)
		}
	}

	// 订阅源本身不受影响（设置页文案承诺「订阅源不受影响」）。
	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	if len(feeds) != 1 {
		t.Fatalf("清空文章不该删订阅源，实际剩 %d 个源", len(feeds))
	}
}

// TestPurgeEntriesEmptyDB 空库返回 0 且不报错：
// 前端拿 deleted==0 只提示「没有可清空的文章」，不能变成一条错误。
func TestPurgeEntriesEmptyDB(t *testing.T) {
	st := newTestStore(t)

	deleted, err := st.PurgeEntries(context.Background(), PurgeUnstarred)
	if err != nil {
		t.Fatalf("空库清空不该报错: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("空库清空应返回 0，实际 %d", deleted)
	}
}

// TestPurgeEntriesAllStarredNothingToDelete 全是星标时返回 0，
// 确认星标豁免在批量语句里也是硬条件。
func TestPurgeEntriesAllStarredNothingToDelete(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	f := mustCreateFeed(t, st, "https://example.com/allstar.xml")
	if _, err := st.InsertEntries(ctx, f.ID, []Entry{mkEntry("s1", "2026-12-09T02:00:00Z")}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	items, _, err := st.ListEntries(ctx, Filter{FeedID: f.ID, Limit: MaxEntryLimit})
	if err != nil {
		t.Fatalf("读取文章失败: %v", err)
	}
	mustMark(t, st, items[0].ID, true, true)

	deleted, err := st.PurgeEntries(ctx, PurgeUnstarred)
	if err != nil {
		t.Fatalf("清空文章失败: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("全星标时应删 0 篇，实际 %d", deleted)
	}
	if got := totalEntries(t, st); got != 1 {
		t.Fatalf("星标文章必须保留，实际剩 %d 篇", got)
	}
}

// TestPurgeEntriesUnknownScope 非零范围必须报错而不是删任何东西。
//
// PurgeUnstarred 的值是 0（iota 的第一个），这恰好是任何整数的零值，
// 所以「未知范围」在这里只能由一个非零值构造出来。这条测试盯的是
// purgeBatchSQL 里那次 `ok` 判断 —— 写成 if/else 就再也拦不住了。
func TestPurgeEntriesUnknownScope(t *testing.T) {
	st := newTestStore(t)
	seedPurgeFixture(t, st)

	if _, err := st.PurgeEntries(context.Background(), PurgeScope(99)); err == nil {
		t.Fatal("未知的清理范围应返回错误")
	}
	if got := totalEntries(t, st); got != 4 {
		t.Fatalf("未知范围不该删任何行，实际剩 %d 篇", got)
	}
}

// TestWALCheckpointAfterPurge 确认 checkpoint 真的能跑通、且跑完连接还能用。
//
// 这条测试的重点不是「WAL 文件变小了」（那取决于宿主机文件系统与 SQLite 的时点，
// 断言它会变成脆测试），而是两件更容易写坏的事：
//  1. PRAGMA wal_checkpoint(TRUNCATE) 返回的是一行结果而不是空结果集 ——
//     把它当 Exec 用会静默什么都不做；
//  2. MaxOpenConns(1) 下结果行必须读完并关掉，否则这条语句一直占着唯一那条连接，
//     后面任何查询都会卡死（测试会超时而不是给出可读的失败）。
//
// 顺带覆盖调用方的真实顺序：purge → incremental_vacuum → wal_checkpoint。
func TestWALCheckpointAfterPurge(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedPurgeFixture(t, st)

	if _, err := st.PurgeEntries(ctx, PurgeUnstarred); err != nil {
		t.Fatalf("清空文章失败: %v", err)
	}
	if err := st.IncrementalVacuum(ctx); err != nil {
		t.Fatalf("回收空间失败: %v", err)
	}
	if err := st.WALCheckpoint(ctx); err != nil {
		t.Fatalf("checkpoint 失败: %v", err)
	}

	// 连接没被那条 PRAGMA 占死：还能正常读写。星标的两篇按口径留着。
	if got := totalEntries(t, st); got != 2 {
		t.Fatalf("清空后应剩 2 篇星标文章，实际 %d", got)
	}
	if _, err := st.LoadCounts(ctx); err != nil {
		t.Fatalf("checkpoint 之后查询应正常: %v", err)
	}

	// 清空之后再 checkpoint 一次也不该报错（重复清理是常见路径）。
	if err := st.WALCheckpoint(ctx); err != nil {
		t.Fatalf("重复 checkpoint 不该报错: %v", err)
	}
}
