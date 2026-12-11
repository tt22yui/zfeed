//go:build windows

package privilege

// Prepare 在 Windows 上什么都不做。
//
// 目标运行环境是 Linux 容器；Windows 只作为开发机，没有 uid/gid 与降权语义，
// `ZFEED_DATA_DIR` 就在开发者自己有权写的目录下，本来就不需要修正属主。
// 这里直接返回 nil，是为了让开发机上的启动路径与容器内保持同一条。
func Prepare(dataDir string) error {
	return nil
}

// Dropped Windows 上永远不会降权。
func Dropped() bool { return false }
