package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// itemView 是列表项：除了文章本身，还带上「这一项之后是否还有下一页」的游标。
// 把游标挂在 DOM 上比额外的哨兵元素更好拼接，前端只需读最后一个 li。
type itemView struct {
	Entry      store.Entry
	NextCursor string
}

// filterView 是列表当前的过滤条件，渲染到 #entry-list 的 data-* 上，
// 前端「加载更多」时读它来拼同样的查询串。
type filterView struct {
	FeedID   int64
	FolderID int64
	Unread   bool
	Starred  bool
	Limit    int
}

// settingsFeedView 是设置页「订阅源」表格的一行。
//
// 只挑展示需要的字段：ETag / LastModified 是抓取协商用的内部状态，
// 既不进 HTML，也不该跟着 data-* 漏到前端。
type settingsFeedView struct {
	ID          int64
	Title       string
	URL         string
	IntervalMin int
	MaxEntries  int
	UnreadCount int
	// EntryCount 是该源的文章总数，删除确认要报准确数量。
	EntryCount int
	ErrorCount int
	LastError  string

	// LastFetchAt 是原始 RFC3339 UTC 串，写到 data-last-fetch，
	// 供前端刷新成功后即时重算相对时间。
	LastFetchAt string
	// LastFetchRel 是服务端算好的相对文案，JS 未加载时也有内容。
	LastFetchRel string
}

// pageData 是所有页面与片段共用的渲染数据。
type pageData struct {
	Title   string
	View    string
	Counts  store.Counts
	DBPath  string
	Version string

	// Stats 是文章的三个全局计数（全部 / 未读 / 星标），供左栏三个入口显示。
	//
	// 与 Counts 里的 Total/Unread/Starred 是同一批数字，但它是**每次渲染都实时
	// 查库**的独立聚合（store.EntryCounts）：裁旧是物理删除（PLAN §5.6），
	// 计数一旦缓存就会在删行之后长期偏高。左栏 60s 轮询 /partials/sidebar
	// 拿的就是这份数据，所以它是「未读计数实时正确」的落点（PLAN §2 #9）。
	Stats store.EntryCounts

	Feeds []store.Feed
	Items []itemView

	// SettingsFeeds 只给设置页用：Feeds 原样带着 ETag 等内部字段，
	// 表格改走这份裁剪过的视图。
	SettingsFeeds []settingsFeedView

	EmptyTitle string
	EmptyText  string
	Filter     filterView
}

// baseData 载入三栏都需要的公共数据：统计、订阅源、过滤条件。
func (s *Server) baseData(ctx context.Context, title, view string, filter filterView) (pageData, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	counts, err := s.store.LoadCounts(ctx)
	if err != nil {
		return pageData{}, err
	}
	feeds, err := s.store.ListFeeds(ctx)
	if err != nil {
		return pageData{}, err
	}
	// 三个入口的计数单独查一次：它要求「每次实时」，不能复用可能被缓存的值。
	stats, err := s.store.EntryCounts(ctx)
	if err != nil {
		return pageData{}, err
	}

	return pageData{
		Title:      title,
		View:       view,
		Counts:     counts,
		Stats:      stats,
		DBPath:     s.cfg.DBPath(),
		Version:    s.version,
		Feeds:      feeds,
		EmptyTitle: "还没有订阅源",
		EmptyText:  "粘贴站点首页或 feed 地址，竹简会自己找出订阅入口。",
		Filter:     filter,
	}, nil
}

// loadStream 把一页文章塞进 pageData，并给最后一条挂上下一页游标。
func (s *Server) loadStream(ctx context.Context, data pageData, f store.Filter) (pageData, error) {
	entries, next, err := s.store.ListEntries(ctx, f)
	if err != nil {
		return pageData{}, err
	}

	items := make([]itemView, len(entries))
	for i, e := range entries {
		items[i] = itemView{Entry: e}
	}
	if next != "" && len(items) > 0 {
		items[len(items)-1].NextCursor = next
	}
	data.Items = items
	return data, nil
}

// filterFromRequest 解析列表过滤参数，非法值一律退化成默认值。
func filterFromRequest(r *http.Request) filterView {
	q := r.URL.Query()
	f := filterView{
		FeedID:   parseID(q.Get("feedId")),
		FolderID: parseID(q.Get("folderId")),
		Unread:   isTruthy(q.Get("unread")),
		Starred:  isTruthy(q.Get("starred")),
		Limit:    parseIntDefault(q.Get("limit"), store.DefaultEntryLimit),
	}
	if f.Limit <= 0 || f.Limit > store.MaxEntryLimit {
		f.Limit = store.DefaultEntryLimit
	}
	return f
}

// toStoreFilter 把视图层过滤条件转成查询条件。
func (f filterView) toStoreFilter(cursor string) store.Filter {
	return store.Filter{
		FeedID:   f.FeedID,
		FolderID: f.FolderID,
		Unread:   f.Unread,
		Starred:  f.Starred,
		Cursor:   cursor,
		Limit:    f.Limit,
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	filter := filterFromRequest(r)
	view := "all"
	title := "全部文章"

	// 未读视图有两种写法：侧栏与 PLAN 里既有的是 ?view=unread，
	// filterFromRequest 支持的通用开关是 ?unread=1。
	//
	// 这里必须显式比字符串，不能再用 isTruthy：isTruthy 只认 1/true/on/yes，
	// "unread" 恒假 —— 之前点「未读」渲染的是全部文章、标题还是「全部文章」
	// （回归测试见 pages_test.go 的 TestUnreadViewFilter）。
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("view")), "unread") || filter.Unread {
		view = "unread"
		title = "未读"
		filter.Unread = true
	}

	data, err := s.baseData(r.Context(), title, view, filter)
	if err != nil {
		s.log.Error("读取页面数据失败", "err", err, "path", r.URL.Path)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if view == "unread" {
		data.EmptyTitle = "没有未读文章"
		data.EmptyText = "全部看完了。新文章会在下次抓取后出现在这里。"
	}

	// 左栏点某个源时按 feedId 过滤，标题换成源名。
	if filter.FeedID > 0 {
		data.View = "feed"
		data.Title = "订阅源"
		for _, f := range data.Feeds {
			if f.ID == filter.FeedID {
				data.Title = f.Title
				break
			}
		}
		data.EmptyTitle = "这个源还没有文章"
		data.EmptyText = "点「刷新全部」或等下一次抓取。"
	}

	data, err = s.loadStream(r.Context(), data, filter.toStoreFilter(""))
	if err != nil {
		s.log.Error("读取文章列表失败", "err", err, "path", r.URL.Path)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "index", "layout", data)
}

func (s *Server) handleStarred(w http.ResponseWriter, r *http.Request) {
	filter := filterFromRequest(r)
	filter.Starred = true
	filter.Unread = false

	data, err := s.baseData(r.Context(), "星标", "starred", filter)
	if err != nil {
		s.log.Error("读取页面数据失败", "err", err, "path", r.URL.Path)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data.EmptyTitle = "还没有星标文章"
	data.EmptyText = "阅读时点星标，收藏会一直留在这里，也不会被缓存裁剪掉。"

	data, err = s.loadStream(r.Context(), data, filter.toStoreFilter(""))
	if err != nil {
		s.log.Error("读取文章列表失败", "err", err, "path", r.URL.Path)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "starred", "layout", data)
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	data, err := s.baseData(r.Context(), "设置", "settings", filterView{Limit: store.DefaultEntryLimit})
	if err != nil {
		s.log.Error("读取页面数据失败", "err", err, "path", r.URL.Path)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data.SettingsFeeds = newSettingsFeedViews(data.Feeds)
	s.render(w, r, "settings", "settings", data)
}

// newSettingsFeedViews 把 store.Feed 裁成表格要展示的字段。
//
// 标题为空时回落到 URL：feeds.title 允许空串（解析不出标题的源），
// 表格里留一个空单元格会让人以为那一行坏了。
func newSettingsFeedViews(feeds []store.Feed) []settingsFeedView {
	views := make([]settingsFeedView, 0, len(feeds))
	for _, f := range feeds {
		title := strings.TrimSpace(f.Title)
		if title == "" {
			title = f.URL
		}
		views = append(views, settingsFeedView{
			ID:           f.ID,
			Title:        title,
			URL:          f.URL,
			IntervalMin:  f.IntervalMin,
			MaxEntries:   f.MaxEntries,
			UnreadCount:  f.UnreadCount,
			EntryCount:   f.EntryCount,
			ErrorCount:   f.ErrorCount,
			LastError:    f.LastError,
			LastFetchAt:  f.LastFetchAt,
			LastFetchRel: lastFetchRelText(f.LastFetchAt),
		})
	}
	return views
}

// lastFetchRelText 把上次抓取时间渲染成相对文案。
//
// 分档与 static/settings.js 的 relText 完全一致：那条用于刷新后的就地更新，
// 这条用于首屏渲染（不依赖 JS）。改一处必须同时改另一处。
//
// 空串表示从未抓取过；解析失败（历史脏数据）显示破折号而不是「未知时间」。
func lastFetchRelText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "从未"
	}
	t, err := store.ParseTime(raw)
	if err != nil {
		return "—"
	}

	// 进程时钟落后于入库时间时会算出负数，这里直接当「刚刚」，
	// 不能让它渲染出「-1 分钟前」。
	diff := time.Since(t)
	switch {
	case diff < time.Minute:
		return "刚刚"
	case diff < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(diff.Hours()))
	default:
		return fmt.Sprintf("%d 天前", int(diff.Hours()/24))
	}
}

// handleHealth 供容器 HEALTHCHECK 与运维探活使用，不做任何鉴权。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.store.Ping(ctx); err != nil {
		s.log.Error("健康检查失败", "err", err)
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n"))
}

// parseID 解析正整数 id，失败返回 0（等价于「不过滤」）。
func parseID(raw string) int64 {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func parseIntDefault(raw string, def int) int {
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

// isTruthy 接受 1 / true / on / yes，其余都是 false。
func isTruthy(raw string) bool {
	switch raw {
	case "1", "true", "TRUE", "True", "on", "yes":
		return true
	default:
		return false
	}
}
