// 本文件实现服务端余量端点（P1-2.5，契约 §4.6）：
//
//	GET /api/v1/server/storage   余量与占用明细（受保护）
//
// handler 只做三件事：方法校验、取身份、把 store 聚合与磁盘统计拼成响应视图。
// 占用口径（total / recycle / by_folder）全在 internal/metadata 的 SummarizeStorage
// （契约 §4.6.1 字段表为准）；磁盘余量是平台相关统计，隔离在 diskusage_unix.go /
// diskusage_windows.go，数据目录与服务启动配置同源（构造函数传入的 dataDir，
// main.go 用配置后的数据目录绝对路径——存 object 内容文件的就是这块盘）。
//
// 响应只含数字与目录逻辑路径，不含任何文件名与对象 ID（契约 §4.6 隐私口径：
// 占用明细只到目录粒度）。无新增错误码：401 / 405 / 500 全部复用既有码。
package api

import (
	"net/http"
)

// storageDiskView 是磁盘余量视图（契约 §4.6.1 disk 字段）。
// 字节一律非负整数；剩余量是「当前服务进程还能写多少」（unix 取 Bavail，
// Windows 取调用方可用量，见 diskusage_*.go 注释）。
type storageDiskView struct {
	TotalBytes int64 `json:"total_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

// storageFolderView 是 by_folder 的一个分组行（契约 §4.6.1）。
// logical_path 是目录的逻辑路径（folders 表字段，文件夹列表端点本就向已认证
// 客户端公开同一信息）；不含任何文件名——对象的 name / logical_path 一律不出现在
// 本端点响应里。
type storageFolderView struct {
	FolderID    string `json:"folder_id"`
	LogicalPath string `json:"logical_path"`
	Objects     int64  `json:"objects"`
	Bytes       int64  `json:"bytes"`
}

// storageResponse 是 GET /api/v1/server/storage 的响应体。
// 字段口径见契约 §4.6.1；by_folder 空时输出 []（不是 null）。
type storageResponse struct {
	TotalBytes     int64               `json:"total_bytes"`
	RecycleBytes   int64               `json:"recycle_bytes"`
	RecycleObjects int64               `json:"recycle_objects"`
	Disk           storageDiskView     `json:"disk"`
	ByFolder       []storageFolderView `json:"by_folder"`
}

// handleServerStorage 处理 GET /api/v1/server/storage（受保护）。
//
// 聚合失败与磁盘统计失败都按 500 internal_error 固定文案处理（第 1 节：
// 不把内部错误原文放进响应）；磁盘不可 stat 在正常部署不会发生——数据目录由
// metadata.Open 在启动时创建，stat 目标一定存在。
func (s *Server) handleServerStorage(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	summary, err := svc.SummarizeStorage(r.Context(), id.Principal)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}

	total, free, err := diskUsage(s.dataDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}

	out := storageResponse{
		TotalBytes:     summary.TotalBytes,
		RecycleBytes:   summary.RecycleBytes,
		RecycleObjects: summary.RecycleObjects,
		Disk:           storageDiskView{TotalBytes: total, FreeBytes: free},
		ByFolder:       make([]storageFolderView, 0, len(summary.ByFolder)),
	}
	for _, row := range summary.ByFolder {
		out.ByFolder = append(out.ByFolder, storageFolderView{
			FolderID:    row.FolderID,
			LogicalPath: row.LogicalPath,
			Objects:     row.Objects,
			Bytes:       row.Bytes,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
