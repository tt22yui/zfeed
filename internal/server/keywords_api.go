package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/tt22yui/zfeed/internal/segment"
	"github.com/tt22yui/zfeed/internal/store"
)

// keywordsReadTimeout 是关键字相关读接口的上限。
//
// 首次调用 handleEntryKeywords 会懒加载中文分词词典（约 0.4s，NAS 上可能更慢），
// 10s 给首次加载留出余量；之后的调用只是查一行 + 切一个标题，毫秒级。
const keywordsReadTimeout = 10 * time.Second

// handleGetKeywords 读取全局关键字过滤列表：GET /api/settings/keywords。
//
// 这是 POST 的同路径读接口，给首页右键「屏蔽关键词」对话框用：
//   - 打开对话框时要把已经在屏蔽词里的标题词标成「已屏蔽」；
//   - 确认时要提交**全量数组**（POST 是整份替换的语义），必须先拿到当前真值。
//
// 设置页首屏仍然由模板直接渲染（不走这个接口），两条路读的是同一个
// store.GetFilterKeywords，不会出现两份数据。
func (s *Server) handleGetKeywords(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), keywordsReadTimeout)
	defer cancel()

	keywords, err := s.store.GetFilterKeywords(ctx)
	if err != nil {
		s.log.Error("读取关键字过滤设置失败", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取关键字设置失败")
		return
	}
	if keywords == nil {
		keywords = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keywords": keywords})
}

// handleEntryKeywords 把一篇文章的标题拆成候选屏蔽词：GET /api/entries/{id}/keywords。
//
// 响应 `{"entryId":1,"title":"…","tokens":["苹果","发布",…]}`。
// 候选词在服务端切（internal/segment，纯 Go 分词），标题也从库里读：
// 不信任前端传来的标题，列表里的 DOM 可能已经和库不一致。
//
// 只返回「能选什么」，不判断哪些词已经在屏蔽词里 —— 那是前端拿
// GET /api/settings/keywords 自己比对的，避免同一条规则在两边各写一遍。
func (s *Server) handleEntryKeywords(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "文章 id 不合法")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), keywordsReadTimeout)
	defer cancel()

	entry, err := s.store.GetEntry(ctx, id)
	if errors.Is(err, store.ErrEntryNotFound) {
		writeAPIError(w, http.StatusNotFound, "entry_not_found", "文章不存在")
		return
	}
	if err != nil {
		s.log.Error("读取文章失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取文章失败")
		return
	}

	tokens, err := segment.TitleWords(entry.Title)
	if err != nil {
		s.log.Error("拆分标题失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "拆分标题失败")
		return
	}
	if tokens == nil {
		tokens = []string{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"entryId": entry.ID,
		"title":   entry.Title,
		"tokens":  tokens,
	})
}
