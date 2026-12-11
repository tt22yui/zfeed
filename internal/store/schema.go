package store

import (
	"context"
	"fmt"
)

// migration 一个版本一条，按顺序执行，用 PRAGMA user_version 记录进度。
//
// 虽然现在可以从零建全量表，但机制先搭好：以后加字段只需在末尾追加一条，
// 不必手改已有的库。
type migration struct {
	version int
	name    string

	// before / after 是在迁移事务**之外**执行的 PRAGMA 开关。
	//
	// 为什么必须放在事务外：foreign_keys 是「事务内改无效」的 PRAGMA ——
	// 在 BEGIN 之后执行 `PRAGMA foreign_keys = OFF` 会被 SQLite **静默忽略**
	// （不报错、不生效）。而 v2 要 DROP TABLE feeds，entries.feed_id 上带着
	// `ON DELETE CASCADE`，外键一旦真的开着，删表会连带把用户所有文章删光。
	// 所以这两个开关必须在 BeginTx 之前设置、提交之后恢复。
	before []string
	after  []string

	stmts []string
}

var migrations = []migration{
	{
		version: 1,
		name:    "init",
		stmts: []string{
			`CREATE TABLE folders (
				id       INTEGER PRIMARY KEY,
				name     TEXT    NOT NULL,
				position INTEGER NOT NULL DEFAULT 0
			)`,

			`CREATE TABLE feeds (
				id             INTEGER PRIMARY KEY,
				url            TEXT    NOT NULL UNIQUE,
				site_url       TEXT    NOT NULL DEFAULT '',
				title          TEXT    NOT NULL,
				folder_id      INTEGER REFERENCES folders(id) ON DELETE SET NULL,
				interval_min   INTEGER NOT NULL DEFAULT 30,
				max_entries    INTEGER NOT NULL DEFAULT 500,
				etag           TEXT    NOT NULL DEFAULT '',
				last_modified  TEXT    NOT NULL DEFAULT '',
				last_fetch_at  TEXT    NOT NULL DEFAULT '',
				next_fetch_at  TEXT    NOT NULL DEFAULT '',
				error_count    INTEGER NOT NULL DEFAULT 0,
				last_error     TEXT    NOT NULL DEFAULT '',
				icon_url       TEXT    NOT NULL DEFAULT ''
			)`,

			`CREATE TABLE entries (
				id           INTEGER PRIMARY KEY,
				feed_id      INTEGER NOT NULL REFERENCES feeds(id) ON DELETE CASCADE,
				guid         TEXT    NOT NULL,
				url          TEXT    NOT NULL DEFAULT '',
				title        TEXT    NOT NULL DEFAULT '',
				author       TEXT    NOT NULL DEFAULT '',
				summary      TEXT    NOT NULL DEFAULT '',
				content      TEXT    NOT NULL DEFAULT '',
				thumb_url    TEXT    NOT NULL DEFAULT '',
				published_at TEXT    NOT NULL,
				fetched_at   TEXT    NOT NULL,
				is_read      INTEGER NOT NULL DEFAULT 0,
				is_starred   INTEGER NOT NULL DEFAULT 0,
				UNIQUE (feed_id, guid)
			)`,

			`CREATE TABLE settings (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL DEFAULT ''
			)`,

			`CREATE INDEX idx_entries_feed_published ON entries (feed_id, published_at DESC, id DESC)`,
			`CREATE INDEX idx_entries_unread ON entries (is_read, published_at DESC)`,
			`CREATE INDEX idx_entries_starred ON entries (is_starred, published_at DESC)`,
			`CREATE INDEX idx_feeds_next_fetch ON feeds (next_fetch_at)`,
		},
	},
	{
		// v2：彻底删掉分组，顺带把 max_entries 从「50–5000 连续取值」收成四档。
		//
		// 产品决策是「只做轻量化」：分组带来的表、外键、接口、侧栏树、模板分支
		// 全删，缓存上限也只给四档，避免用户在设置页面对一个输入框猜「填多少合适」。
		version: 2,
		name:    "drop_folders_cap",
		before: []string{
			// 顺序不能反：先关外键，再切 RENAME 的历史行为。
			"PRAGMA foreign_keys = OFF",
			// legacy_alter_table 也必须开。SQLite 3.25 起，ALTER TABLE ... RENAME
			// 会重写**其它表**里对该名字的引用，并在改写前后校验整份 schema：
			// 此刻 entries 还写着 `REFERENCES feeds(id)`，而 feeds 已经被 DROP 掉了，
			// 校验会因为「引用了一张不存在的表」直接失败（error in table entries
			// after rename）。切到 legacy 行为后 RENAME 只改自己、不碰 entries 的
			// 定义，entries 的外键文本仍指向 feeds，改名完成后自然重新成立。
			"PRAGMA legacy_alter_table = ON",
		},
		after: []string{
			// 恢复顺序同样要紧：先把 RENAME 行为切回来，再打开外键。
			"PRAGMA legacy_alter_table = OFF",
			"PRAGMA foreign_keys = ON",
		},
		stmts: []string{
			// 1. 按新形状建一张临时表：没有 folder_id，max_entries 默认 50。
			`CREATE TABLE feeds_new (
				id             INTEGER PRIMARY KEY,
				url            TEXT    NOT NULL UNIQUE,
				site_url       TEXT    NOT NULL DEFAULT '',
				title          TEXT    NOT NULL,
				interval_min   INTEGER NOT NULL DEFAULT 30,
				max_entries    INTEGER NOT NULL DEFAULT 50,
				etag           TEXT    NOT NULL DEFAULT '',
				last_modified  TEXT    NOT NULL DEFAULT '',
				last_fetch_at  TEXT    NOT NULL DEFAULT '',
				next_fetch_at  TEXT    NOT NULL DEFAULT '',
				error_count    INTEGER NOT NULL DEFAULT 0,
				last_error     TEXT    NOT NULL DEFAULT '',
				icon_url       TEXT    NOT NULL DEFAULT ''
			)`,

			// 2. 搬数据。id 必须原样带走：entries.feed_id 指着它。
			//
			// max_entries 的吸附阶梯与 store.NormalizeMaxEntries 逐档对应
			// （中位线向下取整：20/50 分界 35、50/100 分界 75、100/200 分界 150）。
			// 老库里的 500 会落到 200，1000/3000 之类也都收到 200；两处必须一起改，
			// 否则「迁移后的值」与「用户下一次保存得到的值」会不一样。
			`INSERT INTO feeds_new (id, url, site_url, title, interval_min, max_entries,
				etag, last_modified, last_fetch_at, next_fetch_at, error_count, last_error, icon_url)
			SELECT id, url, site_url, title, interval_min,
				CASE
					WHEN max_entries <= 35  THEN 20
					WHEN max_entries <= 75  THEN 50
					WHEN max_entries <= 150 THEN 100
					ELSE 200
				END,
				etag, last_modified, last_fetch_at, next_fetch_at, error_count, last_error, icon_url
			FROM feeds`,

			// 3. 换表。DROP 在 foreign_keys=OFF 下不会级联删 entries。
			`DROP TABLE feeds`,
			`ALTER TABLE feeds_new RENAME TO feeds`,

			// 4. 索引随旧表一起被 DROP 掉了，按原定义重建。
			`CREATE INDEX idx_feeds_next_fetch ON feeds (next_fetch_at)`,

			// 5. 分组表彻底不要了（feeds 已经不再引用它）。
			`DROP TABLE IF EXISTS folders`,
		},
	},
	{
		// v3：把 interval_min 从「5–1440 连续取值」收成三档 10 / 30 / 60。
		//
		// 与 v2 收 max_entries 是同一件事的第二次：设置页上的数字输入框
		// 换成三档下拉之后，库里的历史值必须先吸附一次，否则会出现
		// 「库里是 45，页面下拉却显示 30」——下拉只能显示某一档，用户的旧设置
		// 就成了看不见也改不掉的东西。
		//
		// 只需一条 UPDATE：不改列定义、不重建表，所以既不需要 before/after
		// 的 PRAGMA 开关，也不会碰 entries（不存在 DROP，级联删除无从谈起）。
		version: 3,
		name:    "snap_interval_min",
		stmts: []string{
			// CASE 里的 20/45 必须与 store.NormalizeInterval 的中位线逐字对应
			// （10 与 30 的中位线 20、30 与 60 的中位线 45，都是向下取整）。
			// 改一处就要改另一处：迁移吸附一次、之后每次保存再吸附一次，
			// 两边不一致会让「迁移后的值」和「用户刚点的档位」打架。
			`UPDATE feeds SET interval_min = CASE
				WHEN interval_min <= 20 THEN 10
				WHEN interval_min <= 45 THEN 30
				ELSE 60
			END`,
		},
	},
}

// migrate 把库升到最新版本。每个版本一个事务，失败即回滚。
func (s *Store) migrate(ctx context.Context) error {
	var current int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("读取 user_version: %w", err)
	}
	if current > len(migrations) {
		return fmt.Errorf("数据库版本 %d 高于程序支持的 %d，请升级 zfeed", current, len(migrations))
	}

	for _, m := range migrations {
		if m.version <= current {
			continue
		}

		// 开关在事务外设置（见 migration.before 的注释）。
		for _, pragma := range m.before {
			if _, err := s.db.ExecContext(ctx, pragma); err != nil {
				return fmt.Errorf("迁移 v%d(%s) 前置开关 %q: %w", m.version, m.name, pragma, err)
			}
		}

		err := s.applyMigration(ctx, m)

		// 无论成败都要恢复开关：foreign_keys 关着继续提供服务，等于全库失去
		// 外键保护，后面的删除操作会悄悄留下孤儿行。
		for _, pragma := range m.after {
			if _, perr := s.db.ExecContext(ctx, pragma); perr != nil && err == nil {
				err = fmt.Errorf("迁移 v%d(%s) 恢复开关 %q: %w", m.version, m.name, pragma, perr)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// applyMigration 在一个事务里跑完某个版本的全部语句并写 user_version。
func (s *Store) applyMigration(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启迁移事务 v%d: %w", m.version, err)
	}
	for i, stmt := range m.stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("迁移 v%d(%s) 第 %d 条语句: %w", m.version, m.name, i+1, err)
		}
	}
	// user_version 不接受绑定参数，这里拼整数是安全的。
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("写入 user_version=%d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移 v%d: %w", m.version, err)
	}
	return nil
}
