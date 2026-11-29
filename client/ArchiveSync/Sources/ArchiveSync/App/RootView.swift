// RootView.swift — 顶层路由：引导流 vs 四页签。
// 路由规则（ui-spec §1/§3）：未配置服务器 → 引导流（A0 欢迎 → A1 地址 → A2 配对码 →
// A3 证书信任 → A4 成功）；已配置 → 四页签（文件/同步/位置/设置）。
// Task #19 接线：isOnboardingNeeded 由 SessionStore.isPaired() 驱动；
// 引导「暂不连接，先用本地」（A0 跳过）与「开始使用」（A4 完成）都进主界面（ui-spec §1.2）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16 骨架；Task #19 接线）。

import SwiftUI

struct RootView: View {
    // 会话判定：已配对 → 主界面；未配对 → 引导流（Task #19，ui-spec §3.0）。
    @State private var isOnboardingNeeded = !SessionStore.isPaired()

    var body: some View {
        if isOnboardingNeeded {
            OnboardingView(
                onSkipToMain: { isOnboardingNeeded = false },
                onFinished: { isOnboardingNeeded = false })
        } else {
            MainTabView()
        }
    }
}

/// 四页签（ui-spec §1：文件 / 同步 / 位置 / 设置）。
/// iOS 15 用 TabView + NavigationView（NavigationStack 是 iOS 16+，tech-spec §7）。
/// iPad 导航容器按 ui-spec §12 渐进口径分层（验收发现④，2026-11-29）：
/// 裸 NavigationView 在 iPad 默认双栏，iOS 16 上侧栏默认收起、detail 空白——
/// iOS 17+ 用 NavigationSplitView 兑现双栏（侧栏默认展开）；iOS 15/16 以 .stack
/// 单栏规避收起态空白（列表全宽，与 iPhone 一致）。
struct MainTabView: View {
    var body: some View {
        TabView {
            TabNavigation { FilesView() }
                .tabItem { Label("文件", systemImage: "folder") }
            TabNavigation { SyncCenterView() }
                .tabItem { Label("同步", systemImage: "arrow.triangle.2.circlepath") }
            TabNavigation { StorageLocationsView() }
                .tabItem { Label("位置", systemImage: "internaldrive") }
            TabNavigation { SettingsView() }
                .tabItem { Label("设置", systemImage: "gearshape") }
        }
    }
}

/// 页签导航容器（ui-spec §12 渐进口径，验收发现④）：
/// - iOS 17+：NavigationSplitView 双栏，columnVisibility 常驻展开；detail 未选中
///   时显示占位空态。侧栏内的 NavigationLink 在 SplitView 下先推入侧栏列，
///   push 到 detail 列的语义待真机联调确认后再细化。
/// - iOS 15/16：NavigationView + .stack 单栏。
struct TabNavigation<Content: View>: View {
    @ViewBuilder let content: () -> Content

    var body: some View {
        if #available(iOS 17, *) {
            NavigationSplitView(columnVisibility: .constant(.all)) {
                content()
            } detail: {
                TabDetailPlaceholder()
            }
        } else {
            NavigationView { content() }
                .navigationViewStyle(.stack)
        }
    }
}

/// 双栏 detail 未选中时的占位空态（人话文案；仅 iOS 17+ 分支参与编译使用）。
@available(iOS 17, *)
struct TabDetailPlaceholder: View {
    var body: some View {
        ContentUnavailableView(
            "从左侧选择要查看的内容",
            systemImage: "sidebar.left",
            description: Text("文件夹与文件都会在这里打开。"))
    }
}
