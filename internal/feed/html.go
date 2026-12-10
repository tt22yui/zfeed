package feed

import "html"

// htmlUnescape 是 html.UnescapeString 的别名，集中放一处方便以后替换实现。
func htmlUnescape(s string) string {
	if s == "" || !containsEntity(s) {
		return s
	}
	return html.UnescapeString(s)
}

// containsEntity 快速判断是否含 '&'，绝大多数情况下可以跳过反转义。
func containsEntity(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '&' {
			return true
		}
	}
	return false
}
