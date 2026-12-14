package server

import (
	"context"
	"net/http"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// purgeTimeout 是「手动清理」的端到端预算。
//
// 不用 entryWriteTimeout（10s）：清理是唯一一个可能删几十万行的写操作，
// 分批删也需要时间。给到 60s 是为了让大库也能一次做完；超时后 ctx 被取消，
// store 那一层会在下一批之前停下并把已删行数返回给上层（不会留下半个事务，
// 每批都是独立的 DELETE）。
const purgeTimeout = 60 * time.Second

// handlePurgeEntries 手动清空文章（PLAN §2 #15「手动清理」、§6 `POST /api/entries/purge`）。
//
// body `{"mode":"unstarred"}`：删掉除星标外的全部文章（已读与未读都删）。
// 星标豁免与裁旧同一条原则——收藏不可被清理误删；文章里的全文缓存
// （entries.content）跟着行一起删，订阅源与 favicon 一行不动。
//
// 其他 mode 一律 400 invalid_mode，**包括历史上的 "read" / "all"**：
// 这个接口不可撤销，参数读错时必须拒绝执行，而不是替用户猜一个更狠的默认值。
// 两个旧 mode 不保留兼容，是因为前端唯一调用点（settings.js）本次已同步改成
// "unstarred"，留一条「旧 mode 也能用」的分支等于把已删的语义又养回来。
//
// 响应 `{"deleted":N}`，N 是真实删除的行数（各批之和）。deleted 为 0 时前端
// 只提示「没有可清空的文章」、不重载页面。
//
// 删完调一次 incremental_vacuum：删行只是把页标记成空闲，db 文件不会自己缩
// （PLAN §4 / §9）。失败只 Warn，不影响响应——空间回收失败不影响「已删掉」这个事实。
func (s *Server) handlePurgeEntries(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	var scope store.PurgeScope
	switch req.Mode {
	case "unstarred":
		scope = store.PurgeUnstarred
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_mode", `mode 只接受 "unstarred"`)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), purgeTimeout)
	defer cancel()

	deleted, err := s.store.PurgeEntries(ctx, scope)
	if err != nil {
		s.log.Error("清理文章失败", "mode", req.Mode, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "清理文章失败")
		return
	}

	// 空间回收用独立的 ctx：purge 那个可能刚好超时被取消，而回收空闲页
	// 是个短操作，不该被上一步的 deadline 连累（也会被 WithoutCancel 剥掉取消信号）。
	vacuumCtx, cancelVacuum := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancelVacuum()
	if err := s.store.IncrementalVacuum(vacuumCtx); err != nil {
		s.log.Warn("清理后回收空间失败", "err", err)
	}

	// 再 checkpoint 一次把回收结果刷回主库并截断 WAL。
	//
	// 用户点「清理数据」就是为了让磁盘占用降下来：incremental_vacuum 只搬动主库
	// 的空闲页，结果先落在 -wal 里，不 checkpoint 的话 zfeed.db 不变、-wal 反而
	// 涨（QA 实测 4096B 主库 + 1.1MB WAL）。TRUNCATE 会把 -wal 截到 0。
	//
	// 再短的独立超时（2s）是刻意的：它只是观感优化，不该拖住响应，更不该
	// 因为拿不到独占锁而把「已删掉 N 篇」报成失败。失败只 Warn。
	checkpointCtx, cancelCheckpoint := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer cancelCheckpoint()
	if err := s.store.WALCheckpoint(checkpointCtx); err != nil {
		s.log.Warn("清理后 checkpoint 失败", "err", err)
	}

	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}
