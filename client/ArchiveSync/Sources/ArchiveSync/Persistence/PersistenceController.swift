// PersistenceController.swift — Core Data 栈（SQLite 为主存储；inMemory 供预览/测试）。
// iOS 15 兼容写法（Xcode 13 前模板模式，不依赖 iOS 17 API）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation
import CoreData

final class PersistenceController {
    static let shared = PersistenceController()

    let container: NSPersistentContainer

    /// SQLite 主存储（Application Support/archivesync.sqlite；轻量迁移开启）。
    init(inMemory: Bool = false) {
        container = NSPersistentContainer(name: "ArchiveSync", managedObjectModel: PersistenceModel.shared)
        if inMemory {
            container.persistentStoreDescriptions.first!.url = URL(fileURLWithPath: "/dev/null")
        }
        // 轻量迁移（tech-spec §4.2 迁移策略；破坏性变更换 model 版本）。
        let desc = container.persistentStoreDescriptions.first
        desc?.setOption(true as NSNumber, forKey: NSMigratePersistentStoresAutomaticallyOption)
        desc?.setOption(true as NSNumber, forKey: NSInferMappingModelAutomaticallyOption)

        container.loadPersistentStores { _, error in
            if let error = error as NSError? {
                // 骨架期 fail-fast：模型与存储不匹配属开发期缺陷，不静默丢数据。
                fatalError("Core Data store 加载失败: \(error), \(error.userInfo)")
            }
        }
        container.viewContext.automaticallyMergesChangesFromParent = true
        container.viewContext.mergePolicy = NSMergeByPropertyObjectTrumpMergePolicy
    }

    /// 后台写入上下文（changelog 批量应用、任务落库用）。
    func newBackgroundContext() -> NSManagedObjectContext {
        let ctx = container.newBackgroundContext()
        ctx.mergePolicy = NSMergeByPropertyObjectTrumpMergePolicy
        return ctx
    }

    /// 预览/测试桩。
    static var preview: PersistenceController = {
        let c = PersistenceController(inMemory: true)
        return c
    }()
}
