package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// newTestStore 在临时目录建一个全新的库，测试之间互不影响。
// 不碰仓库里或用户机器上的任何真实数据。
func newTestStore(t *testing.T) *Store {
	t.Helper()

	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "zfeed.db"))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// mustCreateFeed 建一个源并返回它的 id。
func mustCreateFeed(t *testing.T, st *Store, url string) Feed {
	t.Helper()

	f, err := st.CreateFeed(context.Background(), Feed{URL: url, Title: url})
	if err != nil {
		t.Fatalf("创建测试订阅源失败: %v", err)
	}
	return f
}

// mkEntry 造一条待入库的文章；publishedAt 用 RFC3339 秒级 UTC 字面量。
func mkEntry(guid, publishedAt string) Entry {
	return Entry{
		GUID:        guid,
		URL:         "https://example.com/" + guid,
		Title:       "标题 " + guid,
		Summary:     "<p>正文</p>",
		PublishedAt: publishedAt,
		FetchedAt:   "2026-12-09T00:00:00Z",
	}
}

// countEntries 直接查表，绕开被测试的 API，避免「用被测代码验证被测代码」。
func countEntries(t *testing.T, st *Store, feedID int64) int {
	t.Helper()

	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM entries WHERE feed_id = ?`, feedID).Scan(&n); err != nil {
		t.Fatalf("统计文章数失败: %v", err)
	}
	return n
}

// TestInsertEntriesIsIdempotent 覆盖 PLAN §4 的去重依据 UNIQUE(feed_id, guid)：
// 同一批 items 反复入库，只有第一次算新增，行数不能增长。
func TestInsertEntriesIsIdempotent(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	feed := mustCreateFeed(t, st, "https://example.com/feed.xml")

	items := []Entry{
		mkEntry("a", "2026-12-09T03:00:00Z"),
		mkEntry("b", "2026-12-09T02:00:00Z"),
		mkEntry("c", "2026-12-09T01:00:00Z"),
	}

	first, err := st.InsertEntries(ctx, feed.ID, items)
	if err != nil {
		t.Fatalf("首次入库失败: %v", err)
	}
	if first != 3 {
		t.Fatalf("首次入库应新增 3 条，实际 %d", first)
	}

	second, err := st.InsertEntries(ctx, feed.ID, items)
	if err != nil {
		t.Fatalf("重复入库失败: %v", err)
	}
	if second != 0 {
		t.Fatalf("重复入库不应新增，实际 %d", second)
	}
	if got := countEntries(t, st, feed.ID); got != 3 {
		t.Fatalf("重复入库后行数应仍为 3，实际 %d", got)
	}

	// 半新半旧：只算真正插入的那一条。
	mixed := append(items, mkEntry("d", "2026-12-08T00:00:00Z"))
	third, err := st.InsertEntries(ctx, feed.ID, mixed)
	if err != nil {
		t.Fatalf("混合入库失败: %v", err)
	}
	if third != 1 {
		t.Fatalf("混合入库应只新增 1 条，实际 %d", third)
	}

	// 同一 guid 在另一个源里不算冲突：唯一约束是 (feed_id, guid)。
	other := mustCreateFeed(t, st, "https://example.org/feed.xml")
	same, err := st.InsertEntries(ctx, other.ID, items[:1])
	if err != nil {
		t.Fatalf("跨源入库失败: %v", err)
	}
	if same != 1 {
		t.Fatalf("不同源的相同 guid 应能入库，实际新增 %d", same)
	}
}

// TestInsertEntriesEmpty 空切片应是无操作，不建事务也不报错。
func TestInsertEntriesEmpty(t *testing.T) {
	st := newTestStore(t)
	feed := mustCreateFeed(t, st, "https://example.com/empty.xml")

	n, err := st.InsertEntries(context.Background(), feed.ID, nil)
	if err != nil {
		t.Fatalf("空批次入库不应报错: %v", err)
	}
	if n != 0 {
		t.Fatalf("空批次应返回 0，实际 %d", n)
	}
}

// TestListEntriesCursorPagination 是 PLAN §2 #6「游标式加载更多」的核心保证：
// 逐页取完必须不重不漏，且同一秒的多篇文章不能因为 id 比较被跳过。
func TestListEntriesCursorPagination(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	feed := mustCreateFeed(t, st, "https://example.com/feed.xml")

	// 故意让 b3/b4 落在同一秒，覆盖 (published_at, id) 复合游标。
	times := []struct {
		guid string
		at   string
	}{
		{"b7", "2026-12-09T07:00:00Z"},
		{"b6", "2026-12-09T06:00:00Z"},
		{"b5", "2026-12-09T05:00:00Z"},
		{"b4", "2026-12-09T04:00:00Z"},
		{"b3", "2026-12-09T04:00:00Z"},
		{"b2", "2026-12-09T02:00:00Z"},
		{"b1", "2026-12-09T01:00:00Z"},
	}
	items := make([]Entry, len(times))
	for i, it := range times {
		items[i] = mkEntry(it.guid, it.at)
	}
	if _, err := st.InsertEntries(ctx, feed.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	for _, limit := range []int{1, 2, 3, 7, 100} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			seen := make(map[int64]bool, len(items))
			order := make([]Entry, 0, len(items))
			cursor := ""
			pages := 0

			for {
				page, next, err := st.ListEntries(ctx, Filter{Limit: limit, Cursor: cursor})
				if err != nil {
					t.Fatalf("第 %d 页查询失败: %v", pages+1, err)
				}
				pages++
				if pages > len(items)+2 {
					t.Fatal("分页出现死循环（游标没有推进）")
				}
				for _, e := range page {
					if seen[e.ID] {
						t.Fatalf("文章 %d 重复出现", e.ID)
					}
					seen[e.ID] = true
					order = append(order, e)
				}
				if next == "" {
					if len(page) > limit {
						t.Fatalf("末页超过 limit：%d > %d", len(page), limit)
					}
					break
				}
				if len(page) != limit {
					t.Fatalf("非末页应给满 %d 条，实际 %d", limit, len(page))
				}
				cursor = next
			}

			if len(seen) != len(items) {
				t.Fatalf("应取到 %d 条，实际 %d 条（有遗漏）", len(items), len(seen))
			}
			// 顺序必须严格按 published_at DESC, id DESC。
			for i := 1; i < len(order); i++ {
				prev, cur := order[i-1], order[i]
				if prev.PublishedAt < cur.PublishedAt {
					t.Fatalf("第 %d 条时间顺序错了: %s < %s", i, prev.PublishedAt, cur.PublishedAt)
				}
				if prev.PublishedAt == cur.PublishedAt && prev.ID <= cur.ID {
					t.Fatalf("同一秒内 id 未按倒序排列: %d -> %d", prev.ID, cur.ID)
				}
			}
		})
	}
}

// TestListEntriesFilters 确认各过滤条件不串味。
func TestListEntriesFilters(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	a := mustCreateFeed(t, st, "https://a.example/feed.xml")
	b := mustCreateFeed(t, st, "https://b.example/feed.xml")

	if _, err := st.InsertEntries(ctx, a.ID, []Entry{
		mkEntry("a1", "2026-12-09T03:00:00Z"),
		mkEntry("a2", "2026-12-09T02:00:00Z"),
	}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if _, err := st.InsertEntries(ctx, b.ID, []Entry{
		mkEntry("b1", "2026-12-09T01:00:00Z"),
	}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	all, _, err := st.ListEntries(ctx, Filter{Limit: 10})
	if err != nil {
		t.Fatalf("查全部失败: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("全部应有 3 条，实际 %d", len(all))
	}

	onlyA, _, err := st.ListEntries(ctx, Filter{FeedID: a.ID, Limit: 10})
	if err != nil {
		t.Fatalf("按源过滤失败: %v", err)
	}
	if len(onlyA) != 2 {
		t.Fatalf("源 a 应有 2 条，实际 %d", len(onlyA))
	}

	starred, _, err := st.ListEntries(ctx, Filter{Starred: true, Limit: 10})
	if err != nil {
		t.Fatalf("按星标过滤失败: %v", err)
	}
	if len(starred) != 0 {
		t.Fatalf("没有星标文章时应为 0 条，实际 %d", len(starred))
	}
}

// TestListEntriesBadCursor 垃圾游标要退化成第一页，不能报错也不能 500。
func TestListEntriesBadCursor(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	feed := mustCreateFeed(t, st, "https://example.com/feed.xml")
	if _, err := st.InsertEntries(ctx, feed.ID, []Entry{
		mkEntry("x1", "2026-12-09T03:00:00Z"),
		mkEntry("x2", "2026-12-09T02:00:00Z"),
	}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	cursors := []string{
		"garbage", "!!!!", // 非 base64
		"MTIzfDQ1Ng",                      // base64 解出来是 123|456，时间不是 RFC3339
		"W10=",                            // base64 解出来是 []，没有分隔符
		"MjAyNi0xMi0wOVQwMzowMDowMFp8LTE", // 时间是 RFC3339 但 id 为负
		"%%%",
	}
	for _, c := range cursors {
		got, _, err := st.ListEntries(ctx, Filter{Limit: 10, Cursor: c})
		if err != nil {
			t.Fatalf("垃圾游标 %q 不应报错: %v", c, err)
		}
		if len(got) != 2 {
			t.Fatalf("垃圾游标 %q 应退化成第一页（2 条），实际 %d", c, len(got))
		}
	}
}

// TestListEntriesLimitClamp 覆盖 limit 的夹取：<=0 与 >上限都收敛到合理范围。
func TestListEntriesLimitClamp(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	feed := mustCreateFeed(t, st, "https://example.com/feed.xml")

	items := make([]Entry, MaxEntryLimit+5)
	for i := range items {
		items[i] = mkEntry(fmt.Sprintf("g%03d", i),
			time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i)*time.Minute).Format(TimeLayout))
	}
	if _, err := st.InsertEntries(ctx, feed.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	cases := map[string]struct {
		limit int
		want  int
	}{
		"limit=0 用默认": {0, DefaultEntryLimit},
		"负数用默认":       {-5, DefaultEntryLimit},
		"超上限被夹到上限":    {999, MaxEntryLimit},
		"正常值原样保留":     {7, 7},
	}
	for name, c := range cases {
		got, _, err := st.ListEntries(ctx, Filter{Limit: c.limit})
		if err != nil {
			t.Fatalf("%s: 查询失败: %v", name, err)
		}
		if len(got) != c.want {
			t.Fatalf("%s: 期望返回 %d 条，实际 %d", name, c.want, len(got))
		}
	}
}

// TestDeleteFeedCascadesEntries 确认删源连带删文章，且不留孤儿行。
func TestDeleteFeedCascadesEntries(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	keep := mustCreateFeed(t, st, "https://keep.example/feed.xml")
	drop := mustCreateFeed(t, st, "https://drop.example/feed.xml")

	if _, err := st.InsertEntries(ctx, keep.ID, []Entry{mkEntry("k1", "2026-12-09T03:00:00Z")}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if _, err := st.InsertEntries(ctx, drop.ID, []Entry{
		mkEntry("d1", "2026-12-09T02:00:00Z"),
		mkEntry("d2", "2026-12-09T01:00:00Z"),
	}); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	if err := st.DeleteFeed(ctx, drop.ID); err != nil {
		t.Fatalf("删除订阅源失败: %v", err)
	}

	if n := countEntries(t, st, drop.ID); n != 0 {
		t.Fatalf("删源后该源文章应为 0 条，实际 %d", n)
	}
	if n := countEntries(t, st, keep.ID); n != 1 {
		t.Fatalf("不该误删其它源的文章，实际剩 %d 条", n)
	}

	var orphan int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM entries e
		LEFT JOIN feeds f ON f.id = e.feed_id WHERE f.id IS NULL`).Scan(&orphan); err != nil {
		t.Fatalf("查询孤儿行失败: %v", err)
	}
	if orphan != 0 {
		t.Fatalf("不应留下孤儿文章，实际 %d 条", orphan)
	}

	// 再删一次：feed 已经不在了，应明确报 ErrFeedNotFound。
	if err := st.DeleteFeed(ctx, drop.ID); !errors.Is(err, ErrFeedNotFound) {
		t.Fatalf("重复删除应返回 ErrFeedNotFound，实际 %v", err)
	}
}

// TestCreateFeedDuplicate 是「同一个源只能加一次」在存储层的保证。
func TestCreateFeedDuplicate(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateFeed(ctx, Feed{URL: "https://example.com/feed.xml", Title: "第一个"}); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}
	if _, err := st.CreateFeed(ctx, Feed{URL: "https://example.com/feed.xml", Title: "第二个"}); !errors.Is(err, ErrDuplicateFeed) {
		t.Fatalf("重复 url 应返回 ErrDuplicateFeed，实际 %v", err)
	}

	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM feeds`).Scan(&n); err != nil {
		t.Fatalf("统计订阅源失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("库里应只有 1 个源，实际 %d", n)
	}
}

// TestTimeFormatIsCanonical 锁死 PLAN §4 的时间格式：秒级 RFC3339 UTC。
// 格式一乱，列表排序（字符串比较）就会错。
func TestTimeFormatIsCanonical(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	input := time.Date(2026, 12, 9, 10, 30, 45, 987654321, loc)

	got := FormatTime(input)
	if got != "2026-12-09T02:30:45Z" {
		t.Fatalf("时间应规整成 2026-12-09T02:30:45Z，实际 %s", got)
	}

	back, err := ParseTime(got)
	if err != nil {
		t.Fatalf("解析自己输出的时间失败: %v", err)
	}
	if back.Location() != time.UTC {
		t.Fatalf("解析结果应为 UTC，实际 %v", back.Location())
	}
	if _, err := ParseTime("2026-12-09 02:30:45"); err == nil {
		t.Fatal("非 RFC3339 的时间应解析失败")
	}
}
