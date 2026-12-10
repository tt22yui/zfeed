package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	proxyTimeout  = 10 * time.Second
	proxyMaxBytes = 5 << 20
	// proxyMaxRedirects 限制跳转次数，防止被重定向环拖住。
	proxyMaxRedirects = 5
)

// 保留段：这些网段不允许被代理访问（防 SSRF，PLAN §6）。
//
// 注意 198.18.0.0/15（RFC 2544 基准测试段）不在此列：它不承载内网服务，
// 但不少企业网络的透明代理会把所有公网域名解析到这个段里，
// 拉黑它会让图片代理在这种环境下整体失效。PLAN §6 的清单里也没有它。
var blockedCIDRs = mustCIDRs(
	"0.0.0.0/8",      // 本网络
	"10.0.0.0/8",     // 私有
	"100.64.0.0/10",  // 运营商级 NAT
	"127.0.0.0/8",    // 回环
	"169.254.0.0/16", // 链路本地（含云元数据 169.254.169.254）
	"172.16.0.0/12",  // 私有
	"192.0.0.0/24",   // IETF 协议分配
	"192.168.0.0/16", // 私有
	"224.0.0.0/4",    // 组播
	"240.0.0.0/4",    // 保留
	"::1/128",        // 回环
	"fc00::/7",       // 唯一本地地址
	"fe80::/10",      // 链路本地
	"ff00::/8",       // 组播
)

func mustCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, network, err := net.ParseCIDR(c)
		if err != nil {
			panic("proxy: 非法 CIDR " + c)
		}
		out = append(out, network)
	}
	return out
}

// proxyClient 是图片代理专用的 HTTP 客户端。
//
// 关键点在 DialContext：它在建立连接前解析域名并校验目标 IP，
// 这样 DNS 重绑定（先解析到公网、连接时指向内网）也绕不过去。
var proxyClient = &http.Client{
	Timeout: proxyTimeout,
	Transport: &http.Transport{
		DialContext:           safeDialContext,
		TLSHandshakeTimeout:   proxyTimeout,
		ResponseHeaderTimeout: proxyTimeout,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		ForceAttemptHTTP2:     true,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= proxyMaxRedirects {
			return errors.New("重定向次数过多")
		}
		return checkProxyURL(req.URL)
	},
}

// safeDialContext 只连接公网 IP。
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("解析目标地址失败: %w", err)
	}

	// 目标已经是字面量 IP 时不必走 DNS。
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, fmt.Errorf("拒绝访问非公网地址 %s", ip)
		}
		dialer := &net.Dialer{Timeout: proxyTimeout}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}

	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", host, err)
	}
	for _, a := range addrs {
		if !isPublicIP(a.IP) {
			continue
		}
		dialer := &net.Dialer{Timeout: proxyTimeout}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, fmt.Errorf("%s 没有可用的公网地址", host)
}

// isPublicIP 判断 IP 是否落在公网段。
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	for _, block := range blockedCIDRs {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

// checkProxyURL 校验目标只走 http/https 的 80/443。
func checkProxyURL(u *url.URL) error {
	if u == nil {
		return errors.New("地址为空")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("只支持 http / https 图片")
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return errors.New("只允许 80 / 443 端口")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("地址缺少域名")
	}
	return nil
}

// refererFor 生成防盗链所需的 Referer 头。
//
// ref 是文章页地址（由 ingest 写进图片代理地址），只用来决定一个字符串，
// **绝不参与请求目标的决定**：目标地址始终只由 url 参数给出，
// 并且已经过 checkProxyURL 与公网 IP 校验。
//
// ref 不是 http(s)、解析失败、主机为空，或者是字面量内网 IP 时，
// 一律回落到图片自身域名，避免把内网地址当成 Referer 泄露出去。
func refererFor(target *url.URL, ref string) string {
	if target == nil {
		return "/"
	}
	fallback := target.Scheme + "://" + target.Host + "/"

	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil || u.Host == "" {
		return fallback
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fallback
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !isPublicIP(ip) {
		return fallback
	}
	return u.Scheme + "://" + u.Host + "/"
}

// handleProxy 是极简图片代理（PLAN §6）：只解决防盗链，不做缓存不做签名。
//
// 四道约束缺一不可：协议/端口 → 公网 IP → image/* 响应 → 5MB + 10s。
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("url"))
	if raw == "" {
		http.Error(w, "缺少 url 参数", http.StatusBadRequest)
		return
	}

	target, err := url.Parse(raw)
	if err != nil {
		http.Error(w, "url 参数不合法", http.StatusBadRequest)
		return
	}
	if err := checkProxyURL(target); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), proxyTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		http.Error(w, "构造请求失败", http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", s.feeds.UserAgent())
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/*;q=0.8,*/*;q=0.5")
	// 带 Referer 是代理存在的唯一理由：微信/知乎等站按 Referer 判盗链，
	// 而且校验的是**文章页**（mp.weixin.qq.com），不是图片 CDN。
	req.Header.Set("Referer", refererFor(target, r.URL.Query().Get("ref")))

	resp, err := proxyClient.Do(req)
	if err != nil {
		s.log.Warn("图片代理请求失败", "host", target.Host, "err", err)
		http.Error(w, "拉取图片失败", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		http.Error(w, fmt.Sprintf("原站返回 HTTP %d", resp.StatusCode), http.StatusBadGateway)
		return
	}

	mediaType := respMediaType(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(mediaType, "image/") {
		http.Error(w, "目标不是图片", http.StatusUnsupportedMediaType)
		return
	}
	if resp.ContentLength > proxyMaxBytes {
		http.Error(w, "图片超过 5MB", http.StatusBadGateway)
		return
	}

	// 先读到内存再判断大小，避免边写边截断导致客户端拿到半张破图。
	body, err := io.ReadAll(io.LimitReader(resp.Body, proxyMaxBytes+1))
	if err != nil {
		http.Error(w, "读取图片失败", http.StatusBadGateway)
		return
	}
	if int64(len(body)) > proxyMaxBytes {
		http.Error(w, "图片超过 5MB", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		s.log.Debug("写出图片失败", "host", target.Host, "err", err)
	}
}

// respMediaType 取出不带参数的 media type，解析失败按空串处理（随后被拒）。
func respMediaType(raw string) string {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(mt)
}
