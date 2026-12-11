package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// postKeywords 发一次关键字保存请求，返回 recorder。
//
// 不用 doWrite 是因为这条接口的用例里有一条专门要「不带 JSON Content-Type」，
// 需要自己控制请求头。
func postKeywords(t *testing.T, srv *Server, body string, jsonContentType bool) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/api/settings/keywords", strings.NewReader(body))
	if jsonContentType {
		req.Header.Set("Content-Type", "application/json")
	} else {
		// 跨站表单能发出的类型：CSRF 中间件必须在这里拦下。
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// decodeKeywords 解析 {"keywords":[...]}，顺便钉住「不能是 null」。
func decodeKeywords(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()

	var payload struct {
		Keywords *[]string `json:"keywords"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, rec.Body.String())
	}
	if payload.Keywords == nil {
		t.Fatalf("响应里 keywords 不能是 null（前端会 .length 崩掉）：%s", rec.Body.String())
	}
	return *payload.Keywords
}

// TestKeywordsNormalizeOnSave 钉住归一化的四条规则与「回显真值」。
//
// 前端拿到响应后会**用它重建标签**（settings.js renderKeywords）：服务端
// 若不回显归一化后的真值，用户会同时看到「保存成功」和「框里还是原文」。
func TestKeywordsNormalizeOnSave(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	// 输入里塞了四种坏味道：首尾空白、纯空白、大小写重复、顺序颠倒。
	body := `{"keywords":["  广告  ","spam","","   ","SPAM","促销","Ad"]}`
	rec := postKeywords(t, srv, body, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	got := decodeKeywords(t, rec)
	want := []string{"广告", "spam", "促销", "Ad"}
	if len(got) != len(want) {
		t.Fatalf("归一化后应有 %d 条，实际 %d 条：%v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 条应为 %q，实际 %q（顺序必须与用户输入一致）：%v", i, want[i], got[i], got)
		}
	}

	// 落库的也必须是这一份（不能只改响应不改存储）。
	stored, err := st.GetFilterKeywords(t.Context())
	if err != nil {
		t.Fatalf("读取已保存的关键字失败: %v", err)
	}
	if len(stored) != len(want) {
		t.Fatalf("库里有 %d 条，应为 %d 条：%v", len(stored), len(want), stored)
	}
	for i := range want {
		if stored[i] != want[i] {
			t.Fatalf("库里第 %d 条应为 %q，实际 %q", i, want[i], stored[i])
		}
	}
}

// TestKeywordsRejectTooLong 单条超过 64 个 rune → 400 keyword_too_long。
//
// 用 65 个汉字而不是 65 个字母：这条边界按 rune 判，
// 一旦有人改回 len()（按字节），65 个汉字会变成 195 字节，
// 但 64 个汉字的合法输入也会被拒——那才是这个用例真正在防的回归。
func TestKeywordsRejectTooLong(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	tooLong := strings.Repeat("宽", 65)
	rec := postKeywords(t, srv, `{"keywords":["`+tooLong+`"]}`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("65 个字符应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var apiErr apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &apiErr)
	if apiErr.Code != "keyword_too_long" {
		t.Fatalf("错误码应为 keyword_too_long，实际 %q", apiErr.Code)
	}

	// 64 个字符是合法的（边界本身要能进）。
	atLimit := strings.Repeat("宽", 64)
	rec = postKeywords(t, srv, `{"keywords":["`+atLimit+`"]}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("64 个字符应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestKeywordsRejectTooMany 超过 200 条 → 400 too_many_keywords。
//
// 上限针对的是「归一化之后真正会生效的规则数」：201 条里若有一条是重复，
// 归一化后只剩 200 条，就该放行。这里用 201 条互不相同的，必须拒。
func TestKeywordsRejectTooMany(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	items := make([]string, 0, 201)
	for i := 0; i < 201; i++ {
		items = append(items, `"kw`+itoa(int64(i))+`"`)
	}
	rec := postKeywords(t, srv, `{"keywords":[`+strings.Join(items, ",")+`]}`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("201 条应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var apiErr apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &apiErr)
	if apiErr.Code != "too_many_keywords" {
		t.Fatalf("错误码应为 too_many_keywords，实际 %q", apiErr.Code)
	}

	// 200 条必须能存。
	items = items[:200]
	rec = postKeywords(t, srv, `{"keywords":[`+strings.Join(items, ",")+`]}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("200 条应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodeKeywords(t, rec); len(got) != 200 {
		t.Fatalf("应存下 200 条，实际 %d 条", len(got))
	}
}

// TestKeywordsRequireJSONContentType 非 JSON Content-Type → 403 csrf_content_type。
//
// 这里守的不是「格式校验」而是 CSRF：跨站 HTML 表单能发
// application/x-www-form-urlencoded，发不出 application/json。
func TestKeywordsRequireJSONContentType(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := postKeywords(t, srv, `{"keywords":["广告"]}`, false)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("非 JSON Content-Type 应 403，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var apiErr apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &apiErr)
	if apiErr.Code != "csrf_content_type" {
		t.Fatalf("错误码应为 csrf_content_type，实际 %q", apiErr.Code)
	}
}

// TestKeywordsEmptyArrayClears 传空数组 = 清空过滤规则，存下来是空数组而不是 null。
func TestKeywordsEmptyArrayClears(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	// 先存两条。
	if rec := postKeywords(t, srv, `{"keywords":["广告","spam"]}`, true); rec.Code != http.StatusOK {
		t.Fatalf("首次保存应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	rec := postKeywords(t, srv, `{"keywords":[]}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("清空应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodeKeywords(t, rec); len(got) != 0 {
		t.Fatalf("清空后应返回空列表，实际 %v", got)
	}

	stored, err := st.GetFilterKeywords(t.Context())
	if err != nil {
		t.Fatalf("读取关键字失败: %v", err)
	}
	if len(stored) != 0 {
		t.Fatalf("清空后库里不该还有关键字，实际 %v", stored)
	}
}

// TestSettingsPageRendersKeywords 关键字面板的服务端渲染：
// 已有规则要渲染成可删除的 chip，空态提示要带 hidden 标记。
func TestSettingsPageRendersKeywords(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	if err := st.SetFilterKeywords(t.Context(), []string{"广告", "spam"}); err != nil {
		t.Fatalf("预置关键字失败: %v", err)
	}

	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("/settings 应 200，实际 %d", code)
	}
	for _, want := range []string{
		`id="kw-list"`,
		`data-action="kw-remove" data-keyword="广告"`,
		`data-action="kw-remove" data-keyword="spam"`,
		`id="kw-input"`,
		`data-action="kw-add"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("关键字面板里应出现 %q", want)
		}
	}
	// 有规则时不该显示「还没有关键词」提示（渲染时给 hidden）。
	if strings.Contains(html, `id="kw-empty" >`) {
		t.Fatal("已有规则时空态提示应带 hidden")
	}
}

// TestNoFolderWordingAnywhere 是「分组已彻底删除」的门禁。
//
// 只看 grep 不够：模板里的注释与文案也会被用户看到（设置页的说明文字就是），
// 所以这里真的把两个页面渲染出来，断言 HTML 里一个「分组」都没有。
func TestNoFolderWordingAnywhere(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	mustCreateSettingsFeed(t, st, "https://example.com/feed", "示例源")

	for _, path := range []string{"/", "/settings", "/starred"} {
		rec := httptestGet(t, srv, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应 200，实际 %d", path, rec.Code)
		}
		if body := rec.Body.String(); strings.Contains(body, "分组") {
			t.Fatalf("%s 的渲染结果里还残留「分组」字样", path)
		}
	}
}
