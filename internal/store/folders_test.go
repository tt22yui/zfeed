package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// mustFolder 建一个分组，失败直接结束测试。
func mustFolder(t *testing.T, st *Store, name string) Folder {
	t.Helper()

	f, err := st.CreateFolder(context.Background(), name)
	if err != nil {
		t.Fatalf("创建测试分组 %q 失败: %v", name, err)
	}
	return f
}

// mustFeedInFolder 建一个已经挂在指定分组下的源。
func mustFeedInFolder(t *testing.T, st *Store, url string, folderID int64) Feed {
	t.Helper()

	f, err := st.CreateFeed(context.Background(),
		Feed{URL: url, Title: url, FolderID: &folderID})
	if err != nil {
		t.Fatalf("创建测试订阅源失败: %v", err)
	}
	return f
}

// findTestFolder 从列表里按 id 取分组，取不到直接 fail。
//
// 用 t.Fatalf 而不是返回 ok：所有调用点都是「这个组必须在列表里」，
// 让断言只写一行，失败信息里也不用到处重复。
func findTestFolder(t *testing.T, folders []Folder, id int64) Folder {
	t.Helper()

	for _, f := range folders {
		if f.ID == id {
			return f
		}
	}
	t.Fatalf("列表里找不到分组 %d（共 %d 个）", id, len(folders))
	return Folder{}
}

// folderNames 把当前顺序拼成 "A/B/C"，失败信息里一眼能看出顺序错在哪。
func folderNames(t *testing.T, st *Store) string {
	t.Helper()

	folders, err := st.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	names := make([]string, len(folders))
	for i, f := range folders {
		names[i] = f.Name
	}
	return strings.Join(names, "/")
}

// TestListFoldersEmpty 空库也要返回空切片而不是 nil：
// 接口会把它直接编码成 JSON，nil 会变成 {"folders":null}，前端一 forEach 就炸。
func TestListFoldersEmpty(t *testing.T) {
	st := newTestStore(t)

	folders, err := st.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	if folders == nil {
		t.Fatal("空库应返回空切片，不是 nil")
	}
	if len(folders) != 0 {
		t.Fatalf("空库不该有分组，实际 %d 个", len(folders))
	}
}

// TestCreateFolderAppendsToList 覆盖新建与列表顺序：
// 新组排在最后（position = 当前最大值 + 1），列表按 position 返回。
func TestCreateFolderAppendsToList(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	first := mustFolder(t, st, "技术")
	second := mustFolder(t, st, "生活")

	if first.ID <= 0 || second.ID <= first.ID {
		t.Fatalf("两个分组的 id 应递增，实际 %d / %d", first.ID, second.ID)
	}
	if second.Position <= first.Position {
		t.Fatalf("新组应排在最后：第一组 position=%d，第二组 position=%d",
			first.Position, second.Position)
	}
	if first.FeedCount != 0 || first.UnreadCount != 0 {
		t.Fatalf("新建分组的两个计数应为 0，实际 (%d, %d)", first.FeedCount, first.UnreadCount)
	}

	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	if len(folders) != 2 {
		t.Fatalf("应有 2 个分组，实际 %d 个", len(folders))
	}
	if folders[0].ID != first.ID || folders[1].ID != second.ID {
		t.Fatalf("列表顺序应为 %d,%d，实际 %d,%d",
			first.ID, second.ID, folders[0].ID, folders[1].ID)
	}
	if folders[0].Name != "技术" || folders[1].Name != "生活" {
		t.Fatalf("名字读了回来不一致：%q / %q", folders[0].Name, folders[1].Name)
	}
}

// TestListFoldersCountsFeedsNotEntries 是这次最容易写错的那个聚合的守门测试：
// FeedCount 必须是「源」的数量，不是「文章」的数量。
//
// 组里放 2 个源、共 5 篇文章（3 篇未读），再在组外放 4 篇未读文章：
//   - 若 COUNT(*) 误用成文章数，FeedCount 会变成 5；
//   - 若 JOIN 少了 folder 条件，UnreadCount 会变成 7。
func TestListFoldersCountsFeedsNotEntries(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	tech := mustFolder(t, st, "技术")
	empty := mustFolder(t, st, "空组")

	// 源 A：3 篇，其中 2 篇已读 → 未读 1。
	feedA := mustFeedInFolder(t, st, "https://a.example.com/feed", tech.ID)
	if _, err := st.InsertEntries(ctx, feedA.ID, []Entry{
		mkEntry("a1", "2026-12-09T04:00:00Z"),
		mkEntry("a2", "2026-12-09T03:00:00Z"),
		mkEntry("a3", "2026-12-09T02:00:00Z"),
	}); err != nil {
		t.Fatalf("源 A 入库失败: %v", err)
	}
	// 直接改表造「已读」：这一轮没有「按 guid 标已读」的 store 方法，
	// 而这里要的只是任意分布的两篇已读。
	if _, err := st.db.ExecContext(ctx,
		`UPDATE entries SET is_read = 1 WHERE feed_id = ? AND guid IN ('a1', 'a2')`,
		feedA.ID); err != nil {
		t.Fatalf("标记源 A 的文章已读失败: %v", err)
	}

	// 源 B：2 篇，全未读。
	feedB := mustFeedInFolder(t, st, "https://b.example.com/feed", tech.ID)
	if _, err := st.InsertEntries(ctx, feedB.ID, []Entry{
		mkEntry("b1", "2026-12-09T01:00:00Z"),
		mkEntry("b2", "2026-12-09T00:00:00Z"),
	}); err != nil {
		t.Fatalf("源 B 入库失败: %v", err)
	}

	// 组外的源：4 篇未读，它们一个都不许被算进「技术」组。
	outside := mustCreateFeed(t, st, "https://out.example.com/feed")
	if _, err := st.InsertEntries(ctx, outside.ID, []Entry{
		mkEntry("o1", "2026-12-09T04:00:00Z"),
		mkEntry("o2", "2026-12-09T03:00:00Z"),
		mkEntry("o3", "2026-12-09T02:00:00Z"),
		mkEntry("o4", "2026-12-09T01:00:00Z"),
	}); err != nil {
		t.Fatalf("组外源入库失败: %v", err)
	}

	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	if len(folders) != 2 {
		t.Fatalf("应有 2 个分组，实际 %d 个", len(folders))
	}

	got := findTestFolder(t, folders, tech.ID)
	if got.FeedCount != 2 {
		t.Fatalf("技术组应有 2 个源，实际 %d 个（数成文章数时会是 5）", got.FeedCount)
	}
	if got.UnreadCount != 3 {
		t.Fatalf("技术组应有 3 篇未读，实际 %d 篇（串到组外时会是 7）", got.UnreadCount)
	}

	// 没有源也没有文章的组：LEFT JOIN 不能把它算成 1 个源或者 NULL。
	emptyFolder := findTestFolder(t, folders, empty.ID)
	if emptyFolder.FeedCount != 0 || emptyFolder.UnreadCount != 0 {
		t.Fatalf("空组的两个计数应为 0，实际 (%d, %d)",
			emptyFolder.FeedCount, emptyFolder.UnreadCount)
	}
}

// TestFolderNameValidation 覆盖名字校验：按 rune 计长，入库前去掉首尾空白。
func TestFolderNameValidation(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	badCases := []struct {
		name    string
		input   string
		wantErr error
	}{
		{name: "空串", input: "", wantErr: ErrFolderNameEmpty},
		{name: "全空格", input: " \t\n ", wantErr: ErrFolderNameEmpty},
		{
			// 65 个汉字是 195 个字节：用 len() 判长时这里会被误判成「太长」
			// 从而通过，而 64 个汉字（192 字节）反而会被拒 —— 两个方向都错。
			name:    "65 个中文字符",
			input:   strings.Repeat("组", MaxFolderNameLen+1),
			wantErr: ErrFolderNameTooLong,
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := st.CreateFolder(ctx, tc.input); !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateFolder(%q) 应返回 %v，实际 %v", tc.input, tc.wantErr, err)
			}
			// 改名走同一套校验：只拦住创建的话，改个名照样能写进超长名字。
			f := mustFolder(t, st, "正常分组")
			if err := st.RenameFolder(ctx, f.ID, tc.input); !errors.Is(err, tc.wantErr) {
				t.Fatalf("RenameFolder(%q) 应返回 %v，实际 %v", tc.input, tc.wantErr, err)
			}
		})
	}

	t.Run("64 个中文字符要通过", func(t *testing.T) {
		longest := strings.Repeat("组", MaxFolderNameLen)
		f, err := st.CreateFolder(ctx, longest)
		if err != nil {
			t.Fatalf("%d 个中文字符应在长度上限内，实际报错: %v", MaxFolderNameLen, err)
		}
		if f.Name != longest {
			t.Fatalf("名字被改动了：期望 %q，实际 %q", longest, f.Name)
		}
	})

	t.Run("首尾空白被去掉", func(t *testing.T) {
		f, err := st.CreateFolder(ctx, "  技术  ")
		if err != nil {
			t.Fatalf("创建分组失败: %v", err)
		}
		if f.Name != "技术" {
			t.Fatalf("返回值应已去掉空白，实际 %q", f.Name)
		}
		var stored string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM folders WHERE id = ?`, f.ID).Scan(&stored); err != nil {
			t.Fatalf("回读分组名失败: %v", err)
		}
		if stored != "技术" {
			t.Fatalf("库里的名字应已去掉空白，实际 %q", stored)
		}
	})
}

// TestRenameFolderNotFound 覆盖改名的不存在分支，并确认正常改名真的落库。
func TestRenameFolderNotFound(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	const missing = int64(424242)
	if err := st.RenameFolder(ctx, missing, "新名字"); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("不存在的分组应返回 ErrFolderNotFound，实际 %v", err)
	}

	f := mustFolder(t, st, "旧名字")
	if err := st.RenameFolder(ctx, f.ID, "新名字"); err != nil {
		t.Fatalf("改名失败: %v", err)
	}
	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	if got := findTestFolder(t, folders, f.ID); got.Name != "新名字" {
		t.Fatalf("改名后应读到「新名字」，实际 %q", got.Name)
	}
}

// TestDeleteFolderUnbindsFeeds 覆盖删组的完整后果：
// 组没了、组里的源还在、但 folder_id 变成 NULL（靠 schema 的 ON DELETE SET NULL，
// 而不是 store 里额外写一条 UPDATE）—— 这条测试同时守住「外键真的开着」这件事。
func TestDeleteFolderUnbindsFeeds(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	keep := mustFolder(t, st, "留着的组")
	drop := mustFolder(t, st, "要删的组")

	orphan := mustFeedInFolder(t, st, "https://orphan.example.com/feed", drop.ID)
	stayed := mustFeedInFolder(t, st, "https://stay.example.com/feed", keep.ID)

	if err := st.DeleteFolder(ctx, drop.ID); err != nil {
		t.Fatalf("删除分组失败: %v", err)
	}

	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	if len(folders) != 1 || folders[0].ID != keep.ID {
		t.Fatalf("删组后应只剩 %d，实际 %+v", keep.ID, folders)
	}

	// 直接查表断言 folder_id 是 SQL NULL：走 GetFeed 也能看到，但这里要的
	// 是「库里就是 NULL」，而不是某个上层把空值美化成了 nil。
	var folderID sql.NullInt64
	if err := st.db.QueryRowContext(ctx,
		`SELECT folder_id FROM feeds WHERE id = ?`, orphan.ID).Scan(&folderID); err != nil {
		t.Fatalf("回读源的 folder_id 失败: %v", err)
	}
	if folderID.Valid {
		t.Fatalf("删组后源的 folder_id 应为 NULL，实际 %d", folderID.Int64)
	}

	// 源本身必须还在（删组不该顺手删源）。
	got, err := st.GetFeed(ctx, orphan.ID)
	if err != nil {
		t.Fatalf("删组后源应仍然存在，实际读取失败: %v", err)
	}
	if got.FolderID != nil {
		t.Fatalf("GetFeed 读到的 folder_id 应为 nil，实际 %d", *got.FolderID)
	}

	// 别的组里的源不受影响。
	stayedFeed, err := st.GetFeed(ctx, stayed.ID)
	if err != nil {
		t.Fatalf("读取另一个组的源失败: %v", err)
	}
	if stayedFeed.FolderID == nil || *stayedFeed.FolderID != keep.ID {
		t.Fatalf("另一个组的源不该被解绑，实际 folder_id=%v", stayedFeed.FolderID)
	}

	// 再删一次是「不存在」，不是静默成功。
	if err := st.DeleteFolder(ctx, drop.ID); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("重复删除应返回 ErrFolderNotFound，实际 %v", err)
	}
}

// TestMoveFolderReorders 覆盖上移/下移与两端边界。
func TestMoveFolderReorders(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	a := mustFolder(t, st, "A")
	mustFolder(t, st, "B")
	c := mustFolder(t, st, "C")

	if got := folderNames(t, st); got != "A/B/C" {
		t.Fatalf("初始顺序应为 A/B/C，实际 %s", got)
	}

	// C 上移一位 → A/C/B。
	if err := st.MoveFolder(ctx, c.ID, -1); err != nil {
		t.Fatalf("C 上移失败: %v", err)
	}
	if got := folderNames(t, st); got != "A/C/B" {
		t.Fatalf("C 上移后应为 A/C/B，实际 %s", got)
	}

	// 已在顶部的 A 再上移：不报错、顺序不变（UI 连点不能弹错）。
	if err := st.MoveFolder(ctx, a.ID, -1); err != nil {
		t.Fatalf("已在顶部的分组上移应返回 nil，实际 %v", err)
	}
	if got := folderNames(t, st); got != "A/C/B" {
		t.Fatalf("顶部上移不该改变顺序，实际 %s", got)
	}

	// 把 C 下移一位 → A/B/C（回到最初顺序）。
	if err := st.MoveFolder(ctx, c.ID, 1); err != nil {
		t.Fatalf("C 下移失败: %v", err)
	}
	if got := folderNames(t, st); got != "A/B/C" {
		t.Fatalf("C 下移后应为 A/B/C，实际 %s", got)
	}

	// C 已在最底部，再下移一次：不报错、顺序不变。
	if err := st.MoveFolder(ctx, c.ID, 1); err != nil {
		t.Fatalf("已在底部的分组下移应返回 nil，实际 %v", err)
	}
	if got := folderNames(t, st); got != "A/B/C" {
		t.Fatalf("底部下移不该改变顺序，实际 %s", got)
	}

	// 每次移动都会把 position 整体重写成 0,1,2…：顺序不能只靠巧合。
	folders, err := st.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders 失败: %v", err)
	}
	for i, f := range folders {
		if f.Position != i {
			t.Fatalf("position 应重写成下标：第 %d 个分组 position=%d", i, f.Position)
		}
	}
}

// TestMoveFolderWithLegacyPositions 盯住历史数据：老库的 position 全是
// 建表默认值 0，「交换两条记录的 position」在这种并列数据上换不动。
//
// 整体按下标重写才能既换得动、又把老数据修成 0,1,2…
func TestMoveFolderWithLegacyPositions(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	for _, name := range []string{"A", "B", "C"} {
		if _, err := st.db.ExecContext(ctx,
			`INSERT INTO folders (name, position) VALUES (?, 0)`, name); err != nil {
			t.Fatalf("插入历史分组失败: %v", err)
		}
	}
	// 全并列时靠 name 决定顺序：A/B/C。
	if got := folderNames(t, st); got != "A/B/C" {
		t.Fatalf("并列 position 时的初始顺序应为 A/B/C，实际 %s", got)
	}

	var cID int64
	if err := st.db.QueryRowContext(ctx,
		`SELECT id FROM folders WHERE name = 'C'`).Scan(&cID); err != nil {
		t.Fatalf("读取分组 C 的 id 失败: %v", err)
	}
	if err := st.MoveFolder(ctx, cID, -1); err != nil {
		t.Fatalf("C 上移失败: %v", err)
	}
	if got := folderNames(t, st); got != "A/C/B" {
		t.Fatalf("position 全为 0 时 C 也应能上移，实际顺序 %s", got)
	}
}

// TestMoveFolderInvalidDirection 覆盖非法方向与不存在的分组。
func TestMoveFolderInvalidDirection(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	f := mustFolder(t, st, "A")
	for _, dir := range []int{0, 2, -2, 100} {
		if err := st.MoveFolder(ctx, f.ID, dir); !errors.Is(err, ErrInvalidDirection) {
			t.Fatalf("方向 %d 应返回 ErrInvalidDirection，实际 %v", dir, err)
		}
	}

	const missing = int64(424242)
	if err := st.MoveFolder(ctx, missing, 1); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("不存在的分组应返回 ErrFolderNotFound，实际 %v", err)
	}
}
