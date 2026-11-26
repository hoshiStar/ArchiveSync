// KeychainStore.swift — 会话令牌存取（tech-spec §4.2 密钥纪律：
// 令牌只进 Keychain，不落 Core Data、不进 UserDefaults，设计文档 §14.3）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16 实现骨架；Task #19 已接线：
// OnboardingViewModel.performVerify 配对成功后 saveToken，
// APIClient.tokenProvider={KeychainStore.token(service:)} 经 SessionStore.wireUpAPIClient 注入，
// SessionStore.disconnect 断开时 deleteToken）。

import Foundation
import Security

enum KeychainStore {
    /// 会话令牌的 Keychain 服务名（与 ServerConfig.tokenKeychainKey 对应）。
    static let serviceToken = "archivesync.session_token"
    /// 设备稳定指纹的 Keychain 服务名（B3），与会话令牌分开存放。
    static let serviceDeviceFingerprint = "archivesync.device_fingerprint"
    static let accountDevice = "primary"

    /// 读令牌（nil = 未配对）。
    static func token(service: String = serviceToken) -> String? {
        var query = baseQuery(service: service)
        query[kSecReturnData as String] = kCFBooleanTrue
        query[kSecMatchLimit as String] = kSecMatchLimitOne

        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        if status == errSecSuccess,
           let data = item as? Data,
           let value = String(data: data, encoding: .utf8) {
            return value
        }
        // 模拟器（无开发者证书签名）里 Keychain 会返回 -25300/-34018：
        // 只在该环境下回退到沙盒内的调试文件，真机行为不变。
        #if targetEnvironment(simulator)
        return simulatorFallbackToken(service: service)
        #else
        return nil
        #endif
    }

    /// 写令牌（verify 成功后调用；已存在则更新）。
    @discardableResult
    static func saveToken(_ token: String, service: String = serviceToken) -> Bool {
        let data = Data(token.utf8)
        var query = baseQuery(service: service)
        let attributes: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        ]

        let updateStatus = SecItemUpdate(query as CFDictionary,
                                         [kSecValueData as String: data] as CFDictionary)
        if updateStatus == errSecItemNotFound {
            query[kSecAttrAccount as String] = accountDevice
            query.merge(attributes) { _, new in new }
            if SecItemAdd(query as CFDictionary, nil) == errSecSuccess { return true }
            return storeSimulatorFallbackToken(token, service: service)
        }
        if updateStatus == errSecSuccess { return true }
        return storeSimulatorFallbackToken(token, service: service)
    }

    /// 删令牌（401 处置「重新配对」或用户主动断开时调用）。
    @discardableResult
    static func deleteToken(service: String = serviceToken) -> Bool {
        let status = SecItemDelete(baseQuery(service: service) as CFDictionary)
        removeSimulatorFallbackToken(service: service)
        return status == errSecSuccess || status == errSecItemNotFound
    }

    /// 取本机稳定设备指纹（B3）；不存在则生成随机 UUID（去连字符 hex）并持久化后返回。
    /// 指纹是本地随机值，不读设备序列号/用户名；仅用于服务端把同一台本机的多次配对
    /// 归并到同一身份行。断开重连不清除指纹，只有清空 App 数据才会重新生成。
    static func deviceFingerprint() -> String {
        if let saved = token(service: serviceDeviceFingerprint), !saved.isEmpty {
            return saved
        }
        let fp = UUID().uuidString.replacingOccurrences(of: "-", with: "")
        _ = saveToken(fp, service: serviceDeviceFingerprint)
        return fp
    }

    private static func baseQuery(service: String) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: accountDevice
        ]
    }

    // MARK: - 仅模拟器的令牌回退（真机构建不参与编译）

    #if targetEnvironment(simulator)
    private static func fallbackURL(service: String) -> URL? {
        let dir = FileManager.default.urls(for: .applicationSupportDirectory,
                                           in: .userDomainMask).first
        return dir?.appendingPathComponent("\(service).simulator-token")
    }

    private static func simulatorFallbackToken(service: String) -> String? {
        guard let url = fallbackURL(service: service),
              let text = try? String(contentsOf: url, encoding: .utf8) else { return nil }
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    private static func storeSimulatorFallbackToken(_ token: String, service: String) -> Bool {
        guard let url = fallbackURL(service: service) else { return false }
        do {
            try token.write(to: url, atomically: true, encoding: .utf8)
            return true
        } catch {
            return false
        }
    }

    private static func removeSimulatorFallbackToken(service: String) {
        guard let url = fallbackURL(service: service) else { return }
        try? FileManager.default.removeItem(at: url)
    }
    #else
    private static func storeSimulatorFallbackToken(_ token: String, service: String) -> Bool { false }
    private static func removeSimulatorFallbackToken(service: String) {}
    #endif
}
