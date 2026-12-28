package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// getJSON 发一个 GET 并返回 recorder（读接口不需要 JSON Content-Type）。
func getJSON(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func mustEntryWithTitle(t *testing.T, st *store.Store, title string) int64 {
	t.Helper()
	_, ids := mustFeedWithEntries(t, st, "https://example.com/feed.xml", "示例源", []store.Entry{{
		GUID:        "g1",
		URL:         "https://example.com/a",
		Title:       title,
		Summary:     "<p>正文</p>",
		PublishedAt: "2026-12-09T02:00:00Z",
		FetchedAt:   "2026-12-09T02:00:00Z",
	}})
	if len(ids) != 1 {
		t.Fatalf("应入库 1 篇，实际 %d 篇", len(ids))
	}
	return ids[0]
}

// TestEntryKeywordsReturnsTitleTokens 钉住右键对话框的数据来源：
// 标题来自库、候选词是服务端切好的、英文保留原大小写、纯数字不进候选。
func TestEntryKeywordsReturnsTitleTokens(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	title := "苹果发布新款 MacBook Pro，起售价上调 15%"
	id := mustEntryWithTitle(t, st, title)

	rec := getJSON(t, srv, "/api/entries/"+strconv.FormatInt(id, 10)+"/keywords")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	var payload struct {
		EntryID int64    `json:"entryId"`
		Title   string   `json:"title"`
		Tokens  []string `json:"tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, rec.Body.String())
	}
	if payload.EntryID != id {
		t.Fatalf("entryId 应为 %d，实际 %d", id, payload.EntryID)
	}
	if payload.Title != title {
		t.Fatalf("title 应回库里的原文，实际 %q", payload.Title)
	}
	if len(payload.Tokens) == 0 {
		t.Fatalf("应至少返回一个候选词：%s", rec.Body.String())
	}

	has := make(map[string]bool, len(payload.Tokens))
	for _, w := range payload.Tokens {
		has[w] = true
	}
	for _, want := range []string{"苹果", "MacBook", "Pro"} {
		if !has[want] {
			t.Fatalf("候选词应含 %q，实际 %v", want, payload.Tokens)
		}
	}
	for _, bad := range []string{"macbook", "15", "%"} {
		if has[bad] {
			t.Fatalf("候选词不应含 %q：%v", bad, payload.Tokens)
		}
	}
}

// TestEntryKeywordsEmptyTitleGivesEmptyArray 钉住 tokens 不能是 null：
// 前端拿 null 去循环会抛错；空标题应回 [] 并且仍然 200。
func TestEntryKeywordsEmptyTitleGivesEmptyArray(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	id := mustEntryWithTitle(t, st, "   ")

	rec := getJSON(t, srv, "/api/entries/"+strconv.FormatInt(id, 10)+"/keywords")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Tokens *[]string `json:"tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, rec.Body.String())
	}
	if payload.Tokens == nil {
		t.Fatalf("tokens 不能是 null：%s", rec.Body.String())
	}
	if len(*payload.Tokens) != 0 {
		t.Fatalf("空标题不该有候选词，实际 %v", *payload.Tokens)
	}
}

// TestEntryKeywordsErrors 钉住两种失败口径：id 不合法是 400，文章不存在是 404。
func TestEntryKeywordsErrors(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	if rec := getJSON(t, srv, "/api/entries/0/keywords"); rec.Code != http.StatusBadRequest {
		t.Fatalf("id=0 应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec := getJSON(t, srv, "/api/entries/abc/keywords"); rec.Code != http.StatusBadRequest {
		t.Fatalf("id=abc 应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	rec := getJSON(t, srv, "/api/entries/99999/keywords")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的文章应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !containsCode(t, rec.Body.Bytes(), "entry_not_found") {
		t.Fatalf("错误码应为 entry_not_found：%s", rec.Body.String())
	}
}

func containsCode(t *testing.T, body []byte, want string) bool {
	t.Helper()
	var payload struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("解析错误响应失败: %v：%s", err, body)
	}
	return payload.Code == want
}

// TestGetKeywordsReturnsCurrentList 钉住读接口与写接口是同一份真值：
// 没设过时是 []（不是 null），保存后按保存顺序返回，清空后回到 []。
func TestGetKeywordsReturnsCurrentList(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	empty := decodeKeywords(t, getJSON(t, srv, "/api/settings/keywords"))
	if len(empty) != 0 {
		t.Fatalf("初始应为空列表，实际 %v", empty)
	}

	if rec := postKeywords(t, srv, `{"keywords":["广告","spam","  广告  "]}`, true); rec.Code != http.StatusOK {
		t.Fatalf("保存应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	rec := getJSON(t, srv, "/api/settings/keywords")
	if rec.Code != http.StatusOK {
		t.Fatalf("读取应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	got := decodeKeywords(t, rec)
	want := []string{"广告", "spam"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("应返回 %v，实际 %v", want, got)
	}

	// 清空后读接口也要回 []（不能残留旧值，也不能是 null）。
	if rec := postKeywords(t, srv, `{"keywords":[]}`, true); rec.Code != http.StatusOK {
		t.Fatalf("清空应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if cleared := decodeKeywords(t, getJSON(t, srv, "/api/settings/keywords")); len(cleared) != 0 {
		t.Fatalf("清空后应为空列表，实际 %v", cleared)
	}
}

// TestBlockKeywordEntryPoints 钉住右键「屏蔽关键词」在模板 / 脚本 / 样式里的
// 几个关键挂点：任一被误删，入口会静默消失（接口还在，但没人点得到）。
func TestBlockKeywordEntryPoints(t *testing.T) {
	layoutHTML, err := os.ReadFile(filepath.Join("..", "web", "templates", "layout.html"))
	if err != nil {
		t.Fatalf("读取 layout.html 失败: %v", err)
	}
	layout := string(layoutHTML)
	for _, want := range []string{
		`data-action="ctx-block-keyword"`,
		`class="ctx-sep"`,
		`id="block-keyword-dialog"`,
		`id="kw-block-body"`,
		`data-action="confirm-block-keyword"`,
	} {
		if !strings.Contains(layout, want) {
			t.Fatalf("layout.html 缺少 %s", want)
		}
	}

	appJS, err := os.ReadFile(filepath.Join("..", "web", "static", "app.js"))
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	js := string(appJS)
	for _, want := range []string{
		`case "ctx-block-keyword":`,
		`/api/entries/" + idPath + "/keywords`,
		`/api/settings/keywords`,
		`data-action="block-word-add"`,
		`blockDialog.open`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js 缺少 %s", want)
		}
	}

	appCSS, err := os.ReadFile(filepath.Join("..", "web", "static", "app.css"))
	if err != nil {
		t.Fatalf("读取 app.css 失败: %v", err)
	}
	css := string(appCSS)
	for _, want := range []string{
		`#block-keyword-dialog`,
		`.kw-word.is-selected`,
		`.kw-word.is-existing`,
		`.ctx-item:disabled`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css 缺少 %s", want)
		}
	}
}
