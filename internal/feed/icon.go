package feed

import "strings"

// IconLinks 从站点首页 HTML 里取出 favicon 候选地址，按文档顺序返回。
//
// 收集 rel 里含 icon 的 <link>：`icon`、`shortcut icon`、`apple-touch-icon`、
// `apple-touch-icon-precomposed` 都算。`mask-icon` 一律跳过——它是 SVG 蒙版图标，
// 而服务端明确不接收 SVG（同源返回 SVG 等于给自己开一个 XSS 口子）。
//
// href 可能是相对地址（`/static/i.png`、`//cdn/i.png`），按 `<base href>` 优先、
// 文档地址兜底绝对化；补不全的候选直接丢掉，由调用方回落到 `/favicon.ico`。
//
// 这里复用 Discover 那套 <link> 正则与属性解析，不为 favicon 再写一份 HTML 解析：
// 只为取几个属性新增 golang.org/x/net/html 直接依赖不划算（PLAN §0.5）。
func IconLinks(page, docURL string) []string {
	if strings.TrimSpace(page) == "" {
		return nil
	}

	base := documentBase(page, docURL)
	links := make([]string, 0, 4)
	seen := make(map[string]bool, 4)

	for _, tag := range linkTagRe.FindAllString(page, -1) {
		attrs := parseAttrs(tag)
		rel := strings.ToLower(attrs["rel"])
		if rel == "" || !relHasIcon(rel) {
			continue
		}
		// rel="mask-icon" 的判定用整串包含：`mask-icon` 未必是独立单词
		// （有的站点写 `rel="mask-icon icon"`），宁可多跳过一个 SVG 候选。
		if strings.Contains(rel, "mask-icon") {
			continue
		}

		href := strings.TrimSpace(attrs["href"])
		if href == "" {
			continue
		}
		abs := absolutize(base, href)
		if abs == "" || seen[abs] {
			continue
		}
		seen[abs] = true
		links = append(links, abs)
	}
	return links
}

// relHasIcon 判断一个 rel 属性是否描述图标。
//
// 不能直接用「按空格切词后找 icon」：`apple-touch-icon` 整体是一个词，
// 用词相等会把它整类漏掉。这里按词判「含 icon 子串」，
// 覆盖 `icon`、`shortcut icon`、`apple-touch-icon`、
// `apple-touch-icon-precomposed` 四种常见写法。
func relHasIcon(rel string) bool {
	for _, field := range strings.Fields(rel) {
		if strings.Contains(field, "icon") {
			return true
		}
	}
	return false
}

// FaviconFallbackURL 返回站点根目录下的 /favicon.ico（PLAN §5.3 的回落地址）。
//
// 站点可能在子路径上（`https://example.com/blog/`），但 /favicon.ico 按规范
// 始终在**源站根**，所以这里只取 scheme://host，不拼 path。
func FaviconFallbackURL(docURL string) string {
	origin := originOf(docURL)
	if origin == "" {
		return ""
	}
	return origin + "/favicon.ico"
}
