package store

import (
	"context"
	"testing"
)

// TestNormalizeInterval 锁死三档吸附的边界。
//
// 这条表是**契约**：迁移 v3 里那段 `CASE WHEN interval_min <= 20 ...` 与这里
// 逐字对应。两处算法一旦分叉，会出现「老库升级后是 45，用户点开设置页
// 却发现选中的是 30」这种谁也不信的界面。所以两个分界值（20 / 45）两侧都要钉住。
//
// 20 是 10 与 30 的中位线、45 是 30 与 60 的中位线，都向下取整 ——
// 与 NormalizeMaxEntries 的 35 / 75 / 150 是同一套规则。
//
// 1440 是历史遗留值（旧范围上界 24 小时以内的真实数据），必须落到硬顶 60。
func TestNormalizeInterval(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want int
		note string
	}{
		{in: 0, want: 30, note: "零值 = 没填，回落到默认档（也是中间档）而不是最小档"},
		{in: -1, want: 30, note: "负数同样按没填处理"},
		{in: 9, want: 10, note: "小于最小档 → 最小档"},
		{in: 10, want: 10, note: "档位本身"},
		{in: 20, want: 10, note: "10/30 的分界（含）→ 低档"},
		{in: 21, want: 30, note: "分界 +1 → 高档"},
		{in: 30, want: 30, note: "档位本身（旧默认值，也是默认档）"},
		{in: 45, want: 30, note: "30/60 的分界（含）→ 低档"},
		{in: 46, want: 60, note: "分界 +1 → 高档"},
		{in: 60, want: 60, note: "档位本身（也是硬顶）"},
		{in: 61, want: 60, note: "越过硬顶 → 硬顶"},
		{in: 1440, want: 60, note: "旧范围上界（24 小时），必须收到硬顶"},
	} {
		if got := NormalizeInterval(tc.in); got != tc.want {
			t.Fatalf("NormalizeInterval(%d) = %d，应为 %d（%s）", tc.in, got, tc.want, tc.note)
		}
	}
}

// TestClampIntervalIsNormalize 钉住「旧名字与新语义一致」这条不变式。
//
// 保留 ClampInterval 这个名字是为了不制造一场无声的遗漏（internal/server
// 与 syncjob 都在调用点，改名只会漏掉某一处）；代价是仓库里存在两个名字
// 表达一件事，这条测试保证它们不会各自演化。
func TestClampIntervalIsNormalize(t *testing.T) {
	for _, v := range []int{-5, 0, 1, 9, 20, 21, 45, 46, 60, 61, 1440} {
		if got, want := ClampInterval(v), NormalizeInterval(v); got != want {
			t.Fatalf("ClampInterval(%d)=%d 与 NormalizeInterval(%d)=%d 不一致", v, got, v, want)
		}
	}
}

// TestCreateAndUpdateFeedNormalizeInterval 覆盖两个写入入口：
// 建源与改源都必须落库为档位值，不能让非法值在表里存活。
//
// 这条与 TestCreateAndUpdateFeedNormalizeMaxEntries 成对：两个字段现在
// 都是「只开放档位」的，任何一个入口漏了吸附，设置页的下拉都会显示不出当前值。
func TestCreateAndUpdateFeedNormalizeInterval(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// 建源：老默认 45 → 30（中间档）。45 恰好是分界值，用它能同时验证
	// 「>= 分界往低档吸附」这条规则在写库路径上也成立。
	f, err := st.CreateFeed(ctx, Feed{URL: "https://example.com/a.xml", Title: "A", IntervalMin: 45})
	if err != nil {
		t.Fatalf("建源失败: %v", err)
	}
	if f.IntervalMin != 30 {
		t.Fatalf("建源时 45 应被吸附为 30，实际 %d", f.IntervalMin)
	}

	// 建源：不给值 → 默认档 30。
	d, err := st.CreateFeed(ctx, Feed{URL: "https://example.com/b.xml", Title: "B"})
	if err != nil {
		t.Fatalf("建源失败: %v", err)
	}
	if d.IntervalMin != DefaultIntervalMin {
		t.Fatalf("不给间隔时应落默认档 %d，实际 %d", DefaultIntervalMin, d.IntervalMin)
	}

	// 改源：1440（旧范围上界，24 小时）→ 60。
	day := 24 * 60
	updated, err := st.UpdateFeed(ctx, f.ID, FeedUpdate{IntervalMin: &day})
	if err != nil {
		t.Fatalf("改源失败: %v", err)
	}
	if updated.IntervalMin != 60 {
		t.Fatalf("改源时 1440 应被吸附为 60，实际 %d", updated.IntervalMin)
	}

	// 从库里重读，确认不是只在返回值上修过。
	again, err := st.GetFeed(ctx, f.ID)
	if err != nil {
		t.Fatalf("读源失败: %v", err)
	}
	if again.IntervalMin != 60 {
		t.Fatalf("库里的 interval_min 应为 60，实际 %d", again.IntervalMin)
	}
}
