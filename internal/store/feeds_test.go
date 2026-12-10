package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// TestUpdateFeedFolderIDZeroUnassigns 覆盖「源归了组就再也退不回来」这个缺口。
//
// 语义约定（internal/server/api.go 的 handlePatchFeed 与前端下拉共同依赖它）：
//   - folderId = 0  → 移出分组，库里写 NULL
//   - folderId > 0  → 挂到该分组（不存在则 ErrFolderNotFound）
//   - folderId < 0  → 接口层直接 400，store 层不做特殊处理
//
// 「写 0」是行不通的：folder_id 是外键，参考的 folders 表里没有 id=0 的行，
// SQLite 会以 787（foreign key constraint failed）打回来。所以这一支必须改写 NULL，
// 而且不能把 0 塞进 args —— 占位符按 sets 的顺序排，多一个参数会让后面的
// interval_min / max_entries 整体错位（这是这条用例真正守的东西）。
func TestUpdateFeedFolderIDZeroUnassigns(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	folder := mustFolder(t, st, "技术")
	feed := mustFeedInFolder(t, st, "https://example.com/a.xml", folder.ID)

	// 前置：确实挂上了，否则后面的「解绑成功」可能是空转。
	if got := readFeedFolderID(t, st, feed.ID); !got.Valid || got.Int64 != folder.ID {
		t.Fatalf("前置失败：源应挂在分组 %d 下，实际 %+v", folder.ID, got)
	}

	zero := int64(0)
	updated, err := st.UpdateFeed(ctx, feed.ID, FeedUpdate{FolderID: &zero})
	if err != nil {
		t.Fatalf("folderId=0 不该报错，实际 %v", err)
	}
	if updated.FolderID != nil {
		t.Fatalf("返回值里 FolderID 应为 nil（未分组），实际 %d", *updated.FolderID)
	}

	// 直接查表：只有 SQL NULL 才算真解绑，写 0 会被外键挡住，写空串更不可能。
	if got := readFeedFolderID(t, st, feed.ID); got.Valid {
		t.Fatalf("库里 folder_id 应为 NULL，实际 %d", got.Int64)
	}

	// 源本身不能被顺手删掉或改名。
	feeds, err := st.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("ListFeeds 失败: %v", err)
	}
	var found bool
	for _, f := range feeds {
		if f.ID == feed.ID {
			found = true
			if f.Title != feed.Title {
				t.Fatalf("解绑不该改标题：期望 %q，实际 %q", feed.Title, f.Title)
			}
		}
	}
	if !found {
		t.Fatal("解绑后源不见了")
	}

	// 分组还在（解绑只动 feeds.folder_id）。
	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	if got := findTestFolder(t, folders, folder.ID); got.FeedCount != 0 {
		t.Fatalf("解绑后分组源数应为 0，实际 %d", got.FeedCount)
	}
}

// TestUpdateFeedFolderIDUnknownStillErrors 确认 0 这一支没有把「分组不存在」的
// 校验整体绕掉：999999 这种 id 必须仍然是 ErrFolderNotFound（上层映射 400），
// 而不是被外键约束打成 500。
func TestUpdateFeedFolderIDUnknownStillErrors(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	feed := mustCreateFeed(t, st, "https://example.com/b.xml")

	bogus := int64(999999)
	_, err := st.UpdateFeed(ctx, feed.ID, FeedUpdate{FolderID: &bogus})
	if !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("应返回 ErrFolderNotFound，实际 %v", err)
	}

	// 失败不能留下半截状态。
	if got := readFeedFolderID(t, st, feed.ID); got.Valid {
		t.Fatalf("失败的更新不该改动 folder_id，实际 %d", got.Int64)
	}
}

// TestUpdateFeedFolderZeroKeepsOtherFields 盯住「0 不占 args」这个实现细节：
// folderId=0 与别的字段同批提交时，后面的占位符不能错位。
// 错位的表现很隐蔽（改的是相邻列），所以直接回读列值。
func TestUpdateFeedFolderZeroKeepsOtherFields(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	folder := mustFolder(t, st, "技术")
	feed := mustFeedInFolder(t, st, "https://example.com/c.xml", folder.ID)

	zero := int64(0)
	interval := 45
	maxEntries := 120
	updated, err := st.UpdateFeed(ctx, feed.ID, FeedUpdate{
		FolderID:    &zero,
		IntervalMin: &interval,
		MaxEntries:  &maxEntries,
	})
	if err != nil {
		t.Fatalf("同时解绑与改配置不该失败: %v", err)
	}
	if updated.IntervalMin != interval {
		t.Fatalf("interval_min 错位：期望 %d，实际 %d", interval, updated.IntervalMin)
	}
	if updated.MaxEntries != maxEntries {
		t.Fatalf("max_entries 错位：期望 %d，实际 %d", maxEntries, updated.MaxEntries)
	}
	if updated.FolderID != nil {
		t.Fatalf("folder_id 应被解绑，实际 %d", *updated.FolderID)
	}
}

// readFeedFolderID 直接查表读 folder_id，用 sql.NullInt64 区分「NULL」与「0」。
// 走 QueryRow 而不是 GetFeed，是为了不经过被测试代码自己的转换。
func readFeedFolderID(t *testing.T, st *Store, feedID int64) sql.NullInt64 {
	t.Helper()

	var got sql.NullInt64
	if err := st.db.QueryRow(`SELECT folder_id FROM feeds WHERE id = ?`, feedID).Scan(&got); err != nil {
		t.Fatalf("读取 folder_id 失败: %v", err)
	}
	return got
}
