//
//  TaskDetailView.swift — C2 任务详情（ui-spec §6.2-§6.3）
//  Task #19 客户端 SwiftUI 界面落地。
//
//  依据（写码时逐条对照）：
//  - ui-spec §6.3：文件信息/方向/状态/字节+分块进度/操作（暂停继续、取消、重试、在文件列表中显示）。
//  - §6.2 上传：8 MiB 分块/4 GiB 上限/单会话单分块；进度按字节推进；C2 显示「第 n / N 块 · 已传 X MB / Y MB」。
//  - §6.2 G-2：契约无 Range——下载暂停=挂起调度、继续=从头重新下载；长文件（>100MB）明示。
//  - 数据来源：SyncEngine.TaskSnapshot（#19 增补 size 字段——快照面含 fileName/operation/status/
//    attemptCount/byteOffset/size/updatedAt/lastError）；ItemSnapshot 经 fetchItem(fileID:) 取。
//  - 进度口径：totalSize=TaskSnapshot.size（取自 FileItem.size 真实值，#19 增补字段）。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）。
//

import SwiftUI

struct TaskDetailView: View {
    let task: SyncEngine.TaskSnapshot

    @State private var item: SyncEngine.ItemSnapshot?
    @State private var paused = false
    @State private var cancelledNoticeShown = false
    private let engine = SyncEngine.shared

    var body: some View {
        List {
            Section("任务") {
                row("文件", task.fileName)
                row("方向", task.operation == "upload" ? "上传（本地 → 服务器）" : "下载（服务器 → 本地）")
                row("状态", statusText(task.status))
                row("尝试次数", "第 \(task.attemptCount) 次")
                if let u = task.updatedAt {
                    row("最近活动", DateFormatter.localizedString(from: u, dateStyle: .short, timeStyle: .medium))
                }
            }

            Section("进度") {
                if let it = item {
                    // §6.2 分块进度文案（chunkSize 取 APIEndpoints，不手填）。
                    ByteProgressRow(byteOffset: paused ? it.byteOffset : task.byteOffset,
                                    totalSize: it.size)
                    if task.operation == "upload" {
                        Text(ProgressText.chunkInfo(offset: paused ? it.byteOffset : task.byteOffset,
                                                    total: it.size))
                            .font(.caption)
                            .foregroundColor(.secondary)
                        // 上传暂停语义：已传字节保留在服务器会话中，继续=同会话续传。
                        Text(paused ? "已暂停：已上传的部分保留在服务器，继续后从断点续传。"
                                    : "传输按 8 MiB 分块进行，暂停后可从断点继续。")
                            .font(.caption2)
                            .foregroundColor(.secondary)
                    } else {
                        // G-2 明示：下载恢复=从头。
                        Text(paused ? "已暂停。继续下载将从头开始（服务器暂不支持断点续传）。"
                                    : (it.size > 100 * 1024 * 1024
                                       ? "注意：暂停后继续下载将从头开始（文件较大）。"
                                       : "下载按服务器响应流式进行。"))
                            .font(.caption2)
                            .foregroundColor(.secondary)
                    }
                } else {
                    ProgressView()
                }
            }

            if let err = task.lastError, task.status == SyncTaskStatus.failed.rawValue {
                Section("失败原因") {
                    Text(err).font(.callout).foregroundColor(.red)
                }
            }

            Section("操作") {
                if paused {
                    Button("继续") {
                        engine.resumeTask(fileID: task.fileID)
                        paused = false
                    }
                } else {
                    // §6.3 暂停（G-2 下载暂停=挂起调度，已明示）。
                    Button("暂停") {
                        if task.operation == "upload" { engine.pauseUpload(fileID: task.fileID) }
                        else { engine.pauseDownload(fileID: task.fileID) }
                        paused = true
                    }
                }
                // 取消仅上传语义成立（作废本地意图；服务器 .part 24h 后回收，对用户无感）。
                if task.operation == "upload" {
                    Button("取消任务", role: .destructive) {
                        engine.cancelUpload(fileID: task.fileID)
                        cancelledNoticeShown = true
                    }
                }
                if task.status == SyncTaskStatus.failed.rawValue {
                    Button("重试") {
                        engine.resumeTask(fileID: task.fileID)
                        Task { await engine.syncIfNeeded() }
                    }
                }
            }
        }
        .navigationTitle("任务详情")
        .navigationBarTitleDisplayMode(.inline)
        .task { await load() }
        .alert("任务已取消", isPresented: $cancelledNoticeShown) {
            Button("好", role: .cancel) {}
        } message: {
            Text("已停止该文件的上传；服务器上未完成的部分将在 24 小时后自动清理，本地文件不受影响。")
        }
    }

    private func load() async {
        item = await engine.fetchItem(fileID: task.fileID)
        paused = (task.status == SyncTaskStatus.pending.rawValue
                  && task.operation == "upload"
                  && task.byteOffset > 0)
        // pending 且已有 byteOffset 视为「被暂停过的排队任务」——轻量推断，收尾自查核对意图集合读口。
    }

    private func row(_ k: String, _ v: String) -> some View {
        HStack {
            Text(k).foregroundColor(.secondary)
            Spacer()
            Text(v).multilineTextAlignment(.trailing)
        }
    }

    private func statusText(_ raw: String) -> String {
        switch SyncTaskStatus(rawValue: raw) {
        case .pending: return "等待中"
        case .running: return "运行中"
        case .done: return "已完成"
        case .failed: return "失败"
        case nil: return raw
        }
    }
}
