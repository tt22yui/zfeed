// Package privilege 让容器以 root 启动、在写第一个文件之前自愈数据目录属主，
// 然后立刻降权到普通用户继续跑。
//
// 起因：镜像构建期的 `COPY --chown` 只在构建期有效。用宿主目录 bind mount
// （群晖、极空间的「文件夹映射」，或 docker -v /srv/zfeed:/data）时，宿主目录
// 整层遮住镜像里的 /data，容器看到的是宿主属主（NAS 上通常是 root / 管理员 uid），
// 非 root 进程连 /data/zfeed.lock 都建不出来，进程直接 exit 1、容器秒退。
// distroless 里没有 shell、没有 chown、没有 su-exec，这套逻辑只能写在 Go 里，
// 参考实现（Gist 的 entrypoint.sh：root 起 → 属主不对就递归 chown → 降权执行）
// 在进程内等价重写一遍。
package privilege

const (
	// RunUID / RunGID 是 distroless nonroot 用户的固定编号，与 Dockerfile 里的
	// `--chown=65532:65532` 保持一致。写死数字而不是用用户名：distroless 不保证
	// 能解析 /etc/passwd，而且这里不该再长出第二个「运行用户」配置源。
	RunUID = 65532
	RunGID = 65532

	// 失败提示分三种，按真实 errno 选（见 hintFor）。分开写的原因很直接：
	// 三种现场的处置方式完全不同，一句放之四海皆准的话等于没说。

	// readonlyHint 只读挂载：映射被面板设成了「只读」，chown 必然 EROFS。
	readonlyHint = "（若为宿主目录挂载，请确认映射是「读写」而不是「只读」）"

	// permHint 文件系统可写但权限不足：NFS / SMB 的 root_squash，或容器被
	// --cap-drop 卸掉了 chown 需要的权限。这类场景让用户去翻「读写」开关只会
	// 白折腾一轮。
	//
	// 这里最容易被误诊的是 compose 里的 `user:` —— 写了 user: 之后进程根本不是
	// root 起步，Prepare 整个 no-op，接着所有 chown 都报 EPERM。此时提示「放开
	// CAP_CHOWN」是让用户去调一个错的东西，正确动作是把 user: 删掉。
	permHint = "（权限不足：NFS / SMB 挂载常见 root_squash 不允许改属主；若容器写了 user: 或加了 --cap-drop=ALL，请去掉 user: 让程序以 root 起步（它会自己降权到 65532），并放开 CAP_CHOWN）"

	// genericHint 认不出具体 errno 时的兜底：覆盖面广，但不指错方向。
	genericHint = "（若为宿主目录挂载，请确认映射可读写，且容器未被 --read-only / --cap-drop 限制）"
)
