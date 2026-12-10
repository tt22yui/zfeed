package server

import (
	"net"
	"strings"
	"testing"
)

// TestSafeDialContextRejectsLiteralPrivateIP 覆盖 PLAN §9「图片代理 SSRF」：
// 目标写成字面量内网 IP 时，必须在建立连接之前就被 DialContext 拒掉。
func TestSafeDialContextRejectsLiteralPrivateIP(t *testing.T) {
	targets := []string{
		"127.0.0.1:80",
		"10.0.0.1:80",
		"172.16.0.1:443",
		"192.168.1.1:80",
		"169.254.169.254:80",
		"0.0.0.0:80",
		"[::1]:80",
		"[fc00::1]:80",
	}
	for _, addr := range targets {
		conn, err := safeDialContext(t.Context(), "tcp", addr)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("%s 应该被拒绝，实际连上了", addr)
		}
		if !strings.Contains(err.Error(), "拒绝访问非公网地址") && !strings.Contains(err.Error(), "没有可用的公网地址") {
			t.Fatalf("%s 的拒绝原因不对: %v", addr, err)
		}
	}
}

// TestSafeDialContextRejectsHostnameResolvingToLoopback 是 DNS 重绑定的核心用例：
// 域名本身合法、端口合法，但解析结果落在回环段，必须在 DialContext 层拦住，
// 而不是只在 handleProxy 里看一眼 URL 字符串。
func TestSafeDialContextRejectsHostnameResolvingToLoopback(t *testing.T) {
	// localhost 一定解析到 127.0.0.1 / ::1，不依赖外网。
	addrs, err := net.LookupHost("localhost")
	if err != nil || len(addrs) == 0 {
		t.Skipf("本机无法解析 localhost，跳过: %v", err)
	}

	conn, err := safeDialContext(t.Context(), "tcp", "localhost:9")
	if err == nil {
		_ = conn.Close()
		t.Fatal("解析到回环地址的域名应该被拒绝，实际连上了")
	}
	if !strings.Contains(err.Error(), "没有可用的公网地址") {
		t.Fatalf("拒绝原因不对: %v", err)
	}
}

// TestSafeDialContextRejectsMalformedAddr 畸形地址不应 panic。
func TestSafeDialContextRejectsMalformedAddr(t *testing.T) {
	for _, addr := range []string{"", "example.com", "::::"} {
		conn, err := safeDialContext(t.Context(), "tcp", addr)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("%q 应该被拒绝", addr)
		}
	}
}
