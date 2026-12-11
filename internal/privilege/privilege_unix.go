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
)

// maxReportedErrs 限制一次启动最多列几条条目错误。
//
// 只读挂载下每个条目都会失败，把几百条 errors.Join 出来会把真正的原因埋掉；
// 报前几条 + 总数，既保留 errors.Is 的判断能力，日志也还读得下去。
const maxReportedErrs = 3

// lchown 抽成变量只为单测能数调用次数（验证「顶层已正确时整体跳过」），
// 生产路径就是 os.Lchown。
var lchown = os.Lchown

// dropped 记录本次进程是否确实完成了降权，供 main 决定要不要打那条日志。
var dropped bool

// Prepare 在启动最早期把数据目录交给运行用户：以 root 启动时修正属主并降权，
// 非 root 启动时什么都不做（保持 `--user 65532` 的老用法可用）。
//
// 调用方必须保证这是启动流程里第一个碰数据目录的动作 —— 放在后面就等于没做。
func Prepare(dataDir string) error {
	if os.Geteuid() != 0 {
		return nil
	}

	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return errors.New("数据目录为空，无法修正属主")
	}
	dir = filepath.Clean(dir)

	if err := validateDataDir(dir, dataDir); err != nil {
		return err
	}

	// 已存在时 MkdirAll 返回 nil，属正常路径；首次启动才真的建。
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建数据目录 %s 失败%s: %w", dir, hintFor([]error{err}), err)
	}

	if err := fixOwnership(dir); err != nil {
		return err
	}

	if err := dropPrivileges(); err != nil {
		return err
	}
	dropped = true
	return nil
}

// validateDataDir 拒绝「会把灾难范围放大到整机」的数据目录。
//
// 护栏：ZFEED_DATA_DIR=/ 或 /data/.. 经 Clean 之后就是 /，递归 chown 会把整个
// 容器 rootfs 交给 65532 —— 海量 EPERM、连 /zfeed 二进制都被改掉、启动拖到
// 分钟级。当前目录同理：以 root 在仓库根跑 ZFEED_DATA_DIR=. 会把工作树改属主。
// 这类错配置必须硬拒，不能「尽力而为」。
//
// 抽成纯函数是为了能在非 root 下被单测直接覆盖：真正调 Prepare("/") 的用例
// 是带毒的 —— 护栏哪天回归，测试就会亲手执行 chown -R /，连子进程也关不住它。
func validateDataDir(dir, raw string) error {
	switch dir {
	case string(os.PathSeparator), ".", "..":
		return fmt.Errorf("数据目录不能是根目录或当前目录（ZFEED_DATA_DIR=%q），请给出明确路径", raw)
	default:
		return nil
	}
}

// Dropped 报告本次进程是否已完成降权。
func Dropped() bool { return dropped }

// fixOwnership 把数据目录（含内容）交给运行用户，并保证属主自己拿得到写权限。
//
// 顶层属主已经是运行用户时不做整树递归：图标动辄几百个，每次启动都全盘
// chown 会让 NAS 上的机械盘白转几秒。但「跳过递归」不等于「什么都不查」——
// 曾经用 root 跑过的机器，典型残留是「目录属主对了，zfeed.lock / zfeed.db
// 还是 root」，那正是 README 教用户解读的那条 EACCES 的来源。
func fixOwnership(dir string) error {
	// 数据目录本身可能是 NAS 面板建的符号链接，跟着链接改真实目录才有意义。
	// 但链接内部的内容只能 Lchown，绝不跟随 —— 数据目录里一旦出现符号链接，
	// 跟随一次就可能把属主改到系统文件上。
	root := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		root = resolved
	}

	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("读取 %s 属主失败: %w", root, err)
	}

	var errs []error
	if ownedByRunUser(info) {
		errs = append(errs, walkFirstLevel(root)...)
	} else {
		errs = append(errs, walkOwnership(root)...)
	}
	if aggErr := aggregateOwnershipErr(root, errs); aggErr != nil {
		return aggErr
	}

	return ensureOwnerAccess(root)
}

// walkOwnership 递归修正整棵子树的属主。
//
// 单个条目失败既不中断也不静默：收集起来继续走，最后一起报。中断会让
// 「一个坏文件卡住整个目录」；静默会让用户以为已经修好，实际继续 EACCES。
func walkOwnership(root string) []error {
	var errs []error
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, walkErr))
			// 返回 nil 让遍历继续：读不到的子树会被跳过，其它条目照修。
			return nil
		}
		// ENOENT 是竞态不是错误：WalkDir 读到条目之后、lchown 执行之前，
		// 该条目可能已经被删掉了（图标缓存、-wal/-shm 都会被程序自己来回增删）。
		// 文件都不存在了就没有属主可修，收下这个错误只会让整次启动失败。
		if chownErr := lchown(path, RunUID, RunGID); chownErr != nil && !errors.Is(chownErr, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("%s: %w", path, chownErr))
		}
		return nil
	})
	if err != nil {
		errs = append(errs, err)
	}
	return errs
}

// walkFirstLevel 补「顶层属主已经对了、第一层内容还是 root」的残留。
//
// 只做一层：n 很小（lock / db / -wal / -shm / icons），比递归整棵树便宜得多，
// 又足以发现「icons 目录本身归 root」这种形态 —— 一旦发现某个子目录属主不对，
// 就再对那棵子树递归（图标目录正是这个形态，它的内容也要一起交给运行用户）。
//
// 子目录即使属主已经对了，也要走一次 ensureOwnerAccess：属主对、权限位 0555 的
// icons/ 会让 favicon 落盘每次都 EACCES（只进日志、主服务不挂，最难被发现）。
func walkFirstLevel(root string) []error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return []error{fmt.Errorf("%s: %w", root, err)}
	}

	var errs []error
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		// DirEntry.Info 是 lstat 语义，不跟随符号链接，正合这里的要求。
		info, infoErr := entry.Info()
		if infoErr != nil {
			// 条目在 ReadDir 与 Info 之间消失是正常竞态（另一个进程正在清理图标），
			// 不能因此让启动失败 —— 老的白名单版本对 ENOENT 就是放过的。
			if !errors.Is(infoErr, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("%s: %w", path, infoErr))
			}
			continue
		}
		if info.IsDir() {
			if !ownedByRunUser(info) {
				errs = append(errs, walkOwnership(path)...)
			}
			if accessErr := ensureOwnerAccess(path); accessErr != nil {
				errs = append(errs, accessErr)
			}
			continue
		}
		if ownedByRunUser(info) {
			continue
		}
		// 同 walkOwnership：info 是老快照，chown 时文件可能已经不在了。
		// ENOENT 放过，其它 errno 照收。
		if chownErr := lchown(path, RunUID, RunGID); chownErr != nil && !errors.Is(chownErr, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("%s: %w", path, chownErr))
		}
	}
	return errs
}

// ensureOwnerAccess 兜住「属主换对了、权限位却是 0555」的宿主目录。
//
// 这种目录 chown 会成功，降权之后照样写不进 zfeed.lock，报出来的错误和本次
// 事故一模一样，用户根本分不清。只补属主自己的 rwx 三位，不动组和其他人 ——
// 数据目录的服务对象只有运行用户一个。
func ensureOwnerAccess(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("读取 %s 权限失败: %w", root, err)
	}

	perm := info.Mode().Perm()
	if perm&0o700 == 0o700 {
		return nil
	}

	// 特殊位必须原样带上。Mode().Perm() 只有低 9 位，直接传 perm|0o700 会让
	// chmod 把 setgid / setuid / sticky 一并清掉 —— NAS 共享目录常靠 setgid 让
	// 新建文件继承组，抹掉它造成的麻烦比「写不进去」更大，绝不能顺手带出这种
	// 副作用。判空那步只用 perm，特殊位不影响这个判断。
	special := info.Mode() & (fs.ModeSetgid | fs.ModeSetuid | fs.ModeSticky)
	if chmodErr := os.Chmod(root, perm|0o700|special); chmodErr != nil {
		return fmt.Errorf(
			"数据目录 %s 权限不足（属主 %d 但缺写权限，当前权限位 %#o）%s: %w",
			root, RunUID, perm, hintFor([]error{chmodErr}), chmodErr,
		)
	}
	return nil
}

// aggregateOwnershipErr 把零散错误收成一条可操作的人话错误。
func aggregateOwnershipErr(root string, errs []error) error {
	if len(errs) == 0 {
		return nil
	}

	hint := hintFor(errs)
	if len(errs) > maxReportedErrs {
		head := errors.Join(errs[:maxReportedErrs]...)
		return fmt.Errorf(
			"修正 %s 属主失败%s（共 %d 个条目失败，只列前 %d 条）: %w",
			root, hint, len(errs), maxReportedErrs, head,
		)
	}
	return fmt.Errorf("修正 %s 属主失败%s: %w", root, hint, errors.Join(errs...))
}

// hintFor 按真实 errno 选提示语。
//
// 只读挂载（EROFS）和权限不足（EPERM / EACCES）的处置完全不同：前者让用户
// 去把映射改成「读写」，后者是 NFS / SMB 的 root_squash，或者容器被
// --cap-drop 卸掉了 CAP_CHOWN —— 让 NFS 用户去翻「读写」开关只会白折腾一轮。
// 所以先认 EROFS，再认权限类，认不出来时给一句覆盖面广的兜底话。
func hintFor(errs []error) string {
	for _, err := range errs {
		if errors.Is(err, syscall.EROFS) {
			return readonlyHint
		}
	}
	for _, err := range errs {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			return permHint
		}
	}
	return genericHint
}

// ownedByRunUser 判断条目是否已经归运行用户所有。
func ownedByRunUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		// 取不到 Stat_t 时按「需要修」处理：宁可多做一次无副作用的 chown，
		// 也不要因为平台差异跳过诊断。
		return false
	}
	return int(st.Uid) == RunUID && int(st.Gid) == RunGID
}

// dropPrivileges 降权到运行用户。
//
// 顺序不能换：Setgroups → Setgid → Setuid。先 setuid 的话进程已经丢掉 uid 0，
// 后面既改不动组 ID 也补不回附加组，会留下一个 uid 对了、gid 还是 0 的进程。
// Go 1.16+ 的 syscall.Setuid/Setgid 内部走 AllThreadsSyscall，多线程下安全，
// 不需要自己 LockOSThread 那套野路子。
func dropPrivileges() error {
	if err := syscall.Setgroups([]int{RunGID}); err != nil {
		return fmt.Errorf("设置附加组失败（期望 gid=%d）: %w", RunGID, err)
	}
	if err := syscall.Setgid(RunGID); err != nil {
		return fmt.Errorf("切换到运行组失败（期望 gid=%d）: %w", RunGID, err)
	}
	if err := syscall.Setuid(RunUID); err != nil {
		return fmt.Errorf("切换到运行用户失败（期望 uid=%d）: %w", RunUID, err)
	}

	// 自己验一遍：Setuid 报错被吞掉还继续跑，等于以 root 常驻服务，这是
	// 比权限报错严重得多的事故，必须在启动阶段就拦住。
	if got := os.Geteuid(); got != RunUID {
		return fmt.Errorf("降权未生效: 当前 euid=%d, 期望 %d", got, RunUID)
	}
	return nil
}
