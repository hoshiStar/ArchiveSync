// SyncStatus.swift — 文件同步状态九态全集（设计文档 L88 冻结；ui-spec §5.1 映射表）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// 九态全集；rawValue 与设计文档 L88 字面值逐字一致（tech-spec §8 自查项 3）。
/// 持久化为 CDSyncState.syncStatus 字符串。
enum SyncStatus: String, Codable, CaseIterable {
    /// 仅本地（未启用同步的文件/文件夹）。
    case localOnly
    /// 本地待上传（已启用同步、等待入队执行）。
    case queuedUpload
    /// 上传中。
    case uploading
    /// 云端待下载（服务器有新版本待拉取）。
    case queuedDownload
    /// 下载中。
    case downloading
    /// 已同步（本地与远端一致）。
    case inSync
    /// 冲突（双方并发修改，见 ConflictCopyNaming 与 tech-spec §3.2）。
    case conflict
    /// 同步出错（任务失败，行内可重试）。
    case error
    /// 已移入回收站（不出现在文件列表，仅回收站视图；ui-spec §5.1）。
    case pendingDelete
}
