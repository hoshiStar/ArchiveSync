//
//  SessionStore.swift
//  ArchiveSync
//
//  Task #19：引导流的服务器地址与配对态持久化。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  设计：
//  - APIClient.config 是内存态（#16 冻结签名，不改语义）；服务器地址的持久层在这里。
//    App 启动时 SessionStore.load() → 填 APIClient.shared.config + tokenProvider 接线。
//  - 仅存 JSON 明文（服务器地址非秘密；令牌只进 Keychain，绝不落这里——tech-spec §4.2）。
//  - 用 FileManager 原子写（write .atomically），避免半行状态。
//

import Foundation

/// 服务器地址 + 配对态的持久化（Application Support/archivesync-session.json）。
enum SessionStore {

    /// 落盘内容（键名即 JSON 键，无需 CodingKeys）。
    struct PersistedState: Codable, Equatable {
        /// 用户在 A1 输入的主机与端口（含 scheme；如 https://192.168.1.10:8443）。
        var baseURL: String
        /// A2 配对成功后置 true（重启不再进引导，进主界面）。
        var paired: Bool
        /// 配对成功时服务端登记的设备名（D2 服务器详情展示）。
        var deviceName: String?
    }

    static var defaultKey = "archivesync-session"

    private static var fileURL: URL {
        let base = FileManager.default.urls(for: .applicationSupportDirectory,
                                            in: .userDomainMask)[0]
        return base.appendingPathComponent(defaultKey + ".json")
    }

    /// 读持久化状态；无文件 / 解析失败 → nil（视为未配置）。
    static func load() -> PersistedState? {
        guard let data = try? Data(contentsOf: fileURL) else { return nil }
        return try? JSONDecoder().decode(PersistedState.self, from: data)
    }

    /// 原子写（引导每一步成功后调用）。
    static func save(_ state: PersistedState) {
        let dir = fileURL.deletingLastPathComponent()
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        if let data = try? JSONEncoder().encode(state) {
            try? data.write(to: fileURL, options: .atomic)
        }
    }

    /// A1 保存地址（未配对态）。
    static func saveServerAddress(_ baseURL: String) {
        let previous = load()
        save(PersistedState(baseURL: baseURL,
                            paired: false,
                            deviceName: previous?.deviceName))
    }

    /// A2 配对成功（paired=true + 设备名）。
    static func markPaired(deviceName: String?) {
        let previous = load()
        let base = previous?.baseURL ?? ""
        save(PersistedState(baseURL: base,
                            paired: true,
                            deviceName: deviceName))
    }

    /// 重置（D2「断开」/重新配对）：清状态文件；令牌删除由调用方走 KeychainStore。
    static func reset() {
        try? FileManager.default.removeItem(at: fileURL)
    }

    /// 是否已有地址（引导流第一跳的判定；不要求已配对）。
    static func hasServerAddress() -> Bool {
        load()?.baseURL.isEmpty == false
    }

    /// 是否已配对（RootView 引导/主界面切换判定）。
    static func isPaired() -> Bool {
        load()?.paired == true
    }

    /// 已保存的服务器地址（引导回填 / D2 展示）。
    static func serverAddress() -> String? {
        let s = load()
        return (s?.baseURL.isEmpty == false) ? s?.baseURL : nil
    }

    /// 已登记设备名（D2）。
    static func deviceName() -> String? {
        load()?.deviceName
    }

    /// 把持久化状态接到 APIClient（App 启动 / 配对成功 / 断开时调用）。
    /// - tokenProvider 闭包在这里接线：KeychainStore.token(service:) 直接对齐
    ///   APIClient.tokenProvider 的「无令牌返回 nil」语义。
    static func wireUpAPIClient() {
        guard let saved = load(),
              let url = URL(string: saved.baseURL) else {
            APIClient.shared.config = nil
            APIClient.shared.tokenProvider = nil
            return
        }
        APIClient.shared.config = ServerConfig(baseURL: url)
        APIClient.shared.tokenProvider = { KeychainStore.token(service: KeychainStore.serviceToken) }
    }

    /// 断开（D2）：清持久化 + 删 Keychain 令牌 + APIClient 置空。
    /// 本地文件与元数据全保留（ui-spec §9 / P2 本地优先）。
    static func disconnect() {
        reset()
        KeychainStore.deleteToken(service: KeychainStore.serviceToken)
        APIClient.shared.config = nil
        APIClient.shared.tokenProvider = nil
    }
}
