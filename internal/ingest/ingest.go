// Package ingest 把 gofeed 的 Item 归一化成 entries 表的行。
//
// 这一层负责 PLAN §5 的第 3、4 步：时间统一 UTC、相对链接绝对化、
// 图片地址改写成代理地址、HTML 白名单清洗、guid 兜底。
package ingest

import (
	"crypto/sha1"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/tt22yui/zfeed/internal/sanitize"
	"github.com/tt22yui/zfeed/internal/store"
)

// ProxyPath 是图片代理的固定路径。前端口径与 server 路由必须一致，
// 所以在这里定义一处，避免两边各写一个字符串而漂移。
const ProxyPath = "/api/proxy"

// ProxyURL 把原始图片地址包成同源代理地址。
//
// 走代理的唯一理由是防盗链：微信/知乎/微博的图片校验 Referer，直连必 403。
// 但校验的通常是**文章页**的 Referer（mp.weixin.qq.com），不是图片 CDN 的
// （mmbiz.qpic.cn）——所以这里把文章地址的源站作为 ref 一并带过去，
// 代理端据此生成 Referer。
//
// refPage 为空或不是 http(s) 时只带 url，代理端回落到图片自身的域名。
func ProxyURL(raw, refPage string) string {
	out := ProxyPath + "?url=" + url.QueryEscape(raw)
	if origin := originOf(refPage); origin != "" {
		out += "&ref=" + url.QueryEscape(origin)
	}
	return out
}

// originOf 返回 `scheme://host`，非 http(s) 或解析失败返回空串。
func originOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

var (
	// 只匹配起始标签本身，不动内部文本，避免破坏 HTML 结构。
	imgTagRe    = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	anchorTagRe = regexp.MustCompile(`(?is)<a\b[^>]*>`)
	urlAttrRe   = regexp.MustCompile(`(?is)\s(srcset|src|href)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	firstImgRe  = regexp.MustCompile(`(?is)<img\b[^>]*?\ssrc\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
)

// loadingAttrRe 判断标签里是否已经有 loading 属性。
//
// 大小写不敏感是必须的：源站完全可能写出 `LOADING=Lazy` 或者 `Loading = "eager"`，
// 只匹配小写会让注入逻辑再补一份重复属性（浏览器取第一个，但 HTML 就脏了）。
var loadingAttrRe = regexp.MustCompile(`(?is)\sloading\s*=`)

// PlainText 把一段正文 HTML 压成用于匹配的纯文本：去标签 → 反转义实体 → 折叠空白。
//
// 对外导出的唯一理由是「全局关键字过滤」（见 internal/syncjob 的 dropFiltered）：
// 过滤要拿正文的**人眼可见字符**去比对，不能拿 HTML 源码 —— 关键字「广告」在
// `<a href="/ads">广告</a>` 里能命中，但直接对源码匹配也会被 `class="ad"` 这类
// 属性名误伤，反之关键字「div」在源码里必然命中、在正文里通常不出现。
//
// 实现刻意不在这里重写一遍，直接复用 sanitize.PlainText：它与入口的标题清洗、
// 摘要长度判定用的是同一套规则，多一份实现迟早会和那边漂移。
func PlainText(s string) string {
	return sanitize.PlainText(s)
}

// Items 把解析后的 feed 转成待入库的行。now 用作缺失时间时的兜底。
func Items(f *gofeed.Feed, feedURL string, now time.Time) []store.Entry {
	if f == nil {
		return nil
	}

	base := feedBase(f, feedURL)
	fetchedAt := store.FormatTime(now)

	items := make([]store.Entry, 0, len(f.Items))
	for _, it := range f.Items {
		if it == nil {
			continue
		}

		link := itemLink(it, base)
		title := sanitize.PlainText(it.Title)

		guid := strings.TrimSpace(it.GUID)
		if guid == "" {
			if title == "" && link == "" {
				// 既没 id 也没标题/链接，无法去重也无法展示，直接跳过。
				continue
			}
			guid = fallbackGUID(title, link)
		}

		body := itemBody(it)
		items = append(items, store.Entry{
			GUID:        guid,
			URL:         link,
			Title:       title,
			Author:      authorOf(it),
			Summary:     bodyHTML(base, body, link),
			Content:     "", // 全文抓取是第 4 步的事，这一轮保持空
			ThumbURL:    thumbURL(it, base, body, link),
			PublishedAt: publishedAt(it, now),
			FetchedAt:   fetchedAt,
			IsRead:      false,
			IsStarred:   false,
		})
	}
	return items
}

// feedBase 是绝对化相对链接的基准：feed 里声明的站点链接优先，其次抓取地址。
func feedBase(f *gofeed.Feed, feedURL string) string {
	if f != nil {
		if link := strings.TrimSpace(f.Link); link != "" {
			if abs := absolutize(feedURL, link); abs != "" {
				return abs
			}
		}
	}
	return feedURL
}

// itemLink 取条目链接：it.Link → it.Links[0]，然后绝对化。
func itemLink(it *gofeed.Item, base string) string {
	if link := strings.TrimSpace(it.Link); link != "" {
		if abs := absolutize(base, link); abs != "" {
			return abs
		}
	}
	for _, l := range it.Links {
		if abs := absolutize(base, strings.TrimSpace(l)); abs != "" {
			return abs
		}
	}
	return ""
}

// itemBody 取条目正文：content:encoded / atom content 优先，其次 description。
func itemBody(it *gofeed.Item) string {
	if s := strings.TrimSpace(it.Content); s != "" {
		return it.Content
	}
	return it.Description
}

// authorOf 取作者名，没有就空串。
func authorOf(it *gofeed.Item) string {
	if it.Author != nil {
		if name := sanitize.PlainText(it.Author.Name); name != "" {
			return name
		}
	}
	for _, a := range it.Authors {
		if a == nil {
			continue
		}
		if name := sanitize.PlainText(a.Name); name != "" {
			return name
		}
	}
	return ""
}

// publishedAt 统一输出 RFC3339 秒级 UTC。
//
// 优先级：published → updated → 抓取时间。时间格式只允许经过 store.FormatTime，
// 否则列表排序会错乱（PLAN §9）。
func publishedAt(it *gofeed.Item, now time.Time) string {
	if it.PublishedParsed != nil {
		return store.FormatTime(*it.PublishedParsed)
	}
	if it.UpdatedParsed != nil {
		return store.FormatTime(*it.UpdatedParsed)
	}
	return store.FormatTime(now)
}

// thumbURL 缩略图来源优先级（PLAN §5.3）：
// enclosure(image/*) → media:thumbnail → item.Image → 正文第一张图。
// pageURL 是文章地址，只用于给代理指明 Referer 来源。
func thumbURL(it *gofeed.Item, base, rawBody, pageURL string) string {
	candidates := make([]string, 0, 4)

	for _, enc := range it.Enclosures {
		if enc == nil {
			continue
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(enc.Type)), "image/") {
			candidates = append(candidates, enc.URL)
		}
	}
	if media, ok := it.Extensions["media"]; ok {
		for _, thumb := range media["thumbnail"] {
			if thumb.Attrs != nil {
				candidates = append(candidates, thumb.Attrs["url"])
			}
		}
	}
	if it.Image != nil {
		candidates = append(candidates, it.Image.URL)
	}
	if rawBody != "" {
		if m := firstImgRe.FindStringSubmatch(rawBody); len(m) > 1 {
			candidates = append(candidates, firstNonEmpty(m[1], m[2], m[3]))
		}
	}

	for _, raw := range candidates {
		abs := absolutize(base, strings.TrimSpace(raw))
		if abs == "" || !isWebURL(abs) {
			continue
		}
		return ProxyURL(abs, pageURL)
	}
	return ""
}

// BodyHTML 归一化 + 白名单清洗一段正文 HTML。
//
// 对外导出是给「按需全文抓取」（PLAN §2 #8）复用的：readability 抽出来的正文
// 同样要补全相对地址、把图片改写成本地代理地址（CSP 只放行 'self'，直连外链图
// 会被浏览器拦掉），最后过同一份 sanitize 白名单。分成两份实现迟早会漂移。
func BodyHTML(base, raw, pageURL string) string {
	return bodyHTML(base, raw, pageURL)
}

// bodyHTML 归一化 + 清洗正文。顺序很重要：
// 先补全相对地址、再把图片改写成代理地址，最后才交给白名单过滤。
// pageURL 是文章地址，只用于给代理指明 Referer 来源。
func bodyHTML(base, raw, pageURL string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	var normalized string
	if strings.Contains(raw, "<") {
		normalized = rewriteHTML(base, raw, pageURL)
	} else {
		// 纯文本正文：按空行切段，避免整篇挤成一行。
		normalized = paragraphize(raw)
	}
	return sanitize.HTML(normalized)
}

// rewriteHTML 绝对化 <a href>，把 <img src/srcset> 改写成代理地址。
//
// 用正则只替换属性值，不重排标签，最大程度保留原始结构。
func rewriteHTML(base, html, pageURL string) string {
	out := imgTagRe.ReplaceAllStringFunc(html, func(tag string) string {
		rewritten := rewriteAttrs(tag, func(attr, value string) string {
			switch attr {
			case "src":
				if abs := absolutize(base, value); abs != "" && isWebURL(abs) {
					return ProxyURL(abs, pageURL)
				}
			case "srcset":
				return rewriteSrcset(base, value, pageURL)
			}
			return ""
		})
		return ensureLazyLoading(rewritten)
	})

	return anchorTagRe.ReplaceAllStringFunc(out, func(tag string) string {
		return rewriteAttrs(tag, func(attr, value string) string {
			if attr != "href" {
				return ""
			}
			trimmed := strings.TrimSpace(value)
			// 页内锚点保持原样，绝对化没有意义。
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				return ""
			}
			if abs := absolutize(base, trimmed); abs != "" {
				return abs
			}
			return ""
		})
	})
}

// ensureLazyLoading 给没有 loading 属性的 <img> 补上 loading="lazy"。
//
// 为什么必须在这里做（而不是只靠 CSS 隐藏）：设置页的「无图模式」用
// `display: none` 藏掉图片，但**带了 src 的图片浏览器仍可能去下载**。
// 加上 lazy 之后，视口外（含被 display:none 移出渲染树的）图片不会立刻请求，
// 这是把「无图」从「看不见」推进到「基本不下载」的关键一步。
//
// 不覆盖源站自己的选择：已经有 loading（lazy 或 eager）就原样返回。
func ensureLazyLoading(tag string) string {
	if loadingAttrRe.MatchString(tag) {
		return tag
	}

	trimmed := strings.TrimRight(tag, " \t\r\n")
	// 自闭合写法 <img ... />：属性要插在 "/>" 之前，否则会拼出
	// `<img ... / loading="lazy">` 这种半残结构。
	if strings.HasSuffix(trimmed, "/>") {
		return trimmed[:len(trimmed)-2] + ` loading="lazy"/>`
	}
	if strings.HasSuffix(trimmed, ">") {
		return trimmed[:len(trimmed)-1] + ` loading="lazy">`
	}
	return tag
}

// rewriteAttrs 对标签内的 URL 属性逐条替换。transform 返回空串表示不改。
func rewriteAttrs(tag string, transform func(attr, value string) string) string {
	return urlAttrRe.ReplaceAllStringFunc(tag, func(match string) string {
		sub := urlAttrRe.FindStringSubmatch(match)
		if len(sub) < 5 {
			return match
		}
		attr := strings.ToLower(sub[1])
		value := firstNonEmpty(sub[2], sub[3], sub[4])

		replaced := transform(attr, value)
		if replaced == "" {
			return match
		}
		return ` ` + attr + `="` + escapeAttr(replaced) + `"`
	})
}

// rewriteSrcset 处理 `a.jpg 1x, b.jpg 2x` 这种候选列表。
func rewriteSrcset(base, value, pageURL string) string {
	parts := strings.Split(value, ",")
	rewritten := make([]string, 0, len(parts))
	for _, part := range parts {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		abs := absolutize(base, fields[0])
		if abs == "" || !isWebURL(abs) {
			continue
		}
		entry := ProxyURL(abs, pageURL)
		if len(fields) > 1 {
			entry += " " + strings.Join(fields[1:], " ")
		}
		rewritten = append(rewritten, entry)
	}
	if len(rewritten) == 0 {
		return ""
	}
	return strings.Join(rewritten, ", ")
}

// paragraphize 把纯文本正文按空行切段。
func paragraphize(raw string) string {
	blocks := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n\n")
	var b strings.Builder
	for _, block := range blocks {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		b.WriteString("<p>")
		b.WriteString(strings.ReplaceAll(block, "\n", "<br>"))
		b.WriteString("</p>")
	}
	return b.String()
}

// fallbackGUID 是 PLAN §7 的兜底去重键：sha1(title + url)。
func fallbackGUID(title, link string) string {
	sum := sha1.Sum([]byte(title + "|" + link))
	return hex.EncodeToString(sum[:])
}

// absolutize 按 base 补全相对地址；非 http/https 一律返回空串。
func absolutize(base, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if !u.IsAbs() {
		baseURL, err := url.Parse(strings.TrimSpace(base))
		if err != nil || !baseURL.IsAbs() {
			return ""
		}
		u = baseURL.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

func isWebURL(raw string) bool {
	return strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://")
}

// escapeAttr 只处理会破坏属性定界的字符；后续还会过一遍 sanitize。
func escapeAttr(s string) string {
	replacer := strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;")
	return replacer.Replace(s)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
