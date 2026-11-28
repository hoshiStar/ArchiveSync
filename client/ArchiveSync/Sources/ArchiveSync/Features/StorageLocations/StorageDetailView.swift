//
//  StorageDetailView.swift — 服务器占用明细页（P1-2.5；ui-spec §13 G-4 闭合）
//  入口：D1 私有云卡片「已用 / 剩余」行（StorageLocationsView「已连接」态）。
//  数据：SyncEngine.fetchServerStorage()（GET /api/v1/server/storage，契约 §4.6）。
//
//  性能（ui-spec §12 Air 2 约束）：List 自带懒加载（行按需渲染、复用），目录行
//  只有一条轻量文本行，无缩略图、无图片解码；数据是服务端聚合好的单页响应，
//  一次到位不分页（文件夹数 = 个人自建量级）；进度类节流在本页无场景。
//  刷新入口：出现时 + 下拉刷新，不轮询（余量不是实时状态）。
//
//  诚实边界（契约 §4.6.1）：「已用」= 各文件夹 + 回收站 + 未归入文件夹的差额；
//  差额大于 0 时页脚如实说明，不做假账。响应不含文件名——明细只到目录粒度。
//

import SwiftUI

struct StorageDetailView: View {
    @ObservedObject var vm: StorageLocationsViewModel

    var body: some View {
        List {
            if let s = vm.serverStorage {
                Section("已用") {
                    row("内容占用", StorageUsageText.formatBytes(s.totalBytes))
                    row("服务器磁盘剩余", StorageUsageText.formatBytes(s.disk.freeBytes))
                }

                Section {
                    ForEach(s.byFolder, id: \.folderId) { row in
                        HStack {
                            VStack(alignment: .leading, spacing: 2) {
                                Text(row.logicalPath)
                                    .font(.callout)
                                Text(StorageUsageText.folderLine(row))
                                    .font(.caption2)
                                    .foregroundColor(.secondary)
                            }
                            Spacer()
                            Text(StorageUsageText.formatBytes(row.bytes))
                                .font(.callout.monospacedDigit())
                        }
                    }
                    if s.byFolder.isEmpty {
                        Text("还没有内容同步到服务器。")
                            .font(.callout)
                            .foregroundColor(.secondary)
                    }
                } header: {
                    Text("按文件夹")
                } footer: {
                    // 契约 §4.6.1：空文件夹不出现；占用按全部历史版本计。
                    Text("只列出有内容的文件夹；占用包含这些文件保留的全部历史版本。")
                }

                Section("回收站") {
                    // 回收站对象不计入按文件夹列表（契约口径），在这里单独一行。
                    Text(StorageUsageText.recycleLine(s))
                        .font(.callout)
                }

                let unfiled = StorageUsageText.unfiledBytes(s)
                if unfiled > 0 {
                    Section {
                        Text("另有未归入任何文件夹的占用 \(StorageUsageText.formatBytes(unfiled))，已计入「内容占用」。")
                            .font(.footnote)
                            .foregroundColor(.secondary)
                    }
                }
            } else if let err = vm.storageError {
                Section {
                    Text(err)
                        .font(.subheadline)
                        .foregroundColor(.secondary)
                }
            } else {
                Section {
                    Text("正在读取服务器余量…")
                        .foregroundColor(.secondary)
                }
            }
        }
        .navigationTitle("占用明细")
        .navigationBarTitleDisplayMode(.inline)
        .refreshable { await vm.reloadStorage() }
    }

    private func row(_ k: String, _ v: String) -> some View {
        HStack {
            Text(k).foregroundColor(.secondary)
            Spacer()
            Text(v).multilineTextAlignment(.trailing)
        }
    }
}
