package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// =============================================================================
// 第 4 步独立验收（QA 侧测试，不复用开发者的断言，只复用基础设施 helper）
//
// 设计原则：
//  1. 「响应里的数字对不对」一律以**第二条连接的裸 SQL** 为准，
//     不用 store 的同名方法自证（那是被测代码自己的口径）。
//  2. 出网相关的用例一律不碰真实网络：SSRF 用 safeFetcher + 真实 proxyClient，
//     大小/超时/状态码用「假 RoundTripper + 真实 safeFetcher」——
//     这样 httptest 的 127.0.0.1:随机端口不会撞上 checkProxyURL 的端口白名单，
//     而被测的 safeFetcher 逻辑（上限、超时、非 2xx）仍然是真代码。
//  3. 失败时的报错信息必须带「最小复现」，方便直接回派工程师。
// =============================================================================

// ---------- 裸 SQL：独立口径 ----------

// qaRawDB 开一条独立连接读库。
//
// 被测 *store.Store 是 MaxOpenConns(1)，这里只是读，写完立刻关，
// 不与它抢写锁（与 settings_test.go 的 markEntriesRead 同样处理）。
func qaRawDB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开裸连接失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// qaScalar 跑一个返回单个整数的查询。
func qaScalar(t *testing.T, dbPath, query string, args ...any) int {
	t.Helper()

	var n int
	if err := qaRawDB(t, dbPath).QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("裸 SQL 失败 [%s]: %v", query, err)
	}
	return n
}

// qaExec 跑一条写语句。
func qaExec(t *testing.T, dbPath, query string, args ...any) {
	t.Helper()

	if _, err := qaRawDB(t, dbPath).Exec(query, args...); err != nil {
		t.Fatalf("裸 SQL 写入失败 [%s]: %v", query, err)
	}
}

// qaUnread 是该源的真实未读数（裸 SQL）。
func qaUnread(t *testing.T, dbPath string, feedID int64) int {
	t.Helper()
	return qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE feed_id = ? AND is_read = 0`, feedID)
}

// qaTotal 是该源的真实行数（裸 SQL）。
func qaTotal(t *testing.T, dbPath string, feedID int64) int {
	t.Helper()
	return qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE feed_id = ?`, feedID)
}

// qaMarkReadRaw 绕过所有被测代码，直接把这些 id 标成已读。
func qaMarkReadRaw(t *testing.T, dbPath string, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		qaExec(t, dbPath, `UPDATE entries SET is_read = 1 WHERE id = ?`, id)
	}
}

// ---------- 出网替身 ----------

// qaRoundTripFunc 把函数式 handler 包成 http.RoundTripper。
//
// 用它 + 真实 safeFetcher，可以在离线环境里覆盖「响应体上限 / 超时 / 非 2xx」
// 这三条只活在 safeFetcher 内部的约束（端口白名单会把 httptest 挡在门外）。
type qaRoundTripFunc func(*http.Request) (*http.Response, error)

func (f qaRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// qaFetcherWith 构造一个「校验逻辑是真的、传输层是假的」出网抓取器。
func qaFetcherWith(rt qaRoundTripFunc) *safeFetcher {
	return &safeFetcher{client: &http.Client{Transport: rt}, ua: "zfeed/qa"}
}

// qaResponse 造一个假的 http 响应。
func qaResponse(req *http.Request, status int, contentType string, body []byte) *http.Response {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode:    status,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// qaDecodeAPIError 解析 {code,message}。
func qaDecodeAPIError(t *testing.T, raw string) apiError {
	t.Helper()

	var body apiError
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("错误体不是 {code,message}：%v，原文 %q", err, raw)
	}
	return body
}

// =============================================================================
// A. 状态一致性
// =============================================================================

// TestQAPatchEntryUnreadCountMatchesRawSQL 是 A1：
// PATCH 响应里的 unreadCount 必须等于同一时刻裸 SQL 算出的该源未读数。
//
// 不看响应的自洽性（那只能证明它内部一致），而是拿另一条连接去库里数。
func TestQAPatchEntryUnreadCountMatchesRawSQL(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)

	feedA, idsA := mustFeedWithEntries(t, st, "https://a.example.com/feed", "A 源", []store.Entry{
		mkEntry(0, "a0", "https://a.example.com/0"),
		mkEntry(1, "a1", "https://a.example.com/1"),
		mkEntry(2, "a2", "https://a.example.com/2"),
		mkEntry(3, "a3", "https://a.example.com/3"),
	})
	// B 源只用来证明「不是全库未读数」。
	mustFeedWithEntries(t, st, "https://b.example.com/feed", "B 源", []store.Entry{
		mkEntry(0, "b0", "https://b.example.com/0"),
		mkEntry(1, "b1", "https://b.example.com/1"),
	})

	if got := qaUnread(t, dbPath, feedA.ID); got != 4 {
		t.Fatalf("前置条件错：A 源应有 4 篇未读，实际 %d", got)
	}
	if all := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); all != 6 {
		t.Fatalf("前置条件错：全库应有 6 篇未读，实际 %d", all)
	}

	// 标一篇已读 → 该源未读 4→3，全库 6→5。
	rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(idsA[0]), `{"isRead":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	got := decodeEntryPatch(t, rec.Body.String())

	wantRaw := qaUnread(t, dbPath, feedA.ID)
	if got.UnreadCount != wantRaw {
		t.Fatalf("PATCH 返回 unreadCount=%d，裸 SQL 是 %d（判定：源码缺陷，entries_api.go handlePatchEntry 的 FeedUnreadCount 口径）",
			got.UnreadCount, wantRaw)
	}
	if got.UnreadCount != 3 {
		t.Fatalf("A 源未读应为 3，实际 %d", got.UnreadCount)
	}

	// 左栏角标必须跟着走（同一时刻的第三次独立核对）。
	sidebar := httptestGet(t, srv, "/partials/sidebar").Body.String()
	if !strings.Contains(sidebar, `data-feed-id="`+itoa(feedA.ID)+`"`) {
		t.Fatalf("左栏里应出现 A 源：%s", sidebar)
	}
	if !strings.Contains(sidebar, `<span class="feed-count">3</span>`) {
		t.Fatalf("A 源左栏角标应为 3，实际 HTML：%s", sidebar)
	}

	// 反向：把同一篇标回未读，未读必须回到 4（不能只减不加）。
	rec = doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(idsA[0]), `{"isRead":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	back := decodeEntryPatch(t, rec.Body.String())
	if want := qaUnread(t, dbPath, feedA.ID); back.UnreadCount != want || back.UnreadCount != 4 {
		t.Fatalf("标回未读后 unreadCount 应为 4（裸 SQL %d），实际 %d", want, back.UnreadCount)
	}
}

// TestQATrimAfterPatchKeepsAllCountsConsistent 是 A2：
// 上限 60→50 且被删的 10 行里有 5 行已读时，
// PATCH 响应 / 左栏三个数 / ListFeeds / 裸 SQL 四者必须完全一致。
func TestQATrimAfterPatchKeepsAllCountsConsistent(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)
	ctx := context.Background()

	items := make([]store.Entry, 60)
	for i := range items {
		items[i] = mkEntry(i, fmt.Sprintf("g%02d", i), fmt.Sprintf("https://example.com/p/%02d", i))
	}
	feed, ids := mustFeedWithEntries(t, st, "https://example.com/trim60.xml", "裁旧源", items)

	// mkEntry(index) 的 published_at 随 index 递减，所以 index 越大越旧；
	// 裁旧窗口是「最近 50 条」，将被删除的是 ids[50..59]（全部未读）。
	// 另外把保留窗口里的 5 条先标成已读，验证「剩余行里既有已读也有未读」时计数不漂。
	qaMarkReadRaw(t, dbPath, ids[0], ids[10], ids[20], ids[30], ids[40])

	if got := qaTotal(t, dbPath, feed.ID); got != 60 {
		t.Fatalf("前置条件错：应有 60 行，实际 %d", got)
	}
	if got := qaUnread(t, dbPath, feed.ID); got != 55 {
		t.Fatalf("前置条件错：应有 55 未读，实际 %d", got)
	}

	rec := doWrite(t, srv, http.MethodPatch, "/api/feeds/"+itoa(feed.ID), `{"maxEntries":50}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Feed store.Feed `json:"feed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析 PATCH 响应失败: %v：%s", err, rec.Body.String())
	}

	wantTotal := qaTotal(t, dbPath, feed.ID)
	wantUnread := qaUnread(t, dbPath, feed.ID)
	if wantTotal != 50 {
		t.Fatalf("裁旧后应剩 50 行，实际 %d", wantTotal)
	}
	// 删掉的 10 行（全未读）离场，保留的 50 行里有 5 行已读 → 未读 45。
	if wantUnread != 45 {
		t.Fatalf("裁旧后应有 45 篇未读（50 行 - 5 已读），实际 %d", wantUnread)
	}

	// 1) PATCH 响应（裁旧后重读的那份快照）
	if payload.Feed.EntryCount != wantTotal {
		t.Fatalf("PATCH 响应 entryCount=%d，裸 SQL 是 %d（判定：源码缺陷，api.go handlePatchFeed 裁旧后未重读）",
			payload.Feed.EntryCount, wantTotal)
	}
	if payload.Feed.UnreadCount != wantUnread {
		t.Fatalf("PATCH 响应 unreadCount=%d，裸 SQL 是 %d", payload.Feed.UnreadCount, wantUnread)
	}

	// 2) 左栏三个数
	sidebar := httptestGet(t, srv, "/partials/sidebar").Body.String()
	for _, want := range []string{
		fmt.Sprintf(`data-role="nav-count-all">%d<`, wantTotal),
		fmt.Sprintf(`data-role="nav-count-unread">%d<`, wantUnread),
		`data-role="nav-count-starred">0<`,
	} {
		if !strings.Contains(sidebar, want) {
			t.Fatalf("左栏片段里应出现 %q，实际 HTML：%s", want, sidebar)
		}
	}

	// 3) ListFeeds 的聚合（前端刷新列表时读的就是它）
	feeds, err := st.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("ListFeeds 失败: %v", err)
	}
	var found bool
	for _, f := range feeds {
		if f.ID != feed.ID {
			continue
		}
		found = true
		if f.EntryCount != wantTotal || f.UnreadCount != wantUnread {
			t.Fatalf("ListFeeds 报 (总数, 未读)=(%d, %d)，裸 SQL 是 (%d, %d)",
				f.EntryCount, f.UnreadCount, wantTotal, wantUnread)
		}
	}
	if !found {
		t.Fatalf("ListFeeds 里找不到源 %d", feed.ID)
	}
}

// TestQAMarkReadUpdatedIsExactTransitionCount 是 A3：
// updated 必须是「真正 unread→read 的行数」，混入已读与不存在的 id 后要精确。
func TestQAMarkReadUpdatedIsExactTransitionCount(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)

	_, ids := mustFeedWithEntries(t, st, "https://example.com/upd.xml", "更新数源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
		mkEntry(3, "g3", "https://example.com/3"),
		mkEntry(4, "g4", "https://example.com/4"),
	})
	// 0、1 已经是已读。
	qaMarkReadRaw(t, dbPath, ids[0], ids[1])

	// 混合：已读 + 未读 + 不存在 + 负数 + 重复。
	body := fmt.Sprintf(`{"ids":[%d,%d,%d,987654,%d,%d]}`,
		ids[0], ids[1], ids[2], ids[2], -5)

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
	// 只有 ids[2] 是真正的 unread→read。重复的 ids[2] 不该被数两次，
	// 不存在的 id 与负数不该被数进去。
	if got.Updated != 1 {
		t.Fatalf("updated 应为 1（只有 1 篇真的从未读变已读），实际 %d（判定：源码缺陷，store.MarkRead 的 RowsAffected 口径）", got.Updated)
	}

	if left := qaScalar(t, dbPath,
		`SELECT COUNT(*) FROM entries WHERE is_read = 0 AND id IN (?,?,?)`,
		ids[0], ids[1], ids[2]); left != 0 {
		t.Fatalf("被点到的 3 篇应全部已读，实际还剩 %d 篇未读", left)
	}
	// 没被点到的两篇必须原样留着未读。
	if untouched := qaScalar(t, dbPath,
		`SELECT COUNT(*) FROM entries WHERE is_read = 0 AND id IN (?,?)`,
		ids[3], ids[4]); untouched != 2 {
		t.Fatalf("没被点到的 ids[3]/ids[4] 应保持未读，实际剩 %d 篇", untouched)
	}

	// 第二次必须 0。
	rec = doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("第二次应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Updated != 0 {
		t.Fatalf("重复标记 updated 应为 0，实际 %d", got.Updated)
	}
}

// TestQAMarkReadScopePriority 是 A4：范围优先级与破坏性误操作的防护。
func TestQAMarkReadScopePriority(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)
	folderID := mustCreateFolder(t, dbPath, "技术")

	inFeed, inIDs := mustFeedWithEntries(t, st, "https://in.example.com/feed", "组内源", []store.Entry{
		mkEntry(0, "i0", "https://in.example.com/0"),
		mkEntry(1, "i1", "https://in.example.com/1"),
	})
	mustSetFeedFolder(t, dbPath, inFeed.ID, folderID)

	_, outIDs := mustFeedWithEntries(t, st, "https://out.example.com/feed", "组外源", []store.Entry{
		mkEntry(0, "o0", "https://out.example.com/0"),
		mkEntry(1, "o1", "https://out.example.com/1"),
	})

	t.Run("ids 与 feedId 同时给按 ids", func(t *testing.T) {
		before := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`)

		// ids 只给 outIDs[0]，同时给 inFeed 的 id：必须只命中 ids。
		rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read",
			fmt.Sprintf(`{"ids":[%d],"feedId":%d}`, outIDs[0], inFeed.ID))
		if rec.Code != http.StatusOK {
			t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
		}
		var got struct {
			Updated int64 `json:"updated"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got.Updated != 1 {
			t.Fatalf("按 ids 应只改 1 行，实际 %d（说明 feedId 抢了优先级）", got.Updated)
		}
		if after := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); before-after != 1 {
			t.Fatalf("未读总数应只减少 1（%d→%d）", before, after)
		}
		if mustEntry(t, st, inIDs[0]).IsRead {
			t.Fatalf("组内源不该被波及：%d 已被标已读", inIDs[0])
		}
	})

	t.Run("feedId 与 folderId 同时给必须 400", func(t *testing.T) {
		before := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`)

		rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read",
			fmt.Sprintf(`{"feedId":%d,"folderId":%d}`, inFeed.ID, folderID))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("应 400，实际 %d：%s", rec.Code, rec.Body.String())
		}
		if body := qaDecodeAPIError(t, rec.Body.String()); body.Code != "ambiguous_scope" {
			t.Fatalf("错误码应为 ambiguous_scope，实际 %q", body.Code)
		}
		if after := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); after != before {
			t.Fatalf("400 请求不该改任何行：未读 %d→%d", before, after)
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "feedId 为 -1", body: `{"feedId":-1}`},
		{name: "feedId 为 0", body: `{"feedId":0}`},
		{name: "folderId 为 -1", body: `{"folderId":-1}`},
	} {
		t.Run(tc.name+" 必须 400 且不误标全库", func(t *testing.T) {
			before := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`)
			if before == 0 {
				t.Fatal("前置条件错：未读已为 0，无法验证误操作")
			}

			rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s 应 400（否则会退化成「全库已读」），实际 %d：%s", tc.body, rec.Code, rec.Body.String())
			}
			if after := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); after != before {
				t.Fatalf("%s 不该改任何行：未读 %d→%d（判定：源码缺陷，entries_api.go optionalID）", tc.body, before, after)
			}
		})
	}
}

// TestQAMarkReadEmptyIDsArray 记录一个「破坏性误操作」观察项（低危）。
//
// {"ids":[]} 在语义上是「把这 0 篇文章标已读」，但当前实现把它当成「没给范围」，
// 于是退化为全库已读 —— 与本轮刚加固的 {"feedId":-1} 是同一类坑。
// 这里断言的是**当前**行为并留日志：本项不阻塞验收，作为改进建议上报。
func TestQAMarkReadEmptyIDsArray(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)

	_, ids := mustFeedWithEntries(t, st, "https://example.com/emptyids.xml", "空 ids 源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
	})
	if got := qaUnread(t, dbPath, ids[0]); got != 3 {
		t.Fatalf("前置条件错：应有 3 篇未读，实际 %d", got)
	}

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", `{"ids":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf(`{"ids":[]} 当前应 200（若无改动），实际 %d：%s`, rec.Code, rec.Body.String())
	}
	var got struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)

	if remaining := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); remaining == 0 {
		t.Logf("观察项（低危）：{\"ids\":[]} 被当成「没给范围」，把全库 %d 篇都标成了已读。"+
			"建议与 {\"feedId\":-1} 同等对待：显式给了 ids（哪怕是空数组）就只按 ids 处理。",
			got.Updated)
	}
}

// TestQAPatchEntryConcurrentNoErrors 是 A5：并发写同一批文章不许 500、不许计数越界。
func TestQAPatchEntryConcurrentNoErrors(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)
	h := srv.Handler() // 复用同一个 handler，避免在并发里反复重建 mux

	_, ids := mustFeedWithEntries(t, st, "https://example.com/race.xml", "并发源", []store.Entry{
		mkEntry(0, "c0", "https://example.com/0"),
		mkEntry(1, "c1", "https://example.com/1"),
		mkEntry(2, "c2", "https://example.com/2"),
		mkEntry(3, "c3", "https://example.com/3"),
		mkEntry(4, "c4", "https://example.com/4"),
	})

	const workers = 20
	var wg sync.WaitGroup
	var badMu sync.Mutex
	var bad []string

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			id := ids[i%len(ids)]
			want := i%2 == 0
			body := fmt.Sprintf(`{"isRead":%t}`, want)
			req := httptest.NewRequest(http.MethodPatch, "/api/entries/"+itoa(id),
				strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				badMu.Lock()
				bad = append(bad, fmt.Sprintf("PATCH id=%d want=%t → %d %s",
					id, want, rec.Code, rec.Body.String()))
				badMu.Unlock()
				return
			}
			var got entryPatchResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				badMu.Lock()
				bad = append(bad, "PATCH 响应不是 JSON："+rec.Body.String())
				badMu.Unlock()
				return
			}
			if got.UnreadCount < 0 || got.UnreadCount > len(ids) {
				badMu.Lock()
				bad = append(bad, fmt.Sprintf("unreadCount 越界：%d（源内共 %d 篇）",
					got.UnreadCount, len(ids)))
				badMu.Unlock()
			}
		}(i)
	}

	// 同时不停读左栏：读路径不许被写请求拖成 500。
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/partials/sidebar", nil))
			if rec.Code != http.StatusOK {
				badMu.Lock()
				bad = append(bad, fmt.Sprintf("并发读左栏 → %d", rec.Code))
				badMu.Unlock()
			}
		}()
	}

	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("并发下出现 %d 处异常：\n%s", len(bad), strings.Join(bad, "\n"))
	}

	// 结束后三处口径必须一致，且未读在 [0, 5] 内。
	unread := qaUnread(t, dbPath, ids[0])
	if unread < 0 || unread > len(ids) {
		t.Fatalf("并发写完之后未读越界：%d", unread)
	}
	sidebar := httptestGet(t, srv, "/partials/sidebar").Body.String()
	if !strings.Contains(sidebar, fmt.Sprintf(`data-role="nav-count-unread">%d<`, unread)) {
		t.Fatalf("并发写完之后左栏未读与裸 SQL(%d) 不一致：%s", unread, sidebar)
	}
}

// =============================================================================
// B. 安全
// =============================================================================

// TestQASafeFetcherBlocksInternalTargets 是 B6 的直接部分：
// 全文抓取与 favicon 共用的出网入口必须拒掉一切内网目标。
func TestQASafeFetcherBlocksInternalTargets(t *testing.T) {
	fetcher := newSafeFetcher("zfeed/qa")

	cases := []string{
		"http://127.0.0.1/",
		"http://127.0.0.1:80/",
		"http://[::1]/",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.1/",
		"http://10.0.0.1/",
		"http://172.16.0.1/",
		"http://100.64.0.1/",
		"http://0.0.0.0/",
		"http://localhost/",
		// 端口只允许 80 / 443。
		"http://example.com:8080/",
		"http://example.com:22/",
		// 协议只允许 http / https。
		"file:///etc/passwd",
		"gopher://example.com/",
		"ftp://example.com/x",
	}

	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			target, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("测试地址不合法: %s", raw)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			if _, err := fetcher.Get(ctx, target, acceptHTML, fullTextMaxBytes); err == nil {
				t.Fatalf("%s 必须被拒绝（SSRF），实际请求成功", raw)
			}
		})
	}
}

// TestQARedirectToInternalIsBlockedAtDial 是 B6 里最容易被漏的一条：
// 公网地址 302 到内网。
//
// 说明（重要的实现细节）：proxyClient.CheckRedirect 只复查协议与端口，
// **不复查目标 IP**；真正拦住重定向到内网的是同一 Transport 上的
// safeDialContext（每条新连接都会重新解析并校验 IP）。
// 所以这里分两层断言：
//  1. CheckRedirect 拒掉重定向到非 http(s) / 非 80-443 的目标；
//  2. safeDialContext（重定向第二跳唯一的守门人）拒掉内网字面量与内网域名。
func TestQARedirectToInternalIsBlockedAtDial(t *testing.T) {
	base, err := url.Parse("https://public.example.com/article")
	if err != nil {
		t.Fatalf("测试地址不合法: %v", err)
	}
	via := []*http.Request{{URL: base}}

	for _, raw := range []string{
		"file:///etc/passwd",
		"gopher://internal.example.com/",
		"http://public.example.com:8080/steal",
		"http://public.example.com:6379/",
	} {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("测试地址不合法: %s", raw)
		}
		req := &http.Request{URL: target}
		if err := proxyClient.CheckRedirect(req, via); err == nil {
			t.Fatalf("CheckRedirect 应拒掉重定向到 %s", raw)
		}
	}

	// 第二跳的落地点：safeDialContext 必须拒掉内网。
	for _, addr := range []string{
		"127.0.0.1:80",
		"[::1]:80",
		"169.254.169.254:80",
		"192.168.1.1:80",
		"10.0.0.5:443",
		"0.0.0.0:80",
		"localhost:80",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		conn, err := safeDialContext(ctx, "tcp", addr)
		cancel()
		if err == nil {
			_ = conn.Close()
			t.Fatalf("重定向第二跳到 %s 必须被 safeDialContext 拒绝（这是 302 → 内网 的最后一道闸）", addr)
		}
	}
}

// TestQAFaviconRejectsSVGCamouflaged 是 B7 的一半：
// 扩展名是 .png / 路径是 /i.png 也必须按内容与声明拒掉 SVG。
func TestQAFaviconRejectsSVGCamouflaged(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)

	t.Run("声明 svg + 路径 png", func(t *testing.T) {
		srv, st := newSettingsTestServer(t)
		f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "伪装源")

		srv.fetch = iconServer(`<html><head><link rel="icon" href="/i.png"></head></html>`,
			"/i.png", svg, "image/svg+xml")

		if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got != "" {
			t.Fatalf("声明 image/svg+xml 必须被拒，实际写入 %q", got)
		}
		if _, err := os.Stat(srv.iconPath(f.ID)); !os.IsNotExist(err) {
			t.Fatalf("SVG 不该落盘，err=%v", err)
		}
	})

	t.Run("声明 png 但内容是 svg", func(t *testing.T) {
		srv, st := newSettingsTestServer(t)
		f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "魔数源")

		srv.fetch = iconServer(`<html><head><link rel="icon" href="/i.png"></head></html>`,
			"/i.png", svg, "image/png")

		if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got != "" {
			t.Fatalf("内容是 SVG 时必须被魔数判定拒掉，实际写入 %q", got)
		}
	})
}

// TestQAFaviconMixedPayloadServedAsOpaqueImage 是 B7 的另一半：
// 「PNG 魔数 + 尾部 <script>」这种混合体，
// 接口必须只按图片类型吐出，且带上 nosniff（浏览器不会当 HTML/JS 执行）。
func TestQAFaviconMixedPayloadServedAsOpaqueImage(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "混合体源")

	mixed := append(append([]byte{}, mustPNG(t)...), []byte(`<script>alert(1)</script>`)...)

	srv.fetch = iconServer(`<html><head><link rel="icon" href="/i.png"></head></html>`,
		"/i.png", mixed, "image/png")

	if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got == "" {
		t.Fatal("PNG 魔数开头的图标应被接受（尾部垃圾不影响类型判定）")
	}

	rec := httptestGet(t, srv, iconPublicURL(f.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("图标接口应 200，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type 必须是 image/png（不能是 text/html / octet-stream），实际 %q", ct)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("必须带 X-Content-Type-Options: nosniff 才能让浏览器不嗅探执行，实际 %q", got)
	}

	// 磁盘上出现「未知类型垃圾」时，接口必须 404 而不是把字节吐出去。
	if err := os.MkdirAll(srv.iconsDir(), 0o755); err != nil {
		t.Fatalf("建图标目录失败: %v", err)
	}
	if err := os.WriteFile(srv.iconPath(f.ID+100), []byte("<html>not an image</html>"), 0o644); err != nil {
		t.Fatalf("写脏文件失败: %v", err)
	}
	if rec := httptestGet(t, srv, iconPublicURL(f.ID+100)); rec.Code != http.StatusNotFound {
		t.Fatalf("未知类型的图标文件应 404，实际 %d（body=%q）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/html") {
		t.Fatalf("不能把脏文件按 text/html 吐出去，实际 %q", ct)
	}
}

// TestQAFetchContentStripsActiveContent 是 B7 的第三部分：
// 抓回来的页面里的 script / onerror / javascript: 全部必须消失。
func TestQAFetchContentStripsActiveContent(t *testing.T) {
	srv, st := newSettingsServerForQA(t)

	paragraphs := strings.Repeat("<p>这是一段足够长的正文，用来让正文抽取器认定它是主要内容。</p>", 14)
	page := `<html><head><title>带攻击的正文</title></head><body><article>
		<h1>标题</h1>
		` + paragraphs + `
		<script>window.__pwned = 1;</script>
		<p><img src="https://cdn.example.com/x.png" onerror="alert(1)"></p>
		<p><a href="javascript:alert(2)">点我</a></p>
		<p><a href="JaVaScRiPt:alert(3)">大小写绕过</a></p>
		<iframe src="javascript:alert(4)"></iframe>
		<button onclick="alert(5)">btn</button>
		<p style="color:red">带样式的段落</p>
		<svg><script>alert(6)</script></svg>
	</article></body></html>`

	srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
		return qaResponse(req, http.StatusOK, "text/html; charset=utf-8", []byte(page)), nil
	})

	_, ids := mustFeedWithEntries(t, st, "https://example.com/xss.xml", "XSS 源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/article"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch-content 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	var got struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	stored := mustEntry(t, st, ids[0]).Content
	if strings.TrimSpace(stored) == "" {
		t.Fatal("正文应已入库")
	}
	if stored != got.Content {
		t.Fatal("响应 content 与库里 content 不一致")
	}

	for _, bad := range []string{
		"<script", "</script", "window.__pwned",
		"onerror", "onclick",
		"javascript:", "JaVaScRiPt:",
		"<iframe", "<svg",
		"style=",
	} {
		if strings.Contains(strings.ToLower(stored), strings.ToLower(bad)) {
			t.Fatalf("入库正文里仍有 %q —— 白名单没生效。内容：%s", bad, stored)
		}
	}
	// 正文本身要留下来（不能「把整篇丢掉」冒充安全）。
	if !strings.Contains(stored, "足够长的正文") {
		t.Fatalf("正文被整体丢掉，这不是清洗而是失败：%s", stored)
	}
}

// TestQACSRFProtectsNewWriteEndpoints 是 B8：
// 三个新写接口在无 Content-Type 与跨站 Origin 下都必须 403。
func TestQACSRFProtectsNewWriteEndpoints(t *testing.T) {
	srv, st, dbPath := newSettingsTestServerWithDB(t)

	_, ids := mustFeedWithEntries(t, st, "https://example.com/csrf.xml", "CSRF 源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
	})

	endpoints := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "PATCH entry", method: http.MethodPatch, path: "/api/entries/" + itoa(ids[0]), body: `{"isRead":true}`},
		{name: "mark-read", method: http.MethodPost, path: "/api/entries/mark-read", body: `{}`},
		{name: "fetch-content", method: http.MethodPost, path: "/api/entries/" + itoa(ids[0]) + "/fetch-content", body: ""},
	}

	for _, ep := range endpoints {
		t.Run(ep.name+" 无 Content-Type", func(t *testing.T) {
			before := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`)

			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("无 Content-Type 的写请求应 403，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if body := qaDecodeAPIError(t, rec.Body.String()); body.Code != "csrf_content_type" {
				t.Fatalf("错误码应为 csrf_content_type，实际 %q", body.Code)
			}
			if after := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); after != before {
				t.Fatalf("被拒的请求不该改状态：未读 %d→%d", before, after)
			}
		})

		t.Run(ep.name+" 跨站 Origin", func(t *testing.T) {
			before := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`)

			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://evil.example")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("跨站 Origin 应 403，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if body := qaDecodeAPIError(t, rec.Body.String()); body.Code != "csrf_origin" {
				t.Fatalf("错误码应为 csrf_origin，实际 %q", body.Code)
			}
			if after := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE is_read = 0`); after != before {
				t.Fatalf("被拒的请求不该改状态：未读 %d→%d", before, after)
			}
		})

		t.Run(ep.name+" text/plain 伪装", func(t *testing.T) {
			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Content-Type", "text/plain")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("text/plain 写请求应 403（跨站表单能发这个类型），实际 %d", rec.Code)
			}
		})

		t.Run(ep.name+" 跨站 Sec-Fetch-Site", func(t *testing.T) {
			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("Sec-Fetch-Site: cross-site 应 403，实际 %d", rec.Code)
			}
		})
	}
}

// TestQAIconEndpointRobustness 是 B9：非法 id 不许 500；删源后残留文件要清掉。
func TestQAIconEndpointRobustness(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	for _, path := range []string{
		"/api/icons/abc",
		"/api/icons/0",
		"/api/icons/-1",
		"/api/icons/9223372036854775808", // 超过 int64
		"/api/icons/999999999999",
	} {
		rec := httptestGet(t, srv, path)
		if rec.Code >= 500 {
			t.Fatalf("%s 不许 500，实际 %d", path, rec.Code)
		}
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("%s 应 400/404，实际 %d", path, rec.Code)
		}
	}

	// 删源之后，同 id 的图标文件必须已清理，接口不再 200。
	f := mustCreateSettingsFeed(t, st, "https://example.com/feed.xml", "有图标的源")
	srv.fetch = iconServer(`<html><head><link rel="icon" href="/i.png"></head></html>`,
		"/i.png", mustPNG(t), "image/png")
	if got := srv.ensureFavicon(context.Background(), f.ID, "https://example.com/"); got == "" {
		t.Fatal("前置条件错：图标应已缓存")
	}
	if rec := httptestGet(t, srv, iconPublicURL(f.ID)); rec.Code != http.StatusOK {
		t.Fatalf("前置条件错：图标接口应 200，实际 %d", rec.Code)
	}

	if rec := doWrite(t, srv, http.MethodDelete, "/api/feeds/"+itoa(f.ID), ""); rec.Code != http.StatusOK {
		t.Fatalf("删源应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec := httptestGet(t, srv, iconPublicURL(f.ID)); rec.Code == http.StatusOK {
		t.Fatalf("源已删除，图标接口不该再 200（残留文件未清理），实际 %d", rec.Code)
	}
	if _, err := os.Stat(srv.iconPath(f.ID)); !os.IsNotExist(err) {
		t.Fatalf("源已删除，图标文件应已清理，实际 err=%v", err)
	}
}

// =============================================================================
// C. 抓取边界
// =============================================================================

// TestQAFetchContentSizeLimit 是 C10 的大小上限：
// 6MB 页面必须整份放弃（502），绝不能截断后入库。
func TestQAFetchContentSizeLimit(t *testing.T) {
	srv, st := newSettingsServerForQA(t)

	huge := append([]byte("<html><body><article><p>"),
		bytes.Repeat([]byte("a"), 6<<20)...)
	huge = append(huge, []byte("</p></article></body></html>")...)
	if len(huge) <= fullTextMaxBytes {
		t.Fatalf("前置条件错：测试页面必须大于 %d 字节，实际 %d", fullTextMaxBytes, len(huge))
	}

	var hits int64
	srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt64(&hits, 1)
		return qaResponse(req, http.StatusOK, "text/html", huge), nil
	})

	_, ids := mustFeedWithEntries(t, st, "https://example.com/big.xml", "大页面源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/huge"),
	})
	before := mustEntry(t, st, ids[0])

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("超 5MB 页面应 502，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if body := qaDecodeAPIError(t, rec.Body.String()); body.Code != "fetch_content_failed" {
		t.Fatalf("错误码应为 fetch_content_failed，实际 %q", body.Code)
	}
	if atomic.LoadInt64(&hits) != 1 {
		t.Fatalf("应只发一次请求，实际 %d", hits)
	}

	after := mustEntry(t, st, ids[0])
	if after.Content != "" || after.Content != before.Content {
		t.Fatalf("超限失败后 content 必须保持为空，实际 %q", after.Content)
	}
	if after.Summary != before.Summary {
		t.Fatal("超限失败后 summary 不许被改动")
	}
}

// TestQAFetchContentUpstreamNotOK 是 C10 的非 2xx：404 / 500 都映射成 502。
func TestQAFetchContentUpstreamNotOK(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError, http.StatusForbidden} {
		t.Run(fmt.Sprintf("原站 %d", status), func(t *testing.T) {
			srv, st := newSettingsServerForQA(t)
			srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
				return qaResponse(req, status, "text/html", []byte("<html><body>err</body></html>")), nil
			})

			_, ids := mustFeedWithEntries(t, st, "https://example.com/"+itoa(int64(status))+".xml",
				"原站错误源", []store.Entry{
					mkEntry(0, "g0", "https://example.com/p"),
				})
			before := mustEntry(t, st, ids[0])

			rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("原站 %d 应映射成 502，实际 %d：%s", status, rec.Code, rec.Body.String())
			}
			after := mustEntry(t, st, ids[0])
			if after.Content != "" || after.Summary != before.Summary {
				t.Fatalf("失败后 content/summary 必须保持原样，实际 content=%q summary=%q",
					after.Content, after.Summary)
			}
		})
	}
}

// TestQAFetchContentEmptyBodyIsReadableError 是 C10 的空正文：
// 纯 JS 页面必须给可读错误，不能写入空 content。
func TestQAFetchContentEmptyBodyIsReadableError(t *testing.T) {
	srv, st := newSettingsServerForQA(t)

	jsOnly := `<!doctype html><html><head><title>SPA</title>
		<script src="/app.js"></script></head>
		<body><div id="root"></div><script>window.__render()</script></body></html>`

	srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
		return qaResponse(req, http.StatusOK, "text/html", []byte(jsOnly)), nil
	})

	_, ids := mustFeedWithEntries(t, st, "https://example.com/spa.xml", "SPA 源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/spa"),
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	if rec.Code == http.StatusOK {
		t.Fatalf("纯 JS 空正文不该 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := qaDecodeAPIError(t, rec.Body.String())
	if strings.TrimSpace(body.Message) == "" {
		t.Fatal("必须有可读的失败原因，不能是空 message")
	}
	if stored := mustEntry(t, st, ids[0]).Content; stored != "" {
		t.Fatalf("抽不出正文时绝不能写入 content，实际 %q", stored)
	}
}

// TestQAFetchContentCachedNoRefetch 是 C11：二次调用不重抓，?refresh=1 才重抓。
func TestQAFetchContentCachedNoRefetch(t *testing.T) {
	srv, st := newSettingsServerForQA(t)

	paragraphs := strings.Repeat("<p>这段正文足够长，让抽取器认为它是主要内容。</p>", 14)
	page := `<html><head><title>t</title></head><body><article><h1>h</h1>` +
		paragraphs + `</article></body></html>`

	var hits int64
	srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt64(&hits, 1)
		return qaResponse(req, http.StatusOK, "text/html", []byte(page)), nil
	})

	_, ids := mustFeedWithEntries(t, st, "https://example.com/cache2.xml", "缓存源2", []store.Entry{
		mkEntry(0, "g0", "https://example.com/p"),
	})
	path := "/api/entries/" + itoa(ids[0]) + "/fetch-content"

	first := doWrite(t, srv, http.MethodPost, path, "")
	if first.Code != http.StatusOK {
		t.Fatalf("首次应 200，实际 %d：%s", first.Code, first.Body.String())
	}
	if n := atomic.LoadInt64(&hits); n != 1 {
		t.Fatalf("首次应出网 1 次，实际 %d", n)
	}

	second := doWrite(t, srv, http.MethodPost, path, "")
	if second.Code != http.StatusOK {
		t.Fatalf("二次应 200，实际 %d：%s", second.Code, second.Body.String())
	}
	var cached struct {
		Cached bool `json:"cached"`
	}
	_ = json.Unmarshal(second.Body.Bytes(), &cached)
	if !cached.Cached {
		t.Fatal("二次调用必须返回 cached=true")
	}
	if n := atomic.LoadInt64(&hits); n != 1 {
		t.Fatalf("缓存命中不许再出网，实际出网 %d 次", n)
	}

	third := doWrite(t, srv, http.MethodPost, path+"?refresh=1", "")
	if third.Code != http.StatusOK {
		t.Fatalf("refresh 应 200，实际 %d：%s", third.Code, third.Body.String())
	}
	if n := atomic.LoadInt64(&hits); n != 2 {
		t.Fatalf("?refresh=1 应重抓一次（累计 2 次），实际 %d", n)
	}
}

// TestQAFetchContentRefreshFailureKeepsOldContent 是 C12 的加强版：
// 已经有全文时 refresh 失败，旧全文必须留着（这是最容易写出「先清空再抓」的地方）。
func TestQAFetchContentRefreshFailureKeepsOldContent(t *testing.T) {
	srv, st := newSettingsServerForQA(t)
	ctx := context.Background()

	_, ids := mustFeedWithEntries(t, st, "https://example.com/refresh.xml", "刷新失败源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/p"),
	})
	const oldContent = "<p>这是一份已经抓好的旧全文。</p>"
	if err := st.SetEntryContent(ctx, ids[0], oldContent); err != nil {
		t.Fatalf("写入旧全文失败: %v", err)
	}
	before := mustEntry(t, st, ids[0])

	srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
		return qaResponse(req, http.StatusInternalServerError, "text/html", []byte("boom")), nil
	})

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content?refresh=1", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("refresh 失败应 502，实际 %d：%s", rec.Code, rec.Body.String())
	}

	after := mustEntry(t, st, ids[0])
	if after.Content != oldContent {
		t.Fatalf("refresh 失败必须保留旧全文，实际 %q（原 %q）", after.Content, oldContent)
	}
	if after.Summary != before.Summary {
		t.Fatal("refresh 失败不许动 summary")
	}
}

// TestQAFetchContentTimeoutBudget是一个常量门禁：
// PLAN 要求单次出网 10s、端到端留 2s 余量。
func TestQAFetchContentTimeoutBudget(t *testing.T) {
	if outboundTimeout != 10*time.Second {
		t.Fatalf("单次出网超时应为 10s（PLAN §2 #8），实际 %v", outboundTimeout)
	}
	if fetchContentTimeout <= outboundTimeout {
		t.Fatalf("端到端预算必须大于单次出网预算，实际 %v <= %v",
			fetchContentTimeout, outboundTimeout)
	}
	if fetchContentTimeout > 20*time.Second {
		t.Fatalf("端到端预算过大（%v），10s 超时对用户没有意义", fetchContentTimeout)
	}
	if fullTextMaxBytes != 5<<20 {
		t.Fatalf("全文读取上限应为 5MB，实际 %d", fullTextMaxBytes)
	}
	if iconMaxBytes != 256<<10 {
		t.Fatalf("图标上限应为 256KB，实际 %d", iconMaxBytes)
	}
}

// TestQAFetchContentAbortsAtOutboundTimeout 是 C10 的超时：
// 造一个 15s 才响应的传输层，断言 safeFetcher 在 ~10s 放弃、接口回 502。
func TestQAFetchContentAbortsAtOutboundTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过一次真实的 10s 超时验证（-short）")
	}

	srv, st := newSettingsServerForQA(t)

	// 假传输层：一直阻塞到 safeFetcher 的 10s 子 ctx 到期为止。
	srv.fetch = qaFetcherWith(func(req *http.Request) (*http.Response, error) {
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(15 * time.Second):
			return qaResponse(req, http.StatusOK, "text/html",
				[]byte("<html><body>x</body></html>")), nil
		}
	})

	_, ids := mustFeedWithEntries(t, st, "https://example.com/slow.xml", "慢站源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/slow"),
	})

	start := time.Now()
	rec := doWrite(t, srv, http.MethodPost, "/api/entries/"+itoa(ids[0])+"/fetch-content", "")
	elapsed := time.Since(start)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("超时应 502，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if elapsed < 8*time.Second {
		t.Fatalf("放弃得太早（%v）：10s 预算还没用完，正常慢站会被误杀", elapsed)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("放弃得太晚（%v）：超时预算没生效", elapsed)
	}
	if stored := mustEntry(t, st, ids[0]).Content; stored != "" {
		t.Fatalf("超时后不能写入 content，实际 %q", stored)
	}
	t.Logf("15s 慢站：客户端在 %v 放弃并返回 502", elapsed.Round(100*time.Millisecond))
}

// =============================================================================
// D. 前端（HTTP 层 + 静态断言；本机无浏览器，见报告「未覆盖项」）
// =============================================================================

// TestQAUnreadViewRegression 是 D13：未读视图死链的回归。
func TestQAUnreadViewRegression(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	_, ids := mustFeedWithEntries(t, st, "https://example.com/unread2.xml", "未读源2", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
	})
	if rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[2]), `{"isRead":true}`); rec.Code != http.StatusOK {
		t.Fatalf("标已读失败: %d %s", rec.Code, rec.Body.String())
	}

	cases := []struct {
		path       string
		wantItems  int
		wantTitle  string
		wantUnread bool
	}{
		{path: "/?view=unread", wantItems: 2, wantTitle: "未读", wantUnread: true},
		{path: "/?unread=1", wantItems: 2, wantTitle: "未读", wantUnread: true},
		{path: "/?view=bogus", wantItems: 3, wantTitle: "全部文章", wantUnread: false},
		{path: "/", wantItems: 3, wantTitle: "全部文章", wantUnread: false},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptestGet(t, srv, tc.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 应 200，实际 %d", tc.path, rec.Code)
			}
			html := rec.Body.String()

			if got := strings.Count(html, `<li class="item`); got != tc.wantItems {
				t.Fatalf("%s 应有 %d 篇，实际 %d 篇", tc.path, tc.wantItems, got)
			}
			if !strings.Contains(html, `<h1 class="stream-title">`+tc.wantTitle+`</h1>`) {
				t.Fatalf("%s 标题应为「%s」", tc.path, tc.wantTitle)
			}
			wantAttr := `data-unread=""`
			if tc.wantUnread {
				wantAttr = `data-unread="1"`
			}
			if !strings.Contains(html, wantAttr) {
				t.Fatalf("%s 列表应带 %s", tc.path, wantAttr)
			}
		})
	}
}

// TestQAFrontendFailureIsNotSilent 是 D14 的后端侧：
// 失败必须是「非 2xx + 带 message 的 JSON」，前端 apiJSON 才会 throw 并回滚。
//
// 若失败返回 200 或空 body，前端会「假装成功」。
func TestQAFrontendFailureIsNotSilent(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	_, ids := mustFeedWithEntries(t, st, "https://example.com/silent.xml", "静默源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
	})

	cases := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{name: "PATCH 不存在的文章", method: http.MethodPatch, path: "/api/entries/999999", body: `{"isRead":true}`, want: http.StatusNotFound},
		{name: "fetch-content 不存在的文章", method: http.MethodPost, path: "/api/entries/999999/fetch-content", body: "", want: http.StatusNotFound},
		{name: "PATCH 非法 id", method: http.MethodPatch, path: "/api/entries/abc", body: `{"isRead":true}`, want: http.StatusBadRequest},
		{name: "PATCH 空 body", method: http.MethodPatch, path: "/api/entries/" + itoa(ids[0]), body: `{}`, want: http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doWrite(t, srv, tc.method, tc.path, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("应 %d，实际 %d：%s", tc.want, rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Fatalf("错误响应必须是 JSON（前端 res.json() 才拿得到 message），实际 %q", ct)
			}
			body := qaDecodeAPIError(t, rec.Body.String())
			if body.Code == "" || strings.TrimSpace(body.Message) == "" {
				t.Fatalf("必须有 code 与可读 message，实际 %+v", body)
			}
		})
	}

	// 全部失败路径都不许改状态。
	if mustEntry(t, st, ids[0]).IsRead {
		t.Fatal("失败路径不该把文章标成已读")
	}
}

// funcBody 从源码里切出 `function xxx(...) {` 到收尾 `  }` 之间的文本。
//
// 不做真正的语法分析，也不需要：app.js 是 IIFE 内 2 空格缩进的函数声明，
// 收尾行就是恰好两空格的 `}`（嵌套的匿名函数缩进更深，不会误判）。
// 找不到函数头时返回 ok=false，让调用方退化成全局断言。
func funcBody(src, header string) (string, bool) {
	start := strings.Index(src, header)
	if start < 0 {
		return "", false
	}
	rest := src[start:]
	if end := strings.Index(rest, "\n  }\n"); end >= 0 {
		return rest[:end], true
	}
	return rest, true
}

// TestQAFrontendStaticContract 是 D14/D15/D16 的静态契约（浏览器不可用时的降级）。
//
// 断言的是「前端代码里必须存在的、少一条就会出 bug 的关键点」，
// 而不是 UI 呈现。UI 呈现见报告「未覆盖项」。
func TestQAFrontendStaticContract(t *testing.T) {
	js, err := os.ReadFile(filepath.Join("..", "web", "static", "app.js"))
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	src := string(js)

	css, err := os.ReadFile(filepath.Join("..", "web", "static", "app.css"))
	if err != nil {
		t.Fatalf("读取 app.css 失败: %v", err)
	}
	cssSrc := string(css)

	mustContain := func(name, haystack string, needles ...string) {
		t.Helper()
		for _, n := range needles {
			if !strings.Contains(haystack, n) {
				t.Fatalf("%s 里应包含 %q（少它就会出对应缺陷）", name, n)
			}
		}
	}

	// 写请求必须带 JSON Content-Type，否则 csrfGuard 会 403。
	mustContain("app.js", src,
		`"Content-Type": "application/json"`,
		`/api/entries/`,
		`/fetch-content`,
	)
	// fetch-content 无 body 也必须传 {}，否则 Content-Type 缺失。
	mustContain("app.js", src, `/fetch-content", {}`)

	// 打开即已读（2026-12-11 把「滚动自动已读」整套删掉了）：
	// 打开文章后静默标已读，且当前列表项要保留（keepInList）——
	// 否则在「未读」视图里点开一篇，那一项会从鼠标底下消失。
	mustContain("app.js", src, `markOpenedAsRead`, `keepInList: true`)
	if strings.Contains(src, "AUTO_READ_RATIO") || strings.Contains(src, `"zfeed.autoRead"`) {
		t.Fatalf("滚动自动已读应已删除，app.js 里不该再有 AUTO_READ_* / zfeed.autoRead")
	}

	// 筛选视图里改状态要能摘掉这一项（未读视图标已读、星标视图取消星标）。
	mustContain("app.js", src,
		`dropFromFilteredList`,
		`d.unread === "1" && patch.isRead === true`,
		`d.starred === "1" && patch.isStarred === false`,
	)

	// 失败不许假装成功：非 2xx 必须 throw。
	mustContain("app.js", src, `if (!res.ok)`, `throw err`)

	// favicon 回落：error 事件必须用捕获阶段（img 的 error 不冒泡）。
	mustContain("app.js", src, `feed-icon`, `is-broken`, `true`)

	// 列表项确实带 is-unread（前端摘除/切换依赖它）。
	mustContain("app.css", cssSrc, `.feed-icon.is-broken`, `.tool-btn.is-on`)

	// 列表刷新必须把「非 2xx」和「真空列表」分开：
	//   非 2xx → throw 到 catch，只 toast，DOM 一个字符不动；
	//   200 + 空 body → 合法空视图，才清空列表。
	// 曾经的 `res.ok ? res.text() : ""` 把两者折成同一个空串，一次 500 就会把
	// 屏幕上的文章全抹掉且毫无提示（数据没丢，但用户以为全没了）。
	mustContain("app.js", src, `if (!res.ok) throw new Error("refresh failed")`)
	if body, ok := funcBody(src, "function refreshList()"); ok {
		if strings.Contains(body, `res.ok ? res.text() : ""`) {
			t.Fatal("refreshList 不该再把非 2xx 折成空串：那会把 500 当成空列表")
		}
		if !strings.Contains(body, `html && html.trim() ? html : ""`) {
			t.Fatal("refreshList 必须保留「200 + 空 body 才清空列表」这条分支")
		}
	} else if !strings.Contains(src, `html && html.trim() ? html : ""`) {
		t.Fatal("app.js 里找不到 refreshList 的函数体，也找不到「空 body 清空列表」的分支")
	}

	// 右键菜单（左栏订阅源「全部标为已读」/ 中间栏列表「刷新」）：
	// 两个容器都必须在 body 末尾、样式只有一个 .ctx-menu；判定里必须有
	// closest("#entry-list") —— 只用 li.item 的话，空列表时右键就没菜单了。
	layoutHTML, err := os.ReadFile(filepath.Join("..", "web", "templates", "layout.html"))
	if err != nil {
		t.Fatalf("读取 layout.html 失败: %v", err)
	}
	mustContain("layout.html", string(layoutHTML),
		`id="list-ctx-menu"`, `data-action="ctx-refresh-list"`,
		`id="feed-ctx-menu"`, `data-action="ctx-mark-read"`,
	)
	mustContain("app.js", src,
		`closest("#entry-list")`,
		`case "ctx-refresh-list":`,
	)

	entries, err := os.ReadFile(filepath.Join("..", "web", "templates", "partials", "entries.html"))
	if err != nil {
		t.Fatalf("读取 entries.html 失败: %v", err)
	}
	mustContain("entries.html", string(entries), `is-unread`, `data-entry-id`)

	stream, err := os.ReadFile(filepath.Join("..", "web", "templates", "partials", "stream.html"))
	if err != nil {
		t.Fatalf("读取 stream.html 失败: %v", err)
	}
	mustContain("stream.html", string(stream), `data-unread`, `data-starred`)

	// 窄屏工具按钮 >= 44px（PLAN §2 #13）：必须在 max-width:899px 那一档里。
	mustContain("app.css", cssSrc, `min-height: 44px`, `min-width: 44px`)
	if strings.Index(cssSrc, `min-height: 44px`) < strings.Index(cssSrc, `@media (max-width: 899px)`) {
		t.Fatal("44px 规则必须写在窄屏媒体查询里，否则桌面端也会被撑大")
	}
}

// =============================================================================
// E. 回归
// =============================================================================

// TestQASubscriptionLoopEndToEnd 是 E18：
// 建源 → 立即抓 → 列表/阅读 → 分页游标不重复不丢；重复添加报明确错误。
func TestQASubscriptionLoopEndToEnd(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	upstream := newRSSUpstream(t)
	defer upstream.Close()

	rec := doWrite(t, srv, http.MethodPost, "/api/feeds", `{"url":"`+upstream.URL+`/feed.xml"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("建源应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Feed     store.Feed `json:"feed"`
		Inserted int        `json:"inserted"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析建源响应失败: %v：%s", err, rec.Body.String())
	}
	if created.Inserted != 2 {
		t.Fatalf("首次抓取应入库 2 篇，实际 %d", created.Inserted)
	}

	// 列表页能看到两篇。
	index := httptestGet(t, srv, "/")
	if got := strings.Count(index.Body.String(), `<li class="item`); got != 2 {
		t.Fatalf("列表应有 2 篇，实际 %d", got)
	}

	// 阅读区片段能打开每一篇。
	entriesBody := httptestGet(t, srv, "/partials/entries?limit=30").Body.String()
	if !strings.Contains(entriesBody, "第一篇") || !strings.Contains(entriesBody, "第二篇") {
		t.Fatalf("列表片段应含两篇标题，实际 %s", entriesBody)
	}

	// 分页游标：limit=1 逐页翻，不能重复也不能丢。
	seen := make(map[string]bool)
	cursor := ""
	for page := 0; page < 10; page++ {
		q := "/partials/entries?limit=1"
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		body := httptestGet(t, srv, q).Body.String()
		if strings.TrimSpace(body) == "" {
			break
		}
		ids := qaExtractEntryIDs(body)
		if len(ids) != 1 {
			t.Fatalf("每页应 1 篇，实际 %v（HTML %s）", ids, body)
		}
		if seen[ids[0]] {
			t.Fatalf("分页出现重复文章 %s（游标不单调）", ids[0])
		}
		seen[ids[0]] = true
		cursor = qaExtractCursor(body)
		if cursor == "" {
			break
		}
	}
	if len(seen) != 2 {
		t.Fatalf("翻页应恰好覆盖 2 篇，实际 %d 篇：%v", len(seen), seen)
	}

	// 重复添加必须 409 duplicate_feed。
	dup := doWrite(t, srv, http.MethodPost, "/api/feeds", `{"url":"`+upstream.URL+`/feed.xml"}`)
	if dup.Code != http.StatusConflict {
		t.Fatalf("重复添加应 409，实际 %d：%s", dup.Code, dup.Body.String())
	}
	if body := qaDecodeAPIError(t, dup.Body.String()); body.Code != "duplicate_feed" {
		t.Fatalf("错误码应为 duplicate_feed，实际 %q", body.Code)
	}
}

// TestQATrimStarredExempt 是 E19 的星标豁免：
// 星标文章即使落在保留窗口之外也不许被删；总行数会因此略超上限（设计取舍）。
func TestQATrimStarredExempt(t *testing.T) {
	_, st, dbPath := newSettingsTestServerWithDB(t)
	ctx := context.Background()

	f := mustCreateSettingsFeed(t, st, "https://example.com/starexempt.xml", "星标豁免源")

	const total = 200
	items := make([]store.Entry, total)
	for i := range items {
		items[i] = mkPatchEntry(i) // index 越大越旧
	}
	inserted, err := st.InsertEntries(ctx, f.ID, items)
	if err != nil {
		t.Fatalf("入库失败: %v", err)
	}
	if inserted != total {
		t.Fatalf("前置条件错：应插入 %d 条，实际 %d", total, inserted)
	}

	// 把最旧的一篇标星（它必然落在保留窗口之外）。
	oldestGUID := fmt.Sprintf("g%04d", total-1)
	qaExec(t, dbPath, `UPDATE entries SET is_starred = 1 WHERE feed_id = ? AND guid = ?`, f.ID, oldestGUID)

	removed, err := st.TrimEntries(ctx, f.ID, 60)
	if err != nil {
		t.Fatalf("TrimEntries 失败: %v", err)
	}
	// 窗口 60 条 + 1 条窗口外的星标豁免 → 应删 200-60-1 = 139 行。
	if want := total - 60 - 1; removed != int64(want) {
		t.Fatalf("应删掉 %d 行，实际 %d（星标被误删会少于这个数）", want, removed)
	}

	if got := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE feed_id = ? AND guid = ?`,
		f.ID, oldestGUID); got != 1 {
		t.Fatal("星标文章必须豁免裁旧，实际已被删除")
	}
	// 60 条窗口 + 1 条豁免的星标 = 61。
	if got := qaTotal(t, dbPath, f.ID); got != 61 {
		t.Fatalf("保留窗口 60 + 1 篇豁免星标应为 61 行，实际 %d", got)
	}

	// 再跑一轮：不该有任何变化（没有重插重删）。
	removed2, err := st.TrimEntries(ctx, f.ID, 60)
	if err != nil {
		t.Fatalf("第二轮 TrimEntries 失败: %v", err)
	}
	if removed2 != 0 {
		t.Fatalf("第二轮不该再删任何行，实际 %d", removed2)
	}
	if got := qaTotal(t, dbPath, f.ID); got != 61 {
		t.Fatalf("第二轮后仍应是 61 行，实际 %d", got)
	}

	// 重复入库同一批：被裁掉的 139 行会被重新插入（这是裁旧的必然结果），
	// 但绝不能产生重复行 —— guid 唯一约束必须挡住。
	again, err := st.InsertEntries(ctx, f.ID, items)
	if err != nil {
		t.Fatalf("重复入库失败: %v", err)
	}
	if again != 139 {
		t.Fatalf("被裁掉的 139 行应被重新插入，实际 inserted=%d", again)
	}
	dup := qaScalar(t, dbPath, `
		SELECT COUNT(*) FROM (
			SELECT guid FROM entries WHERE feed_id = ? GROUP BY guid HAVING COUNT(*) > 1
		)`, f.ID)
	if dup != 0 {
		t.Fatalf("重复入库产生了 %d 个重复 guid", dup)
	}
	if got := qaTotal(t, dbPath, f.ID); got != total {
		t.Fatalf("重新入库后应回到 %d 行，实际 %d", total, got)
	}

	// 再裁一次必须又收敛到 61，星标仍然在。
	if _, err := st.TrimEntries(ctx, f.ID, 60); err != nil {
		t.Fatalf("重新入库后裁旧失败: %v", err)
	}
	if got := qaTotal(t, dbPath, f.ID); got != 61 {
		t.Fatalf("再次裁旧后应为 61 行，实际 %d", got)
	}
	if got := qaScalar(t, dbPath, `SELECT COUNT(*) FROM entries WHERE feed_id = ? AND guid = ?`,
		f.ID, oldestGUID); got != 1 {
		t.Fatal("星标文章在第二轮裁旧后仍必须保留")
	}
}

// TestQAProxyConstraintsStillShared 是 E20：
// 图片代理与 favicon/全文抓取共用同一个出网客户端，四道约束仍在。
//
// 注意：四道约束并不都在 checkProxyURL 里 —— 协议/端口在 checkProxyURL，
// 「只连公网 IP」在 safeDialContext（每条连接都会重新解析校验）。
// 所以「内网 IP」这一类必须走到真实 Dial 才算验证到，这里用 handleProxy 端到端打。
func TestQAProxyConstraintsStillShared(t *testing.T) {
	// 共用同一实例：改一处就同时生效（这是「不会漏掉一份校验」的前提）。
	if got := newSafeFetcher("zfeed/qa").client; got != proxyClient {
		t.Fatal("safeFetcher 必须复用 proxyClient，否则 SSRF 校验会有第二份实现")
	}

	// 第一道：协议与端口。
	for _, tc := range []struct {
		raw     string
		wantErr bool
	}{
		{raw: "http://example.com:8888/x.png", wantErr: true},
		{raw: "http://example.com:22/x.png", wantErr: true},
		{raw: "file:///etc/passwd", wantErr: true},
		{raw: "gopher://example.com/x", wantErr: true},
		{raw: "http:///nohost", wantErr: true},
		{raw: "https://example.com/x.png", wantErr: false},
		{raw: "http://example.com/x.png", wantErr: false},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("测试地址不合法: %s", tc.raw)
		}
		if gotErr := checkProxyURL(u) != nil; gotErr != tc.wantErr {
			t.Fatalf("checkProxyURL(%s) 是否报错 = %v，期望 %v", tc.raw, gotErr, tc.wantErr)
		}
	}

	// 第二道 + 端到端：内网 IP 必须由真实 Dial 拦下。
	srv, _ := newSettingsTestServer(t)
	for _, raw := range []string{
		"http://127.0.0.1/x.png",
		"http://192.168.1.1/x.png",
		"http://169.254.169.254/x.png",
		"http://[::1]/x.png",
	} {
		rec := httptestGet(t, srv, "/api/proxy?url="+url.QueryEscape(raw))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("代理 %s 必须被拒（502），实际 %d：%s", raw, rec.Code, rec.Body.String())
		}
	}

	// 第三道在 handler 内：协议/端口不合法在发请求前就是 400。
	rec := httptestGet(t, srv, "/api/proxy?url="+url.QueryEscape("http://example.com:8888/x.png"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非 80/443 端口应 400，实际 %d", rec.Code)
	}
	rec = httptestGet(t, srv, "/api/proxy")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 url 参数应 400，实际 %d", rec.Code)
	}

	if proxyMaxBytes != 5<<20 {
		t.Fatalf("图片代理上限应为 5MB，实际 %d", proxyMaxBytes)
	}
	if proxyTimeout != 10*time.Second {
		t.Fatalf("图片代理超时应为 10s，实际 %v", proxyTimeout)
	}
	if proxyMaxRedirects != 5 {
		t.Fatalf("图片代理重定向上限应为 5，实际 %d", proxyMaxRedirects)
	}
}

// ---------- 小工具 ----------

// newSettingsServerForQA 起一个测试 server，并把出网入口换成「可控」的实现。
func newSettingsServerForQA(t *testing.T) (*Server, *store.Store) {
	t.Helper()

	srv, st := newSettingsTestServer(t)
	// 默认给一个必定失败的出网实现：任何没显式替换 fetch 的用例都不会碰真网络。
	srv.fetch = qaFetcherWith(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("QA 测试未配置出网响应")
	})
	return srv, st
}

// qaExtractEntryIDs 从列表片段里抠出 data-entry-id。
func qaExtractEntryIDs(html string) []string {
	const marker = `data-entry-id="`
	out := make([]string, 0, 4)
	for {
		i := strings.Index(html, marker)
		if i < 0 {
			return out
		}
		rest := html[i+len(marker):]
		j := strings.Index(rest, `"`)
		if j < 0 {
			return out
		}
		out = append(out, rest[:j])
		html = rest[j:]
	}
}

// qaExtractCursor 从列表片段里抠出 data-cursor-next。
func qaExtractCursor(html string) string {
	const marker = `data-cursor-next="`
	i := strings.Index(html, marker)
	if i < 0 {
		return ""
	}
	rest := html[i+len(marker):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	return rest[:j]
}
