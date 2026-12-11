//go:build unix

package privilege

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
)

// TestHintForFullScanBeforeTruncate 钉住「提示语必须基于完整错误集判定」。
//
// aggregateOwnershipErr 只列前 maxReportedErrs 条，但 hintFor 必须扫**全部** errs：
// 否则只读挂载下恰好前几条是 EPERM、后面才是 EROFS 时，用户会被告知去查
// NFS root_squash，而真正的原因（映射是只读）一个字都没提。
//
// 这个用例非 root 也能跑，是 CI（ubuntu runner 非 root）里唯一能盯住
// 「先扫全量、后截断」这个顺序的断言。
func TestHintForFullScanBeforeTruncate(t *testing.T) {
	// 混合现场：权限类错误在前，只读挂载在后。只读属于覆盖性原因，优先。
	mixed := []error{
		fmt.Errorf("lchown /data/zfeed.db: %w", syscall.EPERM),
		fmt.Errorf("lchown /data/icons: %w", syscall.EACCES),
		fmt.Errorf("lchown /data/icons/a.png: %w", syscall.EROFS),
	}
	if got := hintFor(mixed); got != readonlyHint {
		t.Errorf("混合错误里含 EROFS 时必须给只读提示，实际: %q", got)
	}

	// 把 EROFS 挪到截断边界之外：列出来的前几条全是 EPERM，提示仍须是「只读」。
	beyondCut := make([]error, 0, maxReportedErrs+3)
	for i := 0; i < maxReportedErrs+2; i++ {
		beyondCut = append(beyondCut, fmt.Errorf("lchown /data/f%d: %w", i, syscall.EPERM))
	}
	beyondCut = append(beyondCut, fmt.Errorf("lchown /data/last: %w", syscall.EROFS))

	err := aggregateOwnershipErr("/data", beyondCut)
	if err == nil {
		t.Fatal("有错误时必须返回错误")
	}
	if !strings.Contains(err.Error(), readonlyHint) {
		t.Errorf("截断不能影响提示判定：EROFS 在第 %d 条也必须给只读提示, 实际: %v",
			len(beyondCut), err)
	}

	// 只有权限类错误时才给权限提示，反过来不能串台。
	permOnly := []error{
		fmt.Errorf("lchown /data/a: %w", syscall.EPERM),
		fmt.Errorf("lchown /data/b: %w", syscall.EACCES),
	}
	if got := hintFor(permOnly); got != permHint {
		t.Errorf("纯权限类错误应给权限提示，实际: %q", got)
	}
}
