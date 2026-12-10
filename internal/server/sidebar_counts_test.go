package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tt22yui/zfeed/internal/store"
)

// TestSidebarCountsAreRealtime 盯住 PLAN §2 #9「未读计数实时正确」：
//
// 左栏「全部 / 未读 / 星标」三个数由 /partials/sidebar 每次实时查库渲染，
// 改了状态之后立刻再取一次就必须是新值 —— 不能是进程启动时算好的快照，
// 更不能被物理删除（删源 / 裁旧）甩在后面。
func TestSidebarCountsAreRealtime(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	f, ids := mustFeedWithEntries(t, st, "https://example.com/side.xml", "左栏源", []store.Entry{
		mkEntry(0, "g0", "https://example.com/0"),
		mkEntry(1, "g1", "https://example.com/1"),
		mkEntry(2, "g2", "https://example.com/2"),
	})

	assertSidebarCounts(t, srv, 3, 3, 0)

	// 标一篇已读 → 未读 2。
	if rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[0]), `{"isRead":true}`); rec.Code != http.StatusOK {
		t.Fatalf("标记已读失败: %d %s", rec.Code, rec.Body.String())
	}
	assertSidebarCounts(t, srv, 3, 2, 0)

	// 再打一个星标 → 星标 1，全部与未读不变。
	if rec := doWrite(t, srv, http.MethodPatch, "/api/entries/"+itoa(ids[1]), `{"isStarred":true}`); rec.Code != http.StatusOK {
		t.Fatalf("标记星标失败: %d %s", rec.Code, rec.Body.String())
	}
	assertSidebarCounts(t, srv, 3, 2, 1)

	// 全部已读 → 未读 0。
	if rec := doWrite(t, srv, http.MethodPost, "/api/entries/mark-read", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("全部已读失败: %d %s", rec.Code, rec.Body.String())
	}
	assertSidebarCounts(t, srv, 3, 0, 1)

	// 删源是物理删除：三个数必须立刻归零，不能等下一次进程重启。
	if rec := doWrite(t, srv, http.MethodDelete, "/api/feeds/"+itoa(f.ID), ""); rec.Code != http.StatusOK {
		t.Fatalf("删源失败: %d %s", rec.Code, rec.Body.String())
	}
	assertSidebarCounts(t, srv, 0, 0, 0)
}

// assertSidebarCounts 取一次左栏片段并断言三个计数。
func assertSidebarCounts(t *testing.T, srv *Server, all, unread, starred int) {
	t.Helper()

	rec := httptestGet(t, srv, "/partials/sidebar")
	if rec.Code != http.StatusOK {
		t.Fatalf("/partials/sidebar 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()

	for _, want := range []string{
		fmt.Sprintf(`data-role="nav-count-all">%d<`, all),
		fmt.Sprintf(`data-role="nav-count-unread">%d<`, unread),
		fmt.Sprintf(`data-role="nav-count-starred">%d<`, starred),
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("左栏片段里应出现 %q，实际：%s", want, html)
		}
	}
}
