//
//  OnboardingView.swift
//  ArchiveSync
//
//  Task #19：引导流页面（A0 欢迎页 / A1 地址 / A2 配对码 / A3 证书信任 / A4 完成）。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 页面结构/文案 = ui-spec §3.1-§3.5（§2 清单 A0-A4）。
//  - A3 两步证书文案 = server/deploy/README.md §7.5（L275-280）逐字对齐。
//  - 错误态文案 = ErrorText（ui-spec §11 三要素）。
//

import SwiftUI

/// 引导流容器（A0-A4 push 流；整体可关闭——ui-spec §3.5）。
struct OnboardingView: View {
    @StateObject private var vm = OnboardingViewModel()
    /// 「暂不连接，先用本地」后的落点：关闭引导进主界面（本地优先，P1）。
    var onSkipToMain: (() -> Void)? = nil
    /// 引导完成（A4）后的落点：进主界面。
    var onFinished: (() -> Void)? = nil

    var body: some View {
        NavigationView { // iOS 15 基线：不用 NavigationStack（ui-spec §12）
            switch vm.step {
            case .welcome:
                WelcomePage(vm: vm)
            case .address:
                AddressPage(vm: vm)
            case .pairing:
                PairingPage(vm: vm)
            case .certificate:
                CertificateTrustPage(vm: vm)
            case .done:
                OnboardingDonePage(vm: vm, onFinished: onFinished)
            }
        }
        .interactiveDismissDisabled(vm.step != .welcome)
        .onChange(of: vm.finished) { finished in
            if finished { onFinished?() }
        }
    }
}

// MARK: - A0 欢迎页（sheet 一次性；可跳过——ui-spec §1.3 / §2 A0）

private struct WelcomePage: View {
    @ObservedObject var vm: OnboardingViewModel

    var body: some View {
        VStack(spacing: 24) {
            Spacer()
            Image(systemName: "externaldrive.badge.icloud")
                .font(.system(size: 56))
                .foregroundColor(.accentColor)
            Text("ArchiveSync")
                .font(.largeTitle.bold())
            Text("本地优先的文件同步。你可以只用本地功能，也可以连接自建服务器，在设备之间双向同步。")
                .font(.subheadline)
                .foregroundColor(.secondary)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 32)
            Spacer()
            VStack(spacing: 12) {
                Button {
                    vm.goAddress()
                } label: {
                    Text("连接服务器")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.borderedProminent)

                Button {
                    vm.skipOnboarding()
                } label: {
                    Text("暂不连接，先用本地")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered)
            }
            .padding(.horizontal, 24)
            .padding(.bottom, 32)
        }
        .navigationTitle("欢迎")
        .navigationBarTitleDisplayMode(.inline)
    }
}

// MARK: - A1 地址页（ui-spec §3.1）

private struct AddressPage: View {
    @ObservedObject var vm: OnboardingViewModel
    @State private var showScanner = false

    var body: some View {
        Form {
            Section {
                HStack(spacing: 0) {
                    Text("https://")
                        .foregroundColor(.secondary)
                        .font(.body.monospaced())
                    TextField("192.168.1.10:8443", text: $vm.addressHost)
                        .keyboardType(.URL)
                        .autocorrectionDisabled()
                        .textInputAutocapitalization(.never)
                        .font(.body.monospaced())
                    // P1-1.2：扫码填地址（快赢 6）。只接受 https:// 的服务器地址
                    // 二维码；拒绝相机权限时页内给指引，手动输入不受影响。
                    Button {
                        showScanner = true
                    } label: {
                        Image(systemName: "qrcode.viewfinder")
                    }
                    .buttonStyle(.borderless)
                    .accessibilityLabel("扫码")
                }
            } header: {
                Text("服务器地址")
            } footer: {
                Text("只填主机与端口。可以点右侧「扫码」扫服务器设置页的连接二维码；也可以手动输入（Windows 控制台会打印一次地址与配对码入口）。")
            }

            Section {
                switch vm.addressPhase {
                case .idle:
                    Button {
                        vm.continueFromAddress()
                    } label: {
                        Text("继续")
                            .frame(maxWidth: .infinity)
                    }
                case .loading:
                    HStack {
                        Spacer()
                        ProgressView()
                        Text("正在连接…")
                            .foregroundColor(.secondary)
                        Spacer()
                    }
                    .padding(.vertical, 6)
                case .failed(let text):
                    ErrorBanner(text: text) {
                        vm.continueFromAddress()
                    }
                }
            }
            .listRowBackground(Color.clear)

            Section {
                InfoBanner(text: "连接失败不影响本地使用：你可以随时稍后再连接（本地优先）。")
            }
            .listRowBackground(Color.clear)
        }
        .navigationTitle("服务器地址")
        .navigationBarTitleDisplayMode(.inline)
        .sheet(isPresented: $showScanner) {
            QRScannerView { raw in
                guard let host = ScannedAddress.hostFromQRCode(raw) else {
                    // 扫码页内已提示；返回 false 让扫码继续，用户可关闭后手输。
                    return false
                }
                vm.addressHost = host
                showScanner = false
                vm.continueFromAddress()
                return true
            }
        }
    }
}

// MARK: - A2 配对码页（ui-spec §3.2）

private struct PairingPage: View {
    @ObservedObject var vm: OnboardingViewModel

    var body: some View {
        Form {
            Section {
                if let code = vm.pairingCode {
                    VStack(spacing: 8) {
                        Text(code.code)
                            .font(.system(size: 40, weight: .bold, design: .monospaced))
                            .tracking(6)
                        Text("在服务端控制台输入上面的配对码，或直接在下面输入控制台上的码。")
                            .font(.footnote)
                            .foregroundColor(.secondary)
                            .multilineTextAlignment(.center)
                    }
                    .frame(maxWidth: .infinity)
                } else {
                    HStack {
                        Spacer()
                        ProgressView()
                        Spacer()
                    }
                    .padding(.vertical, 6)
                }
                Text("配对码有效期 10 分钟，过期需在服务端重新生成。")
                    .font(.caption)
                    .foregroundColor(.secondary)
            } header: {
                Text("服务端配对码")
            }

            Section {
                TextField("8 位数字配对码", text: $vm.codeText)
                    .keyboardType(.numberPad)
                    .font(.system(.title2, design: .monospaced))
                    .onChange(of: vm.codeText) { newValue in
                        // 只允许数字（§3.2：8 位纯数字，自动过滤其他输入）。
                        vm.codeText = String(newValue.filter { $0.isNumber }.prefix(8))
                    }
            } header: {
                Text("输入配对码")
            }

            Section {
                switch vm.pairingPhase {
                case .idle:
                    Button {
                        vm.verifyPairingCode()
                    } label: {
                        Text("配对")
                            .frame(maxWidth: .infinity)
                    }
                case .loading:
                    HStack {
                        Spacer()
                        ProgressView()
                        Text("正在配对…")
                            .foregroundColor(.secondary)
                        Spacer()
                    }
                    .padding(.vertical, 6)
                case .failed(let text):
                    ErrorBanner(text: text) {
                        vm.verifyPairingCode()
                    }
                }
            }
            .listRowBackground(Color.clear)
        }
        .navigationTitle("配对")
        .navigationBarTitleDisplayMode(.inline)
        .task {
            await vm.requestPairingCodeIfNeeded()
        }
    }
}

// MARK: - A3 证书信任页（ui-spec §3.3；文案对齐 deploy/README §7.5）

private struct CertificateTrustPage: View {
    @ObservedObject var vm: OnboardingViewModel
    @Environment(\.openURL) private var openURL

    var body: some View {
        Form {
            if vm.certificateWarningVisible {
                Section {
                    InfoBanner(text: "检测到需要先信任服务器证书。")
                }
                .listRowBackground(Color.clear)
            }

            Section {
                Text("两步都完成才能连接。只安装、不开启完全信任，与服务器的一切连接都会失败。")
                    .font(.subheadline.bold())
                    .foregroundColor(.orange)
            }
            .listRowBackground(Color.clear)

            Section {
                Text("第 1 步：安装描述文件")
                    .font(.subheadline.bold())
                Text("在 Safari 中打开服务器的根证书（root.crt），下载并安装；安装完成后在「设置 → 通用 → VPN 与设备管理」可以看到它。")
                    .font(.footnote)
                    .foregroundColor(.secondary)
                Button {
                    if let url = vm.rootCertificateURL {
                        openURL(url)
                    }
                } label: {
                    Label("在 Safari 中打开安装页", systemImage: "safari")
                }
                .disabled(vm.rootCertificateURL == nil)
            } header: {
                Text("安装")
            }

            Section {
                Text("第 2 步：开启完全信任")
                    .font(.subheadline.bold())
                Text("「设置 → 通用 → 关于本机 → 证书信任设置」，找到 Caddy Local Authority - 2026 ECC Root，把开关打开。找不到该条目说明第 1 步没装成功。")
                    .font(.footnote)
                    .foregroundColor(.secondary)
            } header: {
                Text("信任")
            }

            // 注意：无 header 的裸多语句 Section 在 iOS 16+ SDK 会解析到 Table 行变体
            // （要求 TableRowContent）；显式空 header 强制选中 View 版 Section。
            Section {
                Button {
                    vm.certificateVerified()
                } label: {
                    Text("验证连接")
                        .frame(maxWidth: .infinity)
                }
                Button {
                    vm.skipCertificate()
                } label: {
                    Text("稍后再试，先返回地址页")
                        .frame(maxWidth: .infinity)
                }
            } header: {
                EmptyView()
            }
            .listRowBackground(Color.clear)
        }
        .navigationTitle("信任服务器证书")
        .navigationBarTitleDisplayMode(.inline)
    }
}

// MARK: - A4 完成页（ui-spec §3.4）

private struct OnboardingDonePage: View {
    @ObservedObject var vm: OnboardingViewModel
    var onFinished: (() -> Void)?

    var body: some View {
        VStack(spacing: 20) {
            Spacer()
            Image(systemName: "checkmark.circle.fill")
                .font(.system(size: 52))
                .foregroundColor(.green)
            Text("已连接")
                .font(.title.bold())
            VStack(spacing: 6) {
                Text("服务器：\(vm.baseURLString)")
                    .font(.footnote)
                    .foregroundColor(.secondary)
                if let device = vm.verifiedDeviceName {
                    Text("已登记设备：\(device)")
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
                Text("连接凭据已保存在设备安全存储（Keychain），服务器只保存其哈希。")
                    .font(.caption)
                    .foregroundColor(.secondary)
                    .multilineTextAlignment(.center)
                    .padding(.horizontal)
            }
            Spacer()
            VStack(spacing: 12) {
                Button {
                    onFinished?()
                } label: {
                    Text("开始使用")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.borderedProminent)
            }
            .padding(.horizontal, 24)
            .padding(.bottom, 32)
        }
        .navigationTitle("完成")
        .navigationBarTitleDisplayMode(.inline)
        .navigationBarBackButtonHidden(true)
    }
}
