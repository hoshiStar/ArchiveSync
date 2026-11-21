//
//  ImportSheetView.swift
//  ArchiveSync
//
//  Task #19：B5 导入 sheet（系统 Files 选择器入口的承载页 + 结果反馈）。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - §5.4：右上 + → Files 选择器 sheet 多选导入，逐个入元数据；
//    导入后按所在文件夹三态决定是否生成上传任务（SyncStore.importLocalFile 内已按 syncEnabled 分支）。
//  - §5.3 空态 CTA「导入文件」复用本 sheet。
//

import SwiftUI
import UniformTypeIdentifiers

/// B5 导入 sheet：fileImporter 的包装页（多选 + 逐个导入 + 结果反馈）。
struct ImportSheetView: View {
    let folder: SyncEngine.FolderSnapshot?

    @Environment(\.dismiss) private var dismiss
    @State private var showImporter = true
    @State private var importedCount = 0
    @State private var failedCount = 0
    @State private var phase: Phase = .picking

    enum Phase: Equatable {
        case picking
        case importing
        case done
    }

    var body: some View {
        NavigationView { // iOS 15 基线：不用 NavigationStack（ui-spec §12）
            Group {
                switch phase {
                case .picking:
                    Text("即将打开系统文件选择器，选择要导入「\(folder?.name ?? "文件")」的内容。")
                        .font(.subheadline)
                        .foregroundColor(.secondary)
                        .padding()
                case .importing:
                    VStack(spacing: 12) {
                        ProgressView()
                        Text("正在导入…")
                            .font(.subheadline)
                    }
                    .padding()
                case .done:
                    VStack(spacing: 12) {
                        Image(systemName: "checkmark.circle.fill")
                            .font(.largeTitle)
                            .foregroundColor(.green)
                        Text("已导入 \(importedCount) 个文件")
                            .font(.subheadline.bold())
                        if failedCount > 0 {
                            Text("\(failedCount) 个导入失败：文件可能无法读取。")
                                .font(.footnote)
                                .foregroundColor(.red)
                        }
                        Text("是否上传由所在文件夹的同步设置决定。")
                            .font(.footnote)
                            .foregroundColor(.secondary)
                    }
                    .padding()
                }
            }
            .navigationTitle("导入")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .navigationBarTrailing) {
                    Button("完成") { dismiss() }
                }
            }
            .fileImporter(isPresented: $showImporter,
                          allowedContentTypes: [.data],
                          allowsMultipleSelection: true) { result in
                guard case .success(let urls) = result, !urls.isEmpty else {
                    dismiss()
                    return
                }
                phase = .importing
                Task {
                    await importAll(urls)
                }
            }
        }
    }

    private func importAll(_ urls: [URL]) async {
        for url in urls {
            // folder 为 nil = 根级导入（B1 根页兜底来源，engine 侧落 localOnly 占位）。
            let ok = await SyncEngine.shared.importFile(at: url, into: folder?.localID)
            if ok { importedCount += 1 } else { failedCount += 1 }
        }
        phase = .done
        // 导入后触发一次同步调度（有任务才会真正上传；§10 触发时机）。
        await SyncEngine.shared.syncIfNeeded()
    }
}
