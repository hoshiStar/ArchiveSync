//
//  SettingsView.swift — E1 设置首页（ui-spec §9）
//  Task #19 客户端 SwiftUI 界面落地。
//
//  依据（写码时逐条对照）：
//  - ui-spec §9：E1 设置首页四组入口（设备管理/网络策略/存储与回收站策略/关于与诊断）。
//  - E2 设备管理：列表（名称/平台/最后活动）+撤销阻断确认→「设备已撤销，其令牌已立即失效」；
//    空态=本设备 1 行+「没有其他已登记设备」。
//  - E3 网络策略：仅 Wi-Fi 开关默认关（允许蜂窝）+低电量说明文字。
//  - E4 存储与回收站策略：只读（5 版本/30 天/4 GB/8 MB/并发 3，标注初值）。
//  - E5 关于与诊断：App 版本构建号+诊断导出（不含文件内容）。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）。
//

import SwiftUI

struct SettingsView: View {
    var body: some View {
        // 外层 NavigationView 由 RootView.MainTabView 提供（避免双导航条）。
        List {
            Section {
                NavigationLink(destination: DeviceManagementView()) {
                    Label("设备管理", systemImage: "iphone.and.arrow.forward")
                }
                NavigationLink(destination: NetworkPolicyView()) {
                    Label("网络策略", systemImage: "wifi")
                }
                NavigationLink(destination: StoragePolicyView()) {
                    Label("存储与回收站策略", systemImage: "externaldrive.badge.timemachine")
                }
                NavigationLink(destination: AboutDiagnosticsView()) {
                    Label("关于与诊断", systemImage: "info.circle")
                }
            } footer: {
                Text("版本与回收站策略由服务器统一执行；本页仅展示当前生效值。")
            }
        }
        .navigationTitle("设置")
        .navigationBarTitleDisplayMode(.inline)
    }
}

// MARK: - E2 设备管理

struct DeviceManagementView: View {
    @StateObject private var vm = SettingsViewModel()

    var body: some View {
        List {
            // 契约 §4：GET /api/v1/devices；撤销 DELETE /api/v1/devices/{id}（令牌立即失效）。
            Section(vm.devices.isEmpty ? "设备" : "已登记设备（\(vm.devices.count)）") {
                ForEach(vm.devices, id: \.id) { d in
                    HStack {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(d.displayName).font(.callout.weight(.medium))
                            Text("平台：\(d.platform) · 登记 \(shortDate(d.createdAt))")
                                .font(.caption2).foregroundColor(.secondary)
                            if let seen = d.lastSeenAt {
                                Text("最后活动：\(shortDate(seen))")
                                    .font(.caption2).foregroundColor(.secondary)
                            }
                        }
                        Spacer()
                        if d.revoked {
                            Text("已撤销").font(.caption).foregroundColor(.secondary)
                        } else {
                            Button("撤销", role: .destructive) { vm.requestRevoke(d) }
                                .font(.callout)
                        }
                    }
                }
                if vm.devices.count == 1 {
                    Text("没有其他已登记设备。")
                        .font(.caption).foregroundColor(.secondary)
                }
                if vm.devices.isEmpty {
                    Text("尚未获取设备列表；连接服务器后可在这里查看与撤销已登记设备。")
                        .font(.caption).foregroundColor(.secondary)
                }
            }
        }
        .navigationTitle("设备管理")
        .navigationBarTitleDisplayMode(.inline)
        .task { await vm.loadDevices() }
        // §9 E2：撤销是不可逆动作（与删除文件不同），阻断确认。
        .alert("撤销设备？", isPresented: $vm.showRevokeConfirm) {
            Button("撤销设备", role: .destructive) { Task { await vm.revoke() } }
            Button("取消", role: .cancel) {}
        } message: {
            Text("该设备的令牌将立即失效，它将无法再同步；如需恢复必须在该设备上重新配对。此操作不可通过本 App 撤销。")
        }
        .alert("设备已撤销", isPresented: $vm.showRevokedDone) {
            Button("好", role: .cancel) {}
        } message: {
            Text("设备已撤销，其令牌已立即失效。")
        }
    }

    private func shortDate(_ rfc3339: String) -> String {
        // 契约时间格式 RFC3339 UTC；解析失败按原样截短展示（不造假数据）。
        guard let t = rfc3339.split(separator: "T").first else { return String(rfc3339.prefix(10)) }
        return String(t)
    }
}

// MARK: - E3 网络策略

struct NetworkPolicyView: View {
    // 仅 Wi-Fi 开关本地持久化（UserDefaults）；默认关=允许蜂窝（§9 冻结口径）。
    @AppStorage("archivesync.wifiOnly") private var wifiOnly = false

    var body: some View {
        List {
            Section {
                Toggle("仅 Wi-Fi 同步", isOn: $wifiOnly)
            } footer: {
                Text("开启后，上传与下载仅在 Wi-Fi 网络下进行；关闭时蜂窝网络默认允许同步。\n\n低电量模式不阻断手动同步，仅推迟后台自动任务（设计文档 §14.10）。")
            }
            Section {
                Label("该开关从下一个同步周期开始生效。", systemImage: "clock.arrow.circlepath")
                    .font(.caption)
                    .foregroundColor(.secondary)
            }
        }
        .navigationTitle("网络策略")
        .navigationBarTitleDisplayMode(.inline)
    }
}

// MARK: - E4 存储与回收站策略（只读）

struct StoragePolicyView: View {
    var body: some View {
        List {
            Section {
                row("版本保留", "每个对象保留最近 5 个版本")
                row("回收站", "删除的文件保留 30 天，到期自动清除")
            } header: {
                Text("服务端策略（只读）")
            } footer: {
                Text("依据：服务端 MaxVersionsPerObject=5、RecycleBinRetention=30 天（versioning.go / lifecycle.go，已实现）。")
            }
            Section {
                row("单文件上限", ByteFormatter.fileSize(APIEndpoints.maxFileSize))
                row("分块大小", ByteFormatter.fileSize(APIEndpoints.chunkSize))
                row("并发任务", "最多 \(APIEndpoints.maxConcurrentTransfers) 个")
            } header: {
                Text("传输参数（初值）")
            } footer: {
                Text("以上为初值，性能测量后可能调整（设计文档 §14.7）。分块与并发由客户端执行；服务端在配对会话中下发实际分块大小。")
            }
        }
        .navigationTitle("存储与回收站策略")
        .navigationBarTitleDisplayMode(.inline)
    }

    private func row(_ k: String, _ v: String) -> some View {
        HStack {
            Text(k).foregroundColor(.secondary)
            Spacer()
            Text(v).multilineTextAlignment(.trailing)
        }
    }
}

// MARK: - E5 关于与诊断

struct AboutDiagnosticsView: View {
    @State private var copied = false

    private var appVersion: String {
        let info = Bundle.main.infoDictionary
        let v = info?["CFBundleShortVersionString"] as? String ?? "—"
        let b = info?["CFBundleVersion"] as? String ?? "—"
        return "\(v)（构建 \(b)）"
    }

    var body: some View {
        List {
            Section {
                row("App 版本", appVersion)
                row("分发方式", "免费 Apple ID 个人签名（7 天有效，需每 7 天重签）")
                row("最低系统", "iOS / iPadOS 15.0")
            } header: {
                Text("关于")
            } footer: {
                Text("免费个人签名的构建 7 天后过期；若 App 无法打开，用 Xcode 重新运行即可（见 client/README.md）。")
            }
            Section {
                Button {
                    Task {
                        let summary = await SyncEngine.shared.diagnosticSummary()
                        UIPasteboard.general.string = summary
                        copied = true
                    }
                } label: {
                    Label("复制诊断信息", systemImage: "doc.on.doc")
                }
                if copied {
                    Text("已复制到剪贴板（不含任何文件内容）。")
                        .font(.caption).foregroundColor(.secondary)
                }
            } header: {
                Text("诊断")
            } footer: {
                Text("诊断信息仅包含 App 版本、连接与同步状态，不包含文件名或文件内容。")
            }
        }
        .navigationTitle("关于与诊断")
        .navigationBarTitleDisplayMode(.inline)
    }

    private func row(_ k: String, _ v: String) -> some View {
        HStack {
            Text(k).foregroundColor(.secondary)
            Spacer()
            Text(v).multilineTextAlignment(.trailing)
        }
    }
}
