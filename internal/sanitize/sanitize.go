// Package sanitize 是服务端唯一的 HTML 白名单出口。
//
// 铁律（AGENTS.md #6）：源里的 HTML 一律在这里过滤，模板层再把结果转成
// template.HTML。除阅读区正文外，全站没有任何地方绕开 html/template 的自动转义。
package sanitize

import (
	"html"
	"regexp"
	"strings"

	"github.com/microcosm-cc/bluemonday"
)

// policy 是包级唯一策略：启动时构建一次，之后只读调用，天然并发安全。
//
// 基线用 UGCPolicy（它已经处理了 script/style/iframe/object 的「连内容一起丢」、
// 事件属性、style 属性、javascript: 伪协议），再按 PLAN §5 第 4 步补齐正文需要的
// 标签与属性。
var policy = buildPolicy()

// strict 用于把标题之类的字段变成纯文本。
var strict = bluemonday.StrictPolicy()

func buildPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()

	// 正文常见的块级结构：图片说明、表格、标题、代码块、分隔线。
	p.AllowElements(
		"figure", "figcaption",
		"table", "thead", "tbody", "tfoot", "tr", "th", "td", "caption", "colgroup", "col",
		"h1", "h2", "h3", "h4", "h5", "h6",
		"pre", "code", "kbd", "samp",
		"blockquote", "hr", "dl", "dt", "dd",
	)

	// 图片：src 走 URL 校验（只放行 http/https 与相对地址），
	// srcset 是纯文本属性，由 ingest 改写后再进来。
	p.AllowAttrs("src").OnElements("img")
	p.AllowAttrs("srcset").OnElements("img")
	p.AllowAttrs("alt", "title", "width", "height").OnElements("img")

	// loading 只放行懒加载语义的两个值：
	// ingest 会给正文图片补 loading="lazy"（配合「无图模式」让视口外的图不下载），
	// 这个属性必须能穿过白名单，否则注入完就被这里剥掉了。
	// 用 Matching 限制取值而不是整段允许：属性值同样是可以被滥用的位置
	// （历史上有站点用畸形属性绕过过滤），能收窄就收窄。
	p.AllowAttrs("loading").
		Matching(regexp.MustCompile(`(?i)^(lazy|eager)$`)).
		OnElements("img")

	// 链接：href 由 URL 策略把关，title 是提示文案。
	p.AllowAttrs("href").OnElements("a")
	p.AllowAttrs("title").OnElements("a")

	// 表格的 colspan / rowspan / scope / span 由 UGCPolicy 的 AllowTables 覆盖，
	// 这里不再重复声明 —— 重复声明会覆盖掉它原本更宽松的数值校验。

	// bluemonday 是白名单模型：没被 Allow* 声明的标签必然被丢弃，
	// 所以 script / style / iframe / object / embed / form / input / svg 等
	// 危险或与正文无关的标签不需要显式 Disallow，下面只补充「连内容一起丢」
	// 的名单，以及一个防回归的单元测试（sanitize_test.go）。
	p.SkipElementsContent("noscript", "template")

	// 事件属性（on*）与 style 属性从来不在白名单里，天然被剥掉。
	return p
}

// HTML 清洗一段 HTML 片段，返回可安全输出的字符串。
//
// 输出仍是 string（不是 template.HTML），调用方必须显式转成 template.HTML，
// 这样「哪里绕开了自动转义」在代码里一眼可见 —— 全站只有阅读区正文一处。
func HTML(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	cleaned := strings.TrimSpace(policy.Sanitize(s))
	if cleaned == "" {
		return ""
	}
	return hardenAnchors(cleaned)
}

// PlainText 把可能含标签/实体的字段（标题、作者）变成纯文本。
//
// 先丢标签再反转义：RSS 里 `<title>&lt;b&gt;hi&lt;/b&gt;</title>` 解析后是字面量
// "<b>hi</b>"，不清掉就会在列表里显示成源码。
func PlainText(s string) string {
	if s == "" {
		return ""
	}
	out := strict.Sanitize(s)
	out = html.UnescapeString(out)
	return strings.Join(strings.Fields(out), " ")
}

var (
	anchorTagRe   = regexp.MustCompile(`(?is)<a\b([^>]*)>`)
	relOrTargetRe = regexp.MustCompile(`(?is)\s(?:rel|target)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'=<>` + "`" + `]+)`)
)

// hardenAnchors 给所有链接补上 rel="noopener noreferrer" 与 target="_blank"。
//
// 放在清洗之后做，避免 bluemonday 的 rel=nofollow 规则与我们打架。
func hardenAnchors(s string) string {
	if !strings.Contains(s, "<a") && !strings.Contains(s, "<A") {
		return s
	}
	return anchorTagRe.ReplaceAllStringFunc(s, func(tag string) string {
		inner := tag[len("<a") : len(tag)-1] // 去掉 "<a" 与 ">"
		inner = relOrTargetRe.ReplaceAllString(inner, "")
		inner = strings.TrimRight(inner, " \t\r\n")
		return `<a` + inner + ` rel="noopener noreferrer" target="_blank">`
	})
}
