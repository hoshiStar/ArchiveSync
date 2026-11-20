//
//  SettingsViewModel.swift — E2 设备管理的取数与撤销（ui-spec §9 E2）
//  Task #19 客户端 SwiftUI 界面落地。
//
//  依据（写码时逐条对照，均为 grep 命中记录）：
//  - 契约 §4：GET /api/v1/devices（认证）；DELETE /api/v1/devices/{id}——
//    200 首次撤销 / 200 already_revoked 重复撤销 / 404 not_found 不存在。
//  - DTO（Networking/DTO/PairingDTOs.swift，Task #16 落盘）：
//    DeviceView{id,displayName,platform,createdAt,lastSeenAt?,revokedAt?,revoked}
//    （JSON 键 id/display_name/platform/created_at/last_seen_at/revoked_at/revoked）；
//    DevicesResponse{devices:[DeviceView]}；RevokeResponse{deviceId,revoked,alreadyRevoked?}
//    （JSON 键 device_id/revoked/already_revoked）。
//  - 撤销语义：令牌立即失效（契约 §0）；重复撤销返回 200 already_revoked，
//    对用户同样提示「已撤销」（幂等收敛，ui-spec §9）。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）。
//

import SwiftUI

@MainActor
final class SettingsViewModel: ObservableObject {
    @Published var devices: [DeviceView] = []
    @Published var showRevokeConfirm = false
    @Published var showRevokedDone = false

    /// 待撤销的设备（确认弹窗点击后使用）。
    private var pendingRevoke: DeviceView?

    func loadDevices() async {
        // 未连接时静默空表（E2 空态文案由页面展示）。
        guard APIClient.shared.config != nil else { return }
        do {
            let resp = try await APIClient.shared.requestJSON(
                expect: DevicesResponse.self,
                path: APIEndpoints.devices,
                method: "GET",
                token: true)
            devices = resp.devices
        } catch {
            // 拉取失败静默保留旧列表；401 场景由引擎全局处理（needsReauthentication）。
            // E2 无独立错误态（ui-spec §9）。
        }
    }

    func requestRevoke(_ d: DeviceView) {
        pendingRevoke = d
        showRevokeConfirm = true
    }

    func revoke() async {
        guard let d = pendingRevoke else { return }
        do {
            // DELETE /api/v1/devices/{id}：200 / 200 already_revoked / 404。
            _ = try await APIClient.shared.requestJSON(
                expect: RevokeResponse.self,
                path: APIEndpoints.device(d.id),
                method: "DELETE",
                token: true)
            showRevokedDone = true
        } catch APIClientError.http(_, 404) {
            // 设备不存在（他人已撤销）：按幂等口径同样提示完成。
            showRevokedDone = true
        } catch {
            // 其他错误静默保留列表；撤销失败可重试（E2 无独立错误态）。
        }
        await loadDevices()
        pendingRevoke = nil
    }
}
