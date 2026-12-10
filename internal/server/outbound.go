package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// outboundTimeout 是按需出网（全文抓取 / favicon 下载）的单次请求上限。
	// 与图片代理保持一致：10s（PLAN §5、§6）。
	outboundTimeout = 10 * time.Second

	// fullTextMaxBytes 是全文抓取读取的响应体上限 5MB（PLAN §5 第 1 步）。
	fullTextMaxBytes = 5 << 20

	// 两个出网场景各自宣告的 Accept，集中放一处避免各处随手写一个。
	acceptHTML = "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5"
	acceptIcon = "image/png,image/x-icon,image/vnd.microsoft.icon,image/jpeg,image/webp," +
		"image/gif;q=0.9,image/*;q=0.5"
)

// outboundResponse 是一次出网抓取的结果。
type outboundResponse struct {
	// Body 是响应体，已按调用方给的上限校验过。
	Body []byte
	// MediaType 是 Content-Type 的 media type 部分（小写、不带参数）。
	// 它只是线索，判定「是不是图片」必须看文件头魔数（见 iconMediaType）。
	MediaType string
	// FinalURL 是跟随重定向后的真实地址，用于绝对化页面里的相对链接。
	FinalURL string
}

// outbound 是「按需抓取一个网页」的出网入口。
//
// 抽成接口有两个理由：
//  1. SSRF / 端口 / 大小限制只能在**一个**实现里做（safeFetcher），全文抓取与
//     favicon 下载共用同一套校验，不会出现第二份越写越松的检查；
//  2. 单元测试能替成一个假实现：真实的实现按设计必须拒掉 127.0.0.1 与
//     非 80/443 端口，而 httptest 起的服务恰好就是 `127.0.0.1:随机端口`，
//     不换实现就没法在离线环境里测成功路径。
type outbound interface {
	Get(ctx context.Context, target *url.URL, accept string, maxBytes int64) (outboundResponse, error)
}

// safeFetcher 用图片代理那套客户端实现 outbound。
//
// 复用 proxyClient 是刻意的：它的 DialContext（safeDialContext）在建立连接前
// 解析域名并校验公网 IP，重定向也用 checkProxyURL 复查，所以「DNS 重绑定绕到
// 内网」这条攻击路径在这里同样被堵住。另写一份客户端就等于把 PLAN §6 的四道
// SSRF 约束实现两遍，迟早有一份会漏。
type safeFetcher struct {
	client *http.Client
	ua     string
}

// newSafeFetcher 构造出网抓取器。ua 用抓取链路同一个 User-Agent，
// 站点侧看到的身份保持一致（也便于对方按 UA 放行/联系）。
func newSafeFetcher(ua string) *safeFetcher {
	return &safeFetcher{client: proxyClient, ua: ua}
}

// Get 抓一个网页 / 图片。协议、端口、目标 IP、大小、超时全部在这一次里收口。
func (f *safeFetcher) Get(ctx context.Context, target *url.URL, accept string, maxBytes int64) (outboundResponse, error) {
	if err := checkProxyURL(target); err != nil {
		return outboundResponse{}, err
	}
	if maxBytes <= 0 {
		maxBytes = fullTextMaxBytes
	}

	ctx, cancel := context.WithTimeout(ctx, outboundTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return outboundResponse{}, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("User-Agent", f.ua)
	if strings.TrimSpace(accept) != "" {
		req.Header.Set("Accept", accept)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return outboundResponse{}, fmt.Errorf("请求 %s 失败: %w", target.Host, err)
	}
	defer func() {
		// 关闭失败不影响结果，介质错误已由读取阶段暴露。
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return outboundResponse{}, fmt.Errorf("原站返回 HTTP %d", resp.StatusCode)
	}

	// 多读 1 字节判断越界，宁可整份放弃也不把截断的内容当成正文入库。
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return outboundResponse{}, fmt.Errorf("读取 %s 响应失败: %w", target.Host, err)
	}
	if int64(len(body)) > maxBytes {
		return outboundResponse{}, fmt.Errorf("%s 的响应超过 %dKB 上限", target.Host, maxBytes/1024)
	}

	finalURL := target.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return outboundResponse{
		Body:      body,
		MediaType: respMediaType(resp.Header.Get("Content-Type")),
		FinalURL:  finalURL,
	}, nil
}

// parseWebURL 校验「拿来出网抓取的地址」：只允许 http / https，且必须有域名。
//
// 这里**不**做端口与 IP 段校验，那是 safeFetcher（checkProxyURL + safeDialContext）
// 的职责，只有一处实现。本函数的意义是让调用方能在发请求之前用 400 拒掉明显
// 非法的输入（file:// / javascript: / 空域名），而不是等一次注定失败的请求。
func parseWebURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("地址为空")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("地址格式不对")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("只支持 http / https 地址")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, fmt.Errorf("地址里缺少域名")
	}
	return u, nil
}
