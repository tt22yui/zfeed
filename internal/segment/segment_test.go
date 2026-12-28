package segment

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func containsWord(words []string, want string) bool {
	for _, w := range words {
		if w == want {
			return true
		}
	}
	return false
}

func TestTitleWordsMixedChineseEnglish(t *testing.T) {
	words, err := TitleWords("苹果发布新款 MacBook Pro，起售价上调 15%")
	if err != nil {
		t.Fatalf("分词失败: %v", err)
	}
	for _, want := range []string{"苹果", "发布", "新款", "MacBook", "Pro", "上调"} {
		if !containsWord(words, want) {
			t.Fatalf("应含候选词 %q，实际 %v", want, words)
		}
	}
	// gse 会把 ASCII 转小写，这里必须还原成标题里的写法（MacBook 不是 macbook）。
	if containsWord(words, "macbook") || containsWord(words, "pro") {
		t.Fatalf("英文词的原始大小写丢了：%v", words)
	}
	// 纯数字与符号不该进候选。
	for _, bad := range []string{"15", "%", "，"} {
		if containsWord(words, bad) {
			t.Fatalf("不应出现 %q：%v", bad, words)
		}
	}
}

func TestTitleWordsFiltersSingleRunesAndStopWords(t *testing.T) {
	words, err := TitleWords("为什么越来越多的人开始用 RSS 重新阅读")
	if err != nil {
		t.Fatalf("分词失败: %v", err)
	}
	for _, want := range []string{"越来越", "开始", "RSS", "重新", "阅读"} {
		if !containsWord(words, want) {
			t.Fatalf("应含候选词 %q，实际 %v", want, words)
		}
	}
	// 单字（的 / 人 / 用）与虚词「为什么」都不该出现。
	for _, bad := range []string{"的", "人", "用", "为什么"} {
		if containsWord(words, bad) {
			t.Fatalf("不应出现 %q：%v", bad, words)
		}
	}
}

func TestTitleWordsEnglishStopWordsAndCase(t *testing.T) {
	words, err := TitleWords("The new SQLite WAL mode in depth")
	if err != nil {
		t.Fatalf("分词失败: %v", err)
	}
	if containsWord(words, "the") || containsWord(words, "in") {
		t.Fatalf("英文停用词应被过滤：%v", words)
	}
	for _, want := range []string{"new", "SQLite", "WAL", "mode", "depth"} {
		if !containsWord(words, want) {
			t.Fatalf("应含候选词 %q，实际 %v", want, words)
		}
	}
}

func TestTitleWordsDedupCaseInsensitive(t *testing.T) {
	words, err := TitleWords("Go Go Go 并发")
	if err != nil {
		t.Fatalf("分词失败: %v", err)
	}
	n := 0
	for _, w := range words {
		if strings.EqualFold(w, "go") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("Go 应只出现一次，实际 %d 次：%v", n, words)
	}
	if !containsWord(words, "Go") {
		t.Fatalf("大小写应保留首次出现的写法 Go：%v", words)
	}
}

func TestTitleWordsEmptyAndPunctuationOnly(t *testing.T) {
	for _, title := range []string{"", "   ", "！！！ 123 456 %%%", "的 了 是 A I"} {
		words, err := TitleWords(title)
		if err != nil {
			t.Fatalf("%q 分词失败: %v", title, err)
		}
		if words == nil {
			t.Fatalf("%q 应返回非 nil 空切片（JSON 要序列化成 []）", title)
		}
		if len(words) != 0 {
			t.Fatalf("%q 不该有候选词，实际 %v", title, words)
		}
	}
}

func TestTitleWordsAllCandidatesValid(t *testing.T) {
	title := "Go 1.27 发布：泛型再增强，标准库新增迭代器工具；如何用 Docker Compose 部署一个自托管服务"
	words, err := TitleWords(title)
	if err != nil {
		t.Fatalf("分词失败: %v", err)
	}
	if len(words) == 0 {
		t.Fatal("应至少有一个候选词")
	}
	for _, w := range words {
		if n := utf8.RuneCountInString(w); n < 2 || n > MaxWordRunes {
			t.Fatalf("候选词 %q 长度不合法（%d）", w, n)
		}
		if strings.TrimSpace(w) != w || w == "" {
			t.Fatalf("候选词不应带首尾空白：%q", w)
		}
	}
	// 「迭代器」这种词典不认的长词可能被切成「迭代」「器」，但至少实词要能落到候选里。
	if !containsWord(words, "发布") || !containsWord(words, "Docker") || !containsWord(words, "服务") {
		t.Fatalf("常见实词缺失：%v", words)
	}
}
