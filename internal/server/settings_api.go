package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// settingsWriteTimeout 是设置类本地写操作的上限。
//
// 不复用 entryWriteTimeout：那个 10s 是给「改一篇文章状态」定的预算，
// 将来调它的时候不该顺手把设置项的预算也改掉。这里只写一行 settings，
// 5s 已经宽裕到接近无限。
const settingsWriteTimeout = 5 * time.Second

// handleSetKeywords 保存全局关键字过滤列表：POST /api/settings/keywords。
//
// 请求体 `{"keywords":["广告","推广"]}`，响应 `{"keywords":[...]}`。
// **响应里的列表是归一化之后的真值，前端必须以它为准重渲染输入框**：
// 用户可能粘进来带空行、重复项的一段文本，归一化之后与他输入的不一样，
// 不回显真值就会让「保存成功」与「框里还是原文」同时成立。
//
// 越界一律 400，不静默截断：截断会让用户以为 200 条之后的规则也存上了，
// 而实际过滤行为少了一半 —— 这种「保存成功但规则没生效」的问题最难排查。
func (s *Server) handleSetKeywords(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keywords []string `json:"keywords"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	// 先归一化再去重再校验：条数上限针对的应该是「真正会生效的规则数」，
	// 用户粘进来 201 行但其中 5 行重复 / 空行时不该被拒。
	keywords := store.NormalizeKeywords(req.Keywords)
	if err := store.ValidateKeywords(keywords); err != nil {
		switch {
		case errors.Is(err, store.ErrTooManyKeywords):
			writeAPIError(w, http.StatusBadRequest, "too_many_keywords", err.Error())
		case errors.Is(err, store.ErrKeywordTooLong):
			writeAPIError(w, http.StatusBadRequest, "keyword_too_long", err.Error())
		default:
			// ValidateKeywords 目前只有这两种失败，留一个分支是防止将来加规则时
			// 悄悄变成 500 —— 越界类错误永远属于「调用方传错了」。
			writeAPIError(w, http.StatusBadRequest, "invalid_keywords", err.Error())
		}
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), settingsWriteTimeout)
	defer cancel()

	if err := s.store.SetFilterKeywords(ctx, keywords); err != nil {
		s.log.Error("保存关键字过滤设置失败", "count", len(keywords), "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "保存关键字设置失败")
		return
	}

	// 空列表也要回 []，不能是 null：前端拿到 null 去 .length 会抛错。
	if keywords == nil {
		keywords = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keywords": keywords})
}
