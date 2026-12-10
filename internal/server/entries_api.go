package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-shiori/go-readability"
	"github.com/tt22yui/zfeed/internal/ingest"
	"github.com/tt22yui/zfeed/internal/store"
)

const (
	// entryWriteTimeout 是「改一个状态位」这类本地写操作的上限。
	// 不用 writeTimeout（90s）：那 90s 是给「发现 + 抓一次」留的，写库不该等那么久。
	entryWriteTimeout = 10 * time.Second

	// fetchContentTimeout 是全文抓取的端到端预算（PLAN §2 #8：超时 10s）。
	// 与 safeFetcher 内部的 outboundTimeout 对齐：外层只负责兜住
	// 「readability 解析 + 清洗 + 入库」那点额外开销。
	fetchContentTimeout = outboundTimeout + 2*time.Second

	// maxMarkReadIDs 是一次「按 id 批量已读」的条数上限。
	//
	// 前端勾选列表最多也就是一页（100 条），给到 1000 是防御性上限：
	// 再大就是在拼一条超长 IN 列表，SQLite 与请求体都吃不消。
	maxMarkReadIDs = 1000
)

// handlePatchEntry 修改单篇文章的已读 / 星标（PLAN §6 `PATCH /api/entries/:id`）。
//
// 响应里直接带上该源的未读数：前端点了「已读」要就地更新左栏角标，
// 让它再发一次 /partials/sidebar 纯属多一次往返，而这里刚好已经知道 feed_id。
func (s *Server) handlePatchEntry(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "文章 id 不合法")
		return
	}

	var req struct {
		IsRead    *bool `json:"isRead"`
		IsStarred *bool `json:"isStarred"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if req.IsRead == nil && req.IsStarred == nil {
		// 空请求体一律 400，不做 no-op 200：no-op 会让前端以为「已经标上了」，
		// 而实际什么都没发生，表现就是「点了没反应」——这类静默失败最难排查。
		writeAPIError(w, http.StatusBadRequest, "empty_update",
			"请求体里没有任何要修改的字段（isRead / isStarred）")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), entryWriteTimeout)
	defer cancel()

	entry, err := s.store.UpdateEntryFlags(ctx, id, req.IsRead, req.IsStarred)
	if errors.Is(err, store.ErrEntryNotFound) {
		writeAPIError(w, http.StatusNotFound, "entry_not_found", "文章不存在")
		return
	}
	if err != nil {
		s.log.Error("更新文章状态失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "更新文章状态失败")
		return
	}

	unread, err := s.store.FeedUnreadCount(ctx, entry.FeedID)
	if err != nil {
		// 状态已经写进库了，但拿不到可以就地更新的未读数。
		// 这种情况只可能是库本身坏了（同一连接刚写完），回 500 让调用方知道
		// 角标数据不可信，而不是给一个 0 让人以为全读完了。
		s.log.Error("读取未读数失败", "feed", entry.FeedID, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "已保存状态，但读取未读数失败")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":          entry.ID,
		"feedId":      entry.FeedID,
		"isRead":      entry.IsRead,
		"isStarred":   entry.IsStarred,
		"unreadCount": unread,
	})
}

// handleMarkRead 批量标已读（PLAN §6 `POST /api/entries/mark-read`）。
//
// 范围优先级：ids > feedId > folderId > 全库。理由与取舍：
//   - ids 优先：前端「勾选几篇一起标已读」只传 ids，此时再叠一个 feedId 只会让
//     语义变得可疑（到底按勾选还是按源？）。既然 ids 是精确集合，就让它说了算，
//     多余的 feedId / folderId 直接忽略（记一条 debug 日志便于排查调用方写错）。
//   - feedId 与 folderId 同时给视为 400 ambiguous_scope：两者是不同粒度的范围，
//     合并成「并集」会带来「我明明只想标这个源」却把整个分组标掉的破坏性后果，
//     这种破坏不可撤销（没有已读历史），宁可报错让调用方明确意图。
//   - 三者都不给 = 全库全部已读（产品要求的「全部已读」入口）。
//
// 返回值 updated 是**真正从 unread 变成 read 的行数**，不是匹配行数。
func (s *Server) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FeedID   *int64  `json:"feedId"`
		FolderID *int64  `json:"folderId"`
		IDs      []int64 `json:"ids"`
		Starred  *bool   `json:"starred"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	feedID, err := optionalID(req.FeedID, "feedId")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", err.Error())
		return
	}
	folderID, err := optionalID(req.FolderID, "folderId")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", err.Error())
		return
	}

	ids := cleanIDs(req.IDs)
	if len(ids) > maxMarkReadIDs {
		writeAPIError(w, http.StatusBadRequest, "too_many_ids",
			fmt.Sprintf("一次最多标记 %d 篇，请分批提交", maxMarkReadIDs))
		return
	}

	switch {
	case len(ids) > 0:
		if feedID > 0 || folderID > 0 {
			s.log.Debug("mark-read 同时给了 ids 与范围，按 ids 精确命中",
				"ids", len(ids), "feedId", feedID, "folderId", folderID)
		}
		feedID, folderID = 0, 0
	case feedID > 0 && folderID > 0:
		writeAPIError(w, http.StatusBadRequest, "ambiguous_scope",
			"feedId 与 folderId 不能同时指定")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), entryWriteTimeout)
	defer cancel()

	updated, err := s.store.MarkRead(ctx, store.ReadScope{
		IDs:      ids,
		FeedID:   feedID,
		FolderID: folderID,
		Starred:  req.Starred,
	})
	if err != nil {
		s.log.Error("批量标记已读失败", "feedId", feedID, "folderId", folderID,
			"ids", len(ids), "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "批量标记已读失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": updated})
}

// handleFetchContent 按需抓取单篇全文（PLAN §6 `POST /api/entries/:id/fetch-content`）。
//
// 「全文抓取 ≠ AI」：整条链路只是本地下载 + readability 抽正文 + 白名单清洗，
// 不调用任何外部模型或 API（PLAN §1 边界说明）。结果写 entries.content 永久缓存，
// 同一篇再次调用直接返回已有内容，除非显式 `?refresh=1`。
//
// 响应形态选 JSON `{content: "...", cached: bool}` 而不是 HTML 片段：
// 写接口一律收发 JSON（PLAN §6），返回片段会让这条路由同时承担两种 content-type；
// 前端拿到字符串直接 insertAdjacentHTML 到文章区即可，也不需要再请求一次阅读区片段。
//
// 失败时**不改** content：源给的摘要必须留着可用（PLAN §2 #8「失败回落到原始摘要」），
// 所以这里只在成功路径上写库，并把可读原因放进 502 的 message。
func (s *Server) handleFetchContent(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "文章 id 不合法")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), fetchContentTimeout)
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

	refresh := isTruthy(r.URL.Query().Get("refresh"))
	if cached := strings.TrimSpace(entry.Content); cached != "" && !refresh {
		// 同一篇文章的抓取结果永久缓存（PLAN §5.6），不做无意义重抓。
		writeJSON(w, http.StatusOK, map[string]any{"content": cached, "cached": true})
		return
	}

	if strings.TrimSpace(entry.URL) == "" {
		// ingest 只保留 http(s) 链接，源给的别的协议（mailto / ftp / 相对地址补不全）
		// 入库时就已经是空串了，这里要给出比「地址为空」更贴近事实的提示。
		writeAPIError(w, http.StatusBadRequest, "entry_url_invalid",
			"这篇文章没有可抓取的原文地址（源没提供 http/https 链接）")
		return
	}

	target, err := parseWebURL(entry.URL)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "entry_url_invalid",
			"这篇文章的原文地址不能用于抓取："+err.Error())
		return
	}

	content, err := s.extractContent(ctx, entry.URL, target)
	if err != nil {
		s.log.Warn("全文抓取失败", "id", id, "host", target.Host, "err", err)
		writeAPIError(w, http.StatusBadGateway, "fetch_content_failed", err.Error())
		return
	}

	if err := s.store.SetEntryContent(ctx, id, content); err != nil {
		if errors.Is(err, store.ErrEntryNotFound) {
			// 抓取期间文章被裁旧删掉了：不是故障，但也没什么可返回的。
			writeAPIError(w, http.StatusNotFound, "entry_not_found", "文章已被删除")
			return
		}
		s.log.Error("写入全文失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "写入全文失败")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"content": content, "cached": false})
}

// extractContent 下载页面 → readability 抽正文 → 归一化 + 白名单清洗。
//
// 清洗必须走 ingest.BodyHTML 这条既有链路：它会把图片改写成同源代理地址
// （CSP 只放行 'self'，直连外链图会被浏览器拦掉），再过 sanitize 白名单。
func (s *Server) extractContent(ctx context.Context, pageURL string, target *url.URL) (string, error) {
	resp, err := s.fetch.Get(ctx, target, acceptHTML, fullTextMaxBytes)
	if err != nil {
		return "", fmt.Errorf("下载原文失败：%w", err)
	}

	article, err := readability.FromReader(bytes.NewReader(resp.Body), target)
	if err != nil {
		return "", fmt.Errorf("解析正文失败：%w", err)
	}
	raw := strings.TrimSpace(article.Content)
	if raw == "" {
		return "", errors.New("没能从页面里抽出正文（可能整页都是脚本渲染的）")
	}

	// base 用跟随重定向后的真实地址：不少站点把文章页跳到 /amp 或子路径，
	// 拿原始 url 绝对化会拼出 404 的图片地址。
	base := strings.TrimSpace(resp.FinalURL)
	if base == "" {
		base = pageURL
	}
	clean := ingest.BodyHTML(base, raw, pageURL)
	if strings.TrimSpace(clean) == "" {
		return "", errors.New("正文清洗后为空（页面里没有可读内容）")
	}
	return clean, nil
}

// optionalID 解析可选的正整数 id 字段。
//
// 显式给了就必须合法：0 或负数如果被悄悄当成「不过滤」，一次
// `{"feedId":-1}` 的调用就会变成「全库已读」，破坏性极强。宁可 400。
func optionalID(v *int64, name string) (int64, error) {
	if v == nil {
		return 0, nil
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s 必须是正整数", name)
	}
	return *v, nil
}

// cleanIDs 过滤掉非正数 id 并去重，保持原有顺序。
func cleanIDs(raw []int64) []int64 {
	if len(raw) == 0 {
		return nil
	}
	out := make([]int64, 0, len(raw))
	seen := make(map[int64]bool, len(raw))
	for _, id := range raw {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
