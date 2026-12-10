package server

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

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
		Entry:   entry,
		Body:    template.HTML(clean), //nolint:gosec // clean 必经 sanitize.HTML，全站唯一豁免点
		HasBody: strings.TrimSpace(clean) != "",
	}
}
