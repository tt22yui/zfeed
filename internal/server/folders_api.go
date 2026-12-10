package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tt22yui/zfeed/internal/store"
)

// folderWriteTimeout 是分组 CRUD 这类纯本地单表写的上限。
//
// 5s 只是「别让一条卡死的连接拖住请求」的兜底，实际耗时在微秒级；
// 不复用 entryWriteTimeout，是因为那个 10s 是给文章写接口定的预算，
// 将来调它的时候不该顺手把分组的预算也改掉。
const folderWriteTimeout = 5 * time.Second

// handleListFolders 返回全部分组（带源数与未读数）：GET /api/folders。
//
// 顺序由 store 保证（position, name, id），接口层不再排一次：
// 排序规则只写在一处，前端「上移/下移」之后拿到的列表才和这里一致。
func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), folderWriteTimeout)
	defer cancel()

	folders, err := s.store.ListFolders(ctx)
	if err != nil {
		s.log.Error("读取分组列表失败", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取分组失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders})
}

// handleCreateFolder 新建分组：POST /api/folders。
//
// 成功回 201 + 单个 Folder 对象（不是 {folder: …}）：分组只有三个字段，
// 前端拿到 id 就能立刻渲染新行，包一层没有额外信息。
func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), folderWriteTimeout)
	defer cancel()

	created, err := s.store.CreateFolder(ctx, req.Name)
	switch {
	case errors.Is(err, store.ErrFolderNameEmpty), errors.Is(err, store.ErrFolderNameTooLong):
		// 具体原因直接用哨兵错误的文案（「分组名不能为空」/「分组名最长 64 个字符」），
		// 与前端 maxlength 提示同源，不在两处各写一遍。
		writeAPIError(w, http.StatusBadRequest, "invalid_name", err.Error())
		return
	case err != nil:
		s.log.Error("创建分组失败", "name", req.Name, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "创建分组失败")
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

// handlePatchFolder 重命名分组：PATCH /api/folders/{id}。
func (s *Server) handlePatchFolder(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		// 路径里的 id 不合法时不回 400 而是 404：调用方真正关心的是
		// 「这个名字有没有改成」，而一个非法 id 与一个已删除的 id 在语义上
		// 没有区别 —— 都是「没有这个分组可改」。
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), folderWriteTimeout)
	defer cancel()

	err := s.store.RenameFolder(ctx, id, req.Name)
	switch {
	case errors.Is(err, store.ErrFolderNameEmpty), errors.Is(err, store.ErrFolderNameTooLong):
		writeAPIError(w, http.StatusBadRequest, "invalid_name", err.Error())
		return
	case errors.Is(err, store.ErrFolderNotFound):
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	case err != nil:
		s.log.Error("重命名分组失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "重命名分组失败")
		return
	}

	// 回读整个列表再挑出这一行：改名不影响任何计数，但响应里如果拼一个
	// FeedCount/UnreadCount 全是 0 的对象，前端拿它替换行内数字就会把
	// 「12 篇未读」冲成 0。列表查询本来就是接口要返回的形态，顺手复用。
	folders, err := s.store.ListFolders(ctx)
	if err != nil {
		s.log.Error("重命名后读取分组列表失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取分组失败")
		return
	}
	folder, ok := findFolder(folders, id)
	if !ok {
		// 改名成功但立刻读不到：只可能是并发删组。报 404 比回 500 准确。
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	}
	writeJSON(w, http.StatusOK, folder)
}

// handleDeleteFolder 删除分组：DELETE /api/folders/{id}。
//
// 组内的源不会被删，只是解绑成未分组（外键 ON DELETE SET NULL，见 store）。
// 响应只回 {deleted:true}，不连带回源列表：前端删完会自己刷新侧栏，
// 而源的新状态（folderId=null）它已经知道该怎么猜。
func (s *Server) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), folderWriteTimeout)
	defer cancel()

	err := s.store.DeleteFolder(ctx, id)
	if errors.Is(err, store.ErrFolderNotFound) {
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	}
	if err != nil {
		s.log.Error("删除分组失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "删除分组失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// handleMoveFolder 上移/下移分组：POST /api/folders/{id}/move。
//
// 响应带重排后的完整列表：移动改的是全局顺序（store 会整体重写 position），
// 只回一个被移动的行，前端还得再拉一次列表才能重渲染，白白多一次往返。
//
// 组已在最前/最后时 store 返回 nil（幂等），这里照样回 200 + 列表：
// 侧栏按钮会连点，到头之后弹红框只会让人以为操作失败。
func (s *Server) handleMoveFolder(w http.ResponseWriter, r *http.Request) {
	id := parseID(r.PathValue("id"))
	if id <= 0 {
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	}

	var req struct {
		Direction string `json:"direction"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	// 方向是面向人的词（up/down），store 只认 -1/+1：翻译只在这一处做，
	// 大小写与首尾空格都容忍，前端写 "UP" 也算对。
	var dir int
	switch strings.ToLower(strings.TrimSpace(req.Direction)) {
	case "up":
		dir = -1
	case "down":
		dir = 1
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_direction", "direction 只能是 up 或 down")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), folderWriteTimeout)
	defer cancel()

	err := s.store.MoveFolder(ctx, id, dir)
	if errors.Is(err, store.ErrFolderNotFound) {
		writeAPIError(w, http.StatusNotFound, "folder_not_found", "分组不存在")
		return
	}
	if errors.Is(err, store.ErrInvalidDirection) {
		// 正常走不到：上面的 switch 已经把方向兜住了。留着是纵深防御，
		// 免得将来有人绕过 switch 直接调 store 时炸成 500。
		writeAPIError(w, http.StatusBadRequest, "invalid_direction", err.Error())
		return
	}
	if err != nil {
		s.log.Error("移动分组失败", "id", id, "dir", dir, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "移动分组失败")
		return
	}

	folders, err := s.store.ListFolders(ctx)
	if err != nil {
		s.log.Error("移动后读取分组列表失败", "id", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "读取分组失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders})
}

// findFolder 从列表里挑出指定分组。
//
// 找不到返回 ok=false 而不是零值：调用方需要区分「这个组真没了」
// （回 404）与「读到了但字段恰好是空」（正常响应）。
func findFolder(folders []store.Folder, id int64) (store.Folder, bool) {
	for _, f := range folders {
		if f.ID == id {
			return f, true
		}
	}
	return store.Folder{}, false
}
