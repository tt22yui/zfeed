//go:build unix

package privilege

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestHintForDistinguishesErrno 钉住「不同 errno 给不同处置建议」这条约定。
//
// 这是纯函数用例，非 root 也能跑：只读挂载与权限不足的现场长得像，但一个要
// 用户去改映射的读写属性，另一个多半是 NFS root_squash 或容器丢了 CAP_CHOWN。
// 说错方向比不说更糟 —— 用户会照着一句错话白折腾一轮。
func TestHintForDistinguishesErrno(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		want    string
		wantNot string
	}{
		{
			name:    "只读挂载给读写提示",
			err:     fmt.Errorf("lchown /data/zfeed.db: %w", syscall.EROFS),
			want:    readonlyHint,
			wantNot: permHint,
		},
		{
			name:    "EPERM 给权限提示",
			err:     fmt.Errorf("lchown /data/zfeed.db: %w", syscall.EPERM),
			want:    permHint,
			wantNot: readonlyHint,
		},
		{
			name:    "EACCES 给权限提示",
			err:     fmt.Errorf("lchown /data/zfeed.db: %w", syscall.EACCES),
			want:    permHint,
			wantNot: readonlyHint,
		},
		{
			name:    "认不出的错误走兜底",
			err:     errors.New("lchown /data/zfeed.db: invalid argument"),
			want:    genericHint,
			wantNot: readonlyHint,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hintFor([]error{tc.err})
			if got != tc.want {
				t.Errorf("hintFor = %q, 期望 %q", got, tc.want)
			}
			if strings.Contains(got, tc.wantNot) {
				t.Errorf("hintFor 里不该出现另一种现场的提示 %q: %q", tc.wantNot, got)
			}
			// 提示必须真的落到最终错误信息里，否则拼得再对也白搭。
			aggErr := aggregateOwnershipErr("/data", []error{tc.err})
			if aggErr == nil {
				t.Fatal("有错误时必须返回错误")
			}
			if !strings.Contains(aggErr.Error(), tc.want) {
				t.Errorf("最终错误信息缺少提示 %q: %v", tc.want, aggErr)
			}
		})
	}
}

// TestAggregateOwnershipErrCapsListedErrors 钉住日志可读性上限。
//
// 只读挂载下每个条目都会失败（图标目录动辄几百个），全量 Join 出来是几百行
// 日志，真正那句原因会被淹掉。要求：如实报总数、只列前几条、errno 仍可还原。
func TestAggregateOwnershipErrCapsListedErrors(t *testing.T) {
	const total = 50
	errs := make([]error, 0, total)
	for i := 0; i < total; i++ {
		errs = append(errs, fmt.Errorf("lchown /data/icons/%d.png: %w", i, syscall.EROFS))
	}

	err := aggregateOwnershipErr("/data", errs)
	if err == nil {
		t.Fatal("有错误时必须返回错误")
	}
	msg := err.Error()
	if !strings.Contains(msg, fmt.Sprintf("共 %d 个条目失败", total)) {
		t.Errorf("必须如实报出失败条目总数，实际: %s", msg)
	}
	if got := strings.Count(msg, "lchown"); got > maxReportedErrs {
		t.Errorf("最多只列 %d 条，实际列了 %d 条", maxReportedErrs, got)
	}
	if !errors.Is(err, syscall.EROFS) {
		t.Errorf("截断后 errno 必须仍能用 errors.Is 还原: %v", err)
	}
	if len(msg) > 800 {
		t.Errorf("错误信息过长（%d 字节），会把真正的原因埋掉", len(msg))
	}
}

// TestFixOwnershipRepairsLockResidueAsRoot 覆盖 zfeed.lock 残留。
//
// 这是最阴的一种现场：目录属主早就对了（之前修过），唯独锁文件是某次以 root
// 启动留下的 root:root —— 顶层检查会直接跳过递归，于是每次启动照样
// `open /data/zfeed.lock: permission denied`，正是 README 教用户解读的那条错。
func TestFixOwnershipRepairsLockResidueAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root 才能验证 chown（容器 / CI 里以 root 跑时生效）")
	}

	dataDir := t.TempDir()
	if err := os.Lchown(dataDir, RunUID, RunGID); err != nil {
		t.Fatalf("Lchown %s: %v", dataDir, err)
	}

	lockPath := filepath.Join(dataDir, "zfeed.lock")
	mustWrite(t, lockPath)
	if err := os.Lchown(lockPath, 0, 0); err != nil {
		t.Fatalf("Lchown %s: %v", lockPath, err)
	}

	if err := fixOwnership(dataDir); err != nil {
		t.Fatalf("fixOwnership: %v", err)
	}
	if uid, gid := statOwner(t, lockPath); uid != RunUID || gid != RunGID {
		t.Errorf("zfeed.lock 属主未修正: 期望 %d:%d，实际 %d:%d", RunUID, RunGID, uid, gid)
	}
}

// TestFixOwnershipGrantsOwnerAccessAsRoot 覆盖「属主对了、权限位 0555」。
//
// chown 会成功，降权之后照样写不进锁文件；不补这一手，用户看到的错误和本次
// 事故一模一样，根本分不清是属主问题还是权限位问题。
//
// 目录上特意带 setgid：补 w 位必须**保留**它。NAS 共享目录常靠 setgid 让新建
// 文件继承组，补权限时顺手抹掉它，副作用比原来的「写不进去」更难被发现。
func TestFixOwnershipGrantsOwnerAccessAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root 才能验证 chown / chmod（容器 / CI 里以 root 跑时生效）")
	}

	dataDir := t.TempDir()
	if err := os.Lchown(dataDir, RunUID, RunGID); err != nil {
		t.Fatalf("Lchown %s: %v", dataDir, err)
	}
	// 先 chown 再 chmod：chown 可能清掉特殊位，顺序反了就测不到东西。
	if err := os.Chmod(dataDir, 0o555|os.ModeSetgid); err != nil {
		t.Fatalf("Chmod %s: %v", dataDir, err)
	}

	if err := fixOwnership(dataDir); err != nil {
		t.Fatalf("fixOwnership: %v", err)
	}

	info, err := os.Lstat(dataDir)
	if err != nil {
		t.Fatalf("Lstat %s: %v", dataDir, err)
	}
	perm := info.Mode().Perm()
	if perm&0o700 != 0o700 {
		t.Errorf("属主仍缺写权限，降权后必然写不进锁文件: 权限位 %#o", perm)
	}
	// 组和其他人的位必须原样保留（这里是 0555 的 r-x）：补权限不是 chmod 777。
	if perm&0o077 != 0o055 {
		t.Errorf("不该改动组/其他人的权限位: 权限位 %#o", perm)
	}
	// 特殊位不能被 chmod 顺手清掉：Mode().Perm() 只含 0777，不带 Setgid 就会丢。
	if info.Mode()&fs.ModeSetgid == 0 {
		t.Errorf("setgid 位被清掉了：chmod 必须带上 ModeSetuid|ModeSetgid|ModeSticky，实际权限位 %v",
			info.Mode())
	}
}

// TestValidateDataDirRejectsRootAndDot 覆盖根目录护栏。
//
// 故意**不**调 Prepare("/")：那条用例是带毒的 —— 护栏一旦回归，测试就会亲手
// 执行 `chown -R 65532 /`，把「测试发现 bug」变成「测试销毁机器」，扔进子进程
// 也关不住破坏范围（被改的是整台机器的文件系统，不是一个进程）。所以护栏本身
// 抽成纯函数 validateDataDir 单独测，Prepare 里只剩一次调用。
func TestValidateDataDirRejectsRootAndDot(t *testing.T) {
	rejected := []string{
		"/",            // ZFEED_DATA_DIR=/
		"/data/..",     // Clean 之后就是 /
		"..",           // 相对根
		".",            // 以 root 在仓库根跑会改工作树属主
		"/srv/x/../..", // Clean 之后是 /
	}
	for _, raw := range rejected {
		cleaned := filepath.Clean(raw)
		if err := validateDataDir(cleaned, raw); err == nil {
			t.Errorf("%q（Clean 后 %q）必须被拒，否则会递归 chown 整机", raw, cleaned)
		}
	}

	accepted := []string{"/data", "/srv/zfeed/data", "data", "./data", "/tmp/zfeed-x"}
	for _, raw := range accepted {
		cleaned := filepath.Clean(raw)
		if err := validateDataDir(cleaned, raw); err != nil {
			t.Errorf("%q（Clean 后 %q）是合法数据目录，不该被拒: %v", raw, cleaned, err)
		}
	}
}

// setgid / sticky 不被 chmod 抹掉这条不变量，由本文件的
// TestFixOwnershipGrantsOwnerAccessAsRoot 覆盖（断言 ModeSetgid 未被清掉）。

// TestFixOwnershipFixesIconsModeAsRoot 覆盖 N2：子目录属主对、权限位 0555。
//
// icons/ 属主已经是 65532，walkFirstLevel 会因为「属主对」直接放过它，于是
// favicon 每次落盘都 EACCES —— 只进日志、服务不挂，最难被发现的那种坏。
func TestFixOwnershipFixesIconsModeAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root 才能验证 chown / chmod（容器 / CI 里以 root 跑时生效）")
	}

	dataDir := t.TempDir()
	icons := filepath.Join(dataDir, "icons")
	mustMkdir(t, icons)
	// 目录与子目录都归运行用户，只有子目录权限位不对。
	for _, p := range []string{dataDir, icons} {
		if err := os.Lchown(p, RunUID, RunGID); err != nil {
			t.Fatalf("Lchown %s: %v", p, err)
		}
	}
	if err := os.Chmod(icons, 0o555); err != nil {
		t.Fatalf("Chmod %s: %v", icons, err)
	}

	if err := fixOwnership(dataDir); err != nil {
		t.Fatalf("fixOwnership: %v", err)
	}

	info, err := os.Lstat(icons)
	if err != nil {
		t.Fatalf("Lstat %s: %v", icons, err)
	}
	perm := info.Mode().Perm()
	if perm&0o700 != 0o700 {
		t.Errorf("icons/ 属主仍缺写权限，favicon 落盘会一直 EACCES: 权限位 %#o", perm)
	}
	if perm&0o077 != 0o055 {
		t.Errorf("不该改动组/其他人的权限位: 权限位 %#o", perm)
	}
}
