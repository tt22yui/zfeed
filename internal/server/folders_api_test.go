package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// folderResponse 是 POST / PATCH /api/folders 的成功响应体（单个分组）。
//
// 独立于 store.Folder 定义一份：接口的线上形状要在这里被钉死，
// 直接复用 store 类型的话，将来给 store.Folder 加字段会「顺便」改了接口契约。
type folderResponse struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Position    int    `json:"position"`
	FeedCount   int    `json:"feedCount"`
	UnreadCount int    `json:"unreadCount"`
}

// folderListResponse 是 GET /api/folders 与 POST /api/folders/{id}/move 的响应体。
type folderListResponse struct {
	Folders []folderResponse `json:"folders"`
}

// decodeFolder 解析单个分组的响应。
func decodeFolder(t *testing.T, raw string) folderResponse {
	t.Helper()

	var got folderResponse
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("解析分组响应失败: %v（原始响应 %s）", err, raw)
	}
	return got
}

// decodeFolderList 解析分组列表响应。
func decodeFolderList(t *testing.T, raw string) []folderResponse {
	t.Helper()

	var got folderListResponse
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("解析分组列表失败: %v（原始响应 %s）", err, raw)
	}
	return got.Folders
}

// mustListFolders 打一次 GET /api/folders 并解析。
func mustListFolders(t *testing.T, srv *Server) []folderResponse {
	t.Helper()

	rec := httptestGet(t, srv, "/api/folders")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/folders 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	return decodeFolderList(t, rec.Body.String())
}

// mustCreateFolderAPI 走接口建一个分组，返回解析后的响应。
func mustCreateFolderAPI(t *testing.T, srv *Server, name string) folderResponse {
	t.Helper()

	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatalf("序列化请求体失败: %v", err)
	}
	rec := doWrite(t, srv, http.MethodPost, "/api/folders", string(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/folders 应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	return decodeFolder(t, rec.Body.String())
}

// folderNamesOf 把接口返回的列表拼成 "A/B/C"，方便断言顺序。
func folderNamesOf(folders []folderResponse) string {
	names := make([]string, len(folders))
	for i, f := range folders {
		names[i] = f.Name
	}
	return strings.Join(names, "/")
}

// mustAttachFeedToFolder 把源挂到分组下。
//
// 走 store 自己的 UpdateFeed 而不是另开连接改表：它是接口层 PATCH feeds
// 用的同一条代码，会顺手校验分组存在，少一条会漂的旁路。
func mustAttachFeedToFolder(t *testing.T, st *store.Store, feedID, folderID int64) {
	t.Helper()

	if _, err := st.UpdateFeed(context.Background(), feedID,
		store.FeedUpdate{FolderID: &folderID}); err != nil {
		t.Fatalf("把源 %d 挂到分组 %d 失败: %v", feedID, folderID, err)
	}
}

// TestCreateFolderAPI 覆盖 POST：201 + 单个分组对象，且名字去过空白。
func TestCreateFolderAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := doWrite(t, srv, http.MethodPost, "/api/folders", `{"name":"技术"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, want := range []string{`"id":`, `"name":"技术"`, `"position":`, `"feedCount":0`, `"unreadCount":0`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("响应里应出现 %q，实际 %s", want, raw)
		}
	}

	created := decodeFolder(t, raw)
	if created.ID <= 0 {
		t.Fatalf("响应里应带新分组的 id，实际 %d", created.ID)
	}

	// 首尾空白在接口这一层就该消失：前端把输入框原样发过来是常态。
	trimmed := mustCreateFolderAPI(t, srv, "  生活  ")
	if trimmed.Name != "生活" {
		t.Fatalf("名字应去掉首尾空白，实际 %q", trimmed.Name)
	}
}

// TestListFoldersAPI 覆盖 GET：数量与顺序都要对。
func TestListFoldersAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	// 先确认空库返回 []，不是 null：前端会直接对它 forEach。
	rec := httptestGet(t, srv, "/api/folders")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/folders 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"folders":[]`) {
		t.Fatalf("空库应返回空数组，实际 %s", rec.Body.String())
	}

	mustCreateFolderAPI(t, srv, "技术")
	mustCreateFolderAPI(t, srv, "生活")
	mustCreateFolderAPI(t, srv, "阅读")

	folders := mustListFolders(t, srv)
	if len(folders) != 3 {
		t.Fatalf("应有 3 个分组，实际 %d 个：%+v", len(folders), folders)
	}
	if got := folderNamesOf(folders); got != "技术/生活/阅读" {
		t.Fatalf("顺序应为 技术/生活/阅读，实际 %s", got)
	}
}

// TestPatchFolderAPI 覆盖 PATCH：改名 200 + 新对象，再 GET 能看到新名。
func TestPatchFolderAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	folder := mustCreateFolderAPI(t, srv, "旧名字")

	rec := doWrite(t, srv, http.MethodPatch, "/api/folders/"+itoa(folder.ID), `{"name":"新名字"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	updated := decodeFolder(t, rec.Body.String())
	if updated.ID != folder.ID || updated.Name != "新名字" {
		t.Fatalf("响应应为 id=%d name=新名字，实际 %+v", folder.ID, updated)
	}

	folders := mustListFolders(t, srv)
	if len(folders) != 1 || folders[0].Name != "新名字" {
		t.Fatalf("列表里应只剩改过名的分组，实际 %+v", folders)
	}

	// 不存在的分组：404，不是 500，也不是「静默成功」。
	rec = doWrite(t, srv, http.MethodPatch, "/api/folders/999999", `{"name":"随便"}`)
	assertAPIError(t, rec, http.StatusNotFound, "folder_not_found")

	// 路径 id 非法（非数字）同样按「不存在」处理。
	rec = doWrite(t, srv, http.MethodPatch, "/api/folders/abc", `{"name":"随便"}`)
	assertAPIError(t, rec, http.StatusNotFound, "folder_not_found")
}

// TestDeleteFolderAPI 覆盖 DELETE：200 {deleted:true}，之后再 GET 就没了。
func TestDeleteFolderAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	keep := mustCreateFolderAPI(t, srv, "留着的组")
	drop := mustCreateFolderAPI(t, srv, "要删的组")

	rec := doWrite(t, srv, http.MethodDelete, "/api/folders/"+itoa(drop.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"deleted":true`) {
		t.Fatalf("响应应为 {deleted:true}，实际 %s", rec.Body.String())
	}

	folders := mustListFolders(t, srv)
	if len(folders) != 1 || folders[0].ID != keep.ID {
		t.Fatalf("删组后应只剩 %d，实际 %+v", keep.ID, folders)
	}

	rec = doWrite(t, srv, http.MethodDelete, "/api/folders/"+itoa(drop.ID), "")
	assertAPIError(t, rec, http.StatusNotFound, "folder_not_found")
}

// TestMoveFolderAPI 覆盖 move：顺序真的变了，且响应带回完整列表。
func TestMoveFolderAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	mustCreateFolderAPI(t, srv, "A")
	b := mustCreateFolderAPI(t, srv, "B")
	c := mustCreateFolderAPI(t, srv, "C")

	rec := doWrite(t, srv, http.MethodPost, "/api/folders/"+itoa(b.ID)+"/move", `{"direction":"up"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("move 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	folders := decodeFolderList(t, rec.Body.String())
	if got := folderNamesOf(folders); got != "B/A/C" {
		t.Fatalf("B 上移后响应里的顺序应为 B/A/C，实际 %q", got)
	}

	// 大小写与空格都容忍：前端写 " DOWN " 不该报 400，顺序也要真的换回来。
	rec = doWrite(t, srv, http.MethodPost, "/api/folders/"+itoa(b.ID)+"/move", `{"direction":" DOWN "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("direction 大小写与空格应被容忍，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := folderNamesOf(mustListFolders(t, srv)); got != "A/B/C" {
		t.Fatalf("B 再下移应回到 A/B/C，实际 %s", got)
	}

	// 已在最底部再下移：200，不报错（UI 连点）。
	rec = doWrite(t, srv, http.MethodPost, "/api/folders/"+itoa(c.ID)+"/move", `{"direction":"down"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("到底后下移应仍然 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := folderNamesOf(mustListFolders(t, srv)); got != "A/B/C" {
		t.Fatalf("到底后下移不该改变顺序，实际 %s", got)
	}
}

// TestMoveFolderNotFoundAPI 覆盖 move 的不存在分支：404 folder_not_found。
func TestMoveFolderNotFoundAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := doWrite(t, srv, http.MethodPost, "/api/folders/999999/move", `{"direction":"up"}`)
	assertAPIError(t, rec, http.StatusNotFound, "folder_not_found")
}

// TestFolderAPINameValidation 覆盖名字校验的三条 4xx：空、超长、非法 JSON。
func TestFolderAPINameValidation(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	cases := []struct {
		name string
		body string
	}{
		{name: "空名字", body: `{"name":""}`},
		{name: "全空格", body: `{"name":"   "}`},
		{name: "65 个中文字符", body: `{"name":"` + strings.Repeat("组", 65) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doWrite(t, srv, http.MethodPost, "/api/folders", tc.body)
			assertAPIError(t, rec, http.StatusBadRequest, "invalid_name")
		})
	}

	t.Run("创建时非法 JSON", func(t *testing.T) {
		rec := doWrite(t, srv, http.MethodPost, "/api/folders", `{"name":`)
		assertAPIError(t, rec, http.StatusBadRequest, "invalid_body")
	})

	// 改名走同一套校验，别只有创建拦住。
	folder := mustCreateFolderAPI(t, srv, "正常分组")
	rec := doWrite(t, srv, http.MethodPatch, "/api/folders/"+itoa(folder.ID), `{"name":""}`)
	assertAPIError(t, rec, http.StatusBadRequest, "invalid_name")
}

// TestMoveFolderInvalidDirectionAPI 覆盖非法方向：400 invalid_direction。
func TestMoveFolderInvalidDirectionAPI(t *testing.T) {
	srv, _ := newSettingsTestServer(t)
	folder := mustCreateFolderAPI(t, srv, "A")

	for _, body := range []string{`{"direction":"sideways"}`, `{"direction":""}`, `{}`} {
		rec := doWrite(t, srv, http.MethodPost, "/api/folders/"+itoa(folder.ID)+"/move", body)
		assertAPIError(t, rec, http.StatusBadRequest, "invalid_direction")
	}
}

// TestMarkReadByFolderClosesLoop 是「按组已读」的端到端闭环：
//
// folders 列表的 UnreadCount 来自 ListFolders 的聚合，mark-read 的
// ReadScope.FolderID 走的是另一条子查询 —— 两条不同的 SQL 必须对得上，
// 否则会出现「点完已读，组上的角标还是 3」。
func TestMarkReadByFolderClosesLoop(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	folder := mustCreateFolderAPI(t, srv, "技术")

	inFolder, _ := mustFeedWithEntries(t, st, "https://in.example.com/feed", "组内源", []store.Entry{
		mkEntry(0, "i0", "https://in.example.com/0"),
		mkEntry(1, "i1", "https://in.example.com/1"),
	})
	mustAttachFeedToFolder(t, st, inFolder.ID, folder.ID)

	// 组外再放两篇未读：按组已读不该碰它们。
	mustFeedWithEntries(t, st, "https://out.example.com/feed", "组外源", []store.Entry{
		mkEntry(0, "o0", "https://out.example.com/0"),
		mkEntry(1, "o1", "https://out.example.com/1"),
	})

	before := findFolderByID(t, mustListFolders(t, srv), folder.ID)
	if before.FeedCount != 1 || before.UnreadCount != 2 {
		t.Fatalf("挂载后应为 1 个源 / 2 篇未读，实际 %d / %d", before.FeedCount, before.UnreadCount)
	}

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read",
		fmt.Sprintf(`{"folderId":%d}`, folder.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var marked struct {
		Updated int64 `json:"updated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &marked); err != nil {
		t.Fatalf("解析 mark-read 响应失败: %v（%s）", err, rec.Body.String())
	}
	if marked.Updated != 2 {
		t.Fatalf("updated 应为 2，实际 %d", marked.Updated)
	}

	after := findFolderByID(t, mustListFolders(t, srv), folder.ID)
	if after.UnreadCount != 0 {
		t.Fatalf("按组标已读后该组未读应为 0，实际 %d", after.UnreadCount)
	}
	if after.FeedCount != 1 {
		t.Fatalf("标已读不该改变源数，实际 %d", after.FeedCount)
	}

	// 组外那两篇必须还是未读：全库未读 = 2。
	sidebar := httptestGet(t, srv, "/partials/sidebar")
	if !strings.Contains(sidebar.Body.String(), `data-role="nav-count-unread">2<`) {
		t.Fatalf("组外文章不该被标已读，左栏应显示 2 篇未读：%s", sidebar.Body.String())
	}
}

// findFolderByID 从接口返回的列表里按 id 取分组。
func findFolderByID(t *testing.T, folders []folderResponse, id int64) folderResponse {
	t.Helper()

	for _, f := range folders {
		if f.ID == id {
			return f
		}
	}
	t.Fatalf("列表里找不到分组 %d：%+v", id, folders)
	return folderResponse{}
}

// assertAPIError 断言错误体的状态码与 code。
func assertAPIError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()

	if rec.Code != status {
		t.Fatalf("状态码应为 %d，实际 %d：%s", status, rec.Code, rec.Body.String())
	}
	var body apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误体不是合法 JSON: %v（%s）", err, rec.Body.String())
	}
	if body.Code != code {
		t.Fatalf("错误码应为 %q，实际 %q（%s）", code, body.Code, rec.Body.String())
	}
	if strings.TrimSpace(body.Message) == "" {
		t.Fatalf("错误体应带可读 message，实际 %s", rec.Body.String())
	}
}

/* ---------- PATCH /api/feeds/{id} 的分组语义 ---------- */

// feedFolderPatchResponse 只取 PATCH /api/feeds/{id} 响应里与分组有关的部分。
// 其余键（title / intervalMin / …）由设置页的测试盯着，这里不重复钉。
type feedFolderPatchResponse struct {
	Feed struct {
		ID       int64  `json:"id"`
		FolderID *int64 `json:"folderId"`
	} `json:"feed"`
}

// TestPatchFeedFolderIDZeroDetaches 守「未分组」这个下拉选项能不能真的生效。
//
// 前端把「未分组」提交成 folderId=0（这是唯一不需要额外中间态的写法），
// 接口必须 200 且真的把 feeds.folder_id 写成 NULL —— 200 而没落库是最坏的一种成功。
func TestPatchFeedFolderIDZeroDetaches(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	folder := mustCreateFolderAPI(t, srv, "技术")
	feed := mustCreateSettingsFeed(t, st, "https://example.com/x.xml", "示例源")
	mustAttachFeedToFolder(t, st, feed.ID, folder.ID)

	rec := doWrite(t, srv, http.MethodPatch, "/api/feeds/"+itoa(feed.ID), `{"folderId":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("folderId=0 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	var got feedFolderPatchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v（%s）", err, rec.Body.String())
	}
	if got.Feed.ID != feed.ID {
		t.Fatalf("响应里的源 id 应为 %d，实际 %d", feed.ID, got.Feed.ID)
	}
	if got.Feed.FolderID != nil {
		t.Fatalf("解绑后响应里的 folderId 应为 null，实际 %d", *got.Feed.FolderID)
	}

	// 回读一次库：响应说什么不算，ListFeeds 读出来的才算。
	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("ListFeeds 失败: %v", err)
	}
	var found bool
	for _, f := range feeds {
		if f.ID != feed.ID {
			continue
		}
		found = true
		if f.FolderID != nil {
			t.Fatalf("库里 folder_id 应为 NULL，实际 %d", *f.FolderID)
		}
	}
	if !found {
		t.Fatal("解绑把源本身弄丢了")
	}

	// 分组还在，且源数归零。
	folders := mustListFolders(t, srv)
	kept := findFolderByID(t, folders, folder.ID)
	if kept.FeedCount != 0 {
		t.Fatalf("解绑后分组源数应为 0，实际 %d", kept.FeedCount)
	}
}

// TestPatchFeedNegativeFolderIDRejected 钉住「负数不是移出分组」：
// 0 才是解绑，负数只可能是调用方传错，必须 400 而不是被当成「目标分组不存在」。
func TestPatchFeedNegativeFolderIDRejected(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	folder := mustCreateFolderAPI(t, srv, "技术")
	feed := mustCreateSettingsFeed(t, st, "https://example.com/y.xml", "示例源")
	mustAttachFeedToFolder(t, st, feed.ID, folder.ID)

	rec := doWrite(t, srv, http.MethodPatch, "/api/feeds/"+itoa(feed.ID), `{"folderId":-1}`)
	assertAPIError(t, rec, http.StatusBadRequest, "invalid_id")

	// 被拒的请求不能改动任何东西：源还挂在原来的分组下。
	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("ListFeeds 失败: %v", err)
	}
	for _, f := range feeds {
		if f.ID != feed.ID {
			continue
		}
		if f.FolderID == nil || *f.FolderID != folder.ID {
			t.Fatalf("400 之后源的 folder_id 应保持 %d，实际 %v", folder.ID, f.FolderID)
		}
	}
}

// TestPatchFeedUnknownFolderIDStill400 确认 0 这一支没有把既有校验带歪：
// 一个不存在的正数 id 仍然是 400 folder_not_found（不是 500）。
func TestPatchFeedUnknownFolderIDStill400(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	feed := mustCreateSettingsFeed(t, st, "https://example.com/z.xml", "示例源")

	rec := doWrite(t, srv, http.MethodPatch, "/api/feeds/"+itoa(feed.ID), `{"folderId":999999}`)
	assertAPIError(t, rec, http.StatusBadRequest, "folder_not_found")
}
