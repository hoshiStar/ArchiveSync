// LocalStorageManager.swift — 沙盒文件操作骨架（tech-spec §1 服务层；设计文档 §4
// StorageManager 职责：文件位置、目录操作、本地元数据联动）。
//
// 职责边界：纯本地操作不依赖服务器或 SyncEngine（设计文档 §4 冻结原则）——
// 服务器不可用时导入/浏览/重命名/移动/删除本地文件完整可用。
// 大文件纪律（设计文档 §6）：流式处理，禁止用 Data 承载大文件。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

enum LocalStorageManager {
    /// 沙盒内归档根目录（Documents/ArchiveSync；用户可见文件都在这里）。
    static var rootDirectory: URL {
        FileManager.default.urls(for: .documentDirectory, in: .userDomainMask)[0]
            .appendingPathComponent("ArchiveSync", isDirectory: true)
    }

    /// 初始化根目录（App 首启；幂等）。
    static func ensureRoot() throws {
        try FileManager.default.createDirectory(at: rootDirectory,
                                                withIntermediateDirectories: true)
    }

    // MARK: - 目录与文件操作（结构占位；实现按里程碑 2「本地文件 MVP」补齐）

    static func createFolder(named name: String, under parent: URL?) throws -> URL {
        // parent 为 nil = 建在归档根目录下（B1 根页新建文件夹）。
        let target = (parent ?? rootDirectory).appendingPathComponent(name, isDirectory: true)
        // 允许“补登记”：旧版本可能已经创建了磁盘目录，却没有写入目录元数据。
        // 只有目标确实是目录时才按幂等成功处理；同名普通文件仍然报错。
        var isDirectory: ObjCBool = false
        if FileManager.default.fileExists(atPath: target.path, isDirectory: &isDirectory) {
            if isDirectory.boolValue { return target }
            throw CocoaError(.fileWriteFileExists, userInfo: [NSFilePathErrorKey: target.path])
        }
        try FileManager.default.createDirectory(at: target, withIntermediateDirectories: false)
        return target
    }

    /// 导入（Files picker / 分享导入；copy 语义：来源可删除，本地持有完整副本）。
    static func importFile(from source: URL, into folder: URL) throws -> URL {
        // 首次导入时归档目录尚不存在；同时兼容导入到尚未物化的子目录。
        try FileManager.default.createDirectory(at: folder,
                                                withIntermediateDirectories: true)
        let target = folder.appendingPathComponent(source.lastPathComponent)
        try FileManager.default.copyItem(at: source, to: target)
        return target
    }

    static func moveItem(at source: URL, to target: URL) throws {
        try FileManager.default.moveItem(at: source, to: target)
    }

    static func renameItem(at url: URL, to newName: String) throws -> URL {
        let target = url.deletingLastPathComponent().appendingPathComponent(newName)
        try FileManager.default.moveItem(at: url, to: target)
        return target
    }

    /// 本地删除 = 移入沙盒回收站目录（不立即物理删；远端删除走 SyncEngine 墓碑流程）。
    static func trashItem(at url: URL) throws {
        let trash = rootDirectory.appendingPathComponent(".trash", isDirectory: true)
        try FileManager.default.createDirectory(at: trash, withIntermediateDirectories: true)
        try FileManager.default.moveItem(at: url, to: trash.appendingPathComponent(url.lastPathComponent))
    }

    /// 下载落盘：临时文件校验通过后原子替换（tech-spec §3.4；downloadItem 实现
    /// 归 TransferCoordinator，此处只保证 replace 语义冻结在本地操作层）。
    static func atomicallyReplace(tempURL: URL, target: URL) throws {
        _ = try FileManager.default.replaceItemAt(target, withItemAt: tempURL)
    }

    // MARK: - #18 增补（同步引擎落盘所需的最小工具；交付披露项）

    /// 确保目标文件的父目录存在（下载流水线落盘前调用）。
    static func ensureParentDirectory(of fileURL: URL) throws {
        let dir = fileURL.deletingLastPathComponent()
        var isDir: ObjCBool = false
        if FileManager.default.fileExists(atPath: dir.path, isDirectory: &isDir), isDir.boolValue {
            return
        }
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
    }

    /// 复制文件（冲突副本登记时复制本地内容；copy 语义保证原件不受影响）。
    @discardableResult
    static func copyItem(at source: URL, to target: URL) throws -> URL {
        try ensureParentDirectory(of: target)
        if FileManager.default.fileExists(atPath: target.path) {
            try FileManager.default.removeItem(at: target)
        }
        try FileManager.default.copyItem(at: source, to: target)
        return target
    }
}
