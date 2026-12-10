package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// fakeOutbound 是 outbound 的测试替身。
//
// 为什么必须替：真实实现（safeFetcher）按设计只允许公网 IP + 80/443，
// 而 httptest 起的服务是 `127.0.0.1:随机端口`，两条都过不了。
type fakeOutbound struct {
	mu      sync.Mutex
	calls   []string
	respond func(target *url.URL) (outboundResponse, error)
}

func (f *fakeOutbound) Get(_ context.Context, target *url.URL, _ string, _ int64) (outboundResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, target.String())
	f.mu.Unlock()

	if f.respond == nil {
		return outboundResponse{}, errors.New("fake: 未配置响应")
	}
	return f.respond(target)
}

// CallCount 返回被调用次数（断言「二次调用不重抓」用）。
func (f *fakeOutbound) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// mkEntry 造一条待入库文章，index 越小越新，URL 可指定。
func mkEntry(index int, guid, pageURL string) store.Entry {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Add(-time.Duration(index) * time.Minute)
	return store.Entry{
		GUID:        guid,
		URL:         pageURL,
		Title:       "文章 " + guid,
		Summary:     "<p>源摘要</p>",
		PublishedAt: store.FormatTime(at),
		FetchedAt:   "2026-12-09T02:00:00Z",
	}
}

// mustFeedWithEntries 建一个源并塞入给定文章，返回源与文章 id（按 items 顺序）。
func mustFeedWithEntries(t *testing.T, st *store.Store, feedURL, title string, items []store.Entry) (store.Feed, []int64) {
	t.Helper()
	ctx := context.Background()

	f, err := st.CreateFeed(ctx, store.Feed{URL: feedURL, Title: title})
	if err != nil {
		t.Fatalf("创建订阅源失败: %v", err)
	}
	if len(items) == 0 {
		return f, nil
	}
	if _, err := st.InsertEntries(ctx, f.ID, items); err != nil {
		t.Fatalf("入库失败: %v", err)
	}

	// 走 store 自己的列表接口拿 id，不额外开连接（单连接库，第二连接会抢锁）。
	stored, _, err := st.ListEntries(ctx, store.Filter{FeedID: f.ID, Limit: store.MaxEntryLimit})
	if err != nil {
		t.Fatalf("读取文章列表失败: %v", err)
	}
	byGUID := make(map[string]int64, len(stored))
	for _, e := range stored {
		byGUID[e.GUID] = e.ID
	}

	ids := make([]int64, 0, len(items))
	for _, it := range items {
		id, ok := byGUID[it.GUID]
		if !ok {
			t.Fatalf("入库后找不到 guid=%s 的文章", it.GUID)
		}
		ids = append(ids, id)
	}
	return f, ids
}

// entryPatchResponse 是 PATCH /api/entries/{id} 的响应体。
type entryPatchResponse struct {
	ID          int64 `json:"id"`
	FeedID      int64 `json:"feedId"`
	IsRead      bool  `json:"isRead"`
	IsStarred   bool  `json:"isStarred"`
	UnreadCount int   `json:"unreadCount"`
}

// decodeEntryPatch 解析 PATCH 响应。
func decodeEntryPatch(t *testing.T, raw string) entryPatchResponse {
	t.Helper()
	var got entryPatchResponse
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, raw)
	}
	return got
}

// mustEntry 直接读库校验一篇文章的状态。
func mustEntry(t *testing.T, st *store.Store, id int64) store.Entry {
	t.Helper()
	e, err := st.GetEntry(context.Background(), id)
	if err != nil {
		t.Fatalf("读取文章 %d 失败: %v", id, err)
	}
	return e
}

// TestPatchEntryIsRead 覆盖「单标已读」并钉住响应形状：
// {id, feedId, isRead, isStarred, unreadCount}，unreadCount 必须是该源剩下没读的篇数。
func TestPatchEntryIsRead(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	f, ids := mustFeedWithEntries(t, st, "https://example.com/read.xml", "已读源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
	})

	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[0]), `{"isRead":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	got := decodeEntryPatch(t, rec.Body.String())
	if got.ID != ids[0] || got.FeedID != f.ID {
		t.Fatalf("响应 id/feedId 不对：%+v（期望 %d/%d）", got, ids[0], f.ID)
	}
	if !got.IsRead {
		t.Fatal("响应里 isRead 应为 true")
	}
	if got.IsStarred {
		t.Fatal("没动 isStarred，响应里不该变成 true")
	}
	if got.UnreadCount != 2 {
		t.Fatalf("该源未读应为 2，实际 %d", got.UnreadCount)
	}

	if !mustEntry(t, st, ids[0]).IsRead {
		t.Fatal("库里 is_read 应为 1")
	}
	if mustEntry(t, st, ids[1]).IsRead {
		t.Fatal("没被点到的文章不该被标已读")
	}
}

// TestPatchEntryIsStarred 覆盖「单标星标」，并确认不影响已读状态。
func TestPatchEntryIsStarred(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	_, ids := mustFeedWithEntries(t, st, "https://example.com/star.xml", "星标源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[0]), `{"isStarred":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	got := decodeEntryPatch(t, rec.Body.String())
	if !got.IsStarred {
		t.Fatal("响应里 isStarred 应为 true")
	}
	if got.IsRead {
		t.Fatal("没传 isRead，不该顺手把文章标成已读")
	}
	if !mustEntry(t, st, ids[0]).IsStarred {
		t.Fatal("库里 is_starred 应为 1")
	}
}

// TestPatchEntryBothFields 覆盖两字段同时给：一次 UPDATE 里两个 set 都要生效。
func TestPatchEntryBothFields(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	_, ids := mustFeedWithEntries(t, st, "https://example.com/both.xml", "双字段源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[0]),
		`{"isRead":true,"isStarred":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	got := decodeEntryPatch(t, rec.Body.String())
	if !got.IsRead || !got.IsStarred {
		t.Fatalf("两个字段都应变成 true，实际 %+v", got)
	}
	e := mustEntry(t, st, ids[0])
	if !e.IsRead || !e.IsStarred {
		t.Fatalf("库里两个字段都应为 1，实际 read=%v starred=%v", e.IsRead, e.IsStarred)
	}
	if got.UnreadCount != 0 {
		t.Fatalf("唯一一篇已读后该源未读应为 0，实际 %d", got.UnreadCount)
	}
}

// TestPatchEntryNotFound 文章不存在必须是 404 entry_not_found，
// 不能 200（前端会以为标记成功）也不能 500（无法区分「传错 id」与「服务坏了」）。
func TestPatchEntryNotFound(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/999999", `{"isRead":true}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的文章应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误体应是 {code,message}: %v：%s", err, rec.Body.String())
	}
	if body.Code != "entry_not_found" {
		t.Fatalf("错误码应为 entry_not_found，实际 %q", body.Code)
	}
	if strings.TrimSpace(body.Message) == "" {
		t.Fatal("错误体应有可读 message")
	}
}

// TestPatchEntryEmptyBody 空请求体（{}）定为 400 —— 明确说明这个选择：
//
// 选 400 而不是 no-op 200，是因为 no-op 会让前端以为「已经标上了」，
// 用户看到的是「点了没反应」，这类静默失败最难排查。
func TestPatchEntryEmptyBody(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	_, ids := mustFeedWithEntries(t, st, "https://example.com/empty.xml", "空 body 源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[0]), `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空请求体应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误体解析失败: %v", err)
	}
	if body.Code != "empty_update" {
		t.Fatalf("错误码应为 empty_update，实际 %q", body.Code)
	}
	if mustEntry(t, st, ids[0]).IsRead {
		t.Fatal("空请求体不该修改任何状态")
	}
}

// TestPatchEntryUnreadCountIsPerFeed 确认 unreadCount 只算本源的未读，
// 别把全库未读数塞进「就地更新单个源角标」的响应里。
func TestPatchEntryUnreadCountIsPerFeed(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	_, idsA := mustFeedWithEntries(t, st, "https://a.example.com/feed", "A 源", []store.Entry{
		mkEntry(0, "a0", "https://a.example.com/0"),
		mkEntry(1, "a1", "https://a.example.com/1"),
	})
	mustFeedWithEntries(t, st, "https://b.example.com/feed", "B 源", []store.Entry{
		mkEntry(0, "b0", "https://b.example.com/0"),
		mkEntry(1, "b1", "https://b.example.com/1"),
		mkEntry(2, "b2", "https://b.example.com/2"),
	})

	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(idsA[0]), `{"isRead":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodeEntryPatch(t, rec.Body.String()).UnreadCount; got != 1 {
		t.Fatalf("A 源未读应为 1（不是全库的 4），实际 %d", got)
	}
}

// TestMarkReadByIDs 精确命中：只标给定 id，别的文章一律不动。
func TestMarkReadByIDs(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	_, ids := mustFeedWithEntries(t, st, "https://example.com/ids.xml", "按 id 源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
	})

	body := fmt.Sprintf(`{"ids":[%d,%d]}`, ids[0], ids[2])
	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Updated int64 `json:"updated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if got.Updated != 2 {
		t.Fatalf("updated 应为 2，实际 %d", got.Updated)
	}

	if !mustEntry(t, st, ids[0]).IsRead || !mustEntry(t, st, ids[2]).IsRead {
		t.Fatal("给定的两篇应已读")
	}
	if mustEntry(t, st, ids[1]).IsRead {
		t.Fatal("没给的 ids[1] 不该被标已读")
	}
}

// TestMarkReadByFeed 按源标已读：只影响这个源。
func TestMarkReadByFeed(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f, ids := mustFeedWithEntries(t, st, "https://a.example.com/feed", "A 源", []store.Entry{
		mkEntry(0, "a0", "https://a.example.com/0"),
		mkEntry(1, "a1", "https://a.example.com/1"),
	})
	_, otherIDs := mustFeedWithEntries(t, st, "https://b.example.com/feed", "B 源", []store.Entry{
		mkEntry(0, "b0", "https://b.example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read",
		fmt.Sprintf(`{"feedId":%d}`, f.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Updated != int64(len(ids)) {
		t.Fatalf("updated 应为 %d，实际 %d", len(ids), got.Updated)
	}
	for _, id := range ids {
		if !mustEntry(t, st, id).IsRead {
			t.Fatalf("源 A 的文章 %d 应已读", id)
		}
	}
	if mustEntry(t, st, otherIDs[0]).IsRead {
		t.Fatal("源 B 不该被波及")
	}
}

// TestMarkReadByFolder 按分组标已读：只影响该分组下的源。
func TestMarkReadByFolder(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)
	folderID := mustCreateFolder(t, dbPath, "技术")

	inFolder, inIDs := mustFeedWithEntries(t, st, "https://in.example.com/feed", "组内源", []store.Entry{
		mkEntry(0, "i0", "https://in.example.com/0"),
		mkEntry(1, "i1", "https://in.example.com/1"),
	})
	mustSetFeedFolder(t, dbPath, inFolder.ID, folderID)

	_, outIDs := mustFeedWithEntries(t, st, "https://out.example.com/feed", "组外源", []store.Entry{
		mkEntry(0, "o0", "https://out.example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read",
		fmt.Sprintf(`{"folderId":%d}`, folderID))
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Updated != int64(len(inIDs)) {
		t.Fatalf("updated 应为 %d，实际 %d", len(inIDs), got.Updated)
	}
	for _, id := range inIDs {
		if !mustEntry(t, st, id).IsRead {
			t.Fatalf("组内文章 %d 应已读", id)
		}
	}
	if mustEntry(t, st, outIDs[0]).IsRead {
		t.Fatal("组外源不该被波及")
	}
}

// TestMarkReadAll 空 body = 全库已读（产品要求的「全部已读」入口）。
func TestMarkReadAll(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	_, idsA := mustFeedWithEntries(t, st, "https://a.example.com/feed", "A 源", []store.Entry{
		mkEntry(0, "a0", "https://a.example.com/0"),
		mkEntry(1, "a1", "https://a.example.com/1"),
	})
	_, idsB := mustFeedWithEntries(t, st, "https://b.example.com/feed", "B 源", []store.Entry{
		mkEntry(0, "b0", "https://b.example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if want := int64(len(idsA) + len(idsB)); got.Updated != want {
		t.Fatalf("updated 应为 %d，实际 %d", want, got.Updated)
	}
	for _, id := range append(append([]int64{}, idsA...), idsB...) {
		if !mustEntry(t, st, id).IsRead {
			t.Fatalf("文章 %d 应已读", id)
		}
	}
}

// TestMarkReadIdempotent 重复标记 updated 必须是 0：
// 返回值是「真正从 unread 变 read 的行数」，不是匹配行数。
func TestMarkReadIdempotent(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f, _ := mustFeedWithEntries(t, st, "https://example.com/twice.xml", "重复源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
	})

	body := fmt.Sprintf(`{"feedId":%d}`, f.ID)
	first := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", body)
	if first.Code != http.StatusOK {
		t.Fatalf("第一次应 200，实际 %d：%s", first.Code, first.Body.String())
	}
	var one struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(first.Body.Bytes(), &one)
	if one.Updated != 2 {
		t.Fatalf("第一次 updated 应为 2，实际 %d", one.Updated)
	}

	second := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", body)
	if second.Code != http.StatusOK {
		t.Fatalf("第二次应 200，实际 %d：%s", second.Code, second.Body.String())
	}
	var two struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(second.Body.Bytes(), &two)
	if two.Updated != 0 {
		t.Fatalf("重复标记 updated 应为 0，实际 %d（这是匹配行数，不是状态变化行数）", two.Updated)
	}
}

// TestMarkReadAmbiguousScope feedId 与 folderId 同时给必须 400：
// 合并成并集会「只想标一个源」却把整个分组标掉，而这是不可撤销的。
func TestMarkReadAmbiguousScope(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)
	folderID := mustCreateFolder(t, dbPath, "技术")
	f, _ := mustFeedWithEntries(t, st, "https://example.com/amb.xml", "歧义源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read",
		fmt.Sprintf(`{"feedId":%d,"folderId":%d}`, f.ID, folderID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("同时给两个范围应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "ambiguous_scope" {
		t.Fatalf("错误码应为 ambiguous_scope，实际 %q", body.Code)
	}
}

// TestMarkReadStarredFilter 覆盖附加的 starred 过滤：只标星标文章。
func TestMarkReadStarredFilter(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	_, ids := mustFeedWithEntries(t, st, "https://example.com/starred.xml", "星标过滤源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
	})

	// 先给第一篇打星标，再按「只标星标」批量已读。
	if rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[0]), `{"isStarred":true}`); rec.Code != http.StatusOK {
		t.Fatalf("打星标失败: %d %s", rec.Code, rec.Body.String())
	}

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", `{"starred":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Updated != 1 {
		t.Fatalf("只有 1 篇星标，updated 应为 1，实际 %d", got.Updated)
	}
	if !mustEntry(t, st, ids[0]).IsRead {
		t.Fatal("星标文章应已读")
	}
	if mustEntry(t, st, ids[1]).IsRead {
		t.Fatal("未星标文章不该被标已读")
	}
}

// TestFetchContentSuccess 成功路径：抓取 → 抽正文 → 清洗 → 入库。
func TestFetchContentSuccess(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	body := strings.Repeat("<p>这是一段足够长的正文，用来让正文抽取器认定它是主要内容。</p>", 12)
	fake := &fakeOutbound{respond: func(_ *url.URL) (outboundResponse, error) {
		return outboundResponse{
			Body: []byte("<html><head><title>标题</title></head><body><article>" +
				"<h1>正文标题</h1>" + body + "<script>alert(1)</script></article></body></html>"),
			MediaType: "text/html",
			FinalURL:  "https://example.com/p/1",
		}, nil
	}}
	srv.fetch = fake

	f, ids := mustFeedWithEntries(t, st, "https://example.com/full.xml", "全文源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/p/1"),
	})
	_ = f

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch-content 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Content string `json:"content"`
		Cached  bool   `json:"cached"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if got.Cached {
		t.Fatal("首次抓取不该标记 cached")
	}
	if !strings.Contains(got.Content, "足够长的正文") {
		t.Fatalf("响应里应含正文内容，实际 %q", got.Content)
	}
	if strings.Contains(got.Content, "<script") {
		t.Fatalf("正文没经过白名单清洗，实际 %q", got.Content)
	}

	stored := mustEntry(t, st, ids[0])
	if !strings.Contains(stored.Content, "足够长的正文") {
		t.Fatalf("全文应写入 entries.content，实际 %q", stored.Content)
	}
	if stored.Summary == "" {
		t.Fatal("summary 应保留原样，不该被全文覆盖")
	}
}

// TestFetchContentCached 二次调用不重抓：出网次数必须停在 1。
func TestFetchContentCached(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	body := strings.Repeat("<p>缓存测试正文，长度要够，否则抽取器会判空。</p>", 12)
	fake := &fakeOutbound{respond: func(_ *url.URL) (outboundResponse, error) {
		return outboundResponse{
			Body:      []byte("<html><body><article>" + body + "</article></body></html>"),
			MediaType: "text/html",
			FinalURL:  "https://example.com/p/1",
		}, nil
	}}
	srv.fetch = fake

	_, ids := mustFeedWithEntries(t, st, "https://example.com/cache.xml", "缓存源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/p/1"),
	})
	path := "/api/entries/" + itoa(ids[0]) + "/fetch-content"

	if rec := doWrite(t, srv, http.MethodPost, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("首次应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	rec := doWrite(t, srv, http.MethodPost, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("二次应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Cached bool `json:"cached"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if !got.Cached {
		t.Fatal("二次调用应返回 cached=true")
	}
	if n := fake.CallCount(); n != 1 {
		t.Fatalf("已抓过的文章不该重抓，出网次数应为 1，实际 %d", n)
	}

	// ?refresh=1 时才允许重抓。
	if rec := doWrite(t, srv, http.MethodPost, path+"?refresh=1", ""); rec.Code != http.StatusOK {
		t.Fatalf("refresh 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if n := fake.CallCount(); n != 2 {
		t.Fatalf("?refresh=1 应重抓一次，出网次数应为 2，实际 %d", n)
	}
}

// TestFetchContentFailureKeepsContent 抓取失败：502 + content 保持原样。
//
// 这是 PLAN §2 #8「失败回落到原始摘要」的防线：绝不能把 content 写成空串，
// 否则阅读区会从「有摘要」变成「什么都没有」。
func TestFetchContentFailureKeepsContent(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	srv.fetch = &fakeOutbound{respond: func(_ *url.URL) (outboundResponse, error) {
		return outboundResponse{}, errors.New("原站返回 HTTP 403")
	}}

	_, ids := mustFeedWithEntries(t, st, "https://example.com/fail.xml", "失败源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/p/1"),
	})
	before := mustEntry(t, st, ids[0])

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("抓取失败应 502，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误体解析失败: %v", err)
	}
	if body.Code != "fetch_content_failed" {
		t.Fatalf("错误码应为 fetch_content_failed，实际 %q", body.Code)
	}
	if !strings.Contains(body.Message, "403") {
		t.Fatalf("message 里应带上可读原因，实际 %q", body.Message)
	}

	after := mustEntry(t, st, ids[0])
	if after.Content != before.Content {
		t.Fatalf("失败不该改 content：前 %q，后 %q", before.Content, after.Content)
	}
	if after.Summary != before.Summary || after.Summary == "" {
		t.Fatal("失败后摘要必须原样保留")
	}
}

// TestFetchContentRejectsNonHTTP 非 http(s) 的原文地址必须在发请求之前就拒掉。
func TestFetchContentRejectsNonHTTP(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	fake := &fakeOutbound{respond: func(_ *url.URL) (outboundResponse, error) {
		return outboundResponse{Body: []byte("<html></html>")}, nil
	}}
	srv.fetch = fake

	_, ids := mustFeedWithEntries(t, st, "https://example.com/scheme.xml", "协议源", []store.Entry{
		mkEntry(0, "g0", "ftp://example.com/file.html"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非 http scheme 应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "entry_url_invalid" {
		t.Fatalf("错误码应为 entry_url_invalid，实际 %q", body.Code)
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("非法 scheme 不该发出任何请求，实际出网 %d 次", n)
	}
}

// TestFetchContentEntryNotFound 文章不存在 → 404。
func TestFetchContentEntryNotFound(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/424242/fetch-content", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的文章应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "entry_not_found" {
		t.Fatalf("错误码应为 entry_not_found，实际 %q", body.Code)
	}
}

// mustCreateFolder 直接开第二个连接插一个分组。
//
// 分组 CRUD 不在这一轮范围内（没有 store 方法），但「按分组标已读」必须被测到，
// 所以这里像 markEntriesRead 那样绕过 store 写一行；写完立刻关连接，不抢锁。
func mustCreateFolder(t *testing.T, dbPath, name string) int64 {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开测试库（第二连接）失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	res, err := db.Exec(`INSERT INTO folders (name, position) VALUES (?, 0)`, name)
	if err != nil {
		t.Fatalf("插入分组失败: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("读取分组 id 失败: %v", err)
	}
	return id
}

// mustSetFeedFolder 把源挂到分组下（同样绕开 store，理由同上）。
func mustSetFeedFolder(t *testing.T, dbPath string, feedID, folderID int64) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开测试库（第二连接）失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`UPDATE feeds SET folder_id = ? WHERE id = ?`, folderID, feedID); err != nil {
		t.Fatalf("设置源分组失败: %v", err)
	}
}
