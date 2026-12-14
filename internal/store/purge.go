package store

import (
	"context"
	"fmt"
)

// PurgeScope 是「手动清理文章」的作用范围。
//
// 用具名常量而不是裸字符串/布尔：这个接口删的是用户数据、且不可撤销，
// 调用方拿错一个参数就会清空全部。类型化之后，拼错的常量在编译期就过不去。
//
// 现在只有一种范围（除星标外的全部文章）。原来还有「清理已读」与「清空全部」
// 两个 scope，2026-12-14 起设置页把两颗按钮合并成一颗「清空」，两个旧 scope
// 随之删掉：留着生产代码里用不到的常量，只会让「点错了会怎样」多出一条
// 永远走不到的分支要理解。
type PurgeScope int

const (
	// PurgeUnstarred 删除除星标外的全部文章（已读与未读都删）。
	//
	// 星标豁免与裁旧同一条产品原则（PLAN §5.6）：收藏是用户唯一的显式表态，
	// 不该被任何「批量清」的动作误删。
	PurgeUnstarred PurgeScope = iota
)

// purgeBatchSize 是手动清理每批删除的行数。
//
// 比裁旧的 500 大一档：手动清理是用户主动发起、一次性动作，等待感比「锁占用」
// 更值得优化；5000 行一批在单连接（MaxOpenConns=1）下仍是毫秒级事务，
// 不会把一次写入卡住太久。看不到「每批」是因为分层删的全程都在同一个请求里。
const purgeBatchSize = 5000

// purgeBatchSQL 按范围生成一批删除语句。
//
// 与裁旧一致：SQLite 的 `DELETE ... LIMIT` 需要 SQLITE_ENABLE_UPDATE_DELETE_LIMIT
// 编译开关（modernc.org/sqlite 默认不开），所以用 `DELETE ... WHERE id IN (子查询 LIMIT n)`。
//
// 为什么不用单条 `DELETE FROM entries WHERE ...` 删到底：一次删几十万行会长时间
// 占住那唯一一条写连接，抓取 worker 的入库事务只能排队等，表现是「点了清理，
// 刷新停摆十几秒」。分批 + 每批尽快提交才是可控的。
//
// 保留成 map（虽然现在只有一个 key）：查询前那次 `ok` 判断是唯一的运行时护栏，
// 挡住「把别的整数强转成 PurgeScope」这种情况 —— 那种值会命中零值 0，
// 而 0 恰好就是合法范围，写成 if/else 就再也拦不住了。
var purgeBatchSQL = map[PurgeScope]string{
	PurgeUnstarred: fmt.Sprintf(`
		DELETE FROM entries WHERE id IN (
			SELECT id FROM entries
			WHERE is_starred = 0
			LIMIT %d
		)`, purgeBatchSize),
}

// PurgeEntries 按范围物理删除文章，返回真实删除的行数。
//
// 只动 entries 一张表：订阅源一行不删（feeds 保持原样），这也是设置页文案
// 「订阅源不受影响」的实现依据。文章里的全文缓存在 entries.content 上，
// 跟着行一起删掉，不需要额外清理。
//
// 外层循环直到某一批删不满（说明已清空）才退出：返回的 deleted 是各批之和，
// 前端拿它弹「已清空 N 篇」，所以必须是真值，不能用「匹配行数」估。
func (s *Store) PurgeEntries(ctx context.Context, scope PurgeScope) (int64, error) {
	query, ok := purgeBatchSQL[scope]
	if !ok {
		return 0, fmt.Errorf("未知的清理范围: %d", int(scope))
	}

	var removed int64
	for {
		// 每批检查一次 ctx：用户关了页面 / 反代断了，不该继续删下去。
		if err := ctx.Err(); err != nil {
			return removed, fmt.Errorf("手动清理被中断: %w", err)
		}

		res, err := s.db.ExecContext(ctx, query)
		if err != nil {
			return removed, fmt.Errorf("清理文章: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return removed, fmt.Errorf("读取清理结果: %w", err)
		}
		removed += n

		// 删不满一批 = 该范围已经空了，省掉最后一次空跑。
		if n < purgeBatchSize {
			return removed, nil
		}
	}
}
