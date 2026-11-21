// ArchiveSyncApp.swift — App 组合根（tech-spec §1 分层：App 入口层）。
//
// ⚠️ 本源码在 Windows 侧编写，未经 Mac 编译验证（Task #16 骨架；Task #19 接线，
// 见 client/README.md）。iOS 15 基线：@main SwiftUI App 从 iOS 14 起可用；
// 不使用 iOS 16+ API。

import SwiftUI

@main
struct ArchiveSyncApp: App {
    // 组合根：构造服务层单例并注入环境。
    // SyncEngine 已实现（Task #18/#19）；PersistenceController 用 SQLite 栈，
    // 预览/测试场景改用 .init(inMemory: true)。
    private let persistence = PersistenceController.shared

    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            RootView()
                .environment(\.managedObjectContext, persistence.container.viewContext)
                .onAppear {
                    // 启动接线（Task #19）：把持久化的服务器地址与 Keychain 令牌
                    // 注入 APIClient（SessionStore.wireUpAPIClient），
                    // 使后台同步与 UI 查询都走已配置的引擎。
                    SessionStore.wireUpAPIClient()
                }
        }
        // 设计文档 §14.10：前台激活是自动同步触发时机之一（机会式触发，§12 P5）。
        .onChange(of: scenePhase) { phase in
            if phase == .active {
                // Task #19 接线：恢复会话后触发一轮同步（引擎内部判断未配置/未登录静默跳过）。
                // syncIfNeeded 是 async 函数，onChange 闭包不支持并发调用，用 Task 包裹。
                Task { await SyncEngine.shared.syncIfNeeded() }
            }
        }
    }
}
