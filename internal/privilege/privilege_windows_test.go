//go:build windows

package privilege

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPrepareIsNoopOnWindows 固定 Windows 上的约定：开发机启动不受影响。
func TestPrepareIsNoopOnWindows(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dataDir, err)
	}
	icon := filepath.Join(dataDir, "icons", "a.png")
	if err := os.MkdirAll(filepath.Dir(icon), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(icon), err)
	}
	if err := os.WriteFile(icon, []byte("zfeed"), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", icon, err)
	}

	if err := Prepare(dataDir); err != nil {
		t.Fatalf("Windows 上 Prepare 应返回 nil，实际: %v", err)
	}
	if Dropped() {
		t.Fatal("Windows 上不该报告已降权")
	}
	if _, err := os.Stat(icon); err != nil {
		t.Errorf("Prepare 不该动数据目录内容: %v", err)
	}
}
