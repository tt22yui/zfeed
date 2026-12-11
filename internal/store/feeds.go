package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// 抓取参数的默认值与合法区间（PLAN §2 #4、#11）。
//
// Min/MaxIntervalMin 只是给调用方与文档看的边界，区间内的取值仍受档位约束：
// 真正的合法值只有 intervalSteps 里那三档，任何写入都会过 NormalizeInterval。
const (
	DefaultIntervalMin = 30
	MinIntervalMin     = 10
	MaxIntervalMin     = 60

	// 缓存上限只开放四档（见 maxEntrySteps），默认取中间档。
	//
	// 为什么不做成「50–5000 随便填」：一个人自用的阅读器里，一个自由数字输入框
	// 只会让人反复试「填多少合适」。四档按钮把这个决定变成一次点击。
	DefaultMaxEntries = 50
	MinMaxEntries     = 20
	MaxMaxEntries     = 200
)

// intervalSteps 是抓取间隔的全部合法取值，从小到大。
//
// 与 maxEntrySteps 是同一套思路：抓取间隔也只剩三档（10 / 30 / 60 分钟）。
// 原来的 5–1440 自由输入，对一个人自用的阅读器来说既没有真实需求，也让人
// 反复试「填多少合适」；三档把决定变成一次点击，同时让「太频繁抓别人的站」
// 这种默认值不好看的选项根本不存在。
//
// 顺序有意义：NormalizeInterval 按相邻两档的中位线做吸附，
// 改顺序会让吸附结果整体错位。
var intervalSteps = []int{10, 30, 60}

// maxEntrySteps 是缓存上限的全部合法取值，从小到大。
//
// 顺序有意义：NormalizeMaxEntries 按相邻两档的中位线做吸附，
// 改顺序会让吸附结果整体错位。
var maxEntrySteps = []int{20, 50, 100, 200}

var (
	// ErrDuplicateFeed 表示同一个 feed 地址已经订阅过（url 唯一约束）。
	ErrDuplicateFeed = errors.New("订阅源已存在")
	// ErrFeedNotFound 表示按 id 找不到订阅源。
	ErrFeedNotFound = errors.New("订阅源不存在")
)

// Feed 是 feeds 表的一行。
//
// 带 json tag 是因为 API 直接把它塞进响应（{feed: ...}）：没有 tag 时
// encoding/json 会吐出 Go 字段名（Title/IntervalMin/…），与请求体的
// camelCase（intervalMin/maxEntries）和 {code, message} 的风格都不一致，
// 前端读 data.feed.title 永远拿不到值。
type Feed struct {
	ID           int64  `json:"id"`
	URL          string `json:"url"`
	SiteURL      string `json:"siteUrl"`
	Title        string `json:"title"`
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
	IntervalMin *int
	MaxEntries  *int
}

const feedColumns = `f.id, f.url, f.site_url, f.title, f.interval_min,
	f.max_entries, f.etag, f.last_modified, f.last_fetch_at, f.next_fetch_at,
	f.error_count, f.last_error, f.icon_url`

// CreateFeed 插入一个订阅源，url 冲突时返回 ErrDuplicateFeed。
//
// 用 ON CONFLICT DO NOTHING + RowsAffected 判断冲突，比解析驱动的错误码更稳。
func (s *Store) CreateFeed(ctx context.Context, f Feed) (Feed, error) {
	f.IntervalMin = ClampInterval(f.IntervalMin)
	f.MaxEntries = ClampMaxEntries(f.MaxEntries)

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO feeds (url, site_url, title, interval_min, max_entries)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(url) DO NOTHING`,
		f.URL, f.SiteURL, f.Title, f.IntervalMin, f.MaxEntries)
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
	sets := make([]string, 0, 3)
	args := make([]any, 0, 4)

	if upd.Title != nil {
		sets = append(sets, "title = ?")
		args = append(args, *upd.Title)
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

	args = append(args, id)
	query := "UPDATE feeds SET " + strings.Join(sets, ", ") + " WHERE id = ?"
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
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

// NormalizeInterval 把任意整数吸附到最近的合法档位（10 / 30 / 60 分钟）。
//
// 吸附规则与 NormalizeMaxEntries 逐字同构：相邻两档的分界取
// `低档 + 差值/2` 向下取整，即 <=20→10、<=45→30、其余→60。
// 这与迁移 v3 里那条 CASE 表达式逐字一致 —— 老库升级时吸附一次、之后用户
// 每次保存再吸附一次，两边算法不同就会让「迁移后的值」和「我刚点的档位」打架。
//
// 非正数（含未设置的零值）回落到默认档 30，而不是最小值 10：零值代表
// 「没填」，不是「想要最频繁」。默认 30 也正好是中间档，是「不打扰上游站点」
// 与「文章别太晚看到」之间的折中。
func NormalizeInterval(v int) int {
	if v <= 0 {
		return DefaultIntervalMin
	}
	for i := 0; i < len(intervalSteps)-1; i++ {
		if v <= intervalSteps[i]+(intervalSteps[i+1]-intervalSteps[i])/2 {
			return intervalSteps[i]
		}
	}
	return intervalSteps[len(intervalSteps)-1]
}

// ClampInterval 保留旧名字，委托给 NormalizeInterval。
//
// 间隔已经档位化（10 / 30 / 60），但 internal/server 与 store 内部的调用点
// 仍在用这个名字（建源、PATCH、同步调度算下次抓取时间）。改名只会制造一场
// 无声的遗漏；改名收益为零，所以只改语义、不改名字。
func ClampInterval(v int) int {
	return NormalizeInterval(v)
}

// NormalizeMaxEntries 把任意整数吸附到最近的合法档位（20 / 50 / 100 / 200）。
//
// 吸附规则是「阶梯中位线」而不是「距谁更近」：相邻两档的分界取
// `低档 + 差值/2` 向下取整，即 <=35→20、<=75→50、<=150→100、其余→200。
// 这与迁移 v2 里那条 CASE 表达式逐字一致 —— 老库升级时吸附一次、之后用户
// 每次保存再吸附一次，两边算法不同就会让「迁移后的值」和「我刚点的档位」打架。
//
// 非正数（含未设置的零值）回落到默认档，而不是给最小值 20：零值代表
// 「没填」，不是「想要最小」。
func NormalizeMaxEntries(v int) int {
	if v <= 0 {
		return DefaultMaxEntries
	}
	for i := 0; i < len(maxEntrySteps)-1; i++ {
		if v <= maxEntrySteps[i]+(maxEntrySteps[i+1]-maxEntrySteps[i])/2 {
			return maxEntrySteps[i]
		}
	}
	return maxEntrySteps[len(maxEntrySteps)-1]
}

// ClampMaxEntries 保留旧名字，委托给 NormalizeMaxEntries。
//
// 历史调用点（裁旧、保留窗口、PATCH、OPML 导入）很多，改名只会制造一场
// 无声的遗漏；改名收益为零，所以只改语义、不改名字。
func ClampMaxEntries(v int) int {
	return NormalizeMaxEntries(v)
}

// scanner 是 *sql.Row 与 *sql.Rows 的公共读接口。
type scanner interface {
	Scan(dest ...any) error
}

// scanFeed 按 feedColumns 的顺序扫描一行（13 列 + 未读数）。
//
// DueFeeds（调度路径）复用这个函数，它的查询靠一个常量 0 占位凑够 14 列，
// 所以这里**不要**再加列：文章总数走下面的 scanFeedWithCounts。
func scanFeed(row scanner) (Feed, error) {
	var f Feed
	err := row.Scan(&f.ID, &f.URL, &f.SiteURL, &f.Title, &f.IntervalMin,
		&f.MaxEntries, &f.ETag, &f.LastModified, &f.LastFetchAt, &f.NextFetchAt,
		&f.ErrorCount, &f.LastError, &f.IconURL, &f.UnreadCount)
	return f, err
}

// scanFeedWithCounts 与 scanFeed 同序，末尾多读一列文章总数。
//
// 两个聚合都派生自同一个 LEFT JOIN，不存在两个 join 互相放大的问题：
// COUNT(e.id) 跳过 NULL（无文章时是 0），SUM(CASE …) 无文章时也是 0。
//
// 没有把它并进 scanFeed 是刻意的：DueFeeds 的查询只有 14 列，
// 那边（trim.go）不该为了这一列跟着改，多一份 5 行的字段列表比
// 让调度路径跟着动更划算。
func scanFeedWithCounts(row scanner) (Feed, error) {
	var f Feed
	err := row.Scan(&f.ID, &f.URL, &f.SiteURL, &f.Title, &f.IntervalMin,
		&f.MaxEntries, &f.ETag, &f.LastModified, &f.LastFetchAt, &f.NextFetchAt,
		&f.ErrorCount, &f.LastError, &f.IconURL, &f.UnreadCount, &f.EntryCount)
	return f, err
}
