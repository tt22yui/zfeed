package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// Store 包装 SQLite 连接。
//
// 并发策略：MaxOpenConns(1)。本项目是单用户阅读器，所有查询都走索引、
// 毫秒级返回；把连接数压到 1 可以彻底避免 SQLITE_BUSY 与写锁竞争，
// 换来的吞吐损失在这里没有意义。
type Store struct {
	db   *sql.DB
	path string
}

// Open 打开（必要时创建）数据库，设置 PRAGMA 并执行迁移。
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建数据目录 %s: %w", dir, err)
		}
	}

	// foreign_keys 必须写进 DSN：它是连接级开关，连接被驱动重建后
	// 靠 initPragmas 里那一次 ExecContext 是补不回来的。
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db, path: path}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("连接数据库: %w", err)
	}
	if err := s.initPragmas(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// initPragmas 设置连接级与库级 PRAGMA。
//
// 顺序很关键：auto_vacuum 必须在任何表创建之前设置，否则只能整库 VACUUM
// 才能改（大库会卡几十秒），所以这里先设它，再切 WAL。
func (s *Store) initPragmas(ctx context.Context) error {
	stmts := []string{
		"PRAGMA auto_vacuum = INCREMENTAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA temp_store = MEMORY",
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}

	var av int
	if err := s.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&av); err != nil {
		return fmt.Errorf("读取 auto_vacuum: %w", err)
	}
	if av != 2 {
		// 已有表的旧库无法就地切换，只能提示；新库走到这里说明设置失败。
		return fmt.Errorf("auto_vacuum 期望 INCREMENTAL(2)，实际 %d；旧库需手动 VACUUM", av)
	}
	return nil
}

// Close 关闭连接。
func (s *Store) Close() error { return s.db.Close() }

// Ping 用于健康检查。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Counts 侧栏与列表头需要的最小统计。
type Counts struct {
	Feeds   int
	Folders int
	Total   int
	Unread  int
	Starred int
}

// LoadCounts 一次性取全部计数，避免多次往返。
func (s *Store) LoadCounts(ctx context.Context) (Counts, error) {
	var c Counts
	err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM feeds),
			(SELECT COUNT(*) FROM folders),
			(SELECT COUNT(*) FROM entries),
			(SELECT COUNT(*) FROM entries WHERE is_read = 0),
			(SELECT COUNT(*) FROM entries WHERE is_starred = 1)
	`).Scan(&c.Feeds, &c.Folders, &c.Total, &c.Unread, &c.Starred)
	if err != nil {
		return Counts{}, fmt.Errorf("统计计数: %w", err)
	}
	return c, nil
}

// IncrementalVacuum 回收已释放页。抓取裁旧后调用。
func (s *Store) IncrementalVacuum(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "PRAGMA incremental_vacuum")
	if err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("incremental_vacuum: %w", err)
	}
	return nil
}
