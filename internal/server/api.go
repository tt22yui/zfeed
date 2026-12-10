package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
	"github.com/tt22yui/zfeed/internal/syncjob"
)

// maxJSONBody 限制写接口请求体大小，写接口只收几十字节的 JSON。
const maxJSONBody = 64 << 10

// writeTimeout 是「发现 + 立即抓一次」这类同步操作的上限。
const writeTimeout = 90 * time.Second

// apiError 是所有写接口的错误体：{code, message}（PLAN §6）。
type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiError{Code: code, Message: message})
}

// decodeJSON 解析请求体，拒绝超长内容与多段 JSON。
func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxJSONBody))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("请求体不是合法的 JSON：%w", err)
	}
	// 允许末尾空白，但拒绝第二个 JSON 值，避免歧义。
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("请求体里只能有一个 JSON 对象")
	}
	return nil
}

// handleCreateFeed 添加订阅源：发现 → 入库 → 立即抓一次（PLAN §2 #1）。
//
// 抓取失败时把刚建的源删掉再报错：一个「能发现但抓不下来」的源留在列表里
// 只会让人困惑，重新添加一次成本很低。
func (s *Server) handleCreateFeed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeAPIError(w, http.StatusBadRequest, "empty_url", "请填写订阅地址")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), writeTimeout)
	defer cancel()

	discovered, err := s.feeds.Discover(ctx, req.URL)
	if err != nil {
		s.log.Warn("发现订阅源失败", "url", req.URL, "err", err)
		writeAPIError(w, http.StatusBadGateway, "discover_failed", err.Error())
		return
	}

	created, err := s.store.CreateFeed(ctx, store.Feed{
		URL:         discovered.FeedURL,
		SiteURL:     discovered.SiteURL,
		Title:       discovered.Title,
		IntervalMin: store.DefaultIntervalMin,
		MaxEntries:  store.DefaultMaxEntries,
	})
	if errors.Is(err, store.ErrDuplicateFeed) {
		writeAPIError(w, http.StatusConflict, "duplicate_feed", "这个订阅源已经加过了")
		return
	}
	if err != nil {
		s.log.Error("创建订阅源失败", "err", err, "url", discovered.FeedURL)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "写入订阅源失败")
		return
	}

	inserted, fetchErr := s.syncFeed(ctx, created)
	if fetchErr != nil {
		s.log.Warn("首个抓取失败，回滚订阅源", "feed", created.URL, "err", fetchErr)
		if delErr := s.store.DeleteFeed(ctx, created.ID); delErr != nil {
			s.log.Error("回滚订阅源失败", "id", created.ID, "err", delErr)
		}
		writeAPIError(w, http.StatusBadGateway, "fetch_failed",
			"找到订阅地址了，但抓取失败："+fetchErr.Error())
		return
	}

	latest, err := s.store.GetFeed(ctx, created.ID)
	if err != nil {
		latest = created
	}

	// 顺手抓一次 favicon（PLAN §5.3）：与首次抓取同一条链路、放在成功之后，
	// 失败静默——抓不到图标绝不能影响「源已经加好、文章已经下来」这个结果。
	// 用独立预算的 ctx：首抓那条 ctx 可能已经耗掉大半预算。
	if icon := s.ensureFavicon(ctx, latest.ID, latest.SiteURL); icon != "" {
		latest.IconURL = icon
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"feed":     latest,
		"inserted": inserted,
	})
}

// handleRefreshFeed 立即刷新单个源（同步执行，返回本次新增条数）。
func (s *Server) handleRefreshFeed(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "订阅源 id 不合法")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), writeTimeout)
	defer cancel()

	f, err := s.store.GetFeed(ctx, id)
	if errors.Is(err, store.ErrFeedNotFound) {
		writeAPIError(w, http.StatusNotFound, "feed_not_found", "订阅源不存在")
		return
	}
	if err != nil {
		s.log.Error("读取订阅源失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取订阅源失败")
		return
	}

	inserted, err := s.syncFeed(ctx, f)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "fetch_failed", err.Error())
		return
	}

	// 只给「还没有图标」的源补一次：图标几乎不会变，每轮刷新都去拉首页
	// 纯属白耗对方带宽。失败静默，不影响刷新结果。
	if strings.TrimSpace(f.IconURL) == "" {
		s.ensureFavicon(ctx, f.ID, f.SiteURL)
	}

	writeJSON(w, http.StatusOK, map[string]any{"inserted": inserted})
}

// handleRefreshAll 并发刷新全部源（手动触发，等全部完成再返回统计）。
//
// 并发度与后台 worker 池一致（syncjob.DefaultWorkers）：手动刷新和定时抓取
// 走同一个 Runner，同域限速由 Runner 的信号量统一管，不会出现「手动刷新时
// 5 个同域请求一起打过去」。
//
// 必须等全部完成再返回：前端要根据 {inserted, failed} 弹提示。
func (s *Server) handleRefreshAll(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*writeTimeout)
	defer cancel()

	feeds, err := s.store.ListFeeds(ctx)
	if err != nil {
		s.log.Error("读取订阅源列表失败", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取订阅源失败")
		return
	}

	// 用带缓冲的 channel 当信号量限制并发数，不引入 errgroup 依赖。
	sem := make(chan struct{}, syncjob.DefaultWorkers)
	var wg sync.WaitGroup

	var mu sync.Mutex // 保护 inserted / failed
	inserted, failed := 0, 0

	for _, f := range feeds {
		wg.Add(1)
		go func(f store.Feed) {
			defer wg.Done()

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				// 整体超时了就别再排队，直接把这次算作失败，避免无限堆积。
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}
			defer func() { <-sem }()

			n, fetchErr := s.syncFeed(ctx, f)

			mu.Lock()
			defer mu.Unlock()
			if fetchErr != nil {
				failed++
				s.log.Warn("刷新订阅源失败", "feed", f.URL, "err", fetchErr)
				return
			}
			inserted += n
		}(f)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{
		"feeds":     len(feeds),
		"refreshed": len(feeds) - failed,
		"failed":    failed,
		"inserted":  inserted,
	})
}

// handlePatchFeed 修改标题 / 分组 / 刷新间隔 / 缓存上限（PLAN §2 #2）。
func (s *Server) handlePatchFeed(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "订阅源 id 不合法")
		return
	}

	var req struct {
		Title       *string `json:"title"`
		FolderID    *int64  `json:"folderId"`
		IntervalMin *int    `json:"intervalMin"`
		MaxEntries  *int    `json:"maxEntries"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	// 负数不是「移出分组」（那是 0），库里也没有负 id 的分组：
	// 放过去只会在 store 层被 folderExists 判成「分组不存在」，语义更糊。
	if req.FolderID != nil && *req.FolderID < 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "folderId 不能为负数")
		return
	}

	upd := store.FeedUpdate{
		FolderID:    req.FolderID,
		IntervalMin: req.IntervalMin,
		MaxEntries:  req.MaxEntries,
	}
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeAPIError(w, http.StatusBadRequest, "empty_title", "标题不能为空")
			return
		}
		upd.Title = &title
	}

	ctx, cancel := context.WithTimeout(r.Context(), writeTimeout)
	defer cancel()

	// 先记下调整前的上限：max_entries 被调小时要立刻裁旧，判断依据是「新值 < 旧值」。
	// 读失败不在这里拦：真找不到的话 UpdateFeed 自己会返回 ErrFeedNotFound。
	prevMax := 0
	if prev, getErr := s.store.GetFeed(ctx, id); getErr == nil {
		prevMax = prev.MaxEntries
	}

	updated, err := s.store.UpdateFeed(ctx, id, upd)
	if errors.Is(err, store.ErrFeedNotFound) {
		writeAPIError(w, http.StatusNotFound, "feed_not_found", "订阅源不存在")
		return
	}
	if errors.Is(err, store.ErrFolderNotFound) {
		// 传一个不存在的 folderId 属于请求参数问题，必须回 4xx 而不是 500，
		// 否则调用方无法区分「我传错了」和「服务坏了」。
		// folderId=0 不走这条路：它是「移出分组」，store 会写 NULL 并正常返回。
		writeAPIError(w, http.StatusBadRequest, "folder_not_found", "目标分组不存在")
		return
	}
	if err != nil {
		s.log.Error("更新订阅源失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "更新订阅源失败")
		return
	}

	// 上限调小后必须立刻裁旧，不能等到下一次抓取。
	//
	// 抓取成功后本来会裁，但源可能几小时（最长 24h）才到下一轮，期间磁盘一直
	// 占着用户已经明确不想留的文章；如果源长期返回 304 就更没有裁的机会。
	// 3000 行裁旧实测 9.85ms，同步跑得起，不必做成异步。
	//
	// 裁旧失败不影响 PATCH 的响应：设置已经写进库了，报错只会让人以为设置没保存。
	var trimmed int64
	if req.MaxEntries != nil && prevMax > 0 && updated.MaxEntries < prevMax {
		removed, trimErr := s.store.TrimEntries(ctx, id, updated.MaxEntries)
		if trimErr != nil {
			s.log.Warn("调整上限后裁旧失败", "feed", id, "err", trimErr)
		} else {
			trimmed = removed
			if removed > 0 {
				s.log.Info("调整上限后裁旧", "feed", id, "removed", removed, "max", updated.MaxEntries)
			}
		}
	}

	// 真删了行就必须重读一次再写响应。
	//
	// updated 是 TrimEntries **之前**读到的快照，它的 entryCount / unreadCount
	// 反映的是裁旧前的状态。QA 实测：上限 200→50 时库里删掉了 150 行，
	// 响应仍然报 entryCount=200，前端拿这个数去弹「及其 200 篇文章」的删除确认，
	// 与实际严重不符。只在 removed > 0 时重读：一行没删的时候这两个聚合值
	// 不可能变，省一次查询。
	if trimmed > 0 {
		if fresh, getErr := s.store.GetFeed(ctx, id); getErr != nil {
			// 读不回来就退回旧快照：设置确实已经生效，不能因为计数读不到就回 500。
			s.log.Warn("裁旧后重读订阅源失败，响应可能带旧计数", "feed", id, "err", getErr)
		} else {
			updated = fresh
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"feed": updated})
}

// handleDeleteFeed 删除订阅源，连带删除它的文章。
func (s *Server) handleDeleteFeed(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", "订阅源 id 不合法")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), writeTimeout)
	defer cancel()

	err := s.store.DeleteFeed(ctx, id)
	if errors.Is(err, store.ErrFeedNotFound) {
		writeAPIError(w, http.StatusNotFound, "feed_not_found", "订阅源不存在")
		return
	}
	if err != nil {
		s.log.Error("删除订阅源失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "删除订阅源失败")
		return
	}
	// 顺手清掉本地图标文件：残留不会出错，但会让 /data/icons 里慢慢堆积孤儿文件。
	s.removeIcon(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// syncFeed 是单个源的一次完整抓取，实现已迁到 internal/syncjob。
//
// 保留这一层薄委托而不是让调用方直接用 runner，是为了让 handleCreateFeed /
// handleRefreshFeed / handleRefreshAll 三处仍然只依赖 server 自己的方法，
// 测试里替换抓取行为也只需要动一个地方。
func (s *Server) syncFeed(ctx context.Context, f store.Feed) (int, error) {
	return s.runner.SyncFeed(ctx, f)
}
