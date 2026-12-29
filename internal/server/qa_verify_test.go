package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// 本文件是 QA 独立验证：只钉本次改动的对外承诺（API 语义、设置页渲染、阅读区片段），
// 不复用工程师写的 fixture，也不用「页面里有这个词」当断言 —— 每条都尽量落到
// 一个能挡住真实回归的判据上（顺序、数量、与库里真值的一致性、禁用态）。

// ---------------------------------------------------------------------------
// 工具：从 HTML 里抠出一个带指定 data-action 的 <button>
// ---------------------------------------------------------------------------

// qaButton 取文档里第一个 data-action 等于 action 的 <button>…</button> 原文。
func qaButton(t *testing.T, html, action string) string {
	t.Helper()

	re := regexp.MustCompile(`(?s)<button[^>]*data-action="` + regexp.QuoteMeta(action) + `"[^>]*>.*?</button>`)
	m := re.FindString(html)
	if m == "" {
		t.Fatalf("页面里找不到 data-action=%q 的按钮", action)
	}
	return m
}

// qaCountAction 统计文档里 data-action 等于 action 的 <button> 个数。
func qaCountAction(html, action string) int {
	re := regexp.MustCompile(`<button[^>]*data-action="` + regexp.QuoteMeta(action) + `"`)
	return len(re.FindAllString(html, -1))
}

// ---------------------------------------------------------------------------
// B. 清理语义（HTTP 层）
// ---------------------------------------------------------------------------

// qaSeedStates 造一个源 + 四种状态各一篇，外加一篇额外的未星标未读，
// 让「删掉的篇数」与「星标篇数」不相等，避免两边写反了还能过。
// 返回 id 顺序：已读未星标、已读星标、未读未星标、未读星标、未读未星标（第二篇）。
func qaSeedStates(t *testing.T, st *store.Store) []int64 {
	t.Helper()
	ctx := context.Background()

	_, ids := mustFeedWithEntries(t, st, "https://example.com/qa-purge.xml", "QA 源", []store.Entry{
		mkEntry(0, "qa-read", "https://example.com/qa/0"),
		mkEntry(1, "qa-read-star", "https://example.com/qa/1"),
		mkEntry(2, "qa-unread", "https://example.com/qa/2"),
		mkEntry(3, "qa-unread-star", "https://example.com/qa/3"),
		mkEntry(4, "qa-unread-2", "https://example.com/qa/4"),
	})

	yes, no := true, false
	if _, err := st.UpdateEntryFlags(ctx, ids[0], &yes, &no); err != nil {
		t.Fatalf("标已读失败: %v", err)
	}
	if _, err := st.UpdateEntryFlags(ctx, ids[1], &yes, &yes); err != nil {
		t.Fatalf("标已读 + 星标失败: %v", err)
	}
	if _, err := st.UpdateEntryFlags(ctx, ids[3], &no, &yes); err != nil {
		t.Fatalf("标未读 + 星标失败: %v", err)
	}
	// ids[2] / ids[4] 保持未读未星标。
	return ids
}

// TestQAPurgeAPIUnstarredDeletesOnlyUnstarred 走一遍真实 HTTP 路径：
// 只删未星标（已读与未读都删），星标两篇与订阅源一行不动，deleted 是真值。
func TestQASrvPurgeAPIUnstarredDeletesOnlyUnstarred(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ids := qaSeedStates(t, st)
	ctx := context.Background()

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", `{"mode":"unstarred"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("purge 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodePurge(t, rec.Body.String()); got != 3 {
		t.Fatalf("deleted 应为 3（未星标三篇），实际 %d", got)
	}

	for _, id := range []int64{ids[0], ids[2], ids[4]} {
		if _, err := st.GetEntry(ctx, id); err == nil {
			t.Fatalf("未星标文章 %d 应被删除", id)
		}
	}
	for _, id := range []int64{ids[1], ids[3]} {
		if _, err := st.GetEntry(ctx, id); err != nil {
			t.Fatalf("星标文章 %d 必须保留: %v", id, err)
		}
	}

	counts, err := st.EntryCounts(ctx)
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	if counts.All != 2 || counts.Starred != 2 || counts.PurgeUnstarred != 0 {
		t.Fatalf("清空后应剩 all=2 starred=2 purge=0，实际 all=%d starred=%d purge=%d",
			counts.All, counts.Starred, counts.PurgeUnstarred)
	}

	feeds, err := st.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	if len(feeds) != 1 {
		t.Fatalf("清空不该删订阅源，实际剩 %d 个", len(feeds))
	}

	// 再打一次：删 0，不报错。前端靠 deleted==0 只提示、不重载。
	rec = doWrite(t, srv, http.MethodPost, "/api/entries/purge", `{"mode":"unstarred"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("重复 purge 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodePurge(t, rec.Body.String()); got != 0 {
		t.Fatalf("重复 purge 的 deleted 应为 0，实际 %d", got)
	}
}

// TestQAPurgeAPIInvalidModesDeleteNothing 非法 mode 必须 400 invalid_mode，
// 且**事后一行都没删**。逐个 mode 前后各查一次真实行数，而不是最后统一看一次：
// 中间某次偷偷删了两行，最后的总数也可能被后面的调用掩盖。
func TestQASrvPurgeAPIInvalidModesDeleteNothing(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	qaSeedStates(t, st)

	// 第一组：mode 是一个「认不出来的字符串」，必须 400 invalid_mode。
	bodies := []string{
		`{}`,                      // 字段缺失
		`{"mode":""}`,             // 空串
		`{"mode":"read"}`,         // 合并前的旧 mode
		`{"mode":"all"}`,          // 合并前的旧 mode
		`{"mode":"Read"}`,         // 大小写
		`{"mode":"ALL"}`,          // 大小写
		`{"mode":"unstarred "}`,   // 尾空格，不该被宽容
		`{"mode":"unstarred\n"}`,  // 换行
		`{"mode":"\u4e71\u7801"}`, // 乱码（中文）
		`{"mode":null}`,           // null 解到 string 是零值 ""，同样算非法
		`{"mode":"purge"}`,        // 看似合理但不存在
		`{"mode":"everyThing"}`,   // 乱造
	}
	// 第二组：mode 根本不是字符串 —— JSON 解码阶段就失败，按项目统一约定回
	// invalid_body（与其它接口一致）。要点同样是 400 + 一行不删。
	typeMismatch := []string{
		`{"mode":123}`,
		`{"mode":["unstarred"]}`,
		`{"mode":{"v":"unstarred"}}`,
		`{"mode":true}`,
	}

	cases := make([]struct{ body, wantCode string }, 0, len(bodies)+len(typeMismatch))
	for _, b := range bodies {
		cases = append(cases, struct{ body, wantCode string }{b, "invalid_mode"})
	}
	for _, b := range typeMismatch {
		cases = append(cases, struct{ body, wantCode string }{b, "invalid_body"})
	}

	for _, c := range cases {
		before := qaTotalRows(t, st)
		beforeStarred := qaStarredRows(t, st)

		rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", c.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s 应 400，实际 %d：%s", c.body, rec.Code, rec.Body.String())
		}
		var apiErr apiError
		if err := json.Unmarshal(rec.Body.Bytes(), &apiErr); err != nil {
			t.Fatalf("body=%s 的错误体解析失败: %v：%s", c.body, err, rec.Body.String())
		}
		if apiErr.Code != c.wantCode {
			t.Fatalf("body=%s 的错误码应为 %q，实际 %q", c.body, c.wantCode, apiErr.Code)
		}

		if after := qaTotalRows(t, st); after != before {
			t.Fatalf("body=%s 被拒后仍删了行：%d → %d", c.body, before, after)
		}
		if after := qaStarredRows(t, st); after != beforeStarred {
			t.Fatalf("body=%s 被拒后星标行数变了：%d → %d", c.body, beforeStarred, after)
		}
	}

	// 全部走完，五篇一篇不少。
	if got := qaTotalRows(t, st); got != 5 {
		t.Fatalf("非法 mode 一轮下来不该删任何文章，实际剩 %d 篇", got)
	}
}

// TestQAPurgeAPIEmptyDBReturnsZero 空库返回 deleted=0 而不是错误。
func TestQASrvPurgeAPIEmptyDBReturnsZero(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", `{"mode":"unstarred"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("空库 purge 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodePurge(t, rec.Body.String()); got != 0 {
		t.Fatalf("空库 deleted 应为 0，实际 %d", got)
	}
	if got := qaTotalRows(t, st); got != 0 {
		t.Fatalf("空库仍是 0 篇，实际 %d", got)
	}
}

// qaTotalRows / qaStarredRows 走 store 的 EntryCounts（两套真实聚合之一），
// 用于「一行都没删」的前后对比。
func qaTotalRows(t *testing.T, st *store.Store) int {
	t.Helper()
	c, err := st.EntryCounts(context.Background())
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	return c.All
}

func qaStarredRows(t *testing.T, st *store.Store) int {
	t.Helper()
	c, err := st.EntryCounts(context.Background())
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	return c.Starred
}

// ---------------------------------------------------------------------------
// C. 设置页渲染
// ---------------------------------------------------------------------------

// TestQASettingsPurgeButtonMatchesDB 钉住设置页那颗「清空」的一切对外特征：
// 只有一颗、两个 count 与库里真值一致、文案带篇数、dialog 与 settings.js 的选择器对得上。
func TestQASrvSettingsPurgeButtonMatchesDB(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	qaSeedStates(t, st) // 未星标 3 篇 / 星标 2 篇

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}

	// 1) 只剩一颗入口，旧入口全没了。
	if n := qaCountAction(html, "purge-unstarred"); n != 1 {
		t.Fatalf("页面里应有且只有 1 颗 data-action=purge-unstarred，实际 %d", n)
	}
	for _, gone := range []string{"purge-read", "purge-all", "purge-read-dialog", "purge-all-dialog", "处理已读"} {
		if strings.Contains(html, gone) {
			t.Fatalf("页面里不该再出现 %q", gone)
		}
	}

	// 2) 两个 data-* 与库中真值逐一对齐。
	btn := qaButton(t, html, "purge-unstarred")
	if got := qaAttr(t, btn, "data-purge-count"); got != "3" {
		t.Fatalf("data-purge-count 应为库中未星标数 3，实际 %q", got)
	}
	if got := qaAttr(t, btn, "data-starred-count"); got != "2" {
		t.Fatalf("data-starred-count 应为库中星标数 2，实际 %q", got)
	}

	// 3) 文案带真实篇数（「清空 N 篇」），不是写死的 N。
	if !strings.Contains(btn, "清空 3 篇") {
		t.Fatalf("按钮文案应为「清空 3 篇」，实际：%s", btn)
	}

	// 4) 有可删的东西时不该 disabled。
	if strings.Contains(btn, "disabled") {
		t.Fatalf("未星标 3 篇时按钮不该禁用：%s", btn)
	}

	// 5) 危险色 + 类型：这是一次不可撤销的整库删除，必须是 btn-danger。
	if !strings.Contains(btn, "btn-danger") {
		t.Fatalf("清空按钮应带 btn-danger：%s", btn)
	}
	if !strings.Contains(btn, `type="button"`) {
		t.Fatalf("清空按钮应是 type=button，避免在 form 里被当提交：%s", btn)
	}

	// 6) dialog 与按钮都在，且 settings.js 的三个 data-action 选择器都能命中。
	if !strings.Contains(html, `id="purge-dialog"`) {
		t.Fatal("页面里缺 #purge-dialog")
	}
	if !strings.Contains(html, `id="purge-text"`) {
		t.Fatal("页面里缺 #purge-text")
	}
	if n := qaCountAction(html, "confirm-purge"); n != 1 {
		t.Fatalf("dialog 里应有 1 颗 confirm-purge，实际 %d", n)
	}
	if n := qaCountAction(html, "cancel-purge"); n != 1 {
		t.Fatalf("dialog 里应有 1 颗 cancel-purge，实际 %d", n)
	}

	// 7) dialog 的服务端默认文案也按同一口径（未星标篇数 / 星标保留篇数），
	//    JS 未加载时用户看到的仍然是对的。
	text := qaTextContent(t, html, "purge-text")
	for _, want := range []string{"3 篇", "2 篇", "不可撤销"} {
		if !strings.Contains(text, want) {
			t.Fatalf("确认框默认文案应含 %q，实际：%s", want, text)
		}
	}
}

// TestQASettingsPurgeButtonDisabledWhenNothingToDelete N=0 时按钮必须 disabled：
// 没有可删的东西还让人点开一个只报 0 的确认框，是纯噪音。
func TestQASrvSettingsPurgeButtonDisabledWhenNothingToDelete(t *testing.T) {
	srv, _ := newSettingsTestServer(t) // 空库

	_, html := getSettings(t, srv)
	btn := qaButton(t, html, "purge-unstarred")

	if !strings.Contains(btn, "disabled") {
		t.Fatalf("空库时清空按钮必须 disabled：%s", btn)
	}
	if got := qaAttr(t, btn, "data-purge-count"); got != "0" {
		t.Fatalf("空库时 data-purge-count 应为 0，实际 %q", got)
	}
	if !strings.Contains(btn, "清空 0 篇") {
		t.Fatalf("空库时按钮文案应为「清空 0 篇」，实际：%s", btn)
	}

	// 全星标也是「没东西可删」：N=0，同样 disabled，且 M 就是全部篇数。
	srv2, st2 := newSettingsTestServer(t)
	qaAllStarred(t, st2)
	_, html2 := getSettings(t, srv2)
	btn2 := qaButton(t, html2, "purge-unstarred")
	if !strings.Contains(btn2, "disabled") {
		t.Fatalf("全星标时清空按钮必须 disabled：%s", btn2)
	}
	if got := qaAttr(t, btn2, "data-starred-count"); got != "2" {
		t.Fatalf("全星标时 data-starred-count 应为 2，实际 %q", got)
	}
}

// qaAllStarred 造两篇都加星标的文章。
func qaAllStarred(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()

	_, ids := mustFeedWithEntries(t, st, "https://example.com/qa-allstar.xml", "全星标源", []store.Entry{
		mkEntry(0, "qa-s1", "https://example.com/qa/s1"),
		mkEntry(1, "qa-s2", "https://example.com/qa/s2"),
	})
	yes := true
	for _, id := range ids {
		if _, err := st.UpdateEntryFlags(ctx, id, &yes, &yes); err != nil {
			t.Fatalf("加星标失败: %v", err)
		}
	}
}

// TestQASettingsNoInlineHandlersOrStyles CSP 是 script-src/style-src 'self'：
// 设置页不能出现内联处理器或内联 style，否则被浏览器直接拦掉（静默失效）。
func TestQASrvSettingsNoInlineHandlersOrStyles(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	qaSeedStates(t, st)

	rec := httptestGet(t, srv, "/settings")
	html := rec.Body.String()

	for _, bad := range []string{"onclick=", "onchange=", "onsubmit=", `style="`} {
		if strings.Contains(html, bad) {
			t.Fatalf("设置页出现 %q，会被 CSP 直接拦掉", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// D. 阅读区片段渲染
// ---------------------------------------------------------------------------

// TestQAReaderImagesTogglePlacementAndShape 钉住工具条图片开关的位置与形状：
// 在「原文」之前；不带 aria-pressed；两个图标常驻；有 .tool-label；
// 且「抓取全文」按钮已经删掉（自动展开是固定行为，不留重复的手动入口）。
func TestQASrvReaderImagesTogglePlacementAndShape(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ids := qaSeedStates(t, st)
	entryID := ids[0]

	rec := httptestGet(t, srv, "/partials/reader/"+qaITOAE(entryID))
	if rec.Code != http.StatusOK {
		t.Fatalf("/partials/reader/%d 应 200，实际 %d", entryID, rec.Code)
	}
	html := rec.Body.String()

	// 0) 工具条里不该再有「抓取全文」按钮。
	if strings.Contains(html, `data-action="fetch-content"`) {
		t.Fatalf("阅读区不应再有「抓取全文」按钮：自动展开全文已是固定行为")
	}

	// 1) 顺序：toggle-images < 原文。
	imagesAt := strings.Index(html, `data-action="toggle-images"`)
	sourceAt := strings.Index(html, `title="在新标签页打开原文"`)
	if imagesAt < 0 || sourceAt < 0 {
		t.Fatalf("工具条两颗按钮缺一：images=%d source=%d", imagesAt, sourceAt)
	}
	if !(imagesAt < sourceAt) {
		t.Fatalf("图片开关必须在「原文」之前（位置 %d / %d）", imagesAt, sourceAt)
	}

	btn := qaButton(t, html, "toggle-images")

	// 2) 刻意不带 aria-pressed：文案是动作（关闭图片 / 加载图片），不是状态。
	if strings.Contains(btn, "aria-pressed") {
		t.Fatalf("图片开关不许带 aria-pressed（动作式文案）：%s", btn)
	}

	// 3) 两个图标常驻 DOM + 一个 .tool-label，服务端先渲染「关闭图片」。
	if n := strings.Count(btn, "<svg"); n != 2 {
		t.Fatalf("图片开关应含 2 个 SVG（显示态 + 隐藏态），实际 %d", n)
	}
	for _, want := range []string{"tool-img-show", "tool-img-hide", `class="tool-label"`, "关闭图片"} {
		if !strings.Contains(btn, want) {
			t.Fatalf("图片开关缺 %q：%s", want, btn)
		}
	}

	// 4) 图标 aria-hidden，且两个 SVG 各自 aria-hidden（读屏不该念出两个图标）。
	if n := strings.Count(btn, `aria-hidden="true"`); n != 2 {
		t.Fatalf("两个 SVG 都应 aria-hidden=true，实际 %d 处", n)
	}

	// 5) CSP：不许内联 style / 内联处理器 / 内联脚本。
	for _, bad := range []string{`style="`, "onclick=", "<script"} {
		if strings.Contains(btn, bad) {
			t.Fatalf("图片开关里出现 %q，会被 CSP 拦掉", bad)
		}
	}
	for _, bad := range []string{`style="`, "onclick="} {
		if strings.Contains(html, bad) {
			t.Fatalf("阅读区片段里出现 %q，会被 CSP 拦掉", bad)
		}
	}
}

// TestQAAppJSImagesToggleWiring 守住 app.js 侧的四件事：
//  1. syncArticleTools 真的调到 syncImagesButton（漏了这一行，首屏文案就永远是「关闭图片」）；
//  2. 点击分派里有 case "toggle-images"（漏了这颗按钮就是死的）；
//  3. 默认值只读 <html> 上的 no-images class，不再碰 localStorage（无图模式已挪到服务端）；
//  4. bfcache 恢复时会向 /api/settings/no-images 对一次真值。
func TestQASrvAppJSImagesToggleWiring(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := httptestGet(t, srv, "/static/app.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("/static/app.js 应 200，实际 %d", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	js := string(body)

	// syncArticleTools 的函数体里必须出现 syncImagesButton(article)。
	syncBody := qaFuncBody(t, js, "function syncArticleTools()")
	if !strings.Contains(syncBody, "syncImagesButton(article)") {
		t.Fatalf("syncArticleTools 没调到 syncImagesButton，首屏文案不会跟随无图模式：%s", syncBody)
	}

	if !strings.Contains(js, `case "toggle-images":`) {
		t.Fatal(`app.js 的点击分派里缺 case "toggle-images"，那颗按钮点了不会有反应`)
	}
	if !strings.Contains(js, "toggleArticleImages(trigger)") {
		t.Fatal("case toggle-images 里没调 toggleArticleImages(trigger)")
	}

	// 默认值只认服务端渲染的 class：缺了这一行，工具条文案会永远以为「有图」。
	imagesBody := qaFuncBody(t, js, "function imagesHiddenByDefault()")
	if !strings.Contains(imagesBody, `classList.contains("no-images")`) {
		t.Fatalf("imagesHiddenByDefault 应读取 <html> 上的 no-images class：%s", imagesBody)
	}

	// 无图模式已存服务端：前端不许再读写 localStorage 的 zfeed.noImages。
	if strings.Contains(js, "zfeed.noImages") {
		t.Fatal("app.js 里还残留 zfeed.noImages：无图模式已改存服务端，前端不该再碰本地存储")
	}
	for _, writer := range []string{"setItem", "removeItem"} {
		if regexp.MustCompile(regexp.QuoteMeta(writer) + `\([^)]*noImages`).MatchString(js) {
			t.Fatalf("app.js 里出现了 %s(...noImages…)：无图模式不许写 localStorage", writer)
		}
	}

	// bfcache 恢复时对真值：读接口路径与字段名必须与服务端一致，否则返回「改了没生效」。
	if !strings.Contains(js, `fetch("/api/settings/no-images"`) {
		t.Fatal(`app.js 的 pageshow 恢复逻辑应请求 /api/settings/no-images`)
	}
	if !strings.Contains(js, "data.noImages === true") {
		t.Fatal("app.js 解析 /api/settings/no-images 时应读 data.noImages（字段名与服务端对齐）")
	}

	// 覆盖的类名必须与 app.css 完全一致，拼错一个字就是「点了没反应」。
	for _, class := range []string{"images-force-show", "images-force-hide"} {
		if !strings.Contains(js, class) {
			t.Fatalf("app.js 里缺覆盖 class %q", class)
		}
	}
}

// TestQACSSImagesOverrideSpecificity 守住「无图模式开着时临时看图」这条 CSS 覆盖。
//
// 这是一条纯静态断言，但挡的是最容易被无声破坏的东西：
// 覆盖规则的权重必须高于全局隐藏规则的权重，且两条都必须带 !important，
// 否则表现为「点一下没反应」，而代码看起来完全正常。
func TestQASrvCSSImagesOverrideSpecificity(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := httptestGet(t, srv, "/static/app.css")
	if rec.Code != http.StatusOK {
		t.Fatalf("/static/app.css 应 200，实际 %d", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("读取 app.css 失败: %v", err)
	}
	css := string(body)

	show := `html.no-images .article.images-force-show .article-body img`
	hide := `.article.images-force-hide .article-body img`
	for _, rule := range []struct {
		name string
		text string
		decl string
	}{
		{"无图模式开着时临时显示", show, "display: block !important"},
		{"默认有图时临时隐藏", hide, "display: none !important"},
	} {
		idx := strings.Index(css, rule.text)
		if idx < 0 {
			t.Fatalf("app.css 里缺覆盖规则 %q（%s）", rule.text, rule.name)
		}
		// 规则块内必须出现对应的 display 声明。
		blockEnd := strings.Index(css[idx:], "}")
		if blockEnd < 0 {
			t.Fatalf("找不到 %q 的规则块结尾", rule.text)
		}
		block := css[idx : idx+blockEnd]
		if !strings.Contains(block, rule.decl) {
			t.Fatalf("%s 的规则体应是 %q，实际：%s", rule.name, rule.decl, block)
		}
	}

	// 全局无图规则必须只挂 .no-images（不带 .article），否则「只影响当前这一篇」就破了。
	// 用行首匹配：`html.no-images .article.images-force-show …` 这条本身是合法的，
	// 只有规则以 `.article.images-force-show` 开头（前面没有 html.no-images）才是错的。
	if regexp.MustCompile(`(?m)^\s*\.article\.images-force-show`).MatchString(css) {
		t.Fatal("images-force-show 的规则必须挂在 html.no-images 之下，否则默认有图时也会被强制显示")
	}
	// 反证：全局隐藏规则自己必须挂在 .no-images 上（不是挂 .article）。
	if !regexp.MustCompile(`(?m)^\.no-images \.article-body img,`).MatchString(css) {
		t.Fatal("全局无图规则应挂在 .no-images .article-body img 上")
	}

	// 两条覆盖都只命中 .article-body，不许波及列表缩略图（.item-thumb）。
	for _, bad := range []string{".images-force-show .item-thumb", ".images-force-hide .item-thumb"} {
		if strings.Contains(css, bad) {
			t.Fatalf("图片覆盖不该影响列表缩略图（%q）", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// qaAttr 从一段标签文本里取属性值（属性写成 key="value"）。
func qaAttr(t *testing.T, tag, key string) string {
	t.Helper()

	m := regexp.MustCompile(regexp.QuoteMeta(key) + `="([^"]*)"`).FindStringSubmatch(tag)
	if m == nil {
		t.Fatalf("标签里找不到属性 %s：%s", key, tag)
	}
	return m[1]
}

// qaTextContent 取 id=elementID 那个元素里的纯文本（去标签）。
func qaTextContent(t *testing.T, html, elementID string) string {
	t.Helper()

	re := regexp.MustCompile(`(?s)<p[^>]*id="` + regexp.QuoteMeta(elementID) + `"[^>]*>(.*?)</p>`)
	m := re.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("找不到 id=%q 的段落", elementID)
	}
	return strings.TrimSpace(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(m[1], ""))
}

// qaFuncBody 粗略抠出一个 JS 函数体（从签名行到下一个顶格 "}"）。
func qaFuncBody(t *testing.T, js, signature string) string {
	t.Helper()

	idx := strings.Index(js, signature)
	if idx < 0 {
		t.Fatalf("app.js 里找不到 %q", signature)
	}
	rest := js[idx:]
	if end := strings.Index(rest, "\n  }"); end > 0 {
		return rest[:end]
	}
	return rest
}

// qaITOAE 把 int64 转成十进制字符串（避免为此引 strconv 之外的东西）。
func qaITOAE(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
