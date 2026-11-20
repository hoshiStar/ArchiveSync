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
    static let accountDevice = "primary"

    /// 读令牌（nil = 未配对）。
    static func token(service: String = serviceToken) -> String? {
        var query = baseQuery(service: service)
        query[kSecReturnData as String] = kCFBooleanTrue
        query[kSecMatchLimit as String] = kSecMatchLimitOne

        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        guard status == errSecSuccess,
              let data = item as? Data,
              let value = String(data: data, encoding: .utf8) else { return nil }
        return value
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
            return SecItemAdd(query as CFDictionary, nil) == errSecSuccess
        }
        return updateStatus == errSecSuccess
    }

    /// 删令牌（401 处置「重新配对」或用户主动断开时调用）。
    @discardableResult
    static func deleteToken(service: String = serviceToken) -> Bool {
        let status = SecItemDelete(baseQuery(service: service) as CFDictionary)
        return status == errSecSuccess || status == errSecItemNotFound
    }

    private static func baseQuery(service: String) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: accountDevice
        ]
    }
}
