package web

import (
	"encoding/xml"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"unicode/utf8"
)

// snippetBytes 是失败信息里回显的原始字节数：够看清开头是什么，
// 又不至于把整份 stylesheet 铺满测试输出。
const snippetBytes = 120

// TestFaviconSVGIsPureSVG 钉住「static/ 下的文件不过 html/template」这条边界。
//
// 背景：favicon.svg 开头曾经写着 {{/* 图标说明 */}}。它放在 static/ 下，
// 经 embed + http.FileServer 原样发给浏览器，根本不经过模板引擎，于是那段注释
// 变成了文档正文，整份文件不是合法 XML —— 浏览器标签页图标与 apple-touch-icon
// 全部失效。页面内联的 brand-mark 是好的，所以肉眼很难发现。
//
// 这条测试盯三件事：能读到、能被 XML 解析器吃下、里面没有模板语法。
func TestFaviconSVGIsPureSVG(t *testing.T) {
	raw, err := FS.ReadFile("static/favicon.svg")
	if err != nil {
		t.Fatalf("读取 static/favicon.svg 失败（embed 是不是漏了这个文件？）: %v", err)
	}
	body := string(raw)

	if strings.HasPrefix(body, "{{") {
		t.Fatalf("favicon.svg 以 {{ 开头：static/ 下的文件不过 html/template，会被原样发给浏览器。"+
			"说明请挪到模板注释或改用 <!-- -->。原文开头：%q", snippet(body))
	}
	if strings.Contains(body, "{{") {
		t.Fatalf("favicon.svg 里出现了 {{：static/ 下的文件不过 html/template，会被原样发给浏览器。"+
			"说明请挪到模板注释或改用 <!-- -->。原文开头：%q", snippet(body))
	}

	var doc struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("favicon.svg 不是合法 XML：%v\n原文开头：%q", err, snippet(body))
	}
	if doc.XMLName.Local != "svg" {
		t.Fatalf("favicon.svg 的根元素应为 svg，实际 %q", doc.XMLName.Local)
	}

	// 第一行必须直接是 <svg 开始标签：XML 声明之外的任何前置内容（包括模板注释）
	// 都会让浏览器把它当纯文本或直接放弃解析。
	firstLine := strings.TrimSpace(strings.SplitN(body, "\n", 2)[0])
	if !strings.HasPrefix(firstLine, "<svg") {
		t.Fatalf("favicon.svg 的第一行必须是 <svg 开始标签，实际 %q", snippet(firstLine))
	}
}

// TestStaticFilesHaveNoTemplateSyntax 把「static/ 下不许有模板语法」扫成全局约束。
//
// 只守 favicon.svg 是不够的：以后往 static/ 里加任何文件（新图标、字体、json）
// 都可能手滑带上 {{ }}，而这类错误在浏览器里只表现为「那个资源不生效」。
//
// 用 fs.WalkDir 而不是单层 ReadDir：static/ 现在是平的，但只要有人建子目录
// （static/icons/、static/fonts/），单层扫描就会静默失效 —— 测试还绿着，
// 子目录里的模板语法已经发出去了。递归的成本和单层一样。
func TestStaticFilesHaveNoTemplateSyntax(t *testing.T) {
	checked := 0
	err := fs.WalkDir(FS, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		raw, err := FS.ReadFile(path)
		if err != nil {
			return fmt.Errorf("读取 %s 失败: %w", path, err)
		}
		checked++
		if idx := strings.Index(string(raw), "{{"); idx >= 0 {
			t.Errorf("%s 里出现了 {{（偏移 %d）：static/ 下的文件不过模板引擎，"+
				"模板语法会原样发给浏览器", path, idx)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 static/ 失败: %v", err)
	}
	if checked == 0 {
		t.Fatal("static/ 下没有任何文件：embed 是不是写错了？")
	}
}

// snippet 截取开头至多 snippetBytes 个字节，且不切断 UTF-8 字符
// （错误信息里出现半个汉字会让人以为是编码问题）。
func snippet(s string) string {
	if len(s) <= snippetBytes {
		return s
	}
	cut := snippetBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
