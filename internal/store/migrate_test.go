package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
)

// TestMigrateV2DropsFoldersAndSnapsMaxEntries 是 v1 → 最新版本迁移的常驻回归。
//
// 这条用例在上一轮是手工验证的（起一个老库、跑二进制、肉眼比对），
// 手工验证的问题是下次改动时没人会再跑一遍 —— 而 v2 恰好是全项目最危险的一次
// 迁移：它要 DROP TABLE feeds，而 entries.feed_id 上带着 ON DELETE CASCADE。
// 外键开关的处理错一步，用户所有文章会在升级瞬间消失，且不可恢复。
//
// 名字里还留着 V2，但 Open 总是把库升到最新版本（现在是 v3），所以这条用例
// 实际覆盖的是 v1 → v2 → v3 的整条链路：v2 的删表与 max_entries 吸附，
// 以及 v3 的 interval_min 吸附都在这里一次验完。
//
// 所以这里把老库的构造过程也写成代码（走 migrations[0] 的语句，不是手抄一份 DDL），
// 让「v1 形状变了」这件事在编译/执行期就暴露出来。
func TestMigrateV2DropsFoldersAndSnapsMaxEntries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v1.db")

	buildV1Fixture(t, path)

	// 触发迁移：Open 内部会读 user_version 并按顺序补跑。
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("打开 v1 库并迁移失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 1) 版本号推进到最新。
	var version int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("读 user_version 失败: %v", err)
	}
	if want := len(migrations); version != want {
		t.Fatalf("迁移后 user_version 应为 %d，实际 %d", want, version)
	}

	// 2) folders 表必须彻底消失（不是留一张空表）。
	if exists := tableExists(t, st, "folders"); exists {
		t.Fatal("v2 迁移后 folders 表必须不存在")
	}

	// 3) feeds 里没有 folder_id 列。
	if columnExists(t, st, "feeds", "folder_id") {
		t.Fatal("v2 迁移后 feeds 不该再有 folder_id 列")
	}

	// 4) max_entries 按四档吸附：500→200、60→50、20→20、3000→200、
	//    140→100、40→50（id 顺序）。
	wantMax := map[int64]int{1: 200, 2: 50, 3: 20, 4: 200, 5: 100, 6: 50}
	gotMax := readFeedInts(t, st, "max_entries")
	if len(gotMax) != len(wantMax) {
		t.Fatalf("应有 %d 个源，实际 %d 个（迁移把行弄丢了）", len(wantMax), len(gotMax))
	}
	for id, want := range wantMax {
		got, ok := gotMax[id]
		if !ok {
			t.Fatalf("迁移后找不到源 id=%d", id)
		}
		if got != want {
			t.Fatalf("源 %d 的 max_entries 应吸附为 %d，实际 %d", id, want, got)
		}
	}

	// 4b) interval_min 按 v3 的三档吸附：5→10、15→10、30→30、45→30、
	//     60→60、1440→60（与 NormalizeInterval 的中位线 20/45 逐字对应）。
	wantInterval := map[int64]int{1: 10, 2: 10, 3: 30, 4: 30, 5: 60, 6: 60}
	gotInterval := readFeedInts(t, st, "interval_min")
	for id, want := range wantInterval {
		got, ok := gotInterval[id]
		if !ok {
			t.Fatalf("迁移后找不到源 id=%d", id)
		}
		if got != want {
			t.Fatalf("源 %d 的 interval_min 应吸附为 %d，实际 %d", id, want, got)
		}
	}

	// 5) 文章一条都不能少。
	//
	// 这是整条用例最要紧的断言：v2 迁移里那句 DROP TABLE feeds 在
	// foreign_keys=ON 时会顺着 ON DELETE CASCADE 把 entries 删光。
	// 少一条就说明 migration.before 里的 PRAGMA 没生效（或者被放进了事务里）。
	var entries int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&entries); err != nil {
		t.Fatalf("统计 entries 失败: %v", err)
	}
	if entries != 12 {
		t.Fatalf("迁移后应仍有 12 篇文章（每源 2 篇），实际 %d 篇 —— 级联删除被触发了", entries)
	}

	// 6) 外键完整性没被破坏。
	rows2, err := st.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatalf("foreign_key_check 失败: %v", err)
	}
	defer func() { _ = rows2.Close() }()
	if rows2.Next() {
		t.Fatal("foreign_key_check 返回了行，说明有孤儿数据")
	}
	if err := rows2.Err(); err != nil {
		t.Fatalf("foreign_key_check 遍历失败: %v", err)
	}

	// 7) 开关必须恢复到 ON：关着继续提供服务等于全库失去外键保护，
	//    后面每一次删源都会悄悄留下孤儿 entries。
	var fk int
	if err := st.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("读 foreign_keys 失败: %v", err)
	}
	if fk != 1 {
		t.Fatalf("迁移后 PRAGMA foreign_keys 必须回到 1，实际 %d", fk)
	}

	// 8) 再开一次必须是纯 no-op：迁移不能重复执行（重复跑会二次吸附、
	//    并试图再 DROP 一张已经不存在的 folders 表）。
	st2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("二次打开已迁移的库失败: %v", err)
	}
	defer func() { _ = st2.Close() }()

	var version2 int
	if err := st2.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version2); err != nil {
		t.Fatalf("二次读 user_version 失败: %v", err)
	}
	if version2 != len(migrations) {
		t.Fatalf("二次打开后 user_version 应仍是 %d，实际 %d", len(migrations), version2)
	}
	var entries2 int
	if err := st2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&entries2); err != nil {
		t.Fatalf("二次统计 entries 失败: %v", err)
	}
	if entries2 != 12 {
		t.Fatalf("二次打开后文章数应仍是 12，实际 %d", entries2)
	}
}

// buildV1Fixture 在 path 上造一个「v1 时代的库」：按 migrations[0] 建表、
// 写 user_version=1，再灌入分组 / 源 / 文章。
//
// 刻意复用 migrations[0].stmts 而不是抄一份 DDL：v1 形状若被改动，
// 这条用例会立刻跟着变，而不是继续验证一份早已不存在的历史结构。
func buildV1Fixture(t *testing.T, path string) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开空库失败: %v", err)
	}

	// auto_vacuum 必须在建表**之前**设：建完表就只能整库 VACUUM 才能改，
	// 而 Open 会断言它等于 2。真实 v1 库也是这么建的（store.Open 的注释）。
	stmts := append([]string{"PRAGMA auto_vacuum = INCREMENTAL"}, migrations[0].stmts...)
	for i, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("建 v1 结构第 %d 条失败: %v", i+1, err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version = 1"); err != nil {
		_ = db.Close()
		t.Fatalf("写 user_version=1 失败: %v", err)
	}

	tx, err := db.Begin()
	if err != nil {
		_ = db.Close()
		t.Fatalf("开启 fixture 事务失败: %v", err)
	}

	// 一个分组，六个源都挂在它下面（v2 要把这个字段删掉）。
	if _, err := tx.Exec(`INSERT INTO folders (id, name, position) VALUES (1, '技术', 0)`); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		t.Fatalf("插入分组失败: %v", err)
	}

	// 六个源覆盖两轮吸附：
	//   max_entries：500→200、60→50、20→20、3000→200、140→100、40→50（v2）；
	//   interval_min：5→10、15→10、30→30、45→30、60→60、1440→60（v3）。
	// 6 与 45 这两个值正是「老范围里合法、新档位里不存在」的那类数据，
	// 它们的存在是为了让「没吸附」这个 bug 一定被断言抓到，而不是碰巧通过。
	feeds := []struct {
		id          int64
		url         string
		title       string
		folderID    int64
		intervalMin int
		maxEntry    int
	}{
		{id: 1, url: "https://a.example.com/feed", title: "A 源", folderID: 1, intervalMin: 5, maxEntry: 500},
		{id: 2, url: "https://b.example.com/feed", title: "B 源", folderID: 1, intervalMin: 15, maxEntry: 60},
		{id: 3, url: "https://c.example.com/feed", title: "C 源", folderID: 1, intervalMin: 30, maxEntry: 20},
		{id: 4, url: "https://d.example.com/feed", title: "D 源", folderID: 1, intervalMin: 45, maxEntry: 3000},
		{id: 5, url: "https://e.example.com/feed", title: "E 源", folderID: 1, intervalMin: 60, maxEntry: 140},
		{id: 6, url: "https://f.example.com/feed", title: "F 源", folderID: 1, intervalMin: 1440, maxEntry: 40},
	}
	for _, f := range feeds {
		if _, err := tx.Exec(`
			INSERT INTO feeds (id, url, site_url, title, folder_id, interval_min, max_entries)
			VALUES (?, ?, '', ?, ?, ?, ?)`,
			f.id, f.url, f.title, f.folderID, f.intervalMin, f.maxEntry); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			t.Fatalf("插入源 %d 失败: %v", f.id, err)
		}
		// 每源 2 篇文章：迁移后必须是 12 篇，少一篇就说明 CASCADE 生效了。
		for i := 0; i < 2; i++ {
			guid := fmt.Sprintf("%s-g%d", f.title, i)
			if _, err := tx.Exec(`
				INSERT INTO entries (feed_id, guid, url, title, published_at, fetched_at)
				VALUES (?, ?, ?, ?, '2026-12-09T02:00:00Z', '2026-12-09T02:00:00Z')`,
				f.id, guid, f.url+"/p"+strconv.Itoa(i), f.title+" 文章"+strconv.Itoa(i)); err != nil {
				_ = tx.Rollback()
				_ = db.Close()
				t.Fatalf("插入源 %d 的文章失败: %v", f.id, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		_ = db.Close()
		t.Fatalf("提交 fixture 失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭 fixture 连接失败: %v", err)
	}
}

// tableExists 判断某张表是否还在。
func tableExists(t *testing.T, st *Store, name string) bool {
	t.Helper()

	var n int
	if err := st.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("查询表 %s 是否存在失败: %v", name, err)
	}
	return n > 0
}

// columnExists 判断某张表是否还有某一列。
func columnExists(t *testing.T, st *Store, table, column string) bool {
	t.Helper()

	rows, err := st.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("读取 %s 的列信息失败: %v", table, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			cid      int
			name     string
			ctype    string
			notNull  int
			defaultV sql.NullString
			primaryK int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &defaultV, &primaryK); err != nil {
			t.Fatalf("扫描 %s 的列信息失败: %v", table, err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 %s 的列信息失败: %v", table, err)
	}
	return false
}

// TestMigrateV3SnapsIntervalFromV2 单独走一遍 v2 → v3。
//
// 上面那条用例从 v1 直接升到最新版本，v3 的 UPDATE 与 v2 的换表混在一起跑；
// 这条用例把库先停在 v2（fixture 只有 v1 的语句，v2 单独重放），
// 于是能单独钉住两件事：
//  1. v2 不碰 interval_min —— 升级到 v2 之后老值必须原样还在；
//  2. v3 只做吸附 —— 一条 UPDATE 之后 interval_min 落到三档，
//     而 v2 已经吸附好的 max_entries 与文章数一个字都不变。
//
// 「v3 只做 UPDATE」这个性质本身就是回归点：如果哪天有人把 v3 也改成
// 重建表，这里对「max_entries 不变」与「文章数不变」的断言会立刻失败。
func TestMigrateV3SnapsIntervalFromV2(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v2.db")

	buildV1Fixture(t, path)
	// v1 库上重放 v2（含 before/after 那对 PRAGMA 开关），把库停在 v2。
	applyMigrationToFixture(t, path, migrations[1])

	// ① 先确认 fixture 真的停在 v2，且 v2 没动 interval_min。
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开 v2 库失败: %v", err)
	}
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("读 v2 的 user_version 失败: %v", err)
	}
	if version != migrations[1].version {
		t.Fatalf("fixture 应停在 v%d，实际 v%d", migrations[1].version, version)
	}
	wantBeforeV3 := map[int64]int{1: 5, 2: 15, 3: 30, 4: 45, 5: 60, 6: 1440}
	if got := readFeedIntsFrom(t, raw, "interval_min"); !intsEqual(got, wantBeforeV3) {
		t.Fatalf("v2 不该改 interval_min，期望 %v，实际 %v", wantBeforeV3, got)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关闭 v2 连接失败: %v", err)
	}

	// ② 再交给 Open 跑 v3。
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("v2 库升到 v3 失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("读 user_version 失败: %v", err)
	}
	if want := len(migrations); version != want {
		t.Fatalf("迁移后 user_version 应为 %d，实际 %d", want, version)
	}

	wantInterval := map[int64]int{1: 10, 2: 10, 3: 30, 4: 30, 5: 60, 6: 60}
	if got := readFeedInts(t, st, "interval_min"); !intsEqual(got, wantInterval) {
		t.Fatalf("v3 后 interval_min 应为 %v，实际 %v", wantInterval, got)
	}

	// ③ v2 的成果不能被 v3 抹掉。
	wantMax := map[int64]int{1: 200, 2: 50, 3: 20, 4: 200, 5: 100, 6: 50}
	if got := readFeedInts(t, st, "max_entries"); !intsEqual(got, wantMax) {
		t.Fatalf("v3 不该改动 max_entries，期望 %v，实际 %v", wantMax, got)
	}

	var entries int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&entries); err != nil {
		t.Fatalf("统计 entries 失败: %v", err)
	}
	if entries != 12 {
		t.Fatalf("v3 不该丢文章，应仍有 12 篇，实际 %d 篇", entries)
	}
}

// applyMigrationToFixture 在裸连接上重放一次迁移，含 before / after 那对
// 必须在事务外执行的 PRAGMA 开关。
//
// 为什么不直接用 store.Open 升到 v2：Open 总会一路升到最新版本，而这里需要
// 「停在 v2」这个中间态。顺序与 applyMigration 严格一致（开关 → 事务 → 恢复），
// 否则 fixture 会造出一个真实升级过程根本不会出现的库。
func applyMigrationToFixture(t *testing.T, path string, m migration) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开 fixture 库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	for _, pragma := range m.before {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("fixture 前置开关 %q 失败: %v", pragma, err)
		}
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("开启 fixture 迁移事务失败: %v", err)
	}
	for i, stmt := range m.stmts {
		if _, err := tx.Exec(stmt); err != nil {
			_ = tx.Rollback()
			t.Fatalf("fixture 重放 v%d 第 %d 条语句失败: %v", m.version, i+1, err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
		_ = tx.Rollback()
		t.Fatalf("fixture 写 user_version=%d 失败: %v", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交 fixture 迁移 v%d 失败: %v", m.version, err)
	}

	for _, pragma := range m.after {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("fixture 恢复开关 %q 失败: %v", pragma, err)
		}
	}
}

// readFeedInts 读出 feeds 表某个整数列，键是 id。column 只在测试内部传入常量。
func readFeedInts(t *testing.T, st *Store, column string) map[int64]int {
	t.Helper()
	return readFeedIntsFrom(t, st.db, column)
}

// readFeedIntsFrom 同上，但接一个裸 *sql.DB（用于「还没被 Open 接管的 fixture」）。
func readFeedIntsFrom(t *testing.T, db *sql.DB, column string) map[int64]int {
	t.Helper()

	rows, err := db.Query(`SELECT id, ` + column + ` FROM feeds ORDER BY id`)
	if err != nil {
		t.Fatalf("查询 feeds.%s 失败: %v", column, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]int)
	for rows.Next() {
		var (
			id  int64
			val int
		)
		if err := rows.Scan(&id, &val); err != nil {
			t.Fatalf("扫描 feeds.%s 失败: %v", column, err)
		}
		out[id] = val
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 feeds.%s 失败: %v", column, err)
	}
	return out
}

// intsEqual 比较两个 id → 整数 的映射（map 不能直接比）。
func intsEqual(a, b map[int64]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if got, ok := a[k]; !ok || got != v {
			return false
		}
	}
	return true
}
