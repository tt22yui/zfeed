// Package feed 负责订阅源的发现与抓取。
//
// 铁律（AGENTS.md #5）：任何外网请求都必须同时带超时与响应体大小上限，
// 缺一不可。本包把这两个边界收敛到 doGet 一处实现，Discover 与 Fetch 都只能
// 通过它发请求，避免以后有人新写一个「无超时 + 无上限」的下载逻辑。
package feed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// RequestTimeout 单次请求超时。慢站直接放弃，不许拖住调用方。
	RequestTimeout = 10 * time.Second
	// MaxBodyBytes 响应体上限 5MB。超出即报错，不截断后继续解析。
	MaxBodyBytes = 5 << 20
	// acceptHeader 同时宣告 feed MIME 与 HTML，兼容按 Accept 协商的站点。
	acceptHeader = "application/rss+xml, application/atom+xml, application/feed+json, " +
		"application/xml;q=0.9, text/xml;q=0.9, text/html;q=0.8, */*;q=0.5"
)

// Client 发起发现与抓取请求。零值不可用，必须用 New 构造。
type Client struct {
	version string
	http    *http.Client
}

// New 构造带固定 UA 与超时的客户端。
func New(version string) *Client {
	v := strings.TrimSpace(version)
	if v == "" {
		v = "dev"
	}
	return &Client{
		version: v,
		http:    &http.Client{Timeout: RequestTimeout},
	}
}

// UserAgent 是固定标识：zfeed/<version> (+self-hosted rss reader)。
func (c *Client) UserAgent() string {
	return "zfeed/" + c.version + " (+self-hosted rss reader)"
}

// httpResponse 是 doGet 的产物，已经把响应体读进内存并做过大小校验。
type httpResponse struct {
	status   int
	header   http.Header
	body     []byte
	finalURL string // 跟随重定向后的真实地址，用于绝对化相对链接
}

// doGet 是全包唯一的出网入口：负责超时、UA、条件请求头与 5MB 上限。
func (c *Client) doGet(ctx context.Context, rawURL, etag, lastModified string) (*httpResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("User-Agent", c.UserAgent())
	req.Header.Set("Accept", acceptHeader)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 %s 失败: %w", displayHost(rawURL), unwrapURLError(err))
	}
	defer func() {
		// 关闭失败不影响结果，介质错误已由读取阶段暴露。
		_ = resp.Body.Close()
	}()

	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	out := &httpResponse{
		status:   resp.StatusCode,
		header:   resp.Header,
		finalURL: finalURL,
	}
	if resp.StatusCode == http.StatusNotModified {
		return out, nil
	}

	// 多读 1 字节用来判断是否越界，不把超大响应当成正常内容往下传。
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取 %s 响应失败: %w", displayHost(rawURL), err)
	}
	if int64(len(body)) > MaxBodyBytes {
		return nil, fmt.Errorf("%s 的响应超过 5MB 上限，已放弃", displayHost(rawURL))
	}
	out.body = body
	return out, nil
}

// unwrapURLError 把 *url.Error 里那层冗长的包装剥掉，让日志与 UI 提示可读。
func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

// displayHost 只回传域名，避免把带完整路径的地址写进用户可见的错误信息。
func displayHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	return u.Host
}

// normalizeURL 规范化用户输入：去空白、补 scheme。
//
// 只接受 http/https。裸域名默认按 https 处理（现在几乎没有纯 http 的站）。
func normalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("地址不能为空")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + strings.TrimPrefix(s, "//")
	}

	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("地址格式不对：%s", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("只支持 http / https 地址")
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("地址里缺少域名：%s", raw)
	}
	u.Scheme = scheme
	u.Fragment = ""
	return u.String(), nil
}
