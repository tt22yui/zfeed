package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// 本文件是 QA 独立验证（不复用工程师写的 fixture），只盯「清空」的删除口径：
// 删谁、留谁、返回的数字是不是真值、批量循环能不能跨过 5000 那道坎。
// 数据全部由被测 store 自己的写入口造出来，断言全部直接查表或走 GetEntry，
// 不拿 PurgeEntries 的结果去证明 PurgeEntries 是对的。

// qaSeed 是一篇「待造」的文章及其目标状态。
type qaSeed struct {
	guid    string
	read    bool
	starred bool
}

// qaSeedEntries 造一个源 + 给定状态的文章，返回 guid → id 的映射。
func qaSeedEntries(t *testing.T, st *Store, feedURL string, seeds []qaSeed) map[string]int64 {
	t.Helper()
	ctx := context.Background()

	f := mustCreateFeed(t, st, feedURL)
	items := make([]Entry, 0, len(seeds))
	for i, s := range seeds {
		items = append(items, mkEntry(s.guid, fmt.Sprintf("2026-12-09T%02d:%02d:00Z", i/60%24, i%60)))
	}
	if _, err := st.InsertEntries(ctx, f.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	// 拿 id 走列表接口的一页足够大的结果（上限 100），所以这里分页取全。
	byGUID := make(map[string]int64, len(seeds))
	cursor := ""
	for {
		page, next, err := st.ListEntries(ctx, Filter{FeedID: f.ID, Limit: MaxEntryLimit, Cursor: cursor})
		if err != nil {
			t.Fatalf("读取文章列表失败: %v", err)
		}
		for _, e := range page {
			byGUID[e.GUID] = e.ID
		}
		if next == "" || len(page) == 0 {
			break
		}
		cursor = next
	}

	for _, s := range seeds {
		id, ok := byGUID[s.guid]
		if !ok {
			t.Fatalf("找不到 guid=%s 的文章", s.guid)
		}
		read, starred := s.read, s.starred
		if _, err := st.UpdateEntryFlags(ctx, id, &read, &starred); err != nil {
			t.Fatalf("设置文章 %s 状态失败: %v", s.guid, err)
		}
	}
	return byGUID
}

// qaCount 直接查表统计满足条件的行数，绕开被测试的聚合查询。
func qaCount(t *testing.T, st *Store, where string, args ...any) int {
	t.Helper()

	q := `SELECT COUNT(*) FROM entries`
	if where != "" {
		q += " WHERE " + where
	}
	var n int
	if err := st.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("统计 entries（%s）失败: %v", where, err)
	}
	return n
}

// qaFeedCount 直接查表统计订阅源行数。
func qaFeedCount(t *testing.T, st *Store) int {
	t.Helper()

	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM feeds`).Scan(&n); err != nil {
		t.Fatalf("统计 feeds 失败: %v", err)
	}
	return n
}

// TestQAPurgeUnstarredMixedStates 是本次改动的核心口径：
// 已读未星标 / 未读未星标 / 已读星标 / 未读星标 各至少一篇（跨两个源），
// PurgeUnstarred 只能删前两类，星标两类与 feeds 行一条不少。
func TestQAStorePurgeUnstarredMixedStates(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// 源 A：四种状态各一篇。
	a := qaSeedEntries(t, st, "https://example.com/qa-a.xml", []qaSeed{
		{guid: "a-read", read: true, starred: false},
		{guid: "a-unread", read: false, starred: false},
		{guid: "a-read-star", read: true, starred: true},
		{guid: "a-unread-star", read: false, starred: true},
	})
	// 源 B：同样四种状态，确认「删干净」不是只对单源生效。
	b := qaSeedEntries(t, st, "https://example.com/qa-b.xml", []qaSeed{
		{guid: "b-read", read: true, starred: false},
		{guid: "b-unread", read: false, starred: false},
		{guid: "b-read-star", read: true, starred: true},
		{guid: "b-unread-star", read: false, starred: true},
	})

	if got := qaCount(t, st, ""); got != 8 {
		t.Fatalf("前置数据应为 8 篇，实际 %d", got)
	}
	if got := qaFeedCount(t, st); got != 2 {
		t.Fatalf("前置数据应为 2 个源，实际 %d", got)
	}

	deleted, err := st.PurgeEntries(ctx, PurgeUnstarred)
	if err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("应删 4 篇未星标文章，实际 %d", deleted)
	}

	// 未星标的四篇必须真的读不到（含两篇未读 —— 未读不豁免）。
	for _, id := range []int64{a["a-read"], a["a-unread"], b["b-read"], b["b-unread"]} {
		if _, err := st.GetEntry(ctx, id); !errors.Is(err, ErrEntryNotFound) {
			t.Fatalf("未星标文章 %d 应被删除，实际 err=%v", id, err)
		}
	}
	// 星标的四篇必须一行不少，且星标状态没被改坏。
	for _, id := range []int64{a["a-read-star"], a["a-unread-star"], b["b-read-star"], b["b-unread-star"]} {
		e, err := st.GetEntry(ctx, id)
		if err != nil {
			t.Fatalf("星标文章 %d 必须保留: %v", id, err)
		}
		if !e.IsStarred {
			t.Fatalf("星标文章 %d 的 is_starred 被改成了 %v", id, e.IsStarred)
		}
	}

	if got := qaCount(t, st, ""); got != 4 {
		t.Fatalf("清空后应剩 4 篇，实际 %d", got)
	}
	if got := qaCount(t, st, "is_starred = 1"); got != 4 {
		t.Fatalf("清空后星标应仍为 4 篇，实际 %d", got)
	}
	if got := qaFeedCount(t, st); got != 2 {
		t.Fatalf("清空不该动订阅源，实际剩 %d 个源", got)
	}

	// 再跑一次：已经空了的范围必须是 0，不能报错（重复点两次是真实路径）。
	again, err := st.PurgeEntries(ctx, PurgeUnstarred)
	if err != nil {
		t.Fatalf("重复清空不该报错: %v", err)
	}
	if again != 0 {
		t.Fatalf("重复清空应删 0 篇，实际 %d", again)
	}
}

// TestQAPurgeCountsMatchActualDelete 钉住「设置页上写的数字 = 真的删掉的数字」。
// 这是一次不可撤销操作，按钮文案与确认框都在承诺数量，错一个就是在骗用户。
func TestQAStorePurgeCountsMatchActualDelete(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	qaSeedEntries(t, st, "https://example.com/qa-count.xml", []qaSeed{
		{guid: "c-read", read: true, starred: false},
		{guid: "c-unread", read: false, starred: false},
		{guid: "c-read-star", read: true, starred: true},
		{guid: "c-unread-star", read: false, starred: true},
		{guid: "c-unread-2", read: false, starred: false},
	})

	counts, err := st.EntryCounts(ctx)
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	// 未星标 3 篇（c-read / c-unread / c-unread-2），星标 2 篇。
	if counts.PurgeUnstarred != 3 {
		t.Fatalf("PurgeUnstarred 承诺应删 3 篇，实际 %d", counts.PurgeUnstarred)
	}
	if counts.Starred != 2 {
		t.Fatalf("Starred 应为 2 篇，实际 %d", counts.Starred)
	}
	if counts.All != 5 {
		t.Fatalf("All 应为 5 篇，实际 %d", counts.All)
	}
	if counts.PurgeUnstarred+counts.Starred != counts.All {
		t.Fatalf("承诺删除 %d + 保留 %d 应等于全部 %d",
			counts.PurgeUnstarred, counts.Starred, counts.All)
	}

	// Counts（左栏/存储面板用的另一套聚合）必须与 EntryCounts 的星标数一致，
	// 否则「清空 N 篇 / 保留 M 篇」两句里的 M 会和页面上的星标数对不上。
	lc, err := st.LoadCounts(ctx)
	if err != nil {
		t.Fatalf("读取 LoadCounts 失败: %v", err)
	}
	if lc.Starred != counts.Starred || lc.Total != counts.All {
		t.Fatalf("两套聚合不一致：LoadCounts{total=%d starred=%d} EntryCounts{all=%d starred=%d}",
			lc.Total, lc.Starred, counts.All, counts.Starred)
	}

	deleted, err := st.PurgeEntries(ctx, PurgeUnstarred)
	if err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	if deleted != int64(counts.PurgeUnstarred) {
		t.Fatalf("PurgeUnstarred 承诺 %d，实际删了 %d", counts.PurgeUnstarred, deleted)
	}

	after, err := st.EntryCounts(ctx)
	if err != nil {
		t.Fatalf("清空后读取计数失败: %v", err)
	}
	if after.Starred != counts.Starred {
		t.Fatalf("承诺保留 %d 篇星标，实际剩 %d 篇", counts.Starred, after.Starred)
	}
	if after.PurgeUnstarred != 0 {
		t.Fatalf("清空后 PurgeUnstarred 应为 0，实际 %d", after.PurgeUnstarred)
	}
	if after.All != counts.Starred {
		t.Fatalf("清空后应只剩星标的 %d 篇，实际 %d", counts.Starred, after.All)
	}
}

// TestQAPurgeBatchBoundary5001 造 5001 篇未星标（跨过 purgeBatchSize=5000 那道坎），
// 确认分批循环真的会跑第二批、删干净、且返回数是真值。
//
// 这个量级是这次合并后才第一次可达的：「清理已读」在小库上几乎删不到东西，
// 「清空」一句就能把整库删掉，分批边界因此成了真实路径而不是理论路径。
func TestQAStorePurgeBatchBoundary5001(t *testing.T) {
	if testing.Short() {
		t.Skip("造 5000+ 行需要一点时间，-short 下跳过")
	}

	st := newTestStore(t)
	ctx := context.Background()

	const unstarred = 5001
	const starred = 3

	f := mustCreateFeed(t, st, "https://example.com/qa-batch.xml")
	items := make([]Entry, 0, unstarred+starred)
	for i := 0; i < unstarred+starred; i++ {
		items = append(items, mkEntry(fmt.Sprintf("batch-%05d", i), "2026-12-09T00:00:00Z"))
	}
	if _, err := st.InsertEntries(ctx, f.ID, items); err != nil {
		t.Fatalf("批量入库失败: %v", err)
	}
	// 直接改表标星标：走 ListEntries 一页 100 条带游标翻 50 页太慢，
	// 而这里要验的是 PurgeEntries，不是列表接口。
	if _, err := st.db.ExecContext(ctx,
		`UPDATE entries SET is_starred = 1 WHERE guid IN (?, ?, ?)`,
		"batch-00000", "batch-00001", "batch-00002"); err != nil {
		t.Fatalf("标星标失败: %v", err)
	}

	if got := qaCount(t, st, ""); got != unstarred+starred {
		t.Fatalf("前置数据应为 %d 篇，实际 %d", unstarred+starred, got)
	}
	if got := qaCount(t, st, "is_starred = 0"); got != unstarred {
		t.Fatalf("前置未星标应为 %d 篇，实际 %d", unstarred, got)
	}

	counts, err := st.EntryCounts(ctx)
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	if counts.PurgeUnstarred != unstarred {
		t.Fatalf("PurgeUnstarred 应为 %d，实际 %d", unstarred, counts.PurgeUnstarred)
	}

	deleted, err := st.PurgeEntries(ctx, PurgeUnstarred)
	if err != nil {
		t.Fatalf("批量清空失败: %v", err)
	}
	if deleted != unstarred {
		t.Fatalf("应删 %d 篇，实际 %d（分批循环可能少跑了一批）", unstarred, deleted)
	}
	if got := qaCount(t, st, "is_starred = 0"); got != 0 {
		t.Fatalf("未星标应被删干净，实际剩 %d 篇", got)
	}
	if got := qaCount(t, st, ""); got != starred {
		t.Fatalf("应只剩 %d 篇星标，实际 %d 篇", starred, got)
	}
	if got := qaFeedCount(t, st); got != 1 {
		t.Fatalf("批量清空不该动订阅源，实际剩 %d 个", got)
	}
}

// TestQAPurgeKeepsStarredWithContent 确认「文章内的全文缓存一并删除」：
// entries.content 是行内字段，删行即删内容 —— 这里显式核对一遍，
// 免得将来有人把 content 拆到独立表却漏了级联。
func TestQAStorePurgeKeepsStarredWithContent(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	f := mustCreateFeed(t, st, "https://example.com/qa-content.xml")
	withContent := mkEntry("has-content", "2026-12-09T00:00:00Z")
	withContent.Content = "<p>抓下来的全文</p>"
	starredWithContent := mkEntry("starred-content", "2026-12-09T01:00:00Z")
	starredWithContent.Content = "<p>星标文章里的全文</p>"
	if _, err := st.InsertEntries(ctx, f.ID, []Entry{withContent, starredWithContent}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	items, _, err := st.ListEntries(ctx, Filter{FeedID: f.ID, Limit: MaxEntryLimit})
	if err != nil {
		t.Fatalf("读取文章失败: %v", err)
	}
	var starredID int64
	for _, e := range items {
		if e.GUID == "starred-content" {
			starredID = e.ID
		}
	}
	if starredID == 0 {
		t.Fatal("找不到 starred-content")
	}
	yes := true
	if _, err := st.UpdateEntryFlags(ctx, starredID, nil, &yes); err != nil {
		t.Fatalf("加星标失败: %v", err)
	}

	if _, err := st.PurgeEntries(ctx, PurgeUnstarred); err != nil {
		t.Fatalf("清空失败: %v", err)
	}

	// 全文缓存不进 feeds 表，也不该在别的表里留下孤儿。
	var orphans int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM entries WHERE content IS NOT NULL AND is_starred = 0`).Scan(&orphans); err != nil {
		t.Fatalf("统计残留 content 失败: %v", err)
	}
	if orphans != 0 {
		t.Fatalf("未星标文章的全文缓存应随行删除，实际残留 %d 行", orphans)
	}
	kept, err := st.GetEntry(ctx, starredID)
	if err != nil {
		t.Fatalf("星标文章必须保留: %v", err)
	}
	if kept.Content == "" {
		t.Fatal("星标文章的全文缓存不该被清空")
	}
}
