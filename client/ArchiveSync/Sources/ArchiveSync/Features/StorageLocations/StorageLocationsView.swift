//
//  StorageLocationsView.swift — D1 位置总览 + D2 服务器详情（ui-spec §9）
//  Task #19 客户端 SwiftUI 界面落地。
//
//  依据（写码时逐条对照）：
//  - ui-spec §9：D1 本地存储卡片恒有数据；无服务器云卡片「未连接私有云」+CTA；
//    云卡片错误五态（不可达/证书未信任→引导 A3/令牌失效→重新配对/服务端维护中/未知）。
//  - D2 未连接引导 CTA；已连接地址端口设备名+「重新配对」「断开」
//    （断开=注销会话，本地数据全保留——设计文档 P2 冻结原则）。
//  - 数据来源：SessionStore（会话状态）+ SyncEngine.fetchSyncSummary()（游标）+ LocalStorageManager.rootDirectory。
//  - 撤销设备在 E2 设置页做（阻断确认），本页只做断开（可重新配对，不撤销服务端设备）。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）。
//

import SwiftUI

struct StorageLocationsView: View {
    @StateObject private var vm = StorageLocationsViewModel()

    var body: some View {
        // 外层 NavigationView 由 RootView.MainTabView 提供（避免双导航条）。
        List {
            // D1 本地存储卡片（P1：恒有数据）。
            Section("本地存储") {
                HStack {
                    Image(systemName: "internaldrive").foregroundColor(.blue)
                    VStack(alignment: .leading, spacing: 4) {
                        Text("本机文件（Documents/ArchiveSync）")
                            .font(.callout.weight(.medium))
                        Text("本地副本始终完整保留；服务器只是同步与备份节点。")
                            .font(.caption2)
                            .foregroundColor(.secondary)
                    }
                }
            }

            // D1 私有云卡片（五态）。
            Section("私有云") {
                cloudCard
            }

            // D2 已连接时的服务器详情入口。
            if vm.isPaired {
                Section {
                    NavigationLink(destination: ServerDetailView(vm: vm)) {
                        HStack {
                            Image(systemName: "server.rack").foregroundColor(.green)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(vm.serverAddress ?? "未知地址").font(.callout)
                                Text("查看详情、重新配对或断开").font(.caption2).foregroundColor(.secondary)
                            }
                        }
                    }
                }
            }
        }
        .navigationTitle("位置")
        .navigationBarTitleDisplayMode(.inline)
        .task { await vm.reload() }
        .refreshable { await vm.reload() }
    }

    @ViewBuilder
    private var cloudCard: some View {
        switch vm.cloudState {
        case .notConfigured:
            // §9：未连接私有云 + CTA。
            HStack {
                Image(systemName: "icloud").foregroundColor(.secondary)
                VStack(alignment: .leading, spacing: 4) {
                    Text("未连接私有云").font(.callout.weight(.medium))
                    Text("连接自建服务器后，所选文件夹可双向同步。")
                        .font(.caption2).foregroundColor(.secondary)
                }
                Spacer()
                NavigationLink("连接") { OnboardingView(onFinished: { Task { await vm.reload() } }) }
                    .font(.callout)
            }
        case .paired:
            HStack {
                Image(systemName: "checkmark.icloud").foregroundColor(.green)
                VStack(alignment: .leading, spacing: 4) {
                    Text("已连接").font(.callout.weight(.medium))
                    Text("已同步到第 \(vm.lastSeq) 条变更（服务器最新 \(vm.latestSeq)）")
                        .font(.caption2).foregroundColor(.secondary)
                }
            }
        case .needsReauthentication:
            HStack {
                Image(systemName: "exclamationmark.triangle.fill").foregroundColor(.orange)
                VStack(alignment: .leading, spacing: 4) {
                    Text("令牌已失效").font(.callout.weight(.medium))
                    Text("需要重新配对。本地文件不受影响。").font(.caption2).foregroundColor(.secondary)
                }
                Spacer()
                NavigationLink("重新配对") { OnboardingView(onFinished: { Task { await vm.reload() } }) }
                    .font(.callout)
            }
        case .unreachable:
            HStack {
                Image(systemName: "wifi.exclamationmark").foregroundColor(.orange)
                VStack(alignment: .leading, spacing: 4) {
                    Text("服务器暂时不可达").font(.callout.weight(.medium))
                    Text("本地功能不受影响，恢复后继续同步。").font(.caption2).foregroundColor(.secondary)
                }
            }
        case .certificateUntrusted:
            HStack {
                Image(systemName: "lock.shield").foregroundColor(.red)
                VStack(alignment: .leading, spacing: 4) {
                    Text("证书未信任").font(.callout.weight(.medium))
                    Text("需要先完成证书信任两步（安装描述文件 + 开启完全信任）。")
                        .font(.caption2).foregroundColor(.secondary)
                }
                Spacer()
                NavigationLink("去引导") { OnboardingView(onFinished: { Task { await vm.reload() } }) }
                    .font(.callout)
            }
        }
    }
}

// MARK: - D2 服务器详情（已连接）

struct ServerDetailView: View {
    @ObservedObject var vm: StorageLocationsViewModel

    var body: some View {
        List {
            Section("服务器") {
                row("地址", vm.serverAddress ?? "—")
                if let name = vm.deviceName {
                    row("本机登记名", name)
                }
                row("服务端版本", vm.serverVersion ?? "未获取（预检不解析语义）")
            }
            Section("同步状态") {
                row("已同步变更", "第 \(vm.lastSeq) 条 / 最新 \(vm.latestSeq) 条")
                if let err = vm.lastSyncError {
                    Text(err).font(.caption).foregroundColor(.red)
                }
            }
            Section {
                // D2：重新配对（保留数据，重新走引导取新令牌）。
                NavigationLink("重新配对") {
                    OnboardingView(onFinished: { Task { await vm.reload() } })
                }
                // D2：断开 = 注销本地会话 + 删除 Keychain 令牌；本地数据全保留（P2）。
                Button("断开连接", role: .destructive) {
                    vm.requestDisconnect()
                }
            } footer: {
                Text("断开只清除本机的连接凭据；设备记录仍在服务器上，本地文件全部保留。")
            }
        }
        .navigationTitle("服务器详情")
        .navigationBarTitleDisplayMode(.inline)
        .alert("断开连接？", isPresented: $vm.showDisconnectConfirm) {
            Button("断开", role: .destructive) { vm.disconnect() }
            Button("取消", role: .cancel) {}
        } message: {
            Text("断开后停止双向同步；重新配对即可恢复。本地文件不受影响。")
        }
        .onAppear { vm.loadServerVersionIfNeeded() }
    }

    private func row(_ k: String, _ v: String) -> some View {
        HStack {
            Text(k).foregroundColor(.secondary)
            Spacer()
            Text(v).multilineTextAlignment(.trailing)
        }
    }
}

// MARK: - ViewModel（只依赖 SessionStore + SyncEngine 快照面）

@MainActor
final class StorageLocationsViewModel: ObservableObject {
    enum CloudState { case notConfigured, paired, needsReauthentication, unreachable, certificateUntrusted }

    @Published var isPaired = false
    @Published var serverAddress: String?
    @Published var deviceName: String?
    @Published var lastSeq: Int64 = 0
    @Published var latestSeq: Int64 = 0
    @Published var lastSyncError: String?
    @Published var cloudState: CloudState = .notConfigured
    @Published var showDisconnectConfirm = false
    @Published var serverVersion: String?

    private let engine = SyncEngine.shared

    func reload() async {
        let paired = SessionStore.isPaired()
        isPaired = paired
        serverAddress = SessionStore.serverAddress()
        deviceName = SessionStore.deviceName()
        if paired {
            let s = await engine.fetchSyncSummary()
            lastSeq = s.lastSeq
            latestSeq = s.latestSeq
            lastSyncError = s.lastSyncError
            // §9 五态推导：优先引擎标记，其次健康检查结论。
            if s.needsReauthentication {
                cloudState = .needsReauthentication
            } else if let err = s.lastSyncError, err.contains("证书") {
                cloudState = .certificateUntrusted
            } else if let err = s.lastSyncError, err.contains("无法连接") || err.contains("超时") {
                cloudState = .unreachable
            } else {
                cloudState = .paired
            }
        } else {
            cloudState = .notConfigured
        }
    }

    func requestDisconnect() { showDisconnectConfirm = true }

    func disconnect() {
        SessionStore.disconnect()
        Task { await reload() }
    }

    /// D2 服务端版本：/healthz 响应带 version 字段（server.go:200-260）。
    /// 仅在已连接时取一次；失败静默（诊断信息不阻塞页面）。
    func loadServerVersionIfNeeded() {
        guard isPaired, serverVersion == nil else { return }
        Task {
            // 契约 L200-226：GET /healthz 无需令牌。此处走 APIClient 无体 GET。
            if let resp = try? await APIClient.shared.requestJSON(
                expect: HealthzResponse.self,
                path: APIEndpoints.healthz,
                method: "GET",
                token: false) {
                serverVersion = resp.version
            }
        }
    }
}
