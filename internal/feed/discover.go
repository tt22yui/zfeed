package feed

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/mmcdole/gofeed"
)

// DiscoverResult 是「给竹简一个地址，它还你一个 feed」的结果。
type DiscoverResult struct {
	// FeedURL 规范化后的 feed 直链，入库就用它。
	FeedURL string
	// SiteURL 站点首页，可能为空（feed 里没写）。
	SiteURL string
	// Title 猜测的显示名：feed 的 title → HTML 的 <title> → 域名。
	Title string
}

// Discover 接受站点首页或 feed 直链，返回可订阅的 feed 地址。
//
// 判定顺序（先信内容再信 header）：
//  1. 直接能被 gofeed 解析成 feed → 该 URL 本身就是 feed
//  2. 否则按 HTML 找 <link rel="alternate" type="rss|atom|json">
//  3. 都没有 → 返回中文可读错误
//
// 这里刻意不用 golang.org/x/net/html 之类的 HTML 解析器：只为取 <link>/<base>/
// <title> 三个标签而新增一个直接依赖不值得（PLAN §0.5 要求直接依赖 ≤5 个）。
func (c *Client) Discover(ctx context.Context, rawURL string) (DiscoverResult, error) {
	target, err := normalizeURL(rawURL)
	if err != nil {
		return DiscoverResult{}, err
	}

	resp, err := c.doGet(ctx, target, "", "")
	if err != nil {
		return DiscoverResult{}, err
	}
	if resp.status < 200 || resp.status >= 300 {
		return DiscoverResult{}, fmt.Errorf("打开 %s 返回 HTTP %d", displayHost(target), resp.status)
	}

	// 1) 本身就是 feed：用解析成功作为唯一判据，content-type 只当线索，
	//    因为不少站点把 XML 错标成 text/html，也有把 XHTML 标成 xml 的。
	f, parseErr := parseFeed(resp.body)
	if parseErr == nil && f != nil {
		siteURL := ""
		if f.Link != "" {
			siteURL = absolutize(resp.finalURL, f.Link)
		}
		if siteURL == "" {
			// 只有 rel="self" 的 feed（Go Blog 这类 Atom）没有站点链接，
			// 用 feed 地址的源站兜底，第 4 步抓 favicon 用得上。
			siteURL = originOf(resp.finalURL)
		}
		title := collapseSpace(stripTags(f.Title))
		if title == "" {
			title = hostTitle(resp.finalURL)
		}
		return DiscoverResult{FeedURL: resp.finalURL, SiteURL: siteURL, Title: title}, nil
	}

	// 空内容单独说清楚。否则会落到最后那句「没找到订阅链接」，
	// 但用户看到的其实是一片空白，提示对不上现实。
	if len(bytes.TrimSpace(resp.body)) == 0 {
		return DiscoverResult{}, fmt.Errorf("%s 返回了空内容，无法识别订阅地址", displayHost(resp.finalURL))
	}

	// 2) 内容本身就该是 feed，却解析不了 → 直说内容有问题。
	//
	// 必须排在扫页面链接之前：用户粘的如果是 feed 地址，再提示他
	// 「可以试试直接粘贴 feed 地址」就是自相矛盾。
	if looksLikeFeed(resp.body, resp.header.Get("Content-Type")) {
		return DiscoverResult{}, fmt.Errorf("%s 的内容不是合法的 feed（XML 解析失败：%v）",
			displayHost(resp.finalURL), parseErr)
	}

	// 3) 看起来是网页：找 <link rel="alternate"> 链接
	page := string(resp.body)
	base := documentBase(page, resp.finalURL)

	for _, candidate := range alternateLinks(page) {
		href := absolutize(base, candidate)
		if href == "" {
			continue
		}
		title := collapseSpace(stripTags(htmlTitle(page)))
		if title == "" {
			title = hostTitle(href)
		}
		return DiscoverResult{FeedURL: href, SiteURL: resp.finalURL, Title: title}, nil
	}

	return DiscoverResult{}, fmt.Errorf(
		"在 %s 里没找到订阅链接；可以试试直接粘贴 feed 地址（常见是 /feed、/rss、/atom.xml）",
		displayHost(resp.finalURL))
}

// feedRootTags 是各类 feed 文档的根元素，全部小写。
//
// 刻意不把 `<?xml` 本身当判据：XHTML 页面同样以 <?xml 声明开头，
// 只凭声明就断言「这是 feed」会把它误判成坏 feed，从而错过页面里的
// <link rel="alternate">。
var feedRootTags = [][]byte{
	[]byte("<rss"),
	[]byte("<feed"),
	[]byte("<rdf"),
	[]byte("<opml"),
}

// utf8BOM 是 UTF-8 的字节顺序标记，常被编辑器写在 XML 声明之前。
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// looksLikeFeed 判断响应体「本来就应该是一个 feed 文档」。
//
// 用途是把「内容坏了」和「这是个普通网页」区分开：用户粘贴的如果是 feed
// 地址却解析失败，再提示他「试试粘贴 feed 地址」就是自相矛盾。
//
// content-type 只当线索：不少站点把 XML 错标成 text/html，
// 也有把 XHTML 标成 application/xml 的，所以最终还要看正文里的根元素。
func looksLikeFeed(body []byte, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "rss") || strings.Contains(ct, "atom") || strings.Contains(ct, "feed+json") {
		return true
	}

	head := bytes.TrimPrefix(bytes.TrimSpace(body), utf8BOM)
	head = bytes.ToLower(bytes.TrimSpace(head))
	if len(head) > 512 {
		head = head[:512]
	}
	for _, tag := range feedRootTags {
		if bytes.Contains(head, tag) {
			return true
		}
	}
	// JSON Feed：标准 MIME 是 application/feed+json，也有站点标成 application/json。
	return len(head) > 0 && head[0] == '{' && strings.Contains(ct, "json")
}

// parseFeed 是包内统一的解析入口，保证所有地方对 5MB 内容的解析行为一致。
func parseFeed(body []byte) (*gofeed.Feed, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("内容为空")
	}
	return gofeed.NewParser().Parse(bytes.NewReader(body))
}

// linkTagRe / baseTagRe / titleTagRe 只匹配需要的三种标签。
// 属性值里出现 ">" 的概率极低，这里接受这个理论上的误判。
var (
	linkTagRe  = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	baseTagRe  = regexp.MustCompile(`(?is)<base\b[^>]*>`)
	titleTagRe = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	anyTagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
	attrPairRe = regexp.MustCompile(`(?is)([a-z_:][-a-z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
)

// parseAttrs 从标签文本里抽出属性表，键统一小写，值做 HTML 实体反转义。
func parseAttrs(tag string) map[string]string {
	attrs := make(map[string]string, 4)
	for _, m := range attrPairRe.FindAllStringSubmatch(tag, -1) {
		key := strings.ToLower(m[1])
		value := m[2]
		if value == "" {
			value = m[3]
		}
		if value == "" {
			value = m[4]
		}
		attrs[key] = htmlUnescape(value)
	}
	return attrs
}

// alternateLinks 按出现顺序返回 rel=alternate 且 type 含 rss/atom/json 的 href。
func alternateLinks(page string) []string {
	var hrefs []string
	for _, tag := range linkTagRe.FindAllString(page, -1) {
		attrs := parseAttrs(tag)
		rel := strings.ToLower(attrs["rel"])
		if rel == "" || !containsWord(rel, "alternate") {
			continue
		}
		typ := strings.ToLower(attrs["type"])
		if !strings.Contains(typ, "rss") && !strings.Contains(typ, "atom") && !strings.Contains(typ, "json") {
			continue
		}
		if href := strings.TrimSpace(attrs["href"]); href != "" {
			hrefs = append(hrefs, href)
		}
	}
	return hrefs
}

// documentBase 返回绝对化用的基准地址：<base href> 优先，其次是文档 URL。
func documentBase(page, docURL string) string {
	if tag := baseTagRe.FindString(page); tag != "" {
		if href := strings.TrimSpace(parseAttrs(tag)["href"]); href != "" {
			if absolute := absolutize(docURL, href); absolute != "" {
				return absolute
			}
		}
	}
	return docURL
}

// htmlTitle 取 <title> 的文本内容。
func htmlTitle(page string) string {
	m := titleTagRe.FindStringSubmatch(page)
	if len(m) < 2 {
		return ""
	}
	return htmlUnescape(m[1])
}

// absolutize 把 ref 按 base 绝对化。ref 已绝对时原样返回（去 fragment）。
func absolutize(base, ref string) string {
	ref = strings.TrimSpace(htmlUnescape(ref))
	if ref == "" {
		return ""
	}
	refURL, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if refURL.IsAbs() {
		if refURL.Scheme != "http" && refURL.Scheme != "https" {
			return ""
		}
		refURL.Fragment = ""
		return refURL.String()
	}
	baseURL, err := url.Parse(strings.TrimSpace(base))
	if err != nil || !baseURL.IsAbs() {
		return ""
	}
	resolved := baseURL.ResolveReference(refURL)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return ""
	}
	resolved.Fragment = ""
	return resolved.String()
}

// hostTitle 是最后的兜底标题：域名去掉 www.。
func hostTitle(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "未命名订阅源"
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

// originOf 返回 `https://host` 形式的源站地址，解析失败返回空串。
func originOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// stripTags 去掉所有标签，用于把标题里的零散 HTML 变成纯文本。
func stripTags(s string) string {
	if s == "" {
		return ""
	}
	return anyTagRe.ReplaceAllString(s, "")
}

// collapseSpace 把连续空白压成一个空格并去首尾。
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// containsWord 判断以空格分隔的单词列表里是否包含 word（rel="alternate stylesheet"）。
func containsWord(list, word string) bool {
	for _, field := range strings.Fields(list) {
		if field == word {
			return true
		}
	}
	return false
}
