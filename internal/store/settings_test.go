package store

import (
	"context"
	"testing"
)

// TestNoImagesRoundTrip 钉住无图模式开关的存取口径：
// 默认关；开 = 写一行 "on"；关 = 删行（保持「缺失 = 默认关」）。
func TestNoImagesRoundTrip(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// 默认关：条目不存在时不该报错。
	on, err := st.GetNoImages(ctx)
	if err != nil {
		t.Fatalf("空库读取无图模式失败: %v", err)
	}
	if on {
		t.Fatal("默认应为关闭")
	}

	// 开启。
	if err := st.SetNoImages(ctx, true); err != nil {
		t.Fatalf("开启无图模式失败: %v", err)
	}
	on, err = st.GetNoImages(ctx)
	if err != nil || !on {
		t.Fatalf("开启后应读到 true，实际 on=%v err=%v", on, err)
	}

	// 库里确实只有一条，值是 "on"。
	var count int
	var value string
	if err := st.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(value), '') FROM settings WHERE key = ?`, noImagesKey).
		Scan(&count, &value); err != nil {
		t.Fatalf("查 settings 表失败: %v", err)
	}
	if count != 1 || value != "on" {
		t.Fatalf("开启后应有一行 value=on，实际 count=%d value=%q", count, value)
	}

	// 重复开启幂等，不能主键冲突或插出第二行。
	if err := st.SetNoImages(ctx, true); err != nil {
		t.Fatalf("重复开启失败: %v", err)
	}
	if err := st.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM settings WHERE key = ?`, noImagesKey).Scan(&count); err != nil {
		t.Fatalf("查行数失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("重复开启后应仍只有一行，实际 %d 行", count)
	}

	// 关闭：删行而不是写 "off"。
	if err := st.SetNoImages(ctx, false); err != nil {
		t.Fatalf("关闭无图模式失败: %v", err)
	}
	on, err = st.GetNoImages(ctx)
	if err != nil || on {
		t.Fatalf("关闭后应读到 false，实际 on=%v err=%v", on, err)
	}
	if err := st.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM settings WHERE key = ?`, noImagesKey).Scan(&count); err != nil {
		t.Fatalf("查行数失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("关闭后应删除该行，实际仍有 %d 行", count)
	}

	// 再关一次也幂等。
	if err := st.SetNoImages(ctx, false); err != nil {
		t.Fatalf("重复关闭失败: %v", err)
	}
}

// TestGetNoImagesIgnoresUnknownValue 防止库里的记录被手改坏后把图片永远藏掉：
// 只有 "on" 才算开，其它值一律按关处理。
func TestGetNoImagesIgnoresUnknownValue(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	for _, raw := range []string{"off", "1", "true", ""} {
		if _, err := st.db.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, noImagesKey, raw); err != nil {
			t.Fatalf("写入 %q 失败: %v", raw, err)
		}
		on, err := st.GetNoImages(ctx)
		if err != nil {
			t.Fatalf("value=%q 时读取失败: %v", raw, err)
		}
		if on {
			t.Fatalf("value=%q 时不应算开启", raw)
		}
	}
}
