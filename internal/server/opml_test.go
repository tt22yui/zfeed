package server

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// getOPML 打一次 GET /api/opml（导出）。
func getOPML(t *testing.T, srv *Server) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/opml", nil))
	return rec
}

// postOPML 导入一段 OPML 文本。走的是前端同一条路径：JSON + {"opml": "..."}。
func postOPML(t *testing.T, srv *Server, opmlText string) *httptest.ResponseRecorder {
	t.Helper()

	body, err := json.Marshal(map[string]string{"opml": opmlText})
	if err != nil {
		t.Fatalf("构造请求体失败: %v", err)
	}
	return doWrite(t, srv, http.MethodPost, "/api/opml", string(body))
}

// mustParseOPML 把导出结果解析回来，顺带钉住「导出的一定是合法 OPML」。
func mustParseOPML(t *testing.T, raw []byte) opmlDocument {
	t.Helper()

	var doc opmlDocument
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("导出的内容无法被解析回来: %v\n%s", err, raw)
	}
	return doc
}

// findOutline 按 text 找一层里的 outline。
func findOutline(outlines []opmlOutline, text string) (opmlOutline, bool) {
	for _, o := range outlines {
		if o.displayName() == text {
			return o, true
		}
	}
	return opmlOutline{}, false
}

// TestExportOPML 覆盖导出的形状：head 有 title/dateCreated、分组是嵌套 outline、
// 未分组源在 body 顶层、响应头是「下载一个 .opml 文件」。
func TestExportOPML(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	tech, err := st.CreateFolder(ctx, "技术")
	if err != nil {
		t.Fatalf("创建分组失败: %v", err)
	}
	// 标题里带 & 与尖括号：手拼 XML 一定会在这里翻车，用 encoding/xml 才不会。
	const trickyTitle = "带 & 和 <尖括号> 的标题"
	grouped := mustCreateSettingsFeed(t, st, "https://example.com/feed?a=1&b=2", trickyTitle)
	if _, err := st.UpdateFeed(ctx, grouped.ID, store.FeedUpdate{FolderID: &tech.ID}); err != nil {
		t.Fatalf("把源挂到分组失败: %v", err)
	}
	loose := mustCreateSettingsFeed(t, st, "https://loose.example.com/rss.xml", "散源")

	rec := getOPML(t, srv)
	if rec.Code != http.StatusOK {
		t.Fatalf("导出应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	if got := rec.Header().Get("Content-Type"); got != "text/x-opml; charset=utf-8" {
		t.Fatalf("Content-Type 应为 text/x-opml，实际 %q", got)
	}
	disposition := rec.Header().Get("Content-Disposition")
	if !strings.Contains(disposition, "attachment") || !strings.Contains(disposition, ".opml") {
		t.Fatalf("Content-Disposition 应声明下载 .opml，实际 %q", disposition)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control 应为 no-store，实际 %q", got)
	}

	doc := mustParseOPML(t, rec.Body.Bytes())
	if strings.TrimSpace(doc.Head.Title) == "" {
		t.Fatal("head 里应有 title")
	}
	if strings.TrimSpace(doc.Head.DateCreated) == "" {
		t.Fatal("head 里应有 dateCreated")
	}

	group, ok := findOutline(doc.Body.Outlines, "技术")
	if !ok {
		t.Fatalf("body 顶层应有「技术」分组，实际 %+v", doc.Body.Outlines)
	}
	if len(group.Outlines) != 1 {
		t.Fatalf("「技术」分组应有 1 个源，实际 %d", len(group.Outlines))
	}
	if got := group.Outlines[0].XMLURL; got != grouped.URL {
		t.Fatalf("组内源的 xmlUrl 应为 %q，实际 %q", grouped.URL, got)
	}
	// title 里的特殊字符必须原样还原（说明走了转义而不是被吃掉）。
	if got := group.Outlines[0].Text; got != trickyTitle {
		t.Fatalf("标题应原样保留，实际 %q", got)
	}
	// 没有 site_url 时不该输出 htmlUrl。
	if got := group.Outlines[0].HTMLURL; got != "" {
		t.Fatalf("site_url 为空时不该输出 htmlUrl，实际 %q", got)
	}

	looseOutline, ok := findOutline(doc.Body.Outlines, "散源")
	if !ok {
		t.Fatalf("未分组的源应放在 body 顶层，实际 %+v", doc.Body.Outlines)
	}
	if looseOutline.XMLURL != loose.URL {
		t.Fatalf("未分组源的 xmlUrl 应为 %q，实际 %q", loose.URL, looseOutline.XMLURL)
	}
	if len(looseOutline.Outlines) != 0 {
		t.Fatal("源节点不该带子 outline")
	}
}

// TestOPMLRoundTrip 是这一组里最重要的一条：导出的文件必须能被自己导入，
// 且分组嵌套、标题、地址全部还原。
func TestOPMLRoundTrip(t *testing.T) {
	source, sourceStore := newSettingsTestServer(t)
	ctx := context.Background()

	tech, err := sourceStore.CreateFolder(ctx, "技术")
	if err != nil {
		t.Fatalf("创建分组失败: %v", err)
	}
	grouped := mustCreateSettingsFeed(t, sourceStore, "https://grouped.example.com/feed", "组内源")
	if _, err := sourceStore.UpdateFeed(ctx, grouped.ID, store.FeedUpdate{FolderID: &tech.ID}); err != nil {
		t.Fatalf("把源挂到分组失败: %v", err)
	}
	mustCreateSettingsFeed(t, sourceStore, "https://loose.example.com/rss.xml", "散源")

	exported := getOPML(t, source)
	if exported.Code != http.StatusOK {
		t.Fatalf("导出应 200，实际 %d", exported.Code)
	}

	target, targetStore := newSettingsTestServer(t)

	rec := postOPML(t, target, exported.Body.String())
	if rec.Code != http.StatusOK {
		t.Fatalf("导入应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"imported":2`, `"skipped":0`, `"failed":0`, `"folders":1`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("导入结果应包含 %q，实际 %s", want, rec.Body.String())
		}
	}

	feeds, err := targetStore.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("读取导入后的源失败: %v", err)
	}
	if len(feeds) != 2 {
		t.Fatalf("应导入 2 个源，实际 %d", len(feeds))
	}

	byURL := make(map[string]store.Feed, len(feeds))
	for _, f := range feeds {
		byURL[f.URL] = f
	}
	imported, ok := byURL["https://grouped.example.com/feed"]
	if !ok {
		t.Fatalf("组内源没有导入：%+v", byURL)
	}
	if imported.Title != "组内源" {
		t.Fatalf("标题应为「组内源」，实际 %q", imported.Title)
	}
	if imported.FolderID == nil {
		t.Fatal("组内源应带上分组")
	}
	if imported.IntervalMin != store.DefaultIntervalMin || imported.MaxEntries != store.DefaultMaxEntries {
		t.Fatalf("间隔与上限应取默认值，实际 %d / %d", imported.IntervalMin, imported.MaxEntries)
	}

	loose, ok := byURL["https://loose.example.com/rss.xml"]
	if !ok {
		t.Fatalf("散源没有导入：%+v", byURL)
	}
	if loose.FolderID != nil {
		t.Fatal("散源不该被塞进分组")
	}

	// 分组名要对上（而不是建了一个叫别的名字的组）。
	folders, err := targetStore.ListFolders(ctx)
	if err != nil {
		t.Fatalf("读取导入后的分组失败: %v", err)
	}
	if len(folders) != 1 || folders[0].Name != "技术" {
		t.Fatalf("应只建一个名为「技术」的分组，实际 %+v", folders)
	}
	if folders[0].ID != *imported.FolderID {
		t.Fatal("源挂的分组不是导入时建的那个")
	}

	// 再导一次同样的文件：全部计入跳过，不会重复建源也不会重复建组。
	again := postOPML(t, target, exported.Body.String())
	if again.Code != http.StatusOK {
		t.Fatalf("重复导入应 200，实际 %d", again.Code)
	}
	for _, want := range []string{`"imported":0`, `"skipped":2`, `"folders":0`} {
		if !strings.Contains(again.Body.String(), want) {
			t.Fatalf("重复导入应包含 %q，实际 %s", want, again.Body.String())
		}
	}
}

// TestImportOPMLFillsSiteURL 盯住「htmlUrl 缺失时用 feed 地址的源站兜底」这条。
//
// 为什么这条值得单独钉：feeds.site_url 是抓 favicon 的唯一输入，空着
// （ensureFavicon 的 parseWebURL("") 直接返回）这个源就永远没图标，手动刷新也补不上。
// 而现实里大量导出工具只写 xmlUrl、不写 htmlUrl，导入是唯一会漏 site_url 的入口。
func TestImportOPMLFillsSiteURL(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	opmlText := `<?xml version="1.0"?>
<opml version="2.0"><head><title>t</title></head><body>
  <outline type="rss" text="只有 xmlUrl" xmlUrl="https://example.com/feed"/>
  <outline type="rss" text="只有 xmlUrl 且带端口" xmlUrl="http://example.com:8080/rss.xml"/>
  <outline type="rss" text="带 htmlUrl" xmlUrl="https://feed.example.net/atom.xml" htmlUrl="https://www.example.org/blog"/>
  <outline type="rss" text="htmlUrl 非法" xmlUrl="https://bad.example.net/rss.xml" htmlUrl="ftp://bad.example.net/"/>
</body></opml>`

	rec := postOPML(t, srv, opmlText)
	if rec.Code != http.StatusOK {
		t.Fatalf("导入应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"imported":4`, `"failed":0`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("导入结果应包含 %q，实际 %s", want, rec.Body.String())
		}
	}

	feeds, err := st.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("读取导入后的源失败: %v", err)
	}
	byURL := make(map[string]store.Feed, len(feeds))
	for _, f := range feeds {
		byURL[f.URL] = f
	}

	cases := []struct {
		feedURL string
		want    string
		why     string
	}{
		{
			// 关键：只取 origin，/feed 不能带进 site_url。
			feedURL: "https://example.com/feed",
			want:    "https://example.com",
			why:     "没有 htmlUrl 时应回落到源站根（不带 feed 路径）",
		},
		{
			feedURL: "http://example.com:8080/rss.xml",
			want:    "http://example.com:8080",
			why:     "回落要保留端口与 http scheme，不能一律改写成 https",
		},
		{
			// 关键：合法的 htmlUrl 不能被兜底覆盖。
			feedURL: "https://feed.example.net/atom.xml",
			want:    "https://www.example.org/blog",
			why:     "htmlUrl 合法时原样保留，连路径也不删",
		},
		{
			feedURL: "https://bad.example.net/rss.xml",
			want:    "https://bad.example.net",
			why:     "htmlUrl 非法（ftp）时同样回落，而不是留空",
		},
	}

	for _, c := range cases {
		t.Run(c.feedURL, func(t *testing.T) {
			created, ok := byURL[c.feedURL]
			if !ok {
				t.Fatalf("源 %q 没有导入：%+v", c.feedURL, byURL)
			}
			// 按 team 约定直接读库里的那一行，而不是用导入时的中间结果。
			stored, err := st.GetFeed(ctx, created.ID)
			if err != nil {
				t.Fatalf("读取订阅源 %d 失败: %v", created.ID, err)
			}
			if stored.SiteURL != c.want {
				t.Fatalf("%s：site_url 应为 %q，实际 %q", c.why, c.want, stored.SiteURL)
			}
		})
	}
}

// TestImportOPMLReusesExistingFolder 盯住「分组按名字复用、大小写不敏感」：
// 已经有一个「技术」时，导入里的「技术」与「技术 」（含尾随空格）都该复用它。
func TestImportOPMLReusesExistingFolder(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ctx := context.Background()

	existing, err := st.CreateFolder(ctx, "Tech")
	if err != nil {
		t.Fatalf("创建分组失败: %v", err)
	}

	opmlText := `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0"><head><title>t</title></head><body>
  <outline text="tech">
    <outline type="rss" text="A" xmlUrl="https://a.example.com/feed"/>
  </outline>
  <outline text=" Tech ">
    <outline type="rss" text="B" xmlUrl="https://b.example.com/feed"/>
  </outline>
</body></opml>`

	rec := postOPML(t, srv, opmlText)
	if rec.Code != http.StatusOK {
		t.Fatalf("导入应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"folders":0`) {
		t.Fatalf("大小写不同 / 带空格的分组名不该新建分组，实际 %s", rec.Body.String())
	}

	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("读取分组失败: %v", err)
	}
	if len(folders) != 1 {
		t.Fatalf("应仍只有 1 个分组，实际 %+v", folders)
	}

	feeds, err := st.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	if len(feeds) != 2 {
		t.Fatalf("应导入 2 个源，实际 %d", len(feeds))
	}
	for _, f := range feeds {
		if f.FolderID == nil || *f.FolderID != existing.ID {
			t.Fatalf("源 %q 应挂在已有分组 %d 上，实际 %v", f.URL, existing.ID, f.FolderID)
		}
	}
}

// TestImportOPMLNormalizesURL 覆盖三个真实世界的脏数据：
// 小写属性名 xmlurl、裸域名（无 scheme）、以及一个非法协议。
func TestImportOPMLNormalizesURL(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	opmlText := `<?xml version="1.0"?>
<opml version="2.0"><head><title>t</title></head><body>
  <outline type="rss" text="小写属性" xmlurl="https://lower.example.com/feed"/>
  <outline type="rss" text="" xmlUrl="bare.example.com/rss"/>
  <outline type="rss" text="非法协议" xmlUrl="ftp://files.example.com/feed"/>
</body></opml>`

	rec := postOPML(t, srv, opmlText)
	if rec.Code != http.StatusOK {
		t.Fatalf("导入应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"imported":2`, `"failed":1`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("导入结果应包含 %q，实际 %s", want, rec.Body.String())
		}
	}

	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	byURL := make(map[string]store.Feed, len(feeds))
	for _, f := range feeds {
		byURL[f.URL] = f
	}
	if _, ok := byURL["https://lower.example.com/feed"]; !ok {
		t.Fatalf("小写 xmlurl 没被识别：%+v", byURL)
	}
	bare, ok := byURL["https://bare.example.com/rss"]
	if !ok {
		t.Fatalf("裸域名应补上 https://：%+v", byURL)
	}
	if bare.Title != "bare.example.com" {
		t.Fatalf("标题为空时应回落到域名，实际 %q", bare.Title)
	}
}

// TestImportOPMLRejectsBadInput 覆盖三种 400：空内容、非 OPML 根元素、超上限。
func TestImportOPMLRejectsBadInput(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	cases := []struct {
		name     string
		opmlText string
		wantCode string
	}{
		{"空内容", "   ", "empty_opml"},
		{"根元素不是 opml", `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`, "invalid_opml"},
		{"根本不是 XML", "this is not xml at all", "invalid_opml"},
		{"合法的 OPML 但一个源都没有", `<?xml version="1.0"?><opml version="2.0"><head></head><body></body></opml>`, "empty_opml"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := postOPML(t, srv, c.opmlText)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("应 400，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.wantCode) {
				t.Fatalf("错误码应为 %q，实际 %s", c.wantCode, rec.Body.String())
			}
		})
	}
}

// TestImportOPMLTooManyFeeds 确认源数上限在**写入之前**生效：
// 中途才发现超限会留下「报错了但源多出来一半」。
func TestImportOPMLTooManyFeeds(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><opml version="2.0"><head></head><body>`)
	for i := 0; i <= maxOPMLFeeds; i++ { // 多一个，正好越界
		b.WriteString(`<outline type="rss" text="f" xmlUrl="https://example.com/`)
		b.WriteString(itoa(int64(i)))
		b.WriteString(`"/>`)
	}
	b.WriteString(`</body></opml>`)

	rec := postOPML(t, srv, b.String())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("超过上限应 400，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "too_many_feeds") {
		t.Fatalf("错误码应为 too_many_feeds，实际 %s", rec.Body.String())
	}

	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	if len(feeds) != 0 {
		t.Fatalf("超上限时一个源都不该入库，实际 %d 个", len(feeds))
	}
}

// TestImportOPMLBodyTooLarge 确认 5MB 上限真的生效（而不是被 64KB 那个常量误伤）。
func TestImportOPMLBodyTooLarge(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	// 用一段合法的 JSON 前缀 + 超长填充，确保被拒的原因是大小而不是 JSON 语法。
	body := `{"opml":"` + strings.Repeat("x", maxOPMLBody) + `"}`
	rec := doWrite(t, srv, http.MethodPost, "/api/opml", body)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超过 5MB 应 413，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "opml_too_large") {
		t.Fatalf("错误码应为 opml_too_large，实际 %s", rec.Body.String())
	}
}
