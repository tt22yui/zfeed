package server

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/tt22yui/zfeed/internal/config"
	"github.com/tt22yui/zfeed/internal/feed"
	"github.com/tt22yui/zfeed/internal/store"
	"github.com/tt22yui/zfeed/internal/syncjob"
	"github.com/tt22yui/zfeed/internal/web"
)

// Server 持有路由、模板与依赖，不保存任何请求状态。
type Server struct {
	cfg     config.Config
	store   *store.Store
	log     *slog.Logger
	version string

	// feeds 是唯一的出网入口，所有抓取都走它（超时 + 5MB 上限已内置）。
	feeds *feed.Client

	// fetch 是「按需抓一个网页」的出网入口：全文抓取（PLAN §2 #8）与
	// favicon 下载（PLAN §5.3）共用。默认实现复用图片代理那套 SSRF 客户端，
	// 测试里可替换成假实现（真实实现按设计必须拒掉 httptest 的 127.0.0.1）。
	fetch outbound

	// runner 是抓取执行器：后台调度循环与手动刷新接口共用同一个实例，
	// 这样同域限速信号量对两条路径都生效（手动刷新也不会和定时抓取同时打一个站）。
	runner *syncjob.Runner

	pages     map[string]*template.Template
	fragments *template.Template
	static    http.Handler
}

// New 编译模板后返回可用的 Server。模板解析失败属于启动期错误，直接返回。
func New(cfg config.Config, st *store.Store, logger *slog.Logger, version string) (*Server, error) {
	s := &Server{
		cfg:     cfg,
		store:   st,
		log:     logger,
		version: version,
		feeds:   feed.New(version),
	}
	s.runner = syncjob.New(st, s.feeds, logger)
	// 全文抓取与 favicon 都用抓取链路同一个 User-Agent，出网身份保持一致。
	s.fetch = newSafeFetcher(s.feeds.UserAgent())
	if err := s.compile(); err != nil {
		return nil, err
	}
	return s, nil
}

// RunScheduler 启动后台抓取调度器，直到 ctx 结束才返回。
//
// 不直接把 *syncjob.Runner 暴露出去是有意的：main 只需要「把调度跑起来」这一件事，
// 拿不到 Runner 就没法在启动流程里误改它的 worker 数或 tick。
// 启动日志由 syncjob 自己打（它才知道 worker 数与周期）。
//
// 调用方必须用 `go srv.RunScheduler(ctx)` 起协程，不要阻塞在这里。
func (s *Server) RunScheduler(ctx context.Context) {
	s.runner.Run(ctx)
}

// compile 为每个页面单独组一套模板：
// layout + 全部 partial + 页面自身，避免不同页面的 block 互相覆盖。
// 片段（partials）另建一套，供接口单独渲染 HTML 片段。
func (s *Server) compile() error {
	tplFS, err := fs.Sub(web.FS, "templates")
	if err != nil {
		return fmt.Errorf("打开模板目录: %w", err)
	}
	staticFS, err := fs.Sub(web.FS, "static")
	if err != nil {
		return fmt.Errorf("打开静态目录: %w", err)
	}
	s.static = http.StripPrefix("/static/", http.FileServer(http.FS(staticFS)))

	s.pages = make(map[string]*template.Template, 3)
	for _, page := range []string{"index", "starred"} {
		t, err := template.New(page).Funcs(templateFuncs).ParseFS(tplFS,
			"layout.html", "partials/*.html", page+".html")
		if err != nil {
			return fmt.Errorf("解析模板 %s: %w", page, err)
		}
		s.pages[page] = t
	}

	settings, err := template.New("settings").Funcs(templateFuncs).ParseFS(tplFS, "settings.html")
	if err != nil {
		return fmt.Errorf("解析模板 settings: %w", err)
	}
	s.pages["settings"] = settings

	frags, err := template.New("fragment").Funcs(templateFuncs).ParseFS(tplFS, "partials/*.html")
	if err != nil {
		return fmt.Errorf("解析片段模板: %w", err)
	}
	s.fragments = frags

	return nil
}

// Handler 组装路由与中间件。中间件由外向内：
// recoverer → 日志 → 安全头 → CSRF → 路由。
//
// 没有认证中间件：产品只跑局域网、不做任何访问限制（PLAN §1 的「不做登录」
// 与「不做 API Token」），所以这条链上唯一会拦请求的是 csrfGuard。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 页面
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /starred", s.handleStarred)
	mux.HandleFunc("GET /settings", s.handleSettings)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /favicon.ico", s.handleFaviconICO)
	mux.Handle("GET /static/", s.handleStatic())

	// 片段（返回 HTML）
	mux.HandleFunc("GET /partials/entries", s.handleEntriesFragment)
	mux.HandleFunc("GET /partials/reader/{id}", s.handleReaderFragment)
	mux.HandleFunc("GET /partials/sidebar", s.handleSidebarFragment)

	// 写接口（JSON）
	mux.HandleFunc("POST /api/feeds", s.handleCreateFeed)
	mux.HandleFunc("POST /api/feeds/{id}/refresh", s.handleRefreshFeed)
	mux.HandleFunc("PATCH /api/feeds/{id}", s.handlePatchFeed)
	mux.HandleFunc("DELETE /api/feeds/{id}", s.handleDeleteFeed)
	mux.HandleFunc("POST /api/refresh", s.handleRefreshAll)

	// 设置接口（JSON）。关键字的写接口是整份替换；读接口给首页右键
	// 「屏蔽关键词」对话框用（设置页首屏仍由模板直接渲染，两边读同一份库）。
	mux.HandleFunc("GET /api/settings/keywords", s.handleGetKeywords)
	mux.HandleFunc("POST /api/settings/keywords", s.handleSetKeywords)

	// 无图模式：服务端惟一真源，存 settings 表。首屏由模板渲染 class，
	// 写接口给设置页复选框用，读接口给 bfcache 恢复时对一次真值用。
	mux.HandleFunc("GET /api/settings/no-images", s.handleGetNoImages)
	mux.HandleFunc("POST /api/settings/no-images", s.handleSetNoImages)

	// 文章写接口（JSON）。mark-read / purge 是字面量路径，Go 1.22 的路由里
	// 字面量优先于 {id} 通配，两者不会互相吃掉；purge 只有一个路径段，
	// 与 /{id}/fetch-content 那段也不冲突。
	mux.HandleFunc("PATCH /api/entries/{id}", s.handlePatchEntry)
	mux.HandleFunc("POST /api/entries/mark-read", s.handleMarkRead)
	mux.HandleFunc("POST /api/entries/purge", s.handlePurgeEntries)
	mux.HandleFunc("POST /api/entries/{id}/fetch-content", s.handleFetchContent)
	// 读接口：把标题拆成候选屏蔽词（右键「屏蔽关键词」对话框，GET 无需 CSRF 头）。
	mux.HandleFunc("GET /api/entries/{id}/keywords", s.handleEntryKeywords)

	// 其他
	mux.HandleFunc("GET /api/proxy", s.handleProxy)
	mux.HandleFunc("GET /api/icons/{feedId}", s.handleIcon)

	// OPML 导入 / 导出（PLAN §2 #12、§6）。导出是 GET + 文件下载，
	// 导入是 POST JSON（csrfGuard 生效），所以两者不需要额外的前缀分组。
	mux.HandleFunc("GET /api/opml", s.handleExportOPML)
	mux.HandleFunc("POST /api/opml", s.handleImportOPML)

	return recoverer(s.log, requestLogger(s.log,
		securityHeaders(csrfGuard(mux))))
}

func (s *Server) handleStatic() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// no-cache 表示「可以缓存，但每次用前必须校验」，配合 http.FileServer 的
		// Last-Modified 会走 304，既省流量又不会出现改了 CSS 半天不生效。
		w.Header().Set("Cache-Control", "no-cache")
		s.static.ServeHTTP(w, r)
	})
}

// handleFaviconICO 在站点根吐出 favicon.ico。
//
// 静态目录挂在 /static/ 下，按惯例直接请求 /favicon.ico 的客户端（浏览器、
// 书签爬虫、极空间 Docker 面板抓项目图标）会拿到 404，只剩 SVG 的 <link> 可用。
// 极空间只认位图 favicon，所以根路径必须有一份 ICO。
func (s *Server) handleFaviconICO(w http.ResponseWriter, r *http.Request) {
	data, err := web.FS.ReadFile("static/favicon.ico")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

// render 先渲染到缓冲区，模板出错时还能干净地返回 500。
func (s *Server) render(w http.ResponseWriter, r *http.Request, page, templateName string, data any) {
	tpl, ok := s.pages[page]
	if !ok {
		s.log.Error("未注册的模板", "page", page)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.execute(w, r, tpl, templateName, data)
}

// renderFragment 渲染 HTML 片段（列表、阅读区、左栏）。
func (s *Server) renderFragment(w http.ResponseWriter, r *http.Request, templateName string, data any) {
	if s.fragments == nil {
		s.log.Error("片段模板未初始化")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.execute(w, r, s.fragments, templateName, data)
}

func (s *Server) execute(w http.ResponseWriter, r *http.Request, tpl *template.Template, templateName string, data any) {
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, templateName, data); err != nil {
		s.log.Error("渲染模板失败", "template", templateName, "err", err, "path", r.URL.Path)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 片段随筛选条件变化，且要能立刻反映未读数，不让浏览器缓存。
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, &buf); err != nil {
		s.log.Warn("写出响应失败", "path", r.URL.Path, "err", err)
	}
}

// templateFuncs 是全站模板可用的格式化函数。
var templateFuncs = template.FuncMap{
	"relTime": relTime,
	"initial": initial,
	"tone":    toneClass,
}

// relTime 把 RFC3339 时间渲染成「刚刚 / N 分钟前 / N 小时前 / N 天前 / 日期」。
//
// 入库时间一律 UTC，这里按服务进程时区换算后展示（容器默认 UTC，
// 因此只有跨零点的文章日期可能与浏览器时区差一天，见报告中的已知问题）。
func relTime(value string) string {
	t, err := store.ParseTime(value)
	if err != nil {
		return "未知时间"
	}

	diff := time.Since(t)
	switch {
	case diff < time.Minute:
		return "刚刚"
	case diff < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(diff.Hours()))
	case diff < 7*24*time.Hour:
		return fmt.Sprintf("%d 天前", int(diff.Hours()/24))
	default:
		return t.Local().Format("2006-01-02")
	}
}

// initial 取标题首字符做 favicon 占位色块（真正的 favicon 抓取是第 4 步）。
func initial(title string) string {
	for _, r := range title {
		if r == ' ' || r == '\t' || r == '\n' {
			continue
		}
		if r >= 'a' && r <= 'z' {
			return string(r - 32)
		}
		return string(r)
	}
	return "竹"
}

// toneClass 用标题哈希出一档色块，保证同一个源每次颜色相同。
func toneClass(seed string) string {
	sum := 0
	for _, b := range []byte(seed) {
		sum += int(b)
	}
	return fmt.Sprintf("tone-%d", sum%5)
}
