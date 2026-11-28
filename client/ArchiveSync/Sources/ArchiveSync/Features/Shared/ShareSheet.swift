//
//  ShareSheet.swift
//  ArchiveSync
//
//  P1-2.3：系统分享面板封装（单档导出用）。
//  iOS 15 基线不用 ShareLink（iOS 16+），走 UIActivityViewController +
//  UIViewControllerRepresentable（tech-spec §7 / P1 任务卡 §9）。
//
//  完成回调（onCompletion）：分享面板收起即回调（完成与用户取消都会回调），
//  调用方据此清理临时文件——取消不残留半文件（任务卡 ④）。
//

import SwiftUI
import UIKit

/// 系统分享面板（UIActivityViewController 的 SwiftUI 封装；iOS 15 基线）。
struct ShareSheet: UIViewControllerRepresentable {
    /// 分享条目（单档导出传 [URL]；文件名即临时文件名，含扩展名）。
    let items: [Any]
    /// 面板收起回调（完成 / 取消均回调；completed=false 表示用户取消）。
    var onCompletion: ((_ completed: Bool) -> Void)? = nil

    func makeUIViewController(context: Context) -> UIActivityViewController {
        let controller = UIActivityViewController(activityItems: items,
                                                  applicationActivities: nil)
        controller.completionWithItemsHandler = { _, completed, _, _ in
            onCompletion?(completed)
        }
        return controller
    }

    func updateUIViewController(_ controller: UIActivityViewController, context: Context) {
        // items 在导出流程中一次性确定（分享期间临时文件固定），无需更新。
    }
}
