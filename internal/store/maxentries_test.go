package store

import (
	"context"
	"testing"
)

// TestNormalizeMaxEntries 锁死四档吸附的边界。
//
// 这条表是**契约**：迁移 v2 里那段 `CASE WHEN max_entries <= 35 ...` 与这里
// 逐字对应。两处算法一旦分叉，会出现「老库升级后是 100，用户点开设置页
// 却发现选中的是 50」这种谁也不信的界面。所以分界值（35/75/150）两侧都要钉住。
//
// 3000 是历史遗留值（旧范围上界 5000 以内的真实数据），必须落到硬顶 200。
func TestNormalizeMaxEntries(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want int
		note string
	}{
		{in: 0, want: 50, note: "零值 = 没填，回落到默认档而不是最小档"},
		{in: -1, want: 50, note: "负数同样按没填处理"},
		{in: 1, want: 20, note: "小于最小档 → 最小档"},
		{in: 20, want: 20, note: "档位本身"},
		{in: 35, want: 20, note: "20/50 的分界（含）→ 低档"},
		{in: 36, want: 50, note: "分界 +1 → 高档"},
		{in: 50, want: 50, note: "档位本身"},
		{in: 75, want: 50, note: "50/100 的分界（含）→ 低档"},
		{in: 76, want: 100, note: "分界 +1 → 高档"},
		{in: 100, want: 100, note: "档位本身"},
		{in: 150, want: 100, note: "100/200 的分界（含）→ 低档"},
		{in: 151, want: 200, note: "分界 +1 → 高档"},
		{in: 200, want: 200, note: "档位本身（也是硬顶）"},
		{in: 500, want: 200, note: "旧默认值 500，必须收到硬顶"},
		{in: 3000, want: 200, note: "旧范围里的真实数据，同样收到硬顶"},
	} {
		if got := NormalizeMaxEntries(tc.in); got != tc.want {
			t.Fatalf("NormalizeMaxEntries(%d) = %d，应为 %d（%s）", tc.in, got, tc.want, tc.note)
		}
	}
}

// TestClampMaxEntriesIsNormalize 钉住「旧名字与新语义一致」这条不变式。
//
// 保留 ClampMaxEntries 这个名字是为了不制造一场无声的遗漏（调用点多），
// 代价是仓库里存在两个名字表达一件事；这条测试保证它们不会各自演化。
func TestClampMaxEntriesIsNormalize(t *testing.T) {
	for _, v := range []int{-5, 0, 1, 35, 75, 150, 500, 9999} {
		if got, want := ClampMaxEntries(v), NormalizeMaxEntries(v); got != want {
			t.Fatalf("ClampMaxEntries(%d)=%d 与 NormalizeMaxEntries(%d)=%d 不一致", v, got, v, want)
		}
	}
}

// TestCreateAndUpdateFeedNormalizeMaxEntries 覆盖两个写入入口：
// 建源与改源都必须落库为档位值，不能让非法值在表里存活。
func TestCreateAndUpdateFeedNormalizeMaxEntries(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// 建源：3000 → 200。
	f, err := st.CreateFeed(ctx, Feed{URL: "https://example.com/a.xml", Title: "A", MaxEntries: 3000})
	if err != nil {
		t.Fatalf("建源失败: %v", err)
	}
	if f.MaxEntries != 200 {
		t.Fatalf("建源时 3000 应被吸附为 200，实际 %d", f.MaxEntries)
	}

	// 建源：不给值 → 默认档 50。
	d, err := st.CreateFeed(ctx, Feed{URL: "https://example.com/b.xml", Title: "B"})
	if err != nil {
		t.Fatalf("建源失败: %v", err)
	}
	if d.MaxEntries != DefaultMaxEntries {
		t.Fatalf("不给上限时应落默认档 %d，实际 %d", DefaultMaxEntries, d.MaxEntries)
	}

	// 改源：1 → 20。
	one := 1
	updated, err := st.UpdateFeed(ctx, f.ID, FeedUpdate{MaxEntries: &one})
	if err != nil {
		t.Fatalf("改源失败: %v", err)
	}
	if updated.MaxEntries != 20 {
		t.Fatalf("改源时 1 应被吸附为 20，实际 %d", updated.MaxEntries)
	}

	// 从库里重读，确认不是只在返回值上修过。
	again, err := st.GetFeed(ctx, f.ID)
	if err != nil {
		t.Fatalf("读源失败: %v", err)
	}
	if again.MaxEntries != 20 {
		t.Fatalf("库里的 max_entries 应为 20，实际 %d", again.MaxEntries)
	}
}
