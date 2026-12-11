package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// decodePurge 解析 `POST /api/entries/purge` 的响应。
func decodePurge(t *testing.T, raw string) int64 {
	t.Helper()

	var got struct {
		Deleted int64 `json:"deleted"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, raw)
	}
	return got.Deleted
}

// seedPurgeEntries 造一个源 + 四篇文章，并摆好三种状态：
// ids[0] 已读未星标（会被 mode=read 删）、ids[1] 已读且星标（保留）、
// ids[2] 未读未星标（保留）、ids[3] 未读且星标（保留）。
func seedPurgeEntries(t *testing.T, st *store.Store) []int64 {
	t.Helper()

	_, ids := mustFeedWithEntries(t, st, "https://example.com/purge.xml", "清理源", []store.Entry{
		mkEntry(0, "read", "https://example.com/0"),
		mkEntry(1, "read-star", "https://example.com/1"),
		mkEntry(2, "unread", "https://example.com/2"),
		mkEntry(3, "unread-star", "https://example.com/3"),
	})

	ctx := context.Background()
	yes := true
	if _, err := st.UpdateEntryFlags(ctx, ids[0], &yes, nil); err != nil {
		t.Fatalf("标已读失败: %v", err)
	}
	if _, err := st.UpdateEntryFlags(ctx, ids[1], &yes, &yes); err != nil {
		t.Fatalf("标已读 + 星标失败: %v", err)
	}
	if _, err := st.UpdateEntryFlags(ctx, ids[3], nil, &yes); err != nil {
		t.Fatalf("加星标失败: %v", err)
	}
	return ids
}

// TestPurgeEntriesModeRead 覆盖 mode=read：只删已读且未星标的文章。
func TestPurgeEntriesModeRead(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	ids := seedPurgeEntries(t, st)

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", `{"mode":"read"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("purge 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodePurge(t, rec.Body.String()); got != 1 {
		t.Fatalf("deleted 应为 1，实际 %d", got)
	}

	if _, err := st.GetEntry(context.Background(), ids[0]); !errors.Is(err, store.ErrEntryNotFound) {
		t.Fatalf("已读且未星标的文章应被删除，实际 err=%v", err)
	}
	for _, id := range []int64{ids[1], ids[2], ids[3]} {
		if _, err := st.GetEntry(context.Background(), id); err != nil {
			t.Fatalf("文章 %d 应保留: %v", id, err)
		}
	}
}

// TestPurgeEntriesModeAll 覆盖 mode=all：全删，含星标与未读。
func TestPurgeEntriesModeAll(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	seedPurgeEntries(t, st)

	rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", `{"mode":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("purge 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := decodePurge(t, rec.Body.String()); got != 4 {
		t.Fatalf("deleted 应为 4，实际 %d", got)
	}

	counts, err := st.EntryCounts(context.Background())
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	if counts.All != 0 {
		t.Fatalf("清空后文章应为 0，实际 %d", counts.All)
	}

	// 订阅源不受影响（设置页文案承诺「订阅源不受影响」；分组已删，文案随之收窄）。
	feeds, err := st.ListFeeds(context.Background())
	if err != nil {
		t.Fatalf("读取订阅源失败: %v", err)
	}
	if len(feeds) != 1 {
		t.Fatalf("清空文章不该删订阅源，实际剩 %d 个", len(feeds))
	}
}

// TestPurgeEntriesInvalidMode 非法 mode 必须 400 invalid_mode，且一行都不许删：
// 这个接口不可撤销，参数读错时必须拒绝执行，不能替用户猜一个更狠的默认值。
func TestPurgeEntriesInvalidMode(t *testing.T) {
	srv, st := newSettingsTestServer(t)
	seedPurgeEntries(t, st)

	for _, body := range []string{`{}`, `{"mode":""}`, `{"mode":"everything"}`, `{"mode":"READ"}`} {
		rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s 应 400，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
		var apiErr apiError
		if err := json.Unmarshal(rec.Body.Bytes(), &apiErr); err != nil {
			t.Fatalf("错误体解析失败: %v", err)
		}
		if apiErr.Code != "invalid_mode" {
			t.Fatalf("body=%s 的错误码应为 invalid_mode，实际 %q", body, apiErr.Code)
		}
	}

	counts, err := st.EntryCounts(context.Background())
	if err != nil {
		t.Fatalf("读取计数失败: %v", err)
	}
	if counts.All != 4 {
		t.Fatalf("非法 mode 不该删任何文章，实际剩 %d 篇", counts.All)
	}
}

// TestPurgeEntriesEmpty 空库返回 deleted=0（前端据此只提示「没有可清理的文章」）。
func TestPurgeEntriesEmpty(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	for _, body := range []string{`{"mode":"read"}`, `{"mode":"all"}`} {
		rec := doWrite(t, srv, http.MethodPost, "/api/entries/purge", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("空库 purge(%s) 应 200，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
		if got := decodePurge(t, rec.Body.String()); got != 0 {
			t.Fatalf("空库 purge(%s) 的 deleted 应为 0，实际 %d", body, got)
		}
	}
}
