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
//  2. 否则按 HTML 收集候选地址，逐个真发请求验证，第一个解析成功的胜出：
//     <link rel="alternate"> → 页面里的 feed 形状链接 → 常见路径探测
//  3. 都没有 → 返回中文可读错误
//
// 第 2 步从「只看 link」扩展成「验证候选」，是因为少数派这类站点的首页
// 一个 <link rel=alternate> 都没有，feed 只存在于导航之外；只看 link 的
// 结果就是用户粘上首页却被告知「没找到订阅链接」。
//
// 这里刻意不用 golang.org/x/net/html 之类的 HTML 解析器：只为取 <link>/<base>/
// <a>/<title> 几个标签而新增一个直接依赖不值得（PLAN §0.5 要求直接依赖 ≤5 个）。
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

	// 3) 看起来是网页：收集候选地址并逐个验证
	page := string(resp.body)
	base := documentBase(page, resp.finalURL)
	pageTitle := collapseSpace(stripTags(htmlTitle(page)))

	for _, candidate := range candidateURLs(page, base, resp.finalURL) {
		// 页面本身就是这个地址时别再抓一遍：它刚刚才被解析失败过。
		// 只省一次请求，但正是「首页就叫 /feed」的那类站点最常见的路径。
		if candidate == resp.finalURL {
			continue
		}
		feedURL, err := c.verifyCandidate(ctx, candidate)
		if err != nil {
			// 单个候选失败静默继续：软 404（把 /feed 重定向到 HTML 首页）
			// 在真实站点里是常态，不该让第一个失败就终止整轮发现。
			continue
		}
		title := pageTitle
		if title == "" {
			title = hostTitle(feedURL)
		}
		return DiscoverResult{FeedURL: feedURL, SiteURL: resp.finalURL, Title: title}, nil
	}

	return DiscoverResult{}, fmt.Errorf(
		"在 %s 里没找到订阅链接；可以试试直接粘贴 feed 地址（常见是 /feed、/rss、/atom.xml）",
		displayHost(resp.finalURL))
}

// maxCandidates 是一次发现里最多验证几个候选地址（含 <link rel=alternate>）。
//
// 上限的作用是「别把用户输入变成站点扫描」：每个候选都要真发一次请求，
// 不设上限时一个堆了几十条 <a href="/feed"> 的页面能把新建订阅拖到超时
// （最坏情况每候选 10s 超时）。
const maxCandidates = 6

// feedHrefRe 认「看起来就是 feed」的链接路径：以 /feed、/rss、/atom（可带 .xml）结尾。
var feedHrefRe = regexp.MustCompile(`(?i)(/feed|/rss|/atom)(\.xml)?$`)

// feedExtensions 是明确的 feed 扩展名，路径以它们结尾也算候选。
var feedExtensions = []string{".rss", ".atom"}

// commonFeedPaths 是首页没写 <link rel=alternate> 时按顺序试的常见路径。
//
// 顺序按命中概率排。它们会被真的抓一次并解析，所以「猜错」的代价只是一次请求，
// 不是存进一条死链。
//
// 刻意没有 Blogger 系（Blogspot 自定义域名）的 /feeds/posts/default?alt=rss：
// 那套模板本身就在 <head> 里写了 rel=alternate，alternate 那条路已经覆盖它；
// 而候选总数上限是 maxCandidates，多列一条只会把 /index.xml 挤掉。
var commonFeedPaths = []string{
	"/feed",
	"/rss",
	"/rss.xml",
	"/atom.xml",
	"/feed.xml",
	"/index.xml",
}

// candidateURLs 收集候选 feed 地址，按可信度排序（alternate → 页面链接 → 常见路径），
// 已绝对化、已去重，最多 maxCandidates 个。
//
// 拆成独立函数是为了能离线单测「排序 / 去重 / 上限」这三件容易写错的事，
// 不必为它们搭服务端。
func candidateURLs(page, base, docURL string) []string {
	seen := make(map[string]bool, maxCandidates)
	out := make([]string, 0, maxCandidates)

	// 收满就停，返回 true 让调用方提前结束。
	add := func(href string) bool {
		absolute := absolutize(base, href)
		if absolute == "" || seen[absolute] {
			return len(out) >= maxCandidates
		}
		seen[absolute] = true
		out = append(out, absolute)
		return len(out) >= maxCandidates
	}

	for _, href := range alternateLinks(page) {
		if add(href) {
			return out
		}
	}
	// base 传进去而不是先收 href 再在 add 里绝对化：feedAnchors 需要绝对地址
	// 才能判断「这条锚点到底指向哪里」（相对写法 `<a href="feed">` 在
	// /blog/ 页面上意味着 /blog/feed）。add 里那次 absolutize 对已经绝对的
	// 地址是幂等的，不必为两条来源拆两种写法。
	for _, href := range feedAnchors(page, base) {
		if add(href) {
			return out
		}
	}
	if origin := originOf(docURL); origin != "" {
		for _, path := range commonFeedPaths {
			if add(origin + path) {
				return out
			}
		}
	}
	return out
}

// feedAnchors 从页面里的 <a href> 找出「路径形状像 feed」的链接，返回**绝对地址**。
//
// 只认路径不认文案：文案写着「RSS」却指向 /subscribe 之类的介绍页很常见，
// 真去抓那一页只会多一次无效请求。这里宁可从宽收集，因为每个候选后面
// 都要经过 verifyCandidate 真发一次请求验证 —— 死链进不了库。
//
// 必须**先绝对化再判路径**，不能拿原始 href 直接给 looksLikeFeedPath：
//   - `<a href="feed">RSS</a>` 这种相对写法在 /blog/ 页面上指的是 /blog/feed，
//     而 url.Parse("feed") 只看得出 path="feed"，判「像不像 feed」时没有
//     上下文可用；更糟的是它会被当成一个与基址无关的碎片，真正抓取时
//     一律解析到站点根，于是 /blog/feed 这种合法地址永远发现不了。
//   - `href="feed.xml"`、`href="./feed"` 同理，全都依赖 base 才能定下来。
//
// 跳过路径里含 /comments/ 的锚点（见 isCommentsFeedPath）：WordPress 系首页
// 会挂一堆 `…/post/comments/feed`，它们也以 /feed 结尾、同样「像 feed」，
// 会把 maxCandidates 的六个名额占满，最后把评论 feed 当站点 feed 入库。
func feedAnchors(page, base string) []string {
	var hrefs []string
	for _, tag := range anchorTagRe.FindAllString(page, -1) {
		href := strings.TrimSpace(parseAttrs(tag)["href"])
		if href == "" {
			continue
		}
		absolute := absolutize(base, href)
		if absolute == "" || !looksLikeFeedPath(absolute) || isCommentsFeedPath(absolute) {
			continue
		}
		hrefs = append(hrefs, absolute)
	}
	return hrefs
}

// isCommentsFeedPath 判断一个地址是不是「某篇文章的评论」feed。
//
// 评论 feed 与站点 feed 的形状完全一样（都以 /feed 结尾），只在中间那一段
// 能区分开，所以只认 /comments/ 这个路径段（小写比较，少数站点写成 /Comments/）。
// 代价是自建站点若真把评论放在别的前缀下会漏掉 —— 那种源本来就是少数，
// 用户还可以直接粘 feed 地址。
func isCommentsFeedPath(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(u.Path), "/comments/")
}

// looksLikeFeedPath 判断一个链接的路径是否像 feed 地址。
//
// 末尾斜杠先去掉再匹配：`/feed/` 与 `/feed` 是同一件事，而正则里的 $ 会把前者漏掉。
func looksLikeFeedPath(href string) bool {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return false
	}
	path := strings.ToLower(strings.TrimRight(u.Path, "/"))
	if path == "" {
		return false
	}
	if feedHrefRe.MatchString(path) {
		return true
	}
	for _, ext := range feedExtensions {
		if strings.HasSuffix(path, ext) {
			return true
		}
	}
	return false
}

// verifyCandidate 真发一次请求，确认候选地址确实能被解析成 feed。
//
// 返回跟随重定向后的真实地址（入库要用它，否则每次抓取都要多跳一次）；失败返回
// error，由调用方静默跳过。这里必须走 doGet —— 超时与 5MB 上限只在那一个地方。
func (c *Client) verifyCandidate(ctx context.Context, candidate string) (string, error) {
	resp, err := c.doGet(ctx, candidate, "", "")
	if err != nil {
		return "", err
	}
	if resp.status < 200 || resp.status >= 300 {
		return "", fmt.Errorf("%s 返回 HTTP %d", displayHost(candidate), resp.status)
	}
	if _, err := parseFeed(resp.body); err != nil {
		return "", err
	}
	return resp.finalURL, nil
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

// linkTagRe / baseTagRe / titleTagRe / anchorTagRe 只匹配需要的四种标签。
// 属性值里出现 ">" 的概率极低，这里接受这个理论上的误判。
var (
	linkTagRe   = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	baseTagRe   = regexp.MustCompile(`(?is)<base\b[^>]*>`)
	titleTagRe  = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	anchorTagRe = regexp.MustCompile(`(?is)<a\b[^>]*>`)
	anyTagRe    = regexp.MustCompile(`(?s)<[^>]*>`)
	attrPairRe  = regexp.MustCompile(`(?is)([a-z_:][-a-z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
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
