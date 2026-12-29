package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// 全局关键字过滤的边界值。
const (
	// MaxKeywordCount 是一次能保存的关键字条数上限。
	// 单人自用场景下几十条就够用，200 是防御「脚本灌进来几千条」的安全线。
	MaxKeywordCount = 200

	// MaxKeywordRunes 是单条关键字的最大长度，按 rune 计而不是 byte。
	//
	// 与分组名同一个理由：64 个汉字在 UTF-8 里是 192 字节，用 len() 判断
	// 会把正常长度的中文关键字直接拒掉。
	MaxKeywordRunes = 64
)

// filterKeywordsKey 是 settings 表里存关键字列表的那一条记录。
//
// 用 settings 表而不是新建一张表：这是一份「一个人几十条字符串」的配置，
// 建表 + 迁移的成本换不来任何查询能力（我们从来不需要按关键字检索）。
const filterKeywordsKey = "filter_keywords"

// noImagesKey 是 settings 表里存「无图模式」开关的那一条记录。
//
// 值只有 "on" 表示开启；关闭时删行 —— 与旧 localStorage 时代「缺失的键 = 默认关」
// 同一口径，库里也不会留下一条与「从没设置过」等价的 "off"。
const noImagesKey = "no_images"

var (
	// ErrTooManyKeywords 表示关键字条数超过 MaxKeywordCount。
	ErrTooManyKeywords = fmt.Errorf("关键字最多 %d 条", MaxKeywordCount)
	// ErrKeywordTooLong 表示单条关键字超过 MaxKeywordRunes 个字符。
	ErrKeywordTooLong = fmt.Errorf("单条关键字最长 %d 个字符", MaxKeywordRunes)
)

// GetFilterKeywords 读取全局关键字列表（标题或正文命中即丢弃的文章过滤规则）。
//
// 三种「读不出东西」都归一成空列表 + nil error：没有这条记录（从没设过）、
// 值是空串、值是损坏的 JSON。理由是这个函数在抓取链路的热路径上，任何一次
// 报错都会被上层当成「配置读失败」——而一条配置读失败绝不该让抓取停下来，
// 更不该让设置页 500。损坏时按「没有过滤规则」处理，用户下次保存就会覆盖掉。
func (s *Store) GetFilterKeywords(ctx context.Context) ([]string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM settings WHERE key = ?`, filterKeywordsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return []string{}, fmt.Errorf("读取关键字过滤设置: %w", err)
	}

	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}, nil
	}

	var keywords []string
	if err := json.Unmarshal([]byte(raw), &keywords); err != nil {
		return []string{}, nil
	}
	if len(keywords) == 0 {
		return []string{}, nil
	}
	return keywords, nil
}

// SetFilterKeywords 保存全局关键字列表（调用方应先过 NormalizeKeywords）。
//
// 这里仍然自己归一化一遍，而不是信任调用方：store 是最后一个能保证
// 「库里不会出现空串/首尾空白」的地方，绕过 API 直接调它（测试、将来的
// 批量导入）同样应该落在同一个形状上。
//
// 超限直接报错、不静默截断：静默截断会让用户以为「200 条之后的也存上了」，
// 而实际过滤规则少了一半 —— 这类反馈闭环断掉的问题最难排查。
func (s *Store) SetFilterKeywords(ctx context.Context, keywords []string) error {
	clean := NormalizeKeywords(keywords)
	if err := ValidateKeywords(clean); err != nil {
		return err
	}

	payload, err := json.Marshal(clean)
	if err != nil {
		return fmt.Errorf("序列化关键字过滤设置: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		filterKeywordsKey, string(payload))
	if err != nil {
		return fmt.Errorf("保存关键字过滤设置: %w", err)
	}
	return nil
}

// GetNoImages 读取无图模式开关（默认关闭）。
//
// 没有这条记录 / 值不是 "on" 都按关闭处理：这是同一个「缺失 = 默认关」口径，
// 也保证库里即使被手改坏也不会把图片永远藏掉。
func (s *Store) GetNoImages(ctx context.Context) (bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM settings WHERE key = ?`, noImagesKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取无图模式设置: %w", err)
	}
	return strings.TrimSpace(raw) == "on", nil
}

// SetNoImages 保存无图模式开关。关闭时删掉记录，保持「缺失 = 默认关」。
func (s *Store) SetNoImages(ctx context.Context, on bool) error {
	if !on {
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM settings WHERE key = ?`, noImagesKey); err != nil {
			return fmt.Errorf("保存无图模式设置: %w", err)
		}
		return nil
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES (?, 'on')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, noImagesKey)
	if err != nil {
		return fmt.Errorf("保存无图模式设置: %w", err)
	}
	return nil
}

// NormalizeKeywords 归一化一份关键字列表，返回可入库的形状。
//
// 四条规则，每条都对应一个具体的坏输入：
//  1. 去首尾空白 —— 用户从文档里复制过来常带着空格/换行，带空白的关键字
//     永远匹配不到（正文里那个位置是别的字符）；
//  2. 丢掉空串 —— 空串是「包含任意内容」的恒真条件，会过滤掉**所有**文章；
//  3. 按小写去重、保留用户原始大小写 —— 「AD」「ad」「Ad」是同一条规则，
//     留三份只会让用户以为自己设了三条不同的；
//  4. 保持用户输入的顺序 —— 设置页按这个顺序回显，排序会让用户以为顺序乱了。
//
// 不做长度/条数裁剪：越界由 ValidateKeywords 报错交给接口层回 400。
func NormalizeKeywords(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		keyword := strings.TrimSpace(item)
		if keyword == "" {
			continue
		}
		key := strings.ToLower(keyword)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, keyword)
	}
	return out
}

// ValidateKeywords 检查条数与单条长度，越界返回哨兵错误。
//
// 单独一个函数是为了让接口层和 store 层共用同一份判定：超限必须是 400 +
// 明确错误码，不能出现「store 拒绝而接口层以为成功」这种半成功状态。
func ValidateKeywords(keywords []string) error {
	if len(keywords) > MaxKeywordCount {
		return ErrTooManyKeywords
	}
	for _, keyword := range keywords {
		if utf8.RuneCountInString(keyword) > MaxKeywordRunes {
			return ErrKeywordTooLong
		}
	}
	return nil
}

// MatchKeywords 判断一条文本是否命中任一关键字（标题或正文共用同一条规则）。
//
// 匹配规则只有这一份：ASCII 大小写不敏感（两边都过 strings.ToLower，
// 中文与全角字符不受影响 —— ToLower 对它们是无操作）。
//
// keywords 应已过 NormalizeKeywords；这里仍然逐条 TrimSpace 并跳过空串，
// 因为空串会退化成「匹配一切」，那是唯一能一次丢光所有文章的输入。
func MatchKeywords(text string, keywords []string) bool {
	if text == "" || len(keywords) == 0 {
		return false
	}
	lowered := strings.ToLower(text)
	for _, keyword := range keywords {
		k := strings.ToLower(strings.TrimSpace(keyword))
		if k == "" {
			continue
		}
		if strings.Contains(lowered, k) {
			return true
		}
	}
	return false
}
