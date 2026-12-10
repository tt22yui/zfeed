package feed

import (
	"reflect"
	"testing"
)

// TestIconLinks 覆盖 PLAN §5.3 的候选发现：rel 里含 icon 的 <link> 都要收，
// 相对地址要绝对化，mask-icon（SVG）要跳过。
func TestIconLinks(t *testing.T) {
	cases := []struct {
		name string
		page string
		doc  string
		want []string
	}{
		{
			name: "相对地址按文档地址补全",
			page: `<html><head><link rel="icon" href="/static/i.png"></head></html>`,
			doc:  "https://example.com/blog/post",
			want: []string{"https://example.com/static/i.png"},
		},
		{
			name: "绝对地址原样保留",
			page: `<link rel="icon" href="https://cdn.example.com/i.ico">`,
			doc:  "https://example.com/",
			want: []string{"https://cdn.example.com/i.ico"},
		},
		{
			name: "shortcut icon 与 apple-touch-icon 都收，按出现顺序",
			page: `<link rel="shortcut icon" href="/a.ico">
				<link rel="apple-touch-icon" href="/b.png">`,
			doc:  "https://example.com/",
			want: []string{"https://example.com/a.ico", "https://example.com/b.png"},
		},
		{
			name: "base href 优先于文档地址",
			page: `<head><base href="https://static.example.com/"><link rel="icon" href="i.png"></head>`,
			doc:  "https://example.com/",
			want: []string{"https://static.example.com/i.png"},
		},
		{
			name: "mask-icon（SVG）跳过",
			page: `<link rel="mask-icon" href="/m.svg"><link rel="icon" href="/i.png">`,
			doc:  "https://example.com/",
			want: []string{"https://example.com/i.png"},
		},
		{
			name: "没有图标声明",
			page: `<html><head><title>x</title></head></html>`,
			doc:  "https://example.com/",
			want: nil,
		},
		{
			name: "非 http 的 href 丢掉",
			page: `<link rel="icon" href="data:image/png;base64,AAA">`,
			doc:  "https://example.com/",
			want: nil,
		},
		{
			name: "空页面不 panic",
			page: "",
			doc:  "https://example.com/",
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := IconLinks(tc.page, tc.doc)
			// nil 与空切片视作相同：调用方只关心「有没有候选」。
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("IconLinks() = %v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestFaviconFallbackURL 回落地址永远在源站根，不带 path。
func TestFaviconFallbackURL(t *testing.T) {
	if got := FaviconFallbackURL("https://example.com/blog/index.html"); got != "https://example.com/favicon.ico" {
		t.Fatalf("回落地址不对: %s", got)
	}
	if got := FaviconFallbackURL(""); got != "" {
		t.Fatalf("空地址应返回空串，实际 %q", got)
	}
}
