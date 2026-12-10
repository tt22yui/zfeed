package server

import (
	"net"
	"net/url"
	"testing"
)

// TestIsPublicIP 覆盖 PLAN §6 点名要拦的网段，外加几个常见误判。
func TestIsPublicIP(t *testing.T) {
	blocked := []string{
		"10.1.2.3",
		"172.16.5.4",
		"192.168.1.10",
		"127.0.0.1",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"224.0.0.1",
		"::1",
		"fc00::1",
		"fe80::1",
	}
	for _, raw := range blocked {
		if isPublicIP(net.ParseIP(raw)) {
			t.Fatalf("%s 应该被判定为非公网", raw)
		}
	}

	allowed := []string{"8.8.8.8", "1.1.1.1", "142.250.66.78", "2606:4700:4700::1111"}
	for _, raw := range allowed {
		if !isPublicIP(net.ParseIP(raw)) {
			t.Fatalf("%s 应该被判定为公网", raw)
		}
	}

	if isPublicIP(nil) {
		t.Fatal("nil IP 不应被放行")
	}
}

// TestCheckProxyURL 确认只放行 http/https 的 80 / 443。
func TestCheckProxyURL(t *testing.T) {
	ok := []string{
		"http://example.com/a.png",
		"https://example.com/a.png",
		"http://example.com:80/a.png",
		"https://example.com:443/a.png",
	}
	for _, raw := range ok {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("测试用例地址不合法: %s", raw)
		}
		if err := checkProxyURL(u); err != nil {
			t.Fatalf("%s 应该被放行，实际: %v", raw, err)
		}
	}

	bad := []string{
		"ftp://example.com/a.png",
		"file:///etc/passwd",
		"gopher://example.com/",
		"http://example.com:8080/a.png",
		"https://example.com:22/a.png",
	}
	for _, raw := range bad {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if err := checkProxyURL(u); err == nil {
			t.Fatalf("%s 应该被拒绝", raw)
		}
	}
}
