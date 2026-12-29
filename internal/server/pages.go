package server

import (
	"context"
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
	FeedID  int64
	Unread  bool
	Starred bool
	Limit   int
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
	// EntryCount 是该源的文章总数，删除确认要报准确数量。
	EntryCount int
	ErrorCount int
	LastError  string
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

	// Feeds 是左栏「订阅源」一节的唯一数据源，顺序由 store 保证（按标题）。
	//
	// 分组删掉之后侧栏只剩一层：没有分组树要摆，也没有「未分组的源」这个
	// 子集要单独取一次。这里刻意只留一份列表 —— 从前 Folders / UngroupedFeeds /
	// Feeds 三份并存，模板里稍微写错一个就渲染出两份源列表。
	Feeds []store.Feed
	Items []itemView

	// SettingsFeeds 只给设置页用：Feeds 原样带着 ETag 等内部字段，
	// 表格改走这份裁剪过的视图。
	SettingsFeeds []settingsFeedView

	// Keywords 是全局关键字过滤的当前值，只给设置页的文本框回显用。
	Keywords []string

	// NoImages 是服务端保存的「无图模式」开关。模板直接把它渲染成
	// <html class="no-images"> 与设置页复选框的 checked —— 首帧就是最终状态，
	// 不依赖 JS 或浏览器本地存储。
	NoImages bool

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
	// 无图模式读失败不拦页面：按默认（关）渲染，日志留痕即可。
	// 用户还能进设置页重新勾一次覆盖掉坏记录。
	noImages, niErr := s.store.GetNoImages(ctx)
	if niErr != nil {
		s.log.Warn("读取无图模式设置失败，按关闭渲染", "err", niErr)
	}

	data := pageData{
		Title:    title,
		View:     view,
		Counts:   counts,
		Stats:    stats,
		DBPath:   s.cfg.DBPath(),
		Version:  s.version,
		Feeds:    feeds,
		Filter:   filter,
		NoImages: noImages,
	}
	// 空态文案在这里先算一次（view 由调用方给）。handleIndex 之后还会改 View
	// （feed），那里要再算一次，见 handleIndex 末尾。
	data.applyEmptyCopy()
	return data, nil
}

// applyEmptyCopy 按当前 View 与「库里有没有源」重算空态的一套文案。
//
// 成对赋值、只此一处：之前标题与副文案分散在三四个 if 里各改一半，
// 才出现「标题说还没有文章、副文案却让人去粘贴站点首页」这种串味。
func (d *pageData) applyEmptyCopy() {
	d.EmptyTitle, d.EmptyText = emptyCopy(d.View, len(d.Feeds) > 0)
}

// emptyCopy 选空态文案：标题与副文案成对返回，不允许拼错。
//
// 为什么要按视图分：空列表有几种完全不同的成因 —— 库是空的、这个源还没抓到文章、
// 未读读完了、收藏还没开始。它们对应完全不同的下一步。
// 以前所有视图都写死「还没有订阅源 / 粘贴站点首页」，于是清空文章之后左栏
// 明明有一排源，中间栏却说「还没有订阅源」，把用户引向一个已经做完的动作。
//
// view 的取值就是 baseData 写进 pageData.View 的那几个字面量（与 handleIndex /
// handleStarred 的调用一致）：all / unread / feed / starred。
// 其余值（设置页传的是 "settings"）落进默认分支即可 —— 那一页不渲染空态。
//
// hasFeeds 只影响默认分支：有源说明「没文章」是缺内容，无源说明还缺订阅。
// 其余视图的文案与有没有源无关（星标为空只跟收藏有关，不该劝人去加源）。
//
// 副文案提到刷新时写「左栏顶部的刷新按钮」而不是「刷新全部」：那个按钮是纯图标
// （sidebar.html 的 data-action="refresh-all"），界面上没有任何可见文字，
// 「刷新全部」只存在于 title / aria-label。照着文案去找一个叫「刷新全部」的按钮，
// 用户只会看到一个圆形箭头。
func emptyCopy(view string, hasFeeds bool) (title, text string) {
	switch view {
	case "starred":
		return "还没有星标文章", "在文章里点一下星标，之后就会出现在这里。"
	case "unread":
		return "没有未读文章", "全部读完了。新文章抓到后会出现在这里。"
	case "feed":
		return "这个订阅源还没有文章", "点左栏顶部的刷新按钮抓一次，新文章会出现在这里。"
	}
	if hasFeeds {
		return "还没有文章", "点左栏顶部的刷新按钮抓一次，或换个视图看看。"
	}
	return "还没有订阅源", "粘贴站点首页或 feed 地址，竹简会自己找出订阅入口。"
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
		FeedID:  parseID(q.Get("feedId")),
		Unread:  isTruthy(q.Get("unread")),
		Starred: isTruthy(q.Get("starred")),
		Limit:   parseIntDefault(q.Get("limit"), store.DefaultEntryLimit),
	}
	if f.Limit <= 0 || f.Limit > store.MaxEntryLimit {
		f.Limit = store.DefaultEntryLimit
	}
	return f
}

// toStoreFilter 把视图层过滤条件转成查询条件。
func (f filterView) toStoreFilter(cursor string) store.Filter {
	return store.Filter{
		FeedID:  f.FeedID,
		Unread:  f.Unread,
		Starred: f.Starred,
		Cursor:  cursor,
		Limit:   f.Limit,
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
	}

	// View 定稿之后再算空态文案。baseData 里算的那一次是按入参 view=all 算的，
	// 上面的分支可能把它改成 feed，早算会拿到「还没有文章」这种笼统说法。
	data.applyEmptyCopy()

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
	// 空态文案由 baseData 的 applyEmptyCopy 按 view=starred 给好了，这里不再覆盖。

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

	// 关键字过滤首屏由模板直接渲染，不依赖 GET /api/settings/keywords
	// （那个读接口是给首页右键「屏蔽关键词」对话框用的，读的是同一份库）。
	//
	// 读失败不拦页面：GetFilterKeywords 内部已经把「没有这条记录 / 值损坏」
	// 归一成空列表，走到这里的 error 只会是数据库真的坏了。那种情况下让设置页
	// 其他面板（清理、OPML、源表格）还能用，比整页 500 更有价值。
	if keywords, kwErr := s.store.GetFilterKeywords(r.Context()); kwErr != nil {
		s.log.Warn("读取关键字过滤设置失败，页面按空列表渲染", "err", kwErr)
	} else {
		data.Keywords = keywords
	}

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
			ID:          f.ID,
			Title:       title,
			URL:         f.URL,
			IntervalMin: f.IntervalMin,
			MaxEntries:  f.MaxEntries,
			EntryCount:  f.EntryCount,
			ErrorCount:  f.ErrorCount,
			LastError:   f.LastError,
		})
	}
	return views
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
