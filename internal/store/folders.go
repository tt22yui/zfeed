package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxFolderNameLen 是分组名的长度上限，按 rune 计而不是按 byte。
//
// 64 个汉字在 UTF-8 里是 192 字节，用 len() 判断会把「科技新闻」这种正常
// 长度的中文名直接拒掉；前端 maxlength 也是按字符算的，两边必须一致。
const MaxFolderNameLen = 64

var (
	// ErrFolderNameEmpty 表示分组名去掉首尾空白后为空。
	ErrFolderNameEmpty = errors.New("分组名不能为空")
	// ErrFolderNameTooLong 表示分组名超过 MaxFolderNameLen 个字符。
	ErrFolderNameTooLong = fmt.Errorf("分组名最长 %d 个字符", MaxFolderNameLen)
	// ErrInvalidDirection 表示移动方向不是 -1（上移）或 +1（下移）。
	//
	// 放在 store 层而不是让接口层自己比字符串，是为了让「方向」这个语义
	// 只有一处定义：接口层负责把 up/down 翻成 -1/+1，翻错的值在这里被挡回来。
	ErrInvalidDirection = errors.New("移动方向只能是上移或下移")
)

// Folder 是 folders 表的一行，外加列表页要用的两个聚合计数。
//
// 带 json tag 的原因与 Feed 相同：接口直接把它塞进响应，没有 tag 时
// encoding/json 会吐出 Go 字段名（FeedCount/UnreadCount），前端读
// data.feedCount 永远拿不到值。
type Folder struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Position int    `json:"position"`
	// FeedCount 是组内订阅源个数，UnreadCount 是这些源里未读文章的总数。
	// 两者都只由 ListFolders 聚合填充，CreateFolder 之类单行操作里是 0。
	FeedCount   int `json:"feedCount"`
	UnreadCount int `json:"unreadCount"`
}

// ListFolders 列出全部分组，带源数与未读数。
//
// 两个聚合派生自同一条两跳 LEFT JOIN，各有各的坑：
//   - COUNT(DISTINCT fe.id) 数的是源，不是文章。少了 DISTINCT 会把
//     「一个源有 5 篇文章」算成 5 个源 —— 本文件最容易犯的错，有测试盯着。
//   - SUM(CASE WHEN e.is_read = 0 …) 数未读；没有文章时 e.* 全是 NULL，
//     CASE 落到 ELSE 0，最外层 COALESCE 再兜住「整组没有任何行」的 NULL。
//
// 排序必须是确定性的：position, name, id 三级递进。老库里 position 全是
// 默认值 0（建表时没有写 position 的地方），只按 position 排的话顺序由
// SQLite 的返回顺序决定，侧栏每次刷新都可能换位置。
func (s *Store) ListFolders(ctx context.Context) ([]Folder, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT f.id, f.name, f.position,
			COUNT(DISTINCT fe.id),
			COALESCE(SUM(CASE WHEN e.is_read = 0 THEN 1 ELSE 0 END), 0)
		FROM folders f
		LEFT JOIN feeds fe ON fe.folder_id = f.id
		LEFT JOIN entries e ON e.feed_id = fe.id
		GROUP BY f.id
		ORDER BY f.position, f.name COLLATE NOCASE, f.id`)
	if err != nil {
		return nil, fmt.Errorf("列出分组: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// 初始化成空切片而不是 nil：没有分组时 JSON 会输出 []，
	// 前端直接 .forEach 不会因为拿到 null 而抛错。
	folders := make([]Folder, 0, 8)
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.Name, &f.Position, &f.FeedCount, &f.UnreadCount); err != nil {
			return nil, fmt.Errorf("扫描分组: %w", err)
		}
		folders = append(folders, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历分组: %w", err)
	}
	return folders, nil
}

// CreateFolder 新建分组，position 排在最后，返回带 id 的行。
func (s *Store) CreateFolder(ctx context.Context, name string) (Folder, error) {
	clean, err := normalizeFolderName(name)
	if err != nil {
		return Folder{}, err
	}

	// position 用「当前最大值 + 1」。写成 INSERT … SELECT 而不是先读 MAX
	// 再 INSERT：单连接下虽然不会真的并发，但一条语句能少一次往返，
	// 也不会出现「读到 3、写进去时已经是 4」这种将来换连接池才会暴露的坑。
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO folders (name, position)
		SELECT ?, COALESCE(MAX(position), 0) + 1 FROM folders`, clean)
	if err != nil {
		return Folder{}, fmt.Errorf("插入分组: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Folder{}, fmt.Errorf("读取分组 id: %w", err)
	}

	// 回读 position：值是 SQL 算出来的，猜不出来。新组没有源也没有文章，
	// 两个计数必然是 0，不必再跑一次聚合查询。
	var position int
	if err := s.db.QueryRowContext(ctx, `SELECT position FROM folders WHERE id = ?`, id).Scan(&position); err != nil {
		return Folder{}, fmt.Errorf("读取新分组 %d 的 position: %w", id, err)
	}
	return Folder{ID: id, Name: clean, Position: position}, nil
}

// RenameFolder 改分组名。分组不存在时返回 ErrFolderNotFound。
func (s *Store) RenameFolder(ctx context.Context, id int64, name string) error {
	clean, err := normalizeFolderName(name)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, `UPDATE folders SET name = ? WHERE id = ?`, clean, id)
	if err != nil {
		return fmt.Errorf("重命名分组 %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取重命名结果: %w", err)
	}
	if affected == 0 {
		return ErrFolderNotFound
	}
	return nil
}

// DeleteFolder 删除分组。组内的源不会被删掉，只会解绑成未分组。
//
// 这里**故意不写** UPDATE feeds SET folder_id = NULL：schema 上是
// ON DELETE SET NULL，而连接一直带着 _pragma=foreign_keys(1)（见 Open），
// 删组时 SQLite 会自己解绑。多写一条语句反而会掩盖「外键其实没开」
// 这种配置退步 —— 解绑这件事由测试直接查 feeds 表来保证。
func (s *Store) DeleteFolder(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM folders WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除分组 %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取删除结果: %w", err)
	}
	if affected == 0 {
		return ErrFolderNotFound
	}
	return nil
}

// MoveFolder 把分组上移（dir=-1）或下移（dir=+1）一位。
//
// 实现方式是「读出当前完整顺序 → 交换相邻两项 → 按下标整体重写 position」，
// 而不是只交换两条记录的 position 值。原因：老数据里 position 全是默认值 0
// （建表时没有写 position 的地方），两个并列的 0 互换之后还是 0，界面看起来
// 完全没动。整体重写一次顺手把这些历史数据修成 0,1,2…，既修好老库又让
// 顺序确定。分组数量是「一个人手建几个」的量级，全量重写没有性能问题。
//
// 已经在最前（上移）或最后（下移）时不报错也不写库：侧栏按钮会被连点，
// 到头之后报错只会让人以为操作失败了。
func (s *Store) MoveFolder(ctx context.Context, id int64, dir int) error {
	if dir != -1 && dir != 1 {
		return ErrInvalidDirection
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启移动分组事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM folders
		ORDER BY position, name COLLATE NOCASE, id`)
	if err != nil {
		return fmt.Errorf("读取分组顺序: %w", err)
	}
	ids := make([]int64, 0, 16)
	for rows.Next() {
		var fid int64
		if err := rows.Scan(&fid); err != nil {
			_ = rows.Close()
			return fmt.Errorf("扫描分组 id: %w", err)
		}
		ids = append(ids, fid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("遍历分组 id: %w", err)
	}
	// 必须在写库之前显式关闭游标：整库只有一条连接（MaxOpenConns(1)），
	// 游标不释放时后面的 UPDATE 会一直排队等连接，表现为整个请求挂死。
	if err := rows.Close(); err != nil {
		return fmt.Errorf("关闭分组游标: %w", err)
	}

	index := -1
	for i, fid := range ids {
		if fid == id {
			index = i
			break
		}
	}
	if index < 0 {
		return ErrFolderNotFound
	}

	target := index + dir
	if target < 0 || target >= len(ids) {
		return nil
	}
	ids[index], ids[target] = ids[target], ids[index]

	// 按下标重写：position = 0,1,2…，与 ORDER BY 里的排序键完全对齐。
	for pos, fid := range ids {
		if _, err := tx.ExecContext(ctx,
			`UPDATE folders SET position = ? WHERE id = ?`, pos, fid); err != nil {
			return fmt.Errorf("重写分组 %d 的 position: %w", fid, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交移动分组 %d: %w", id, err)
	}
	return nil
}

// normalizeFolderName 去掉首尾空白并校验长度，返回可入库的名字。
//
// 首尾空白必须去掉：分组名会直接进侧栏，名称里带着空格会让
// 「重命名成同名」这种操作看起来没生效（前后名字肉眼一致但库里不同）。
func normalizeFolderName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", ErrFolderNameEmpty
	}
	if utf8.RuneCountInString(name) > MaxFolderNameLen {
		return "", ErrFolderNameTooLong
	}
	return name, nil
}
