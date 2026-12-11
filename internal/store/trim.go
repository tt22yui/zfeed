package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// 调度与裁旧的边界值（PLAN §5、§5.6）。
const (
	// DefaultDueLimit 是单轮调度扫描的默认上限。
	//
	// 单人自用场景下源的数量通常是几十到几百，一次扫完最省事；
	// 设上限只是为了防御「脚本灌进来几千个源」这种极端情况，
	// 避免一轮 tick 里把整个 feeds 表读进内存。
	DefaultDueLimit = 200

	// MaxDueLimit 是调用方能拿到的上限，再大就截断。
	MaxDueLimit = 1000

	// trimBatchSize 是裁旧每批删除的行数（PLAN §5.6「分批删」）。
	//
	// SQLite 的 `DELETE ... LIMIT` 需要 SQLITE_ENABLE_UPDATE_DELETE_LIMIT
	// 编译开关，modernc.org/sqlite 默认不开，所以这里用
	// `DELETE ... WHERE id IN (子查询 LIMIT n)` 实现同样的分批效果。
	trimBatchSize = 500

	// trimMaxBatches 是保险丝：50 批 × 500 行 = 25000 行。
	//
	// 正常情况下一轮抓取最多带来几十条新文章，需要裁掉的也是几十条，
	// 一两批就结束。真的撞到 25000 行说明 max_entries 被调小了很多，
	// 剩下的交给下一轮抓取继续裁——宁可分批慢慢删，也不要在这里长时间占锁。
	trimMaxBatches = 50
)

// trimBatchSQL 分批删除「排序位置超出 max_entries 的非星标文章」。
//
// 三点必须注意（PLAN §5.6）：
//  1. 外层 `is_starred = 0` 是硬要求，没有它用户的收藏会被删掉；
//  2. **子查询里不排除星标**：星标文章仍然占用保留窗口的位置，
//     所以它会把窗口外的普通文章挤出去。这是原设计的取舍——
//     星标永久保留，但会推高实际保留的条数（结果就是该源总行数可能
//     大于 max_entries）；
//  3. 排序键 `published_at DESC, id DESC` 必须与 ListEntries 完全一致，
//     否则「保留最近 N 条」和用户在列表里看到的前 N 条不是同一批。
//
// OFFSET 用 ?2 绑定：max_entries 变化时不用重建语句。
var trimBatchSQL = fmt.Sprintf(`
	DELETE FROM entries WHERE id IN (
		SELECT e.id FROM entries e
		WHERE e.feed_id = ?1 AND e.is_starred = 0
		  AND e.id IN (
			SELECT id FROM entries
			WHERE feed_id = ?1
			ORDER BY published_at DESC, id DESC
			LIMIT -1 OFFSET ?2
		  )
		LIMIT %d
	)`, trimBatchSize)

// DueFeeds 返回到期待抓取的源，按 next_fetch_at 升序（最早的先抓）。
//
// next_fetch_at 为空串表示「从未抓过」，这类源必须排在前面：空串在字符串
// 比较里小于任何 RFC3339 时间，所以 `<= now` 本身就能覆盖它，但这里仍然
// 把空串条件显式写出来，避免以后有人把 next_fetch_at 换成非时间格式时漏掉。
//
// limit 做防御：<=0 用默认 200，>1000 截到 1000。
func (s *Store) DueFeeds(ctx context.Context, now string, limit int) ([]Feed, error) {
	if limit <= 0 {
		limit = DefaultDueLimit
	}
	if limit > MaxDueLimit {
		limit = MaxDueLimit
	}

	// 未读数在这里没有意义（调度不看未读），但 scanFeed 需要一个 15 列的行，
	// 所以补一个常量 0 占位，复用同一个扫描函数，避免出现第二份列顺序。
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+feedColumns+`, 0
		FROM feeds f
		WHERE f.next_fetch_at = '' OR f.next_fetch_at <= ?
		ORDER BY f.next_fetch_at ASC, f.id ASC
		LIMIT ?`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("查询待抓取源: %w", err)
	}
	defer func() { _ = rows.Close() }()

	feeds := make([]Feed, 0, limit)
	for rows.Next() {
		f, err := scanFeed(rows)
		if err != nil {
			return nil, fmt.Errorf("扫描待抓取源: %w", err)
		}
		feeds = append(feeds, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历待抓取源: %w", err)
	}
	return feeds, nil
}

// RetentionBoundary 返回该源保留窗口里最旧一条的 published_at。
//
// 「保留窗口」就是 TrimEntries 会保留的那批行：按 published_at DESC, id DESC
// 排序后的前 maxEntries 条。抓取时用它当入库前的门槛——严格早于边界的文章
// 插进来也会被紧跟着的裁旧删掉，用户永远看不到，但会造成「插了又删」的写放大，
// 并且让 inserted 计数虚高到用户面前（前端拿它弹「新增 N 篇」）。
//
// ok=false 表示窗口没满（行数不足 maxEntries），此时调用方必须不过滤：
// 源的历史回填（一次性补几百篇旧文）依赖这一点，否则正常站点会被误杀。
//
// 不需要单独 COUNT：OFFSET 越界时 SQLite 返回 0 行，正好就是「窗口没满」的语义。
func (s *Store) RetentionBoundary(ctx context.Context, feedID int64, maxEntries int) (string, bool, error) {
	if feedID <= 0 {
		return "", false, nil
	}
	// ClampMaxEntries 保证 >= MinMaxEntries(20)，减 1 后不会为负；
	// 即便真算出 0 也是合法的 OFFSET。
	offset := ClampMaxEntries(maxEntries) - 1

	var boundary string
	err := s.db.QueryRowContext(ctx, `
		SELECT published_at FROM entries
		WHERE feed_id = ?1
		ORDER BY published_at DESC, id DESC
		LIMIT 1 OFFSET ?2`, feedID, offset).Scan(&boundary)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("读取源 %d 的保留窗口边界: %w", feedID, err)
	}
	return boundary, true, nil
}

// TrimEntries 按 maxEntries 裁掉该源最旧的文章，返回实际删除的行数。
//
// 规则见 PLAN §5.6：星标豁免、未读不豁免、排序键与列表页一致、每批 500 行。
// 分批执行且**不包在一个大事务里**——分批的目的就是尽快释放写锁，
// 放进单事务反而把锁占得更久。
func (s *Store) TrimEntries(ctx context.Context, feedID int64, maxEntries int) (int64, error) {
	if feedID <= 0 {
		return 0, nil
	}
	limit := ClampMaxEntries(maxEntries)

	// 先 COUNT 提前返回。这个查询走 idx_entries_feed_published 的覆盖索引，
	// 比后面那串带排序和 OFFSET 的删除语句便宜得多；绝大多数抓取（源没到达
	// 上限）都会在这里就结束。
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM entries WHERE feed_id = ?`, feedID).Scan(&total); err != nil {
		return 0, fmt.Errorf("统计源 %d 的文章数: %w", feedID, err)
	}
	if total <= limit {
		return 0, nil
	}

	var removed int64
	for batch := 0; batch < trimMaxBatches; batch++ {
		res, err := s.db.ExecContext(ctx, trimBatchSQL, feedID, limit)
		if err != nil {
			return removed, fmt.Errorf("裁剪源 %d 的旧文章: %w", feedID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return removed, fmt.Errorf("读取裁剪结果: %w", err)
		}
		removed += n
		// 删不满一批说明已经删干净了，省掉最后那次空跑。
		if n < trimBatchSize {
			break
		}
	}
	return removed, nil
}
