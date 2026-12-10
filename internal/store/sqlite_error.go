package store

import (
	"errors"

	"modernc.org/sqlite"
)

// sqliteConstraintForeignKey 是 SQLITE_CONSTRAINT_FOREIGNKEY 的扩展错误码。
//
// SQLite 把扩展错误码 = 主错误码 | (子错误码 << 8)，787 = 19 | (3 << 8)，
// 即 SQLITE_CONSTRAINT + FOREIGN KEY。这个值是 SQLite 的稳定 ABI 常量，
// 比匹配驱动的中文/英文错误文案可靠得多（文案会随版本变）。
const sqliteConstraintForeignKey = 787

// isForeignKeyViolation 判断错误链里是否有外键约束失败。
//
// 用 errors.As 而不是字符串匹配：UpdateFeed 会把驱动错误用 %w 包一层，
// 直接比对字符串容易在包了 fmt.Errorf 之后失效。
func isForeignKeyViolation(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	return sqliteErr.Code() == sqliteConstraintForeignKey
}
