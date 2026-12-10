package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// 抓取参数的默认值与合法区间（PLAN §2 #4、#11）。
const (
	DefaultIntervalMin = 30
	MinIntervalMin     = 5
	MaxIntervalMin     = 24 * 60

	DefaultMaxEntries = 500
	MinMaxEntries     = 50
	MaxMaxEntries     = 5000
)

var (
	// ErrDuplicateFeed 表示同一个 feed 地址已经订阅过（url 唯一约束）。
	ErrDuplicateFeed = errors.New("订阅源已存在")
	// ErrFeedNotFound 表示按 id 找不到订阅源。
	ErrFeedNotFound = errors.New("订阅源不存在")
	// ErrFolderNotFound 表示要挂载的分组不存在（feeds.folder_id 外键不满足）。
	//
	// 单独给一个哨兵错误，是为了让上层能返回 400 folder_not_found，
	// 而不是把驱动的约束错误原样透出去变成 500。
	ErrFolderNotFound = errors.New("分组不存在")
)

// Feed 是 feeds 表的一行。FolderID 为空表示未分组。
//
// 带 json tag 是因为 API 直接把它塞进响应（{feed: ...}）：没有 tag 时
// encoding/json 会吐出 Go 字段名（Title/IntervalMin/…），与请求体的
// camelCase（folderId/intervalMin/maxEntries）和 {code, message} 的风格都不一致，
// 前端读 data.feed.title 永远拿不到值。
type Feed struct {
	ID           int64  `json:"id"`
	URL          string `json:"url"`
	SiteURL      string `json:"siteUrl"`
	Title        string `json:"title"`
	FolderID     *int64 `json:"folderId"`
	IntervalMin  int    `json:"intervalMin"`
	MaxEntries   int    `json:"maxEntries"`
	ETag         string `json:"-"` // 条件请求的校验指纹，前端一个都不该看见
	LastModified string `json:"-"` // 同上
	LastFetchAt  string `json:"lastFetchAt"`
	NextFetchAt  string `json:"nextFetchAt"`
	ErrorCount   int    `json:"errorCount"`
	LastError    string `json:"lastError"`
	IconURL      string `json:"iconUrl"`
	// UnreadCount 由 ListFeeds / GetFeed 聚合，其他路径查询时保持 0。
	UnreadCount int `json:"unreadCount"`
	// EntryCount 是该源当前库里的文章总数（含已读），同上只由聚合查询填充。
	// 删除确认要报准确数量，不能靠前端数列表行数——列表是分页的。
	EntryCount int `json:"entryCount"`
}

// FeedUpdate 是 PATCH 的可选字段集合：nil 表示不改。
type FeedUpdate struct {
	Title       *string
	FolderID    *int64
	IntervalMin *int
	MaxEntries  *int
}

const feedColumns = `f.id, f.url, f.site_url, f.title, f.folder_id, f.interval_min,
	f.max_entries, f.etag, f.last_modified, f.last_fetch_at, f.next_fetch_at,
	f.error_count, f.last_error, f.icon_url`

// CreateFeed 插入一个订阅源，url 冲突时返回 ErrDuplicateFeed。
//
// 用 ON CONFLICT DO NOTHING + RowsAffected 判断冲突，比解析驱动的错误码更稳。
func (s *Store) CreateFeed(ctx context.Context, f Feed) (Feed, error) {
	f.IntervalMin = ClampInterval(f.IntervalMin)
	f.MaxEntries = ClampMaxEntries(f.MaxEntries)

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO feeds (url, site_url, title, folder_id, interval_min, max_entries)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(url) DO NOTHING`,
		f.URL, f.SiteURL, f.Title, nullableInt64(f.FolderID), f.IntervalMin, f.MaxEntries)
	if err != nil {
		return Feed{}, fmt.Errorf("插入订阅源: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Feed{}, fmt.Errorf("读取插入结果: %w", err)
	}
	if affected == 0 {
		return Feed{}, ErrDuplicateFeed
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Feed{}, fmt.Errorf("读取订阅源 id: %w", err)
	}

	created, err := s.GetFeed(ctx, id)
	if err != nil {
		return Feed{}, err
	}
	return created, nil
}

// GetFeed 按 id 读取订阅源（含未读与文章总数）。
func (s *Store) GetFeed(ctx context.Context, id int64) (Feed, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+feedColumns+`,
			COALESCE(SUM(CASE WHEN e.id IS NOT NULL AND e.is_read = 0 THEN 1 ELSE 0 END), 0),
			COUNT(e.id)
		FROM feeds f
		LEFT JOIN entries e ON e.feed_id = f.id
		WHERE f.id = ?
		GROUP BY f.id`, id)

	f, err := scanFeedWithCounts(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Feed{}, ErrFeedNotFound
	}
	if err != nil {
		return Feed{}, fmt.Errorf("读取订阅源 %d: %w", id, err)
	}
	return f, nil
}

// ListFeeds 列出全部订阅源，带未读计数与文章总数，按标题排序便于左栏查找。
func (s *Store) ListFeeds(ctx context.Context) ([]Feed, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+feedColumns+`,
			COALESCE(SUM(CASE WHEN e.id IS NOT NULL AND e.is_read = 0 THEN 1 ELSE 0 END), 0),
			COUNT(e.id)
		FROM feeds f
		LEFT JOIN entries e ON e.feed_id = f.id
		GROUP BY f.id
		ORDER BY f.title COLLATE NOCASE, f.id`)
	if err != nil {
		return nil, fmt.Errorf("列出订阅源: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var feeds []Feed
	for rows.Next() {
		f, err := scanFeedWithCounts(rows)
		if err != nil {
			return nil, fmt.Errorf("扫描订阅源: %w", err)
		}
		feeds = append(feeds, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历订阅源: %w", err)
	}
	return feeds, nil
}

// UpdateFeed 只更新显式给出的字段。返回更新后的行。
func (s *Store) UpdateFeed(ctx context.Context, id int64, upd FeedUpdate) (Feed, error) {
	sets := make([]string, 0, 4)
	args := make([]any, 0, 5)

	if upd.Title != nil {
		sets = append(sets, "title = ?")
		args = append(args, *upd.Title)
	}
	if upd.FolderID != nil {
		if *upd.FolderID == 0 {
			// 0 表示「移出分组」，落库要写 NULL：folder_id 是外键，
			// 写 0 会被约束打回来（也不存在 id=0 的分组）。
			// 这一支刻意不占 args —— 占位符按 sets 的顺序排，多塞一个参数
			// 会让后面的 interval_min / max_entries 整体错位。
			sets = append(sets, "folder_id = NULL")
		} else {
			sets = append(sets, "folder_id = ?")
			args = append(args, *upd.FolderID)
		}
	}
	if upd.IntervalMin != nil {
		sets = append(sets, "interval_min = ?")
		args = append(args, ClampInterval(*upd.IntervalMin))
	}
	if upd.MaxEntries != nil {
		sets = append(sets, "max_entries = ?")
		args = append(args, ClampMaxEntries(*upd.MaxEntries))
	}
	if len(sets) == 0 {
		return s.GetFeed(ctx, id)
	}

	// 先确认目标分组存在，而不是等外键约束把 UPDATE 打回来。
	//
	// 依赖驱动返回的 FK 错误有两个问题：不同驱动/SQLite 版本给出的错误码
	// 与文案不统一，而且外键检查能被 PRAGMA foreign_keys 关掉——关掉之后
	// 这里就会悄悄写进一个悬空的 folder_id。显式查一次最稳。
	//
	// 只在 folderID > 0 时校验：0 是「移出分组」的合法指令（见上面写 NULL
	// 那一支），负数由接口层挡掉（数据库里没有负 id 的分组）。
	if upd.FolderID != nil && *upd.FolderID > 0 {
		// 先确认订阅源本身存在，否则「源不存在」会被误报成「分组不存在」。
		if _, err := s.GetFeed(ctx, id); err != nil {
			return Feed{}, err
		}
		exists, err := s.folderExists(ctx, *upd.FolderID)
		if err != nil {
			return Feed{}, err
		}
		if !exists {
			return Feed{}, ErrFolderNotFound
		}
	}

	args = append(args, id)
	query := "UPDATE feeds SET " + strings.Join(sets, ", ") + " WHERE id = ?"
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		// 兜底：极端情况下（并发删分组）仍可能撞上外键，映射成同一个哨兵错误。
		if isForeignKeyViolation(err) {
			return Feed{}, ErrFolderNotFound
		}
		return Feed{}, fmt.Errorf("更新订阅源 %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Feed{}, fmt.Errorf("读取更新结果: %w", err)
	}
	if affected == 0 {
		return Feed{}, ErrFeedNotFound
	}
	return s.GetFeed(ctx, id)
}

// folderExists 判断分组是否存在，供写 feeds.folder_id 之前校验。
func (s *Store) folderExists(ctx context.Context, id int64) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM folders WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取分组 %d: %w", id, err)
	}
	return true, nil
}

// DeleteFeed 删除订阅源，连带删掉它的文章。
//
// 建表时有 ON DELETE CASCADE，但 PRAGMA foreign_keys 是连接级开关，
// 这里显式删一次，避免将来连接被重建后留下孤儿文章。
func (s *Store) DeleteFeed(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启删除事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE feed_id = ?`, id); err != nil {
		return fmt.Errorf("删除订阅源 %d 的文章: %w", id, err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM feeds WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除订阅源 %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取删除结果: %w", err)
	}
	if affected == 0 {
		return ErrFeedNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交删除订阅源 %d: %w", id, err)
	}
	return nil
}

// SaveFetchState 记录一次抓取的结果，成功与失败共用。
//
// 成功：errCount=0、lastErr=""、etag/lastModified 更新为本次响应值。
// 失败：保留旧的 etag/lastModified，errCount 递增，lastErr 供 UI 展示。
func (s *Store) SaveFetchState(ctx context.Context, id int64, etag, lastModified, lastFetchAt, nextFetchAt string, errCount int, lastErr string) error {
	if errCount < 0 {
		errCount = 0
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE feeds
		SET etag = ?, last_modified = ?, last_fetch_at = ?, next_fetch_at = ?,
		    error_count = ?, last_error = ?
		WHERE id = ?`,
		etag, lastModified, lastFetchAt, nextFetchAt, errCount, lastErr, id)
	if err != nil {
		return fmt.Errorf("保存抓取状态 %d: %w", id, err)
	}
	return nil
}

// ClampInterval 把刷新间隔夹到 [5, 1440] 分钟。
func ClampInterval(v int) int {
	if v <= 0 {
		return DefaultIntervalMin
	}
	if v < MinIntervalMin {
		return MinIntervalMin
	}
	if v > MaxIntervalMin {
		return MaxIntervalMin
	}
	return v
}

// ClampMaxEntries 把缓存上限夹到 [50, 5000]。
func ClampMaxEntries(v int) int {
	if v <= 0 {
		return DefaultMaxEntries
	}
	if v < MinMaxEntries {
		return MinMaxEntries
	}
	if v > MaxMaxEntries {
		return MaxMaxEntries
	}
	return v
}

// scanner 是 *sql.Row 与 *sql.Rows 的公共读接口。
type scanner interface {
	Scan(dest ...any) error
}

// scanFeed 按 feedColumns 的顺序扫描一行（14 列 + 未读数）。
//
// DueFeeds（调度路径）复用这个函数，它的查询靠一个常量 0 占位凑够 15 列，
// 所以这里**不要**再加列：文章总数走下面的 scanFeedWithCounts。
func scanFeed(row scanner) (Feed, error) {
	var f Feed
	err := row.Scan(&f.ID, &f.URL, &f.SiteURL, &f.Title, &f.FolderID, &f.IntervalMin,
		&f.MaxEntries, &f.ETag, &f.LastModified, &f.LastFetchAt, &f.NextFetchAt,
		&f.ErrorCount, &f.LastError, &f.IconURL, &f.UnreadCount)
	return f, err
}

// scanFeedWithCounts 与 scanFeed 同序，末尾多读一列文章总数。
//
// 两个聚合都派生自同一个 LEFT JOIN，不存在两个 join 互相放大的问题：
// COUNT(e.id) 跳过 NULL（无文章时是 0），SUM(CASE …) 无文章时也是 0。
//
// 没有把它并进 scanFeed 是刻意的：DueFeeds 的查询只有 15 列，
// 那边（trim.go）不该为了这一列跟着改，多一份 5 行的字段列表比
// 让调度路径跟着动更划算。
func scanFeedWithCounts(row scanner) (Feed, error) {
	var f Feed
	err := row.Scan(&f.ID, &f.URL, &f.SiteURL, &f.Title, &f.FolderID, &f.IntervalMin,
		&f.MaxEntries, &f.ETag, &f.LastModified, &f.LastFetchAt, &f.NextFetchAt,
		&f.ErrorCount, &f.LastError, &f.IconURL, &f.UnreadCount, &f.EntryCount)
	return f, err
}

// nullableInt64 把 *int64 变成 sql 能识别的 NULL。
func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}
