//go:build unix

package privilege

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// statOwner 取条目属主。全部用 Lstat：符号链接要断言的是链接自身，
// 这正好和实现里「不跟随链接」的要求一致。
func statOwner(t *testing.T, path string) (int, int) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s: 取不到 Stat_t", path)
	}
	return int(st.Uid), int(st.Gid)
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
}

func mustWrite(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("zfeed"), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

// TestPrepareIsNoopWhenNotRoot 覆盖开发机 / `--user 65532` 启动时的分支：
// 不建目录、不改属主、不降权，老用法必须完全不受影响。
func TestPrepareIsNoopWhenNotRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("以 root 运行时走不到这个分支；属主修正见 TestFixOwnershipRecursiveAsRoot")
	}

	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	mustMkdir(t, dataDir)
	icons := filepath.Join(dataDir, "icons")
	mustMkdir(t, icons)
	icon := filepath.Join(icons, "a.png")
	mustWrite(t, icon)

	paths := []string{dataDir, icons, icon}
	type owner struct{ uid, gid int }
	before := make(map[string]owner, len(paths))
	for _, p := range paths {
		uid, gid := statOwner(t, p)
		before[p] = owner{uid: uid, gid: gid}
	}

	if err := Prepare(dataDir); err != nil {
		t.Fatalf("非 root 时 Prepare 应返回 nil，实际: %v", err)
	}
	if Dropped() {
		t.Fatal("非 root 时不该报告已降权")
	}
	for _, p := range paths {
		uid, gid := statOwner(t, p)
		if uid != before[p].uid || gid != before[p].gid {
			t.Errorf("%s 属主被改动: %d:%d → %d:%d", p, before[p].uid, before[p].gid, uid, gid)
		}
	}

	// 非 root 时不负责建目录，避免掩盖真实的映射错误。
	absent := filepath.Join(base, "not-created")
	if err := Prepare(absent); err != nil {
		t.Fatalf("Prepare 非 root 且目录不存在应返回 nil，实际: %v", err)
	}
	if _, err := os.Lstat(absent); !os.IsNotExist(err) {
		t.Errorf("非 root 时不该创建数据目录，Lstat 结果: %v", err)
	}
}

// TestFixOwnershipRecursiveAsRoot 需要 root，才能真正验证 chown。
// 这里只测 fixOwnership，不测 Prepare：Prepare 里的 Setuid 不可逆，
// 在测试进程里降权会让 tempdir 清理跟着失败。
func TestFixOwnershipRecursiveAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root 才能验证 chown（容器 / CI 里以 root 跑时生效）")
	}

	dataDir := t.TempDir()
	mustMkdir(t, filepath.Join(dataDir, "icons"))
	icon := filepath.Join(dataDir, "icons", "a.png")
	mustWrite(t, icon)

	// 单独的符号链接目标：用来证明走的是 Lchown 而不是 Chown。
	outside := t.TempDir()
	target := filepath.Join(outside, "target.txt")
	mustWrite(t, target)
	link := filepath.Join(dataDir, "link-to-outside.png")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// 复现 bind mount 现场：目录与内容全归 root，运行用户无权写。
	owned := []string{dataDir, filepath.Join(dataDir, "icons"), icon, link}
	for _, p := range owned {
		if err := os.Lchown(p, 0, 0); err != nil {
			t.Fatalf("Lchown %s: %v", p, err)
		}
	}

	if err := fixOwnership(dataDir); err != nil {
		t.Fatalf("fixOwnership: %v", err)
	}

	for _, p := range owned {
		uid, gid := statOwner(t, p)
		if uid != RunUID || gid != RunGID {
			t.Errorf("%s 属主未修正: 期望 %d:%d，实际 %d:%d", p, RunUID, RunGID, uid, gid)
		}
	}

	// 符号链接必须被跟随保护：目标文件的属主不能变。
	if uid, gid := statOwner(t, target); uid == RunUID || gid == RunGID {
		t.Errorf("符号链接被跟随了: %s 属主变成 %d:%d", target, uid, gid)
	}

	// 顶层属主已正确时应整体跳过递归 —— 用计数验证，避免每次启动空转几百个图标。
	calls := 0
	orig := lchown
	lchown = func(path string, uid, gid int) error {
		calls++
		return orig(path, uid, gid)
	}
	defer func() { lchown = orig }()

	if err := fixOwnership(dataDir); err != nil {
		t.Fatalf("二次 fixOwnership: %v", err)
	}
	if calls != 0 {
		t.Errorf("顶层属主已正确时不该再递归 chown，实际调用 %d 次", calls)
	}
}

// TestFixOwnershipRepairsDBResidueAsRoot 覆盖历史残留：
// 目录属主对、但 zfeed.db 还归 root（曾用 root 跑过的那台机器）。
func TestFixOwnershipRepairsDBResidueAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root 才能验证 chown（容器 / CI 里以 root 跑时生效）")
	}

	dataDir := t.TempDir()
	if err := os.Lchown(dataDir, RunUID, RunGID); err != nil {
		t.Fatalf("Lchown %s: %v", dataDir, err)
	}

	dbPath := filepath.Join(dataDir, "zfeed.db")
	mustWrite(t, dbPath)
	// WAL / SHM 不存在属正常（首次启动），确保不会因此报错。
	if err := os.Lchown(dbPath, 0, 0); err != nil {
		t.Fatalf("Lchown %s: %v", dbPath, err)
	}

	if err := fixOwnership(dataDir); err != nil {
		t.Fatalf("fixOwnership: %v", err)
	}
	if uid, gid := statOwner(t, dbPath); uid != RunUID || gid != RunGID {
		t.Errorf("zfeed.db 属主未修正: 期望 %d:%d，实际 %d:%d", RunUID, RunGID, uid, gid)
	}
}

// TestOwnedByRunUser 保证对真实 FileInfo 的判断没问题（不 panic、字段读对）。
func TestOwnedByRunUser(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("Lstat %s: %v", dir, err)
	}
	uid, gid := statOwner(t, dir)
	want := uid == RunUID && gid == RunGID
	if got := ownedByRunUser(info); got != want {
		t.Errorf("ownedByRunUser = %v, 期望 %v（属主 %d:%d）", got, want, uid, gid)
	}
}

// TestAggregateOwnershipErr 是本包里唯一**不需要 root** 就能跑到
// privilege_unix.go 的用例，故意留在这里：
//
// 上面三个改属主的用例都以 root 为门槛，而 GitHub Actions 的 ubuntu runner
// 与开发机都是非 root，于是 CI 里 privilege_unix.go 被执行到的语句数是 0 ——
// 「只读挂载要给用户一句可操作的话」这条最容易写丢的约定，怎么改都不会红。
// aggregateOwnershipErr 是纯函数，正好能在非 root 下把这段文案钉住。
func TestAggregateOwnershipErr(t *testing.T) {
	if err := aggregateOwnershipErr("/data", nil); err != nil {
		t.Fatalf("没有错误时不该造出错误，实际: %v", err)
	}

	// 只读挂载是最常见的失败现场：chown 返回 EROFS。
	cause := fmt.Errorf("lchown /data/icons/a.png: %w", syscall.EROFS)
	err := aggregateOwnershipErr("/data", []error{cause})
	if err == nil {
		t.Fatal("有错误时必须返回错误，不能静默")
	}

	msg := err.Error()
	if !strings.Contains(msg, "/data") {
		t.Errorf("错误信息里必须带数据目录路径，实际: %s", msg)
	}
	if !strings.Contains(msg, readonlyHint) {
		t.Errorf("chown 失败时必须附带「确认映射是读写」的可操作提示，实际: %s", msg)
	}
	// 原始 errno 必须还能用 errors.Is 还原：排查时靠它区分 EROFS / EPERM / EACCES。
	if !errors.Is(err, syscall.EROFS) {
		t.Errorf("errors.Is(err, EROFS) 应为 true，否则错误链被吃掉了: %v", err)
	}
}

// 子进程 helper 用的环境变量：降权不可逆，只能在子进程里验证。
const (
	privHelperEnv = "ZFEED_PRIV_HELPER"
	privHelperDir = "ZFEED_PRIV_HELPER_DATA"
)

// TestPrepareDropsPrivilegesAsRoot 是唯一能证明 Setgroups → Setgid → Setuid
// 真的生效、且顺序正确的用例 —— 在父进程里调 Prepare 会把测试进程自己降权，
// 连 t.TempDir 的清理都会失败，所以必须 fork 一个自己来跑。
//
// 子进程只回报两件事：自己的 uid/gid，以及降权后还能不能写数据目录。
// 后者比任何断言都硬：属主没改对，这一行写不进去。
func TestPrepareDropsPrivilegesAsRoot(t *testing.T) {
	if os.Getenv(privHelperEnv) == "1" {
		runPrivHelper() // 永不返回
	}
	if os.Geteuid() != 0 {
		t.Skip("需要 root 才能验证降权（root 容器 / root CI 里生效）")
	}

	// t.TempDir() 建出来的是 0700 root，降权到 65532 的子进程连穿都穿不过去
	// （路径查找要对每一级祖先有 x 权限）。这里放宽到 0755，否则子进程报的
	// EACCES 会来自临时目录本身，把真正要验的「/data 属主」掩盖掉。
	base := t.TempDir()
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatalf("Chmod %s: %v", base, err)
	}

	dataDir := filepath.Join(base, "data")
	icon := filepath.Join(dataDir, "icons", "a.png")
	mustMkdir(t, filepath.Dir(icon))
	mustWrite(t, icon)

	// 复现 bind mount 现场：目录与内容全归 root，运行用户无权写。
	for _, p := range []string{dataDir, filepath.Dir(icon), icon} {
		if err := os.Lchown(p, 0, 0); err != nil {
			t.Fatalf("Lchown %s: %v", p, err)
		}
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestPrepareDropsPrivilegesAsRoot$")
	cmd.Env = append(os.Environ(), privHelperEnv+"=1", privHelperDir+"="+dataDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("子进程降权失败: %v\n子进程输出:\n%s", err, out)
	}

	// 只有 Prepare 真正调用过 Setuid/Setgid，这三个值才可能同时对上。
	want := fmt.Sprintf("uid=%d gid=%d dropped=true", RunUID, RunGID)
	if !strings.Contains(string(out), want) {
		t.Errorf("子进程回报缺少 %q，完整输出:\n%s", want, out)
	}
	if !strings.Contains(string(out), "write=ok") {
		t.Errorf("降权后写不进数据目录 —— 属主没有真正交给运行用户，输出:\n%s", out)
	}
}

// runPrivHelper 在子进程里执行真正的降权流程。
//
// 用 os.Exit 而不是 t.Fatalf：这里已经不能依赖测试框架把结论传回父进程，
// 退出码就是唯一的信号。
func runPrivHelper() {
	dir := os.Getenv(privHelperDir)
	if err := Prepare(dir); err != nil {
		fmt.Fprintf(os.Stderr, "prepare: %v\n", err)
		os.Exit(3)
	}
	fmt.Printf("uid=%d gid=%d dropped=%v\n", os.Getuid(), os.Getgid(), Dropped())

	// 真的写一次：这一步同时验证 chown 和 setuid 两件事。
	if err := os.WriteFile(filepath.Join(dir, "probe.txt"), []byte("zfeed"), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write: %v\n", err)
		os.Exit(4)
	}
	fmt.Println("write=ok")
	os.Exit(0)
}
