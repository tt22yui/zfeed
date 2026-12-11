package server

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tt22yui/zfeed/internal/store"
)

const (
	// maxOPMLBody 是导入请求体（JSON 里那段 OPML 文本）的上限 5MB。
	//
	// 单独一个常量、**不复用** maxJSONBody（64KB）：写接口那 64KB 是按「几十字节的
	// 一个 JSON 开关」定的，而 OPML 天生是「几百上千个源」的量级，64KB 连一个
	// 中等规模的导出文件都装不下。
	maxOPMLBody = 5 << 20

	// maxOPMLFeeds 是单次导入的源数上限。
	//
	// 这不是留给正常用户的：一个人手订的源是几十上百个，2000 已经很宽；
	// 它的作用是挡住「一个几百 MB 的生成文件把库灌满」这类事故。
	maxOPMLFeeds = 2000

	// opmlExportTimeout / opmlImportTimeout 是两条路径的总预算。
	//
	// 导入**不联网**（不同步抓取，新源的 next_fetch_at 留空交给调度器），
	// 全是本地 INSERT，60s 已经非常宽裕。
	opmlExportTimeout = 10 * time.Second
	opmlImportTimeout = 60 * time.Second
)

// opmlDocument 是 OPML 2.0 的最小可用形状：head + body，body 下是递归的 outline。
//
// topline 没有 title 之类的扩展字段是刻意的：导入只认标准那几项，
// 导出也只写标准那几项，别让「我们自己的私有属性」污染给别人的文件。
type opmlDocument struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    opmlHead `xml:"head"`
	Body    opmlBody `xml:"body"`
}

type opmlHead struct {
	Title       string `xml:"title"`
	DateCreated string `xml:"dateCreated"`
}

type opmlBody struct {
	Outlines []opmlOutline `xml:"outline"`
}

// opmlOutline 既表示分组也表示订阅源：有 xmlUrl 的是源，没有的是分组名。
//
// xmlUrl / htmlUrl 各留两个字段（XMLURL 与 XMLURLLower），是因为 encoding/xml
// 的属性名匹配**区分大小写**，而现实里的导出工具并不统一：有的写 xmlUrl
// （OPML 2.0 规范），有的写 xmlurl。一个字段接不住两种写法。
// 导出时只填规范写法那个，另一个带 omitempty，不会重复输出。
type opmlOutline struct {
	Text  string `xml:"text,attr"`
	Title string `xml:"title,attr,omitempty"`
	Type  string `xml:"type,attr,omitempty"`

	XMLURL       string        `xml:"xmlUrl,attr,omitempty"`
	XMLURLLower  string        `xml:"xmlurl,attr,omitempty"`
	HTMLURL      string        `xml:"htmlUrl,attr,omitempty"`
	HTMLURLLower string        `xml:"htmlurl,attr,omitempty"`
	Outlines     []opmlOutline `xml:"outline,omitempty"`
}

// feedURL 返回 outline 里的订阅地址（兼容两种大小写写法），空表示这是分组。
func (o opmlOutline) feedURL() string {
	if v := strings.TrimSpace(o.XMLURL); v != "" {
		return v
	}
	return strings.TrimSpace(o.XMLURLLower)
}

// siteURL 返回 outline 里的站点地址（兼容两种大小写写法），可能为空。
func (o opmlOutline) siteURL() string {
	if v := strings.TrimSpace(o.HTMLURL); v != "" {
		return v
	}
	return strings.TrimSpace(o.HTMLURLLower)
}

// displayName 取 outline 的显示名：text 优先，其次 title。
//
// 两个都要认：规范里 text 是必填、title 可选，但反过来写（只有 title）的
// 导出文件在真实世界同样常见。
func (o opmlOutline) displayName() string {
	if v := strings.TrimSpace(o.Text); v != "" {
		return v
	}
	return strings.TrimSpace(o.Title)
}

// handleExportOPML 导出全部订阅源为 OPML 2.0（PLAN §6 `GET /api/opml`）。
//
// 分组用嵌套 outline 表达、未分组源放在 body 顶层，这是所有阅读器都认的形状。
// 用 encoding/xml 生成而不是手拼字符串：站点标题里带 `&`、`<`、引号是常态，
// 手拼一定会漏转义。
func (s *Server) handleExportOPML(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), opmlExportTimeout)
	defer cancel()

	feeds, err := s.store.ListFeeds(ctx)
	if err != nil {
		s.log.Error("导出 OPML 时读取订阅源失败", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	folders, err := s.store.ListFolders(ctx)
	if err != nil {
		s.log.Error("导出 OPML 时读取分组失败", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	byFolder := make(map[int64][]opmlOutline, len(folders))
	ungrouped := make([]opmlOutline, 0, len(feeds))
	for _, f := range feeds {
		outline := newFeedOutline(f)
		if f.FolderID != nil && *f.FolderID > 0 {
			byFolder[*f.FolderID] = append(byFolder[*f.FolderID], outline)
			continue
		}
		ungrouped = append(ungrouped, outline)
	}

	outlines := make([]opmlOutline, 0, len(folders)+len(ungrouped))
	for _, folder := range folders {
		// 空分组也导出：分组本身是用户手建的结构，导回别的阅读器时应该还在。
		outlines = append(outlines, opmlOutline{
			Text:     folder.Name,
			Title:    folder.Name,
			Outlines: byFolder[folder.ID],
		})
	}
	outlines = append(outlines, ungrouped...)

	doc := opmlDocument{
		Version: "2.0",
		Head: opmlHead{
			Title: "竹简 zfeed 订阅源",
			// OPML 规范的 dateCreated 是 RFC 822 风格时间，按 UTC 写。
			DateCreated: time.Now().UTC().Format(time.RFC1123),
		},
		Body: opmlBody{Outlines: outlines},
	}

	payload, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		s.log.Error("生成 OPML 失败", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="%s"`, opmlFileName(time.Now())))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, xml.Header)
	_, _ = w.Write(payload)
	_, _ = io.WriteString(w, "\n")
}

// opmlFileName 给出导出文件名：zfeed-feeds-YYYYMMDD.opml（按服务进程本地时区取日期）。
func opmlFileName(now time.Time) string {
	return "zfeed-feeds-" + now.Format("20060102") + ".opml"
}

// newFeedOutline 把一个订阅源转成 OPML outline。
func newFeedOutline(f store.Feed) opmlOutline {
	title := strings.TrimSpace(f.Title)
	if title == "" {
		// 标题允许为空（解析不出标题的源），但 outline 的 text 是必填项，
		// 空着导出会在别的阅读器里显示成一行空白。
		title = f.URL
	}
	return opmlOutline{
		Type:    "rss",
		Text:    title,
		Title:   title,
		XMLURL:  f.URL,
		HTMLURL: strings.TrimSpace(f.SiteURL),
	}
}

// handleImportOPML 导入 OPML（PLAN §6 `POST /api/opml`，body 为 {"opml": "<xml…>"}）。
//
// 请求体是 JSON 而不是 multipart：csrfGuard 只放行 application/json（跨站表单
// 发不出这个类型），前端用 FileReader 把文件读成文本再塞进 JSON 即可，
// 这样「写接口一律 JSON」这条约定不会因为一个导入功能破出例外。
//
// **不同步抓取**：导入只写 feeds 表，next_fetch_at 留空，调度器一分钟内会捡起来
// （见 internal/store/trim.go 的 DueFeeds 注释）。一次导入 1000 个源要是同步抓，
// 这个请求会跑几十分钟，而且会把别人的站点瞬间打一顿。
func (s *Server) handleImportOPML(w http.ResponseWriter, r *http.Request) {
	// 单独读一遍再拆 JSON：decodeJSON 用的是 maxJSONBody（64KB），
	// 而这里必须允许到 5MB。多读 1 字节用来判断越界。
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxOPMLBody+1))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", "读取请求体失败")
		return
	}
	if len(raw) > maxOPMLBody {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "opml_too_large",
			fmt.Sprintf("OPML 文件超过 %dMB 上限", maxOPMLBody>>20))
		return
	}

	var req struct {
		OPML string `json:"opml"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", "请求体不是合法的 JSON")
		return
	}
	if strings.TrimSpace(req.OPML) == "" {
		writeAPIError(w, http.StatusBadRequest, "empty_opml", "OPML 内容为空")
		return
	}

	var doc opmlDocument
	if err := xml.Unmarshal([]byte(req.OPML), &doc); err != nil {
		// 根元素不对（比如误选了 RSS 文件或普通 XML）也会走到这里：
		// encoding/xml 会报 "expected element type <opml> but have <rss>"。
		writeAPIError(w, http.StatusBadRequest, "invalid_opml",
			"不是合法的 OPML 2.0 文件（根元素必须是 <opml>）")
		return
	}

	total := countOPMLFeeds(doc.Body.Outlines)
	if total > maxOPMLFeeds {
		writeAPIError(w, http.StatusBadRequest, "too_many_feeds",
			fmt.Sprintf("这个 OPML 里有 %d 个源，超过单次导入上限 %d", total, maxOPMLFeeds))
		return
	}
	if total == 0 {
		// 结构合法但一个源都没有：多半是选错了文件。比回「新增 0」更直白。
		writeAPIError(w, http.StatusBadRequest, "empty_opml", "这个 OPML 里没有任何订阅源")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), opmlImportTimeout)
	defer cancel()

	importer, err := newOPMLImporter(ctx, s)
	if err != nil {
		s.log.Error("导入 OPML 时读取现有分组失败", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取现有分组失败")
		return
	}
	importer.walk(doc.Body.Outlines, 0)

	s.log.Info("导入 OPML 完成",
		"imported", importer.stats.Imported,
		"skipped", importer.stats.Skipped,
		"failed", importer.stats.Failed,
		"folders", importer.stats.Folders)

	writeJSON(w, http.StatusOK, map[string]any{
		"imported": importer.stats.Imported,
		"skipped":  importer.stats.Skipped,
		"failed":   importer.stats.Failed,
		"folders":  importer.stats.Folders,
	})
}

// opmlImportStats 是一次导入的四个计数，直接就是响应体。
type opmlImportStats struct {
	Imported int
	Skipped  int
	Failed   int
	Folders  int
}

// opmlImporter 持有一次导入的可变状态。
//
// 抽成结构体而不是给 Server 加字段：导入是短暂、串行的操作，状态不该留在
// Server 上（并发导入会互相污染）。
type opmlImporter struct {
	srv *Server
	ctx context.Context

	// folderIDs 是「小写分组名 → 分组 id」的缓存。
	// 先装现有分组，本次新建的也写进来，所以同一个名字只会建一次。
	folderIDs map[string]int64

	stats opmlImportStats
}

// newOPMLImporter 预载现有分组，构造导入器。
func newOPMLImporter(ctx context.Context, s *Server) (*opmlImporter, error) {
	folders, err := s.store.ListFolders(ctx)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]int64, len(folders))
	for _, f := range folders {
		ids[strings.ToLower(strings.TrimSpace(f.Name))] = f.ID
	}
	return &opmlImporter{srv: s, ctx: ctx, folderIDs: ids}, nil
}

// walk 递归处理一层 outline，folderID 是这些 outline 所属的分组（0 = 未分组）。
//
// 「有 xmlUrl 的是源，没有的是分组」这条判定就是 OPML 的全部结构逻辑；
// 其余（大小写变体、text/title 二选一）都在 opmlOutline 的方法里。
func (im *opmlImporter) walk(outlines []opmlOutline, folderID int64) {
	for _, outline := range outlines {
		current := folderID

		if feedURL := outline.feedURL(); feedURL != "" {
			im.importFeed(feedURL, outline.siteURL(), outline.displayName(), folderID)
		} else if name := outline.displayName(); name != "" {
			if id := im.ensureFolder(name); id > 0 {
				current = id
			}
		}

		// 分组自己也可能带子 outline；源带子 outline（少见）时子项仍归父分组。
		if len(outline.Outlines) > 0 {
			im.walk(outline.Outlines, current)
		}
	}
}

// ensureFolder 按名字复用分组，没有才新建。返回 0 表示这个名字不可用（跳过）。
func (im *opmlImporter) ensureFolder(name string) int64 {
	clean := strings.TrimSpace(name)
	// 名字空或超长就跳过这一层：让它的子项落到上一层分组里，而不是整份文件失败。
	if clean == "" || utf8.RuneCountInString(clean) > store.MaxFolderNameLen {
		im.srv.log.Warn("导入 OPML 时跳过不合法的分组名", "name", clean)
		return 0
	}

	key := strings.ToLower(clean)
	if id, ok := im.folderIDs[key]; ok {
		return id
	}

	folder, err := im.srv.store.CreateFolder(im.ctx, clean)
	if err != nil {
		// 建分组失败不该中断整次导入：后面的源挂到未分组也还能用。
		im.srv.log.Warn("导入 OPML 时创建分组失败", "name", clean, "err", err)
		return 0
	}
	im.folderIDs[key] = folder.ID
	im.stats.Folders++
	return folder.ID
}

// importFeed 写入一个订阅源。重复地址计入 skipped，其他错误计入 failed，
// 两种都不中断整体导入。
//
// htmlURL 只用来填 feeds.site_url（抓 favicon 要用），缺失或非法都不影响入库：
// 少一个图标远比「这个源导不进来」轻。
func (im *opmlImporter) importFeed(rawURL, htmlURL, title string, folderID int64) {
	feedURL, err := normalizeFeedURL(rawURL)
	if err != nil {
		im.stats.Failed++
		im.srv.log.Debug("导入 OPML 时跳过非法地址", "url", rawURL, "err", err)
		return
	}

	feed := store.Feed{
		URL:         feedURL,
		Title:       strings.TrimSpace(title),
		IntervalMin: store.DefaultIntervalMin,
		MaxEntries:  store.DefaultMaxEntries,
	}
	// htmlUrl 合法就照用，缺失或非法才回落到 feed 地址的源站。
	//
	// 回落这一步不是锦上添花：ensureFavicon 第一行就是 parseWebURL(siteURL)，
	// 拿到空串直接返回，于是这类源永远没有图标，之后手动刷新也补不上
	// （refresh 分支同样只传 f.SiteURL）。而现实里大量导出工具根本不写 htmlUrl，
	// 导入正是唯一会漏掉 site_url 的入口——新建源走 feed 发现那条路是有值的。
	if siteURL, err := normalizeFeedURL(htmlURL); err == nil {
		feed.SiteURL = siteURL
	} else if origin := originOfFeedURL(feedURL); origin != "" {
		feed.SiteURL = origin
	}
	if feed.Title == "" {
		feed.Title = feedHostTitle(feedURL)
	}
	if folderID > 0 {
		id := folderID
		feed.FolderID = &id
	}

	if _, err := im.srv.store.CreateFeed(im.ctx, feed); err != nil {
		if errors.Is(err, store.ErrDuplicateFeed) {
			im.stats.Skipped++
			return
		}
		im.stats.Failed++
		im.srv.log.Warn("导入 OPML 的订阅源失败", "url", feedURL, "err", err)
		return
	}
	im.stats.Imported++
}

// originOfFeedURL 取订阅地址的源站根（scheme://host），用于 htmlUrl 缺失时兜底
// feeds.site_url。
//
// 只取 origin、**不带路径**：site_url 的语义是「站点首页」，favicon 抓取会在此基础上
// 拼 /favicon.ico；把 /feed 或 /rss.xml 留在里面，图标请求就会打到订阅地址上，
// 拿回一段 XML 自然抓不到图标。
// 调用方传进来的必须是已经 normalizeFeedURL 过的地址，那样 scheme 与 host 都已可信。
func originOfFeedURL(feedURL string) string {
	u, err := url.Parse(feedURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// normalizeFeedURL 规范化 OPML 里的地址：去空白、无 scheme 时补 https://、
// 只接受 http / https。
//
// 不补 https 的话 `example.com/feed` 这种写法会被 url.Parse 当成无 scheme 的相对
// 地址，存进库后调度器每次抓取都失败；而现实里确实有导出工具写裸域名。
func normalizeFeedURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errors.New("地址为空")
	}
	if !strings.Contains(value, "://") {
		value = "https://" + strings.TrimPrefix(value, "//")
	}

	u, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("地址格式不对")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("只支持 http / https 地址")
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("地址里缺少域名")
	}
	u.Scheme = scheme
	u.Fragment = ""
	return u.String(), nil
}

// feedHostTitle 是导入时的兜底标题：域名去掉 www.。
func feedHostTitle(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "未命名订阅源"
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

// countOPMLFeeds 数一遍 OPML 里有几个源，用于「导入前先判上限」。
//
// 先数再导：中途才发现超限的话，前半截已经落库了，
// 用户会看到「报错了但源多出来一半」这种最难受的中间态。
func countOPMLFeeds(outlines []opmlOutline) int {
	total := 0
	for _, outline := range outlines {
		if outline.feedURL() != "" {
			total++
		}
		total += countOPMLFeeds(outline.Outlines)
	}
	return total
}
