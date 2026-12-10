package store

import (
	"context"
	"errors"
	"testing"
)

// TestUpdateFeedFolderForeignKey 覆盖 QA 报的第 1 个问题：
// PATCH 一个不存在的 folderId 必须得到哨兵错误（上层映射成 400），
// 而不是把驱动的约束失败原样透出去变成 500。
func TestUpdateFeedFolderForeignKey(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	feed := mustCreateFeed(t, st, "https://example.com/feed.xml")

	t.Run("分组不存在", func(t *testing.T) {
		bogus := int64(99999)
		_, err := st.UpdateFeed(ctx, feed.ID, FeedUpdate{FolderID: &bogus})
		if !errors.Is(err, ErrFolderNotFound) {
			t.Fatalf("应返回 ErrFolderNotFound，实际 %v", err)
		}
	})

	t.Run("分组存在", func(t *testing.T) {
		res, err := st.db.ExecContext(ctx, `INSERT INTO folders (name) VALUES ('技术')`)
		if err != nil {
			t.Fatalf("插入测试分组失败: %v", err)
		}
		folderID, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("读取分组 id 失败: %v", err)
		}

		updated, err := st.UpdateFeed(ctx, feed.ID, FeedUpdate{FolderID: &folderID})
		if err != nil {
			t.Fatalf("挂到已存在的分组不该失败: %v", err)
		}
		if updated.FolderID == nil || *updated.FolderID != folderID {
			t.Fatalf("folder_id 应更新为 %d，实际 %v", folderID, updated.FolderID)
		}
	})

	t.Run("订阅源不存在优先", func(t *testing.T) {
		// 源不存在时 UPDATE 命中 0 行，不会触发外键检查，
		// 因此这里必须仍然是 ErrFeedNotFound，不能被分组错误盖掉。
		bogus := int64(99999)
		_, err := st.UpdateFeed(ctx, feed.ID+1000, FeedUpdate{FolderID: &bogus})
		if !errors.Is(err, ErrFeedNotFound) {
			t.Fatalf("应优先返回 ErrFeedNotFound，实际 %v", err)
		}
	})
}

// TestIsForeignKeyViolation 确认错误码识别的边界，不误伤其他错误。
func TestIsForeignKeyViolation(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// 必须先有源：源不存在时 UPDATE 命中 0 行，SQLite 根本不做外键检查。
	feed := mustCreateFeed(t, st, "https://example.com/fk.xml")

	// 真实触发一次外键违例，拿到驱动原始错误。
	_, execErr := st.db.ExecContext(ctx,
		`UPDATE feeds SET folder_id = 424242 WHERE id = ?`, feed.ID)
	if execErr == nil {
		t.Fatal("预期触发外键约束失败")
	}
	if !isForeignKeyViolation(execErr) {
		t.Fatalf("应识别为外键违例，实际 %v", execErr)
	}

	if isForeignKeyViolation(nil) {
		t.Fatal("nil 不应被识别为外键违例")
	}
	if isForeignKeyViolation(errors.New("随便一个错误")) {
		t.Fatal("普通错误不应被识别为外键违例")
	}
}
