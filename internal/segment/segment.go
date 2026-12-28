// Package segment 把文章标题切成「屏蔽关键词」对话框里可选的候选词。
//
// 分词用 github.com/go-ego/gse（纯 Go、无 cgo），只在用户右键「屏蔽关键词」时
// 按需加载一次词典，不在抓取热路径上。
//
// 这里只负责「给出候选」：不读库、不看现有屏蔽词、不做过滤转发。
// 候选是否已在屏蔽词里、用户选了什么，都是前端与接口层的事。
package segment

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"errors"
	"io"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/go-ego/gse"
)

// dictGzip 是 gse v1.3.4 自带的简体中文词典 data/dict/zh/s_1.txt（352279 行）
// 的 gzip 压缩副本。
//
// 为什么不直接 gse.NewEmbed("zh_s")：gse 默认构建会把日语词典（23MB）与
// 繁体词典一起嵌入二进制，实测让 Linux 静态二进制从 16.8MB 涨到 49.9MB，
// 直接顶破「镜像 <40MB」的验收线。改成自己 go:embed 一份压缩的简体词典、
// 用 seg.LoadDictStr 喂给它：gse 里那几个没被引用到的 embed 变量会被
// 链接器丢掉，二进制只多出约 2MB 词典，总量约 19MB。
//
// 词典来源：gse（Apache-2.0），其 zh 词典来自 jieba（MIT）。
//
//go:embed dict.zh_s.txt.gz
var dictGzip []byte

// MaxCandidates 是一次最多给出的候选词数。
//
// 标题再长也不该把对话框撑成一屏词块（20 个词块已经要铺三四行），
// 而且能被选中的通常就前几个实词；截断按标题里出现的先后顺序。
const MaxCandidates = 20

// MaxWordRunes 与 store.MaxKeywordRunes 一致：超过这个长度的词
// 即使被选中，提交时也会被关键字接口拒掉，所以直接不进候选。
const MaxWordRunes = 64

var (
	// seg 与加载状态：gse 加载简体词典约 400ms、常驻几十 MB 内存，
	// 所以懒加载一次、进程内复用，不为每个请求重建。
	loadOnce sync.Once
	seg      gse.Segmenter
	loadErr  error

	// cutMu 串行化 Cut：gse 的 Segmenter 没有承诺并发安全，
	// 对话框打开的频次很低，一把互斥锁的成本可以忽略。
	cutMu sync.Mutex
)

// stopWords 是不值得当候选的虚词 / 功能词（小写）。
//
// 单字词（的 / 了 / 人 / 把…）由「长度至少 2 个 rune」挡掉；剩下的
// 「为什么 / 如何 / 一个 / the / in」这类即使列出来也没人想屏蔽，
// 只会把词块区撑大。刻意不放实词（如「值得」「新」），那是用户可能真想屏蔽的。
var stopWords = map[string]struct{}{
	// 英文（gse 会把 ASCII 转小写，所以这里的键都是小写）
	"a": {}, "an": {}, "the": {}, "and": {}, "or": {}, "of": {}, "to": {},
	"in": {}, "on": {}, "at": {}, "for": {}, "from": {}, "by": {}, "with": {},
	"as": {}, "is": {}, "are": {}, "was": {}, "were": {}, "be": {}, "been": {},
	"it": {}, "its": {}, "this": {}, "that": {}, "these": {}, "those": {},
	"vs": {}, "via": {}, "but": {}, "if": {}, "then": {}, "than": {},
	"into": {}, "about": {}, "over": {}, "under": {},

	// 中文虚词 / 功能词（多为 2 字以上，不会被长度规则挡掉）
	"为什么": {}, "什么": {}, "怎么": {}, "如何": {},
	"这个": {}, "那个": {}, "这些": {}, "那些": {}, "这样": {}, "那样": {},
	"一个": {}, "一些": {}, "我们": {}, "你们": {}, "他们": {},
	"以及": {}, "或者": {}, "但是": {}, "因为": {}, "所以": {}, "如果": {},
	"虽然": {}, "不过": {}, "已经": {}, "正在": {}, "可以": {}, "就是": {},
	"没有": {}, "不是": {}, "还是": {}, "非常": {}, "比较": {},
}

// load 懒加载简体中文分词器。
//
// 只喂简体词典（产品只做简体中文，PLAN §1）；AlphaNum 打开后
// MacBook / iOS / SQLite 这类字母数字串保持整词，不被拆成单个字母。
// 加载约 0.4s、词典常驻几十 MB，只在首次打开「屏蔽关键词」对话框时发生。
func load() error {
	loadOnce.Do(func() {
		zr, err := gzip.NewReader(bytes.NewReader(dictGzip))
		if err != nil {
			loadErr = errors.New("解压中文分词词典失败: " + err.Error())
			return
		}
		dict, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			loadErr = errors.New("读取中文分词词典失败: " + err.Error())
			return
		}

		seg.SkipLog = true
		seg.AlphaNum = true
		if err := seg.LoadDictStr(string(dict)); err != nil {
			loadErr = errors.New("加载中文分词词典失败: " + err.Error())
		}
	})
	return loadErr
}

// TitleWords 把标题切成候选屏蔽词，保持标题里的先后顺序。
//
// 规则：
//   - 标题为空 / 全是空白 → 空切片（不是 nil，JSON 里要是 [] 而不是 null）；
//   - 丢掉空白、标点、纯数字（如 15、2026、%）—— 它们当屏蔽词既没用也容易误伤；
//   - 丢掉单字词（中文的 / 了 / 人，英文的 A / I）与 stopWords 里的虚词；
//   - 按 ASCII 大小写不敏感去重，大小写以标题里第一次出现的写法为准
//     （gse 会把 ASCII 统一转小写，这里按顺序在原标题里找回原样写法）；
//   - 最多返回 MaxCandidates 个，按标题里出现的顺序截断。
func TitleWords(title string) ([]string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return []string{}, nil
	}
	if err := load(); err != nil {
		return nil, err
	}

	cutMu.Lock()
	raw := seg.Cut(title, true)
	cutMu.Unlock()

	raw = restoreCase(title, raw)

	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, tok := range raw {
		word := strings.TrimSpace(tok)
		if !isCandidate(word) {
			continue
		}
		key := strings.ToLower(word)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, word)
		if len(out) >= MaxCandidates {
			break
		}
	}
	return out, nil
}

// isCandidate 判断一个切出来的 token 值不值得进候选。
func isCandidate(word string) bool {
	if word == "" {
		return false
	}
	n := utf8.RuneCountInString(word)
	if n < 2 || n > MaxWordRunes {
		return false
	}
	// 必须至少含一个字母（unicode.IsLetter 覆盖汉字）：纯数字 / 符号 / 标点全丢。
	hasLetter := false
	for _, r := range word {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return false
	}
	if _, stop := stopWords[strings.ToLower(word)]; stop {
		return false
	}
	return true
}

// restoreCase 把 gse 统一转成小写的 ASCII 词还原成标题里的原样写法。
//
// gse 的 Cut 会把 MacBook / iOS 输出成 macbook / ios（即使开了 AlphaNum）。
// 候选词最终会写进屏蔽词列表并显示给用户，大小写应该与标题一致才不别扭。
// token 与标题里对应片段的字节长度一致（ASCII 小写不改字节数，中文原样），
// 按 token 出现顺序在标题里向后找第一处忽略大小写匹配即可。
func restoreCase(title string, tokens []string) []string {
	out := make([]string, len(tokens))
	pos := 0
	for i, tok := range tokens {
		if tok == "" {
			continue
		}
		idx := indexFold(title, tok, pos)
		if idx < 0 {
			// 找不到就保留分词器原样（防御：词典将来若做了归一化改写）。
			out[i] = tok
			continue
		}
		out[i] = title[idx : idx+len(tok)]
		pos = idx + len(tok)
	}
	return out
}

// indexFold 在 text[from:] 里找第一处与 sub 忽略大小写相等的位置（字节下标）。
func indexFold(text, sub string, from int) int {
	for i := from; i+len(sub) <= len(text); i++ {
		if strings.EqualFold(text[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}
