package server

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tt22yui/zfeed/internal/sanitize"
	"github.com/tt22yui/zfeed/internal/store"
)

// readerView 是阅读区片段的渲染数据。
type readerView struct {
	Entry store.Entry
	// Body 是全站唯一绕过 html/template 自动转义的地方（PLAN §9）。
	// 内容在入库时已清洗过，这里再洗一遍作为纵深防御，且转换点只有这一处。
	Body template.HTML
	// HasBody 为假时模板显示「这个源没给正文」的提示。
	HasBody bool
	// AutoFullText 为真时渲染 data-auto-fulltext="1"，前端据此在打开文章后
	// 自动抓一次全文（见 static/app.js 的 armAutoFullText）。
	// 按钮与工具条不因它改变：抓取可能失败，按钮必须仍然可点。
	AutoFullText bool
}

// handleEntriesFragment 返回列表片段：一批 li + 最后一条上的下一页游标。
//
// 没有更多数据时返回空响应体，前端据此停止观察哨兵。
func (s *Server) handleEntriesFragment(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	filter := filterFromRequest(r)

	entries, next, err := s.store.ListEntries(ctx, filter.toStoreFilter(r.URL.Query().Get("cursor")))
	if err != nil {
		s.log.Error("读取文章片段失败", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(entries) == 0 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}

	items := make([]itemView, len(entries))
	for i, e := range entries {
		items[i] = itemView{Entry: e}
	}
	if next != "" {
		items[len(items)-1].NextCursor = next
	}

	s.renderFragment(w, r, "entries-fragment", pageData{
		Items:  items,
		Filter: filter,
	})
}

// handleReaderFragment 返回阅读区片段（标题 / 来源 / 时间 / 正文）。
func (s *Server) handleReaderFragment(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		http.Error(w, "文章 id 不合法", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	entry, err := s.store.GetEntry(ctx, id)
	if errors.Is(err, store.ErrEntryNotFound) {
		http.Error(w, "文章不存在", http.StatusNotFound)
		return
	}
	if err != nil {
		s.log.Error("读取文章失败", "id", id, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	s.renderFragment(w, r, "reader-article", newReaderView(entry))
}

// handleSidebarFragment 返回左栏片段，前端每 60s 轮询一次刷新未读数。
//
// view 不能只照抄查询参数：左栏的选中态是按 View **加** Filter 判的，而轮询
// 只带得动少量参数。在 /?folderId=3 上如果这里给出 all，60 秒后分组的高亮就掉了。
// 所以按与 handleIndex 相同的优先级把 view 归位（feed 比 folder 精确，
// 与页面标题的取舍一致）。
func (s *Server) handleSidebarFragment(w http.ResponseWriter, r *http.Request) {
	view := strings.TrimSpace(r.URL.Query().Get("view"))
	filter := filterFromRequest(r)

	switch {
	case view == "unread":
		filter.Unread = true
	case view == "" || view == "all":
		if filter.FeedID > 0 {
			view = "feed"
		} else if filter.FolderID > 0 {
			view = "folder"
		}
	}

	data, err := s.baseData(r.Context(), "", view, filter)
	if err != nil {
		s.log.Error("读取左栏数据失败", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.renderFragment(w, r, "sidebar", data)
}

// newReaderView 决定正文用哪一份：全文抓取结果优先，没有就退回源给的正文。
func newReaderView(entry store.Entry) readerView {
	raw := entry.Content
	if strings.TrimSpace(raw) == "" {
		raw = entry.Summary
	}
	clean := sanitize.HTML(raw)
	return readerView{
		Entry:        entry,
		Body:         template.HTML(clean), //nolint:gosec // clean 必经 sanitize.HTML，全站唯一豁免点
		HasBody:      strings.TrimSpace(clean) != "",
		AutoFullText: needsAutoFullText(entry),
	}
}

// autoFullTextSummaryRunes 是「摘要太短，明显只是导语」的阈值（按 rune 计）。
const autoFullTextSummaryRunes = 1000

// fullTextHintRe 认摘要里的「全文入口」文案。
//
// 很多源只给一段几百字的导语，末尾一句「阅读全文」指向原站 —— 这种摘要可能超过
// 长度阈值却依然不是正文，文案是最可靠的信号。
var fullTextHintRe = regexp.MustCompile(`(?i)(阅读全文|阅读原文|read more|continue reading|全文)`)

// needsAutoFullText 判断打开这篇时是否值得自动抓一次全文（PLAN §2 #8）。
//
// 三条同时成立才抓：
//  1. 还没有缓存正文（entries.content 为空）—— 抓过的文章再抓是白跑一趟；
//  2. 原文地址是一个 http(s) 绝对地址 —— 没有地址、或地址是 file:/javascript:
//     这类非网页 scheme 时，后端只会回 400，前端不该发这个请求；
//  3. 摘要不可靠：纯文本不足 1000 字（含摘要为空），或明确写着「阅读全文」。
//
// 只做判断不发请求：自动抓取是前端行为（可在设置里关），服务端只负责告诉它
// 「这篇值不值得抓」，这样判定逻辑只有一份、可单测。
func needsAutoFullText(entry store.Entry) bool {
	if strings.TrimSpace(entry.Content) != "" {
		return false
	}
	if !isHTTPURL(entry.URL) {
		return false
	}
	text := sanitize.PlainText(entry.Summary)
	if utf8.RuneCountInString(text) < autoFullTextSummaryRunes {
		return true
	}
	return fullTextHintRe.MatchString(text)
}

// isHTTPURL 判断 s 是不是一个 http(s) 绝对地址。
//
// entry.URL 入库时已经过归一化（internal/ingest 只收 http/https），这里再校验一次
// 属于纵深防御：库里可能留着历史数据、或者被手工改坏的一行。为什么要较真 ——
// 前端拿到 data-auto-fulltext 就会无条件发 POST，地址不是 http(s) 时后端必然回
// 400 entry_url_invalid，等于每次打开这篇文章都白发一个注定失败的请求。
//
// 同时要求 Host 非空：`http://` 这种缺主机的残址同样抓不到东西，
// 不该因为它有 scheme 就被当成可用地址。
func isHTTPURL(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return u.Host != ""
}
