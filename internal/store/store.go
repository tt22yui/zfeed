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

// WALCheckpoint 把 WAL 里已提交的页刷回主库并把日志截断到 0。
//
// 为什么需要它：incremental_vacuum 只回收主库里的空闲页，回收结果先落在 WAL 里，
// 文件大小要等一次 checkpoint 才真的降下来。手动清理（PLAN §2 #15）是唯一一个
// 「用户点按钮就为了腾空间」的操作，如果磁盘占用不动，他会以为清理没生效。
//
// 用 TRUNCATE 而不是 PASSIVE：只有前者会把 -wal 截到 0 字节。代价是它需要拿到
// 独占锁 —— 有活跃读者（正在跑的分页查询、另一个写事务）时 SQLite 会回 busy，
// 这时候日志不会被截断。所以调用方必须把它当 best-effort：失败只记日志，
// 不要因为它把「已删掉 N 篇」这个已经落库的事实报成错误。
//
// PRAGMA wal_checkpoint 不返回错误码而是返回一行 (busy, log, checkpointed)，
// 第一列非 0 表示有读者挡着、这次没做完 —— 那也当成成功（数据是安全的，
// 只是这次没截断），下次清理或关闭数据库时还会再 checkpoint。
func (s *Store) WALCheckpoint(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("wal_checkpoint: %w", err)
	}
	defer rows.Close()
	// 必须把结果行读完再关：不读等于留着一条活跃语句占着连接，
	// 后面 MaxOpenConns(1) 的其它查询会被它挡住。
	for rows.Next() {
		var busy, logPages, checkpointed int
		if err := rows.Scan(&busy, &logPages, &checkpointed); err != nil {
			return fmt.Errorf("wal_checkpoint: %w", err)
		}
	}
	if err := rows.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("wal_checkpoint: %w", err)
	}
	return nil
}
