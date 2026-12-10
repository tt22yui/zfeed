package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// versionPattern 就是发布流水线里用的同一条三段式规则。
// 放在测试里是为了让「VERSION 文件写错」在本地 go test 阶段就红，
// 而不是等到打 tag 之后由 CI 来告诉你。
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// TestVersionFallbackFromFile 守住「本地构建也有真实版本」这条不变量。
//
// 这个测试挡的是「有人把 VERSION 写成 `v0.2.0`、写成空文件、或者删掉
// //go:embed 让它退回 "dev"」这类错版 —— 不是测试 embed 机制本身。
func TestVersionFallbackFromFile(t *testing.T) {
	got := strings.TrimSpace(version)
	if got == "" {
		t.Fatal("version 为空：-ldflags 没注入时应该回退到 VERSION 文件，而不是空串")
	}
	if got == "dev" {
		t.Fatalf("version 还是 dev：VERSION 文件没被 embed 进来，或文件内容为空")
	}
	if !versionPattern.MatchString(got) {
		t.Fatalf("version=%q 不是 MAJOR.MINOR.PATCH 三段式（不带 v、不带多余字符）", got)
	}
}

// TestVersionFileMatchesRoot 直接读仓库根的 VERSION 文件，断言它与进程里
// 拿到的 version 完全一致。
//
// 测试的工作目录就是本包目录（即仓库根），所以路径直接写 "VERSION"。
// 这条断言挡的是「有人改 VERSION 却忘了同步别处」——在这个设计里
// version 只有 VERSION 一个来源，因此它其实是在证明「读到的就是真源」。
func TestVersionFileMatchesRoot(t *testing.T) {
	raw, err := os.ReadFile("VERSION")
	if err != nil {
		t.Fatalf("读取 VERSION 失败：%v", err)
	}
	fileVersion := strings.TrimSpace(string(raw))
	if fileVersion == "" {
		t.Fatal("VERSION 文件为空")
	}
	if !versionPattern.MatchString(fileVersion) {
		t.Fatalf("VERSION 内容 %q 不是 MAJOR.MINOR.PATCH（不带 v）", fileVersion)
	}
	if got := strings.TrimSpace(version); got != fileVersion {
		t.Fatalf("version=%q 与 VERSION 文件 %q 不一致：真源与代码已经脱节", got, fileVersion)
	}
}
