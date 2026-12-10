//go:build windows

package lockfile

// Acquire 在 Windows 上不做事。
// 目标运行环境是 Linux 容器；Windows 只作为开发机，单实例保护在这里不重要。
func Acquire(path string) (Release, error) {
	return func() {}, nil
}
