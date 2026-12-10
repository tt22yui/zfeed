package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 列表分页参数（PLAN §2 #6：游标式「加载更多」，不做页码）。
const (
	DefaultEntryLimit = 30
	MaxEntryLimit     = 100
)

// ErrEntryNotFound 表示按 id 找不到文章。
var ErrEntryNotFound = errors.New("文章不存在")

// Entry 是 entries 表的一行。
//
// Summary 存源给的正文/摘要（已清洗），Content 预留给第 4 步的全文抓取结果。
// FeedTitle 只在列表查询时由 JOIN 填充，其余路径为空。
type Entry struct {
	ID          int64
	FeedID      int64
	GUID        string
	URL         string
	Title       string
	Author      string
	Summary     string
	Content     string
	ThumbURL    string
	PublishedAt string
	FetchedAt   string
	IsRead      bool
	IsStarred   bool
	FeedTitle   string
}

// Filter 描述一次列表查询。
type Filter struct {
	FeedID   int64
	FolderID int64
	Unread   bool
	Starred  bool
	Cursor   string
	Limit    int
}

const entryColumns = `e.id, e.feed_id, e.guid, e.url, e.title, e.author, e.summary,
	e.content, e.thumb_url, e.published_at, e.fetched_at, e.is_read, e.is_starred`

// InsertEntries 单事务批量写入，靠 UNIQUE(feed_id, guid) 去重。
//
// 返回真正插入的行数（已存在的行不计入），调用方据此告诉用户「新增 N 篇」。
func (s *Store) InsertEntries(ctx context.Context, feedID int64, items []Entry) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开启入库事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO entries (feed_id, guid, url, title, author, summary, content,
			thumb_url, published_at, fetched_at, is_read, is_starred)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0)
		ON CONFLICT(feed_id, guid) DO NOTHING`)
	if err != nil {
		return 0, fmt.Errorf("准备入库语句: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	inserted := 0
	for _, it := range items {
		res, err := stmt.ExecContext(ctx,
			feedID, it.GUID, it.URL, it.Title, it.Author, it.Summary, it.Content,
			it.ThumbURL, it.PublishedAt, it.FetchedAt)
		if err != nil {
			return 0, fmt.Errorf("写入文章 %q: %w", it.Title, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("读取文章写入结果: %w", err)
		}
		inserted += int(affected)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交入库事务: %w", err)
	}
	return inserted, nil
}

// ListEntries 按发布时间倒序取一页，返回当页内容与下一页游标。
//
// 游标是 (published_at, id) 复合键，SQL 里写成
// `published_at < ? OR (published_at = ? AND id < ?)`，
// 这样同一秒的多篇文章不会因为 id 比较被跳过或重复。
func (s *Store) ListEntries(ctx context.Context, f Filter) ([]Entry, string, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultEntryLimit
	}
	if limit > MaxEntryLimit {
		limit = MaxEntryLimit
	}

	where := make([]string, 0, 5)
	args := make([]any, 0, 8)

	if f.FeedID > 0 {
		where = append(where, "e.feed_id = ?")
		args = append(args, f.FeedID)
	}
	if f.FolderID > 0 {
		where = append(where, "f.folder_id = ?")
		args = append(args, f.FolderID)
	}
	if f.Unread {
		where = append(where, "e.is_read = 0")
	}
	if f.Starred {
		where = append(where, "e.is_starred = 1")
	}
	if pubAt, id, ok := decodeCursor(f.Cursor); ok {
		where = append(where, "(e.published_at < ? OR (e.published_at = ? AND e.id < ?))")
		args = append(args, pubAt, pubAt, id)
	}

	query := `SELECT ` + entryColumns + `, f.title
		FROM entries e
		JOIN feeds f ON f.id = e.feed_id`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY e.published_at DESC, e.id DESC LIMIT ?"

	// 多取一行用来判断「还有下一页」，比额外 COUNT(*) 便宜。
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("查询文章列表: %w", err)
	}
	defer func() { _ = rows.Close() }()

	entries := make([]Entry, 0, limit+1)
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.FeedID, &e.GUID, &e.URL, &e.Title, &e.Author,
			&e.Summary, &e.Content, &e.ThumbURL, &e.PublishedAt, &e.FetchedAt,
			&e.IsRead, &e.IsStarred, &e.FeedTitle); err != nil {
			return nil, "", fmt.Errorf("扫描文章: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("遍历文章: %w", err)
	}

	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		next = encodeCursor(entries[len(entries)-1])
	}
	return entries, next, nil
}

// GetEntry 读取单篇文章（带来源标题，供阅读区展示）。
func (s *Store) GetEntry(ctx context.Context, id int64) (Entry, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+entryColumns+`, f.title
		FROM entries e
		JOIN feeds f ON f.id = e.feed_id
		WHERE e.id = ?`, id)

	var e Entry
	err := row.Scan(&e.ID, &e.FeedID, &e.GUID, &e.URL, &e.Title, &e.Author,
		&e.Summary, &e.Content, &e.ThumbURL, &e.PublishedAt, &e.FetchedAt,
		&e.IsRead, &e.IsStarred, &e.FeedTitle)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, ErrEntryNotFound
	}
	if err != nil {
		return Entry{}, fmt.Errorf("读取文章 %d: %w", id, err)
	}
	return e, nil
}

// encodeCursor 把一行的排序键编码成对前端不透明、对服务端可逆的字符串。
func encodeCursor(e Entry) string {
	raw := e.PublishedAt + "|" + strconv.FormatInt(e.ID, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeCursor 解析游标；空串或格式不对时返回 ok=false，退化成第一页。
func decodeCursor(cursor string) (string, int64, bool) {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return "", 0, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", 0, false
	}
	parts := strings.SplitN(string(decoded), "|", 2)
	if len(parts) != 2 {
		return "", 0, false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	if _, err := ParseTime(parts[0]); err != nil {
		return "", 0, false
	}
	return parts[0], id, true
}
