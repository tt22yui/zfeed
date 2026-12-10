package store

import (
	"fmt"
	"time"
)

// TimeLayout 是全库唯一的时间格式：TEXT + RFC3339 秒级 UTC。
//
// 顺序错乱是 PLAN §9 点名的风险，所以格式化只允许走 FormatTime 一个出口。
const TimeLayout = time.RFC3339

// FormatTime 把时间规整成 `2026-12-09T02:00:00Z` 形式。
func FormatTime(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(TimeLayout)
}

// ParseTime 解析库里的时间字符串。空串与非 RFC3339 都返回零值时间与错误。
func ParseTime(s string) (time.Time, error) {
	t, err := time.Parse(TimeLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("解析时间 %q: %w", s, err)
	}
	return t.UTC(), nil
}
