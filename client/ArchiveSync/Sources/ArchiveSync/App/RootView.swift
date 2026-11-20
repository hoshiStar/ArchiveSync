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
struct MainTabView: View {
    var body: some View {
        TabView {
            NavigationView { FilesView() }
                .tabItem { Label("文件", systemImage: "folder") }
            NavigationView { SyncCenterView() }
                .tabItem { Label("同步", systemImage: "arrow.triangle.2.circlepath") }
            NavigationView { StorageLocationsView() }
                .tabItem { Label("位置", systemImage: "internaldrive") }
            NavigationView { SettingsView() }
                .tabItem { Label("设置", systemImage: "gearshape") }
        }
    }
}
