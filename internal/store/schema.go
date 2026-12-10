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
	stmts   []string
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
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("开启迁移事务 v%d: %w", m.version, err)
		}
		for i, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("迁移 v%d(%s) 第 %d 条语句: %w", m.version, m.name, i+1, err)
			}
		}
		// user_version 不接受绑定参数，这里拼整数是安全的。
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			tx.Rollback()
			return fmt.Errorf("写入 user_version=%d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("提交迁移 v%d: %w", m.version, err)
		}
	}
	return nil
}
