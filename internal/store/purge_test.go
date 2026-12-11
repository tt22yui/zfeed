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

	mustMark(t, st, ids[0], true, false)  // 已读、未星标 → 会被清理
	mustMark(t, st, ids[1], true, true)   // 已读但星标 → 保留
	mustMark(t, st, ids[2], false, false) // 未读 → 保留
	mustMark(t, st, ids[3], false, true)  // 未读 + 星标 → 保留
	return ids
}

// TestPurgeEntriesReadKeepsStarred 是「清理已读」的核心口径：
// 只删「已读且未星标」，星标与未读一行都不能少。
func TestPurgeEntriesReadKeepsStarred(t *testing.T) {
	st := newTestStore(t)
	ids := seedPurgeFixture(t, st)

	deleted, err := st.PurgeEntries(context.Background(), PurgeRead)
	if err != nil {
		t.Fatalf("清理已读失败: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("应只删 1 篇（已读且未星标），实际 %d", deleted)
	}
	if got := totalEntries(t, st); got != 3 {
		t.Fatalf("剩 3 篇，实际 %d", got)
	}

	// 被删的那篇读不到了。
	if _, err := st.GetEntry(context.Background(), ids[0]); err == nil {
		t.Fatal("已读且未星标的文章应被删除")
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
	// 未读的那篇也在。
	if _, err := st.GetEntry(context.Background(), ids[2]); err != nil {
		t.Fatalf("未读文章必须保留: %v", err)
	}
}

// TestPurgeEntriesAll 清空全部：含星标、含未读，一篇不剩。
func TestPurgeEntriesAll(t *testing.T) {
	st := newTestStore(t)
	seedPurgeFixture(t, st)

	deleted, err := st.PurgeEntries(context.Background(), PurgeAll)
	if err != nil {
		t.Fatalf("清空全部失败: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("应删 4 篇，实际 %d", deleted)
	}
	if got := totalEntries(t, st); got != 0 {
		t.Fatalf("清空后应为 0 篇，实际 %d", got)
	}

	// 订阅源本身不受影响（设置页文案承诺「订阅源不受影响」；分组已删，文案随之收窄）。
	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	if len(feeds) != 1 {
		t.Fatalf("清空文章不该删订阅源，实际剩 %d 个源", len(feeds))
	}
}

// TestPurgeEntriesEmptyDB 空库返回 0 且不报错：
// 前端拿 deleted==0 只提示「没有可清理的文章」，不能变成一条错误。
func TestPurgeEntriesEmptyDB(t *testing.T) {
	st := newTestStore(t)

	for _, scope := range []PurgeScope{PurgeRead, PurgeAll} {
		deleted, err := st.PurgeEntries(context.Background(), scope)
		if err != nil {
			t.Fatalf("空库清理（scope=%d）不该报错: %v", scope, err)
		}
		if deleted != 0 {
			t.Fatalf("空库清理（scope=%d）应返回 0，实际 %d", scope, deleted)
		}
	}
}

// TestPurgeEntriesReadNothingToDo 全是星标时「清理已读」返回 0，
// 确认星标豁免在批量语句里也是硬条件。
func TestPurgeEntriesReadNothingToDo(t *testing.T) {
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

	deleted, err := st.PurgeEntries(ctx, PurgeRead)
	if err != nil {
		t.Fatalf("清理已读失败: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("全星标时应删 0 篇，实际 %d", deleted)
	}
	if got := totalEntries(t, st); got != 1 {
		t.Fatalf("星标文章必须保留，实际剩 %d 篇", got)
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

	if _, err := st.PurgeEntries(ctx, PurgeAll); err != nil {
		t.Fatalf("清空全部失败: %v", err)
	}
	if err := st.IncrementalVacuum(ctx); err != nil {
		t.Fatalf("回收空间失败: %v", err)
	}
	if err := st.WALCheckpoint(ctx); err != nil {
		t.Fatalf("checkpoint 失败: %v", err)
	}

	// 连接没被那条 PRAGMA 占死：还能正常读写。
	if got := totalEntries(t, st); got != 0 {
		t.Fatalf("清空后应为 0 篇，实际 %d", got)
	}
	if _, err := st.LoadCounts(ctx); err != nil {
		t.Fatalf("checkpoint 之后查询应正常: %v", err)
	}

	// 空库上再来一次也不该报错（重复清理是常见路径）。
	if err := st.WALCheckpoint(ctx); err != nil {
		t.Fatalf("空库上 checkpoint 不该报错: %v", err)
	}
}
