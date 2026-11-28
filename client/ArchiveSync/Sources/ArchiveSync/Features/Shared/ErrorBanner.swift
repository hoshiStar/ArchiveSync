//
//  ErrorBanner.swift
//  ArchiveSync
//
//  Task #19 共享组件：错误卡片 / 错误横幅（ui-spec §0 P4 三要素 + §3.5 通用规则）。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 三要素文案全部来自 ui-spec §11 错误文案表（错误码→场景→文案→处置）。
//  - 错误分支判定走 APIClientError（#16 冻结枚举，不自己造判断——白砚预审口径②）。
//

import SwiftUI

/// 错误卡片（A1/A2/A3/B1 顶部/C1 失败组头；图标 + 三要素 + 重试 + 帮助）。
struct ErrorBanner: View {
    let text: String
    var onRetry: (() -> Void)?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .top, spacing: 8) {
                Image(systemName: "exclamationmark.circle.fill")
                    .foregroundColor(.red)
                Text(text)
                    .font(.subheadline)
            }
            HStack {
                if let onRetry = onRetry {
                    Button("重试", action: onRetry)
                        .font(.subheadline.bold())
                }
                Spacer()
                NavigationLink("查看帮助") {
                    HelpPage()
                }
                .font(.footnote)
            }
        }
        .padding(12)
        .background(Color.red.opacity(0.08))
        .cornerRadius(10)
    }
}

/// 通用帮助页（错误卡「查看帮助」落点；本地操作不受影响的提示在此常驻——P1）。
struct HelpPage: View {
    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                Text("常见问题")
                    .font(.title2.bold())
                Text("• 服务器地址从哪里来：服务端安装完成时，Windows 控制台会打印一次地址与配对码入口。")
                Text("• 证书信任：局域网服务器使用自签证书，需要在 iOS「设置 → 通用 → VPN 与设备管理」安装描述文件，再到「关于本机 → 证书信任设置」开启完全信任。两步缺一不可。")
                Text("• 配对码有效期 10 分钟：过期需在服务端控制台重新生成。")
                Text("• 本地功能不受影响：连接失败时，你仍可以导入、浏览、预览、移动和删除本地文件（本地优先）。")
                Text("• 同步不承诺即时：任务会排队，在网络恢复或下次打开 App 时自动继续。")
            }
            .padding()
        }
        .navigationTitle("帮助")
    }
}

/// 顶部提示条（非阻断性提示：低电量推迟 / 仅 Wi-Fi 等待 / 上次同步时间）。
struct InfoBanner: View {
    let text: String

    var body: some View {
        HStack(spacing: 8) {
            Image(systemName: "info.circle")
                .foregroundColor(.blue)
            Text(text)
                .font(.footnote)
                .foregroundColor(.secondary)
        }
        .padding(10)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.blue.opacity(0.08))
        .cornerRadius(8)
    }
}

/// 空态卡片（B1/C1/C4 空态；文案逐字对齐 ui-spec 各页四态）。
struct EmptyStateCard: View {
    let icon: String
    let title: String
    var subtitle: String? = nil
    var actionTitle: String? = nil
    var action: (() -> Void)? = nil

    var body: some View {
        VStack(spacing: 10) {
            Image(systemName: icon)
                .font(.system(size: 36))
                .foregroundColor(.secondary)
            Text(title)
                .font(.headline)
            if let subtitle = subtitle {
                Text(subtitle)
                    .font(.footnote)
                    .foregroundColor(.secondary)
                    .multilineTextAlignment(.center)
            }
            if let actionTitle = actionTitle, let action = action {
                Button(actionTitle, action: action)
                    .buttonStyle(.borderedProminent)
            }
        }
        .padding(24)
        .frame(maxWidth: .infinity)
    }
}

/// 错误文案字典（ui-spec §11 表的 Swift 侧唯一落点；键 = 契约错误码字面值）。
/// 引擎 describe() 是同步任务的文案源；本表服务引导流与页面直连请求的错误展示。
enum ErrorText {
    /// 服务端 APIError → 三要素文案（未知码兜底 internal_error 行）。
    static func forCode(_ code: String) -> String {
        switch code {
        case "invalid_pairing_code":
            return "配对码不正确，或已被其他设备使用。未登记的设备无法连接。请核对服务端控制台上的 8 位码再输入；如果码已被用过，请在服务端重新生成。"
        case "pairing_code_expired":
            return "配对码已超过 10 分钟有效期。请在服务端控制台重新生成一个新码再试。"
        case "too_many_requests":
            return "尝试次数过多，暂时被服务器限制。请等待约 1 分钟后再重试。"
        case "unauthorized":
            return "连接已失效，需要重新配对。本地文件不受影响。"
        case "not_found":
            return "内容不存在或已移除。请刷新列表后重试。"
        case "object_too_large":
            return "文件超过 4 GiB 上限，不会被上传。请改用其他方式传输，或联系服务端管理员调整限制。"
        case "chunk_too_large":
            return "单个数据块超过服务器限制，上传已停止。本地文件不受影响，请更新 App 后重试。"
        case "content_hash_mismatch":
            return "传输校验失败，内容与预期不一致。不会覆盖任何有效文件。App 会自动重传，请稍后查看任务状态。"
        case "incomplete_upload":
            return "上传未完成，内容不完整。请重新发起同步，任务会从断点继续。"
        case "invalid_request":
            return "请求无法被服务器接受。请更新 App 后重试；本地文件不受影响。"
        case "conflict":
            return "目标位置已被同名对象占用。请重命名后再同步。"
        case "invalid_sync_mode":
            return "文件夹同步设置无法保存。请更新 App 后重试。"
        case "object_tombstoned":
            return "该内容已在回收站。可在「同步 → 回收站」中恢复，30 天内有效。"
        case "content_missing":
            return "服务器上找不到文件内容。请刷新列表；本地副本不受影响。"
        case "already_active":
            return "内容已恢复，无需再次操作。列表已刷新。"
        // P1-2.3「恢复到 PC」创建期错误码（契约 §4.5.3；已登记进契约 §5 表）。
        case "target_device_revoked":
            return "所选电脑已在服务器上被撤销，恢复没有发起。任何内容都没有变化。请先在该电脑重新配对登记，再重新发起恢复。"
        case "target_not_capable":
            return "所选设备不能执行恢复（手机只能发起，不能执行）。恢复没有发起，任何内容都没有变化。请选择一台电脑后重试。"
        case "invalid_payload":
            return "恢复请求无法被服务器接受。恢复没有发起，任何内容都没有变化。请更新 App 后重试。"
        case "object_in_recycle_bin":
            return "该内容已在回收站，不能发起恢复。恢复没有发起，任何内容都没有变化。请先在回收站恢复该内容，再重新发起。"
        case "version_pruned":
            return "该时间点已超出保留范围，服务器上已取不回。恢复没有发起，任何内容都没有变化。请在版本列表里另选一个仍显示的时间点。"
        case "command_not_actionable":
            return "该恢复当前状态不允许此操作。请刷新状态后重试；若反复出现请更新 App。"
        case "forbidden_device":
            return "当前设备无权查看这条恢复。本地内容不受影响。请重新配对或联系服务器维护者。"
        case "internal_error":
            return "服务器暂时不可用，稍后重试。本地功能不受影响。"
        default:
            // 契约 §1：未知码按 500 internal_error 语义处置。
            return "服务器暂时不可用，稍后重试。本地功能不受影响。"
        }
    }

    /// 「恢复到 PC」指令的失败原因 → 三要素文案（P1-2.3；契约 §4.5.8）。
    /// 这些值存于指令的失败原因字段（game_running / file_locked / disk_full /
    /// download_failed / version_pruned + unknown 兜底），不是 HTTP 错误码、
    /// 不进契约 §5 表；未知码走三要素兜底（发生了什么 / 影响 / 下一步），
    /// 不把原始错误码透出给用户（P6）。
    static func forCommandFailure(_ code: String?) -> String {
        switch code {
        case "game_running":
            return "PC 正在运行游戏，未执行恢复。目标 PC 上的内容没有变化。请关闭 PC 上的游戏后重试。"
        case "file_locked":
            return "PC 上的文件正被其他程序占用，未执行恢复。目标 PC 上的内容没有变化。请关闭占用该文件的程序后重试。"
        case "disk_full":
            return "PC 磁盘空间不足，未执行恢复。目标 PC 上的内容没有变化。请清理 PC 磁盘空间后重试。"
        case "download_failed":
            return "PC 下载恢复内容失败，未执行恢复。目标 PC 上的内容没有变化。请检查 PC 的网络后重试。"
        case "version_pruned":
            return "该时间点已超出保留范围，PC 未执行恢复。内容没有变化。请在版本列表里另选一个仍显示的时间点。"
        default:
            // unknown 与一切未知码：三要素兜底，不透出原始码。
            return "PC 执行恢复时出现问题，未执行恢复。目标 PC 上的内容没有变化。请稍后重试；反复出现请在「设置 → 关于与诊断」导出诊断反馈。"
        }
    }

    /// 网络层错误（APIClientError 非分支场景）→ 文案。
    static func forConnectionError(_ error: APIClientError) -> String {
        switch error {
        case .certificateUntrusted:
            return "无法建立安全连接：服务器证书未被设备信任。请完成证书信任两步（安装描述文件 + 开启完全信任）后重试。"
        case .offline:
            return "无法连接服务器。本地功能不受影响。请检查网络与服务器状态后重试。"
        case .timeout:
            return "连接超时。本地功能不受影响。请确认服务器已开机、地址正确后重试。"
        case .http(let apiError, _):
            return forCode(apiError.code)
        case .decodeFailed:
            return "服务器响应无法解析。请更新 App 后重试。"
        }
    }
}
