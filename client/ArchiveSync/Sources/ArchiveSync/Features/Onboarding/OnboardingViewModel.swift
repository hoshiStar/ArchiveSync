//
//  OnboardingViewModel.swift
//  ArchiveSync
//
//  Task #19：引导流（A0-A4）状态机。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 分流逻辑 = ui-spec §3.0（A1 预检 /healthz → A2；TLS 不受信任 → A3 → 重新预检 → 回 A2）。
//  - 预检 = CertificateTrust.precheck（#16 冻结，GET /healthz 10s 超时）。
//  - 配对请求/校验 = APIEndpoints.pairingRequest / pairingVerify + PairingDTOs（键逐字）。
//  - 错误分支判定 = APIClientError（不自己造判断——白砚预审口径②）；文案 = ErrorText（§11）。
//  - 地址持久化 = SessionStore；令牌只进 Keychain（tech-spec §4.2）。
//

import SwiftUI
import UIKit

@MainActor
final class OnboardingViewModel: ObservableObject {

    enum Step { case welcome, address, pairing, certificate, done }
    enum Phase: Equatable {
        case idle
        case loading
        case failed(String)
    }

    // MARK: 发布状态
    @Published var step: Step = .welcome
    /// A1 输入：主机与端口（https:// 前缀固定，不含在输入里——ui-spec §3.1）。
    @Published var addressHost: String = ""
    @Published var addressPhase: Phase = .idle
    /// A2 输入：8 位配对码。
    @Published var codeText: String = ""
    @Published var pairingPhase: Phase = .idle
    /// 服务端下发的配对码（A2 顶部展示 8 位大号 + 有效期提示）。
    @Published var pairingCode: PairingCodeResponse?
    /// A4 展示：verify 成功后登记的设备名。
    @Published var verifiedDeviceName: String?
    /// A3 顶部警示条（跳过后不消失——ui-spec §3.3）。
    @Published var certificateWarningVisible = false

    private let api: APIClient

    init(api: APIClient = .shared) {
        self.api = api
        // 地址回填（ui-spec §3.5：各步保留回填）。
        addressHost = SessionStore.serverAddress().map { url in
            url.hasPrefix("https://") ? String(url.dropFirst("https://".count)) : url
        } ?? ""
    }

    // MARK: 派生值

    /// 完整 base URL（A1 输入拼 https:// 前缀）。
    var baseURLString: String {
        let host = addressHost.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !host.isEmpty else { return "" }
        return host.lowercased().hasPrefix("https://") || host.lowercased().hasPrefix("http://")
            ? host
            : "https://" + host
    }

    /// 证书安装页（deploy/README §7.5：根证书 root.crt；服务端未定义专用端点，
    /// 用 baseURL + /root.crt ——交付披露的假设）。
    var rootCertificateURL: URL? {
        URL(string: baseURLString + "/root.crt")
    }

    // MARK: 步骤迁移

    func start() {
        step = .welcome
    }

    /// A0 → A1。
    func goAddress() {
        step = .address
        addressPhase = .idle
    }

    /// A0「暂不连接，先用本地」→ 主界面（本地功能完整可用——P1）。
    func skipOnboarding() {
        step = .done
    }

    /// A1「继续」：存地址 → 预检 → 分流（§3.0）。
    func continueFromAddress() {
        let base = baseURLString
        guard !base.isEmpty else {
            addressPhase = .failed("请输入服务器地址。服务端安装完成时，Windows 控制台会打印一次地址。")
            return
        }
        addressPhase = .loading
        SessionStore.saveServerAddress(base)
        SessionStore.wireUpAPIClient()
        Task { await precheckFromAddress() }
    }

    private func precheckFromAddress() async {
        guard let url = URL(string: baseURLString) else {
            addressPhase = .failed("地址格式不正确。请输入形如 192.168.1.10:8443 的主机与端口。")
            return
        }
        let outcome = await CertificateTrust.precheck(baseURL: url)
        switch outcome {
        case .reachable:
            addressPhase = .idle
            step = .pairing
        case .certificateUntrusted:
            addressPhase = .idle
            certificateWarningVisible = true
            step = .certificate
        case .unreachable:
            addressPhase = .failed(ErrorText.forConnectionError(.offline))
        }
    }

    /// A2 进入时拉取配对码（§3.2：静态提示 10 分钟，不做客户端倒计时）。
    func requestPairingCodeIfNeeded() async {
        guard pairingCode == nil, !pairingCodeRequested else { return }
        pairingCodeRequested = true
        pairingPhase = .idle
        do {
            let resp = try await api.requestJSON(expect: PairingCodeResponse.self,
                                                 path: APIEndpoints.pairingRequest,
                                                 method: "POST",
                                                 token: false)
            pairingCode = resp
        } catch let error as APIClientError {
            if case .certificateUntrusted = error {
                certificateWarningVisible = true
                step = .certificate
            } else {
                pairingPhase = .failed(ErrorText.forConnectionError(error))
            }
        } catch {
            pairingPhase = .failed(ErrorText.forConnectionError(.offline))
        }
    }

    private var pairingCodeRequested = false

    /// A2「配对」：verify → 存令牌 + 置 paired → A4。
    func verifyPairingCode() {
        let code = codeText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard code.count == 8, code.allSatisfy({ $0.isNumber }) else {
            pairingPhase = .failed("请输入 8 位数字配对码。配对码只包含数字。")
            return
        }
        pairingPhase = .loading
        Task { await performVerify(code: code) }
    }

    private func performVerify(code: String) async {
        let deviceName = UIDevice.current.name
        let body = PairingVerifyRequest(code: code,
                                        deviceName: deviceName,
                                        platform: "iOS",
                                        deviceFingerprint: KeychainStore.deviceFingerprint())
        do {
            let resp = try await api.requestJSON(body,
                                                 expect: PairingVerifyResponse.self,
                                                 path: APIEndpoints.pairingVerify,
                                                 method: "POST",
                                                 token: false)
            // 令牌只进 Keychain（tech-spec §4.2）；地址+配对态落 SessionStore。
            _ = KeychainStore.saveToken(resp.token, service: KeychainStore.serviceToken)
            SessionStore.markPaired(deviceName: resp.device.displayName)
            SessionStore.wireUpAPIClient()
            verifiedDeviceName = resp.device.displayName
            pairingPhase = .idle
            step = .done
            // P1-2.4：通知授权请求放在首次配对成功后（不在冷启动弹）；
            // 已请求过（含被拒绝）不再弹，拒绝路径静默降级、设置页给指引。
            NotificationCoordinator.shared.requestAuthorizationIfNeededAfterPairing()
            // 配对成功立刻拉一轮增量（首同步；失败静默，同步中心可见）。
            Task { await SyncEngine.shared.syncIfNeeded() }
        } catch let error as APIClientError {
            switch error {
            case .certificateUntrusted:
                pairingPhase = .idle
                certificateWarningVisible = true
                step = .certificate
            case .http(let apiError, _):
                pairingPhase = .failed(ErrorText.forCode(apiError.code))
            default:
                pairingPhase = .failed(ErrorText.forConnectionError(error))
            }
        } catch {
            pairingPhase = .failed(ErrorText.forConnectionError(.offline))
        }
    }

    /// A3「验证连接」：重新预检（§3.3），成功回 A2（配对码已填则可直接重试）。
    func certificateVerified() {
        Task { await precheckFromAddress() }
    }

    /// A3「跳过」→ 回 A1（警示条不消失——§3.3）。
    func skipCertificate() {
        certificateWarningVisible = true
        step = .address
    }

    /// 引导整体关闭（A4 完成 / A0 跳过）。
    var finished: Bool { step == .done }
}
