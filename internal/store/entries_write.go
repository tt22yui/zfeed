package store

import (
	"context"
	"fmt"
	"strings"
)

// boolColumn 把 bool 写成 SQLite 能认的 0/1。
//
// 不用 db 驱动的 bool 绑定：modernc.org/sqlite 对 bool 的处理依赖版本，
// 而库里这几列是显式 INTEGER，直接写整数最没有歧义。
func boolColumn(v bool) int {
	if v {
		return 1
	}
	return 0
}

// UpdateEntryFlags 修改单篇文章的已读 / 星标状态，返回更新后的行。
//
// nil 表示「这个字段不改」。两个都为 nil 时退化成一次读（不做无用 UPDATE），
// 让调用方拿到的仍然是同一份结构；「空请求体」的判定属于 HTTP 层，不在这里。
//
// 找不到 id 时返回 ErrEntryNotFound —— 由末尾的 GetEntry 给出，不需要先查一次。
func (s *Store) UpdateEntryFlags(ctx context.Context, id int64, isRead, isStarred *bool) (Entry, error) {
	if id <= 0 {
		return Entry{}, ErrEntryNotFound
	}

	sets := make([]string, 0, 2)
	args := make([]any, 0, 3)
	if isRead != nil {
		sets = append(sets, "is_read = ?")
		args = append(args, boolColumn(*isRead))
	}
	if isStarred != nil {
		sets = append(sets, "is_starred = ?")
		args = append(args, boolColumn(*isStarred))
	}
	if len(sets) == 0 {
		return s.GetEntry(ctx, id)
	}

	args = append(args, id)
	if _, err := s.db.ExecContext(ctx,
		"UPDATE entries SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		return Entry{}, fmt.Errorf("更新文章 %d: %w", id, err)
	}

	// 读回一次而不是就地拼结构：is_read / is_starred 的真实值、以及 feed_id
	// （调用方要拿它算该源的未读数）只有库里有权威答案。
	return s.GetEntry(ctx, id)
}

// SetEntryContent 写入按需抓取到的全文（PLAN §2 #8）。
//
// 只写 content 一列：summary 必须保留原样，抓取失败或用户想看摘要时还要用。
func (s *Store) SetEntryContent(ctx context.Context, id int64, content string) error {
	if id <= 0 {
		return ErrEntryNotFound
	}
	res, err := s.db.ExecContext(ctx, `UPDATE entries SET content = ? WHERE id = ?`, content, id)
	if err != nil {
		return fmt.Errorf("写入文章 %d 的全文: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取全文写入结果: %w", err)
	}
	if affected == 0 {
		return ErrEntryNotFound
	}
	return nil
}

// ReadScope 描述一次「批量标已读」的作用范围。
//
// 优先级（与 PLAN §6 `POST /api/entries/mark-read` 的约定一致）：
// ids > FeedID > FolderID > 全库。三者都为空就是「全部已读」。
// 优先级在这里而不是调用方实现，是为了让「到底改了哪些行」只有一处定义。
type ReadScope struct {
	// IDs 精确命中一批文章 id，优先于任何范围条件。
	IDs []int64
	// FeedID 限定单个订阅源。<=0 表示不按源限定。
	FeedID int64
	// FolderID 限定单个分组下的全部源。<=0 表示不按分组限定。
	FolderID int64
	// Starred 是可叠加的附加过滤：nil 不限制，true 只标星标，false 只标未星标。
	Starred *bool
}

// MarkRead 把范围内的未读文章标为已读，返回**真正从「未读」变成「已读」的行数**。
//
// 返回值不是「匹配到的行数」：UPDATE 里带 `is_read = 0` 条件后，RowsAffected
// 天然就是状态发生变化的行数。前端拿它判断「要不要提示已全部读完」，
// 拿匹配行数会把已经读过的文章也算进去，提示就永远在骗人。
func (s *Store) MarkRead(ctx context.Context, scope ReadScope) (int64, error) {
	where := make([]string, 0, 3)
	args := make([]any, 0, len(scope.IDs)+2)

	// 与 UpdateEntryFlags 同样用 0/1 整数，避免驱动对 bool 的处理差异。
	where = append(where, "is_read = 0")

	switch {
	case len(scope.IDs) > 0:
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(scope.IDs)), ",")
		where = append(where, "id IN ("+placeholders+")")
		for _, id := range scope.IDs {
			args = append(args, id)
		}
	case scope.FeedID > 0:
		where = append(where, "feed_id = ?")
		args = append(args, scope.FeedID)
	case scope.FolderID > 0:
		// 用子查询而不是 JOIN：UPDATE 里带 JOIN 要写 modernc 不保证支持的语法，
		// 子查询在任何 SQLite 上都一样。
		where = append(where, "feed_id IN (SELECT id FROM feeds WHERE folder_id = ?)")
		args = append(args, scope.FolderID)
	}

	if scope.Starred != nil {
		where = append(where, "is_starred = ?")
		args = append(args, boolColumn(*scope.Starred))
	}

	res, err := s.db.ExecContext(ctx,
		"UPDATE entries SET is_read = 1 WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return 0, fmt.Errorf("批量标记已读: %w", err)
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取批量已读结果: %w", err)
	}
	return updated, nil
}

// FeedUnreadCount 返回某个源当前的未读数。
//
// 单独一个 COUNT 而不是复用 GetFeed：PATCH /api/entries 每次都要拿它就地更新
// 左栏角标，GetFeed 那串 LEFT JOIN + GROUP BY 会顺便把 14 个字段读出来，
// 对一次「点了已读」来说太重。
func (s *Store) FeedUnreadCount(ctx context.Context, feedID int64) (int, error) {
	if feedID <= 0 {
		return 0, nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM entries WHERE feed_id = ? AND is_read = 0`, feedID).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计源 %d 的未读数: %w", feedID, err)
	}
	return n, nil
}

// EntryCounts 是全库的文章计数，供左栏「全部 / 未读 / 星标」三个入口显示。
//
// 全部是派生量（All = 所有行），未读 / 星标各是一次 COUNT。
//
// PurgeRead 是「清理已读」会删掉的行数（已读且未加星标）。它不进左栏，
// 只用于设置页二次确认里的「将删除 N 篇」——那个数字必须与 PurgeEntries(PurgeRead)
// 的实际删除口径完全一致（星标豁免），否则确认框承诺的数量和真删的对不上。
//
// **每次实时查库，不许在内存里缓存**：裁旧是物理删除（PLAN §5.6），
// 缓存一个数就会在删行之后长期偏高，用户看到的是「已删除的文章还在计数里」。
type EntryCounts struct {
	All       int
	Unread    int
	Starred   int
	PurgeRead int
}

// EntryCounts 一次取齐四个数，避免多次往返。
func (s *Store) EntryCounts(ctx context.Context) (EntryCounts, error) {
	var c EntryCounts
	err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM entries),
			(SELECT COUNT(*) FROM entries WHERE is_read = 0),
			(SELECT COUNT(*) FROM entries WHERE is_starred = 1),
			(SELECT COUNT(*) FROM entries WHERE is_read = 1 AND is_starred = 0)
	`).Scan(&c.All, &c.Unread, &c.Starred, &c.PurgeRead)
	if err != nil {
		return EntryCounts{}, fmt.Errorf("统计文章计数: %w", err)
	}
	return c, nil
}

// SetFeedIcon 记录该源 favicon 的同源访问路径（空串表示没有可用图标）。
func (s *Store) SetFeedIcon(ctx context.Context, id int64, iconURL string) error {
	if id <= 0 {
		return ErrFeedNotFound
	}
	res, err := s.db.ExecContext(ctx, `UPDATE feeds SET icon_url = ? WHERE id = ?`, iconURL, id)
	if err != nil {
		return fmt.Errorf("写入订阅源 %d 的图标: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取图标写入结果: %w", err)
	}
	if affected == 0 {
		return ErrFeedNotFound
	}
	return nil
}
