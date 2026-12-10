// Package lockfile 保证同一个数据目录只被一个进程打开。
// 两个容器同时挂同一个 /data 会写坏 SQLite，这里做最便宜的互斥。
//
// 具体实现分平台：Unix 用 flock；Windows 只用于开发机，退化为空实现。
package lockfile

// Release 释放锁，可在 defer 中直接调用。
type Release func()
