package feed

import (
	"context"
	"fmt"
	"strings"

	"github.com/mmcdole/gofeed"
)

// FetchResult 是一次抓取的完整结果。
type FetchResult struct {
	// NotModified 为真时表示源返回 304，Feed 为 nil，调用方不应解析也不应入库。
	NotModified bool
	// ETag / LastModified 是本次响应的缓存校验值，下次请求原样带回去。
	ETag         string
	LastModified string
	// FeedURL 是跟随重定向后的真实地址，用于绝对化 feed 里的相对链接。
	FeedURL string
	// Feed 是解析结果，NotModified 时为 nil。
	Feed *gofeed.Feed
}

// Fetch 带条件请求抓取一个 feed。
//
// 304 直接返回 NotModified，不做解析（PLAN §5 第 1 步）。
// 非 2xx、超时、超过 5MB、解析失败都返回 error，由调用方记入 feeds.last_error。
func (c *Client) Fetch(ctx context.Context, feedURL, etag, lastModified string) (*FetchResult, error) {
	target, err := normalizeURL(feedURL)
	if err != nil {
		return nil, err
	}

	resp, err := c.doGet(ctx, target, strings.TrimSpace(etag), strings.TrimSpace(lastModified))
	if err != nil {
		return nil, err
	}

	result := &FetchResult{
		ETag:         strings.TrimSpace(resp.header.Get("ETag")),
		LastModified: strings.TrimSpace(resp.header.Get("Last-Modified")),
		FeedURL:      resp.finalURL,
	}
	if resp.status == 304 {
		result.NotModified = true
		return result, nil
	}
	if resp.status < 200 || resp.status >= 300 {
		return nil, fmt.Errorf("抓取 %s 返回 HTTP %d", displayHost(target), resp.status)
	}

	parsed, err := parseFeed(resp.body)
	if err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", displayHost(target), err)
	}
	if parsed == nil {
		return nil, fmt.Errorf("解析 %s 失败: 内容不是可识别的 feed", displayHost(target))
	}
	result.Feed = parsed
	return result, nil
}
