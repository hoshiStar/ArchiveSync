//
//  QRScannerView.swift
//  ArchiveSync
//
//  P1-1.2：服务器地址二维码扫描器（A1「扫码」入口的容器）。
//
//  技术口径（iOS 15 基线）：
//  - AVFoundation MetadataObjects 方式（AVCaptureMetadataOutput + .qr），
//    不用 iOS 16+ 专属 API；
//  - 解析逻辑不在这里：扫描器只交付原始字符串，合法性判断复用
//    ScannedAddress.hostFromQRCode（纯 Foundation，可被 swiftc harness 单测）；
//  - 相机权限拒绝 / 受限时优雅降级：页内展示指引文案（可去系统设置开启，
//    或关闭本页改用手动输入），不崩溃、不反复弹窗；
//  - 扫到内容但校验不通过（返回 false）→ 页内短暂提示后继续扫（用户可随时
//    关闭本页手输）。
//

import SwiftUI
import AVFoundation

/// A1 地址页的扫码 sheet：UIViewControllerRepresentable 包一个
/// 扫码控制器（预览层 + 提示层），扫到内容回调给 SwiftUI 侧。
struct QRScannerView: UIViewControllerRepresentable {

    /// 扫到原始内容的回调（主线程调用）。
    /// 返回 true = 已接受（停止扫码，调用方负责关闭 sheet）；
    /// 返回 false = 内容不合法（页内提示后继续扫）。
    var onScanned: (String) -> Bool

    func makeUIViewController(context: Context) -> QRScannerController {
        let vc = QRScannerController()
        vc.onScanned = onScanned
        return vc
    }

    func updateUIViewController(_ uiViewController: QRScannerController, context: Context) {}
}

/// 扫码控制器：相机会话、权限分流与降级提示都在这里。
final class QRScannerController: UIViewController, AVCaptureMetadataOutputObjectsDelegate {

    var onScanned: ((String) -> Bool)?

    /// 相机会话的串行队列（startRunning 阻塞，不占主线程）。
    private let sessionQueue = DispatchQueue(label: "com.archivesync.qrscanner.session")
    private let session = AVCaptureSession()
    private var previewLayer: AVCaptureVideoPreviewLayer?

    /// 提示层：扫码引导 / 无效内容提示 / 权限拒绝降级共用。
    private let statusLabel = UILabel()
    private let hintLabel = UILabel()
    private let deniedHintLabel = UILabel()
    private var isHandlingResult = false
    /// 会话只配置一次（切换前后台 / 重新拉起时复用）。
    private var configured = false

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .black
        buildOverlay()
        checkPermissionAndStart()
    }

    override func viewWillDisappear(_ animated: Bool) {
        super.viewWillDisappear(animated)
        sessionQueue.async { [session] in
            if session.isRunning {
                session.stopRunning()
            }
        }
    }

    // MARK: 权限分流

    private func checkPermissionAndStart() {
        switch AVCaptureDevice.authorizationStatus(for: .video) {
        case .authorized:
            startSession()
        case .notDetermined:
            AVCaptureDevice.requestAccess(for: .video) { [weak self] granted in
                DispatchQueue.main.async {
                    guard let self = self else { return }
                    // 拒绝即降级为提示文案，不弹第二次、不阻塞手动输入。
                    granted ? self.startSession() : self.showPermissionDenied()
                }
            }
        case .denied, .restricted:
            showPermissionDenied()
        @unknown default:
            showPermissionDenied()
        }
    }

    private func startSession() {
        statusLabel.text = "对准服务器设置页「手机扫码连接」的二维码"
        hintLabel.isHidden = false
        deniedHintLabel.isHidden = true
        sessionQueue.async { [weak self] in
            guard let self = self else { return }
            self.configureSessionIfNeeded()
            if !self.session.isRunning {
                self.session.startRunning()
            }
        }
    }

    /// 配置相机 + 元数据输出（只配一次；失败不崩溃，退到降级提示）。
    private func configureSessionIfNeeded() {
        guard !session.isRunning, !configured else { return }
        configured = true

        session.beginConfiguration()
        defer { session.commitConfiguration() }

        guard let device = AVCaptureDevice.default(.builtInWideAngleCamera, for: .video, position: .back),
              let input = try? AVCaptureDeviceInput(device: device),
              session.canAddInput(input) else {
            DispatchQueue.main.async { [weak self] in
                self?.showCaptureUnavailable()
            }
            return
        }
        session.addInput(input)

        let output = AVCaptureMetadataOutput()
        guard session.canAddOutput(output) else {
            DispatchQueue.main.async { [weak self] in
                self?.showCaptureUnavailable()
            }
            return
        }
        session.addOutput(output)
        output.setMetadataObjectsDelegate(self, queue: sessionQueue)
        output.metadataObjectTypes = [.qr]

        DispatchQueue.main.async { [weak self] in
            guard let self = self, let layer = self.previewLayer else { return }
            layer.session = self.session
        }
    }

    // MARK: AVCaptureMetadataOutputObjectsDelegate（MetadataObjects 方式）

    func metadataOutput(_ output: AVCaptureMetadataOutput,
                        didOutput metadataObjects: [AVMetadataObject],
                        from connection: AVCaptureConnection) {
        guard !isHandlingResult,
              let readable = metadataObjects.compactMap({ $0 as? AVMetadataMachineReadableCodeObject }).first,
              let text = readable.stringValue else {
            return
        }
        isHandlingResult = true
        // 会话先停（命中即收）；不接受时由主线程重新拉起继续扫。
        if session.isRunning {
            session.stopRunning()
        }
        DispatchQueue.main.async { [weak self] in
            guard let self = self else { return }
            let accepted = self.onScanned?(text) ?? false
            if accepted {
                UIImpactFeedbackGenerator(style: .medium).impactOccurred()
                return // 调用方负责关闭 sheet。
            }
            self.showInvalidHint()
        }
    }

    /// 内容不合法（如 http 明文、非 URL）：提示后继续扫（用户可关闭本页手输）。
    private func showInvalidHint() {
        hintLabel.text = "这个二维码不是服务器地址（只接受 https:// 开头的服务器地址）。\n可以继续扫，或关闭本页手动输入地址。"
        hintLabel.textColor = .systemOrange
        isHandlingResult = false
        sessionQueue.async { [session] in
            if !session.isRunning {
                session.startRunning()
            }
        }
    }

    // MARK: 降级提示（权限拒绝 / 相机不可用）

    private func showPermissionDenied() {
        statusLabel.text = "无法使用相机"
        statusLabel.textColor = .systemRed
        hintLabel.isHidden = true
        deniedHintLabel.isHidden = false
    }

    private func showCaptureUnavailable() {
        statusLabel.text = "相机不可用"
        statusLabel.textColor = .systemRed
        hintLabel.isHidden = true
        deniedHintLabel.isHidden = false
    }

    // MARK: 覆盖层

    private func buildOverlay() {
        statusLabel.textColor = .white
        statusLabel.font = .preferredFont(forTextStyle: .headline)
        statusLabel.numberOfLines = 0
        statusLabel.textAlignment = .center
        statusLabel.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(statusLabel)

        hintLabel.textColor = .white
        hintLabel.font = .preferredFont(forTextStyle: .footnote)
        hintLabel.numberOfLines = 0
        hintLabel.textAlignment = .center
        hintLabel.text = "对准服务器设置页「手机扫码连接」的二维码"
        hintLabel.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(hintLabel)

        deniedHintLabel.textColor = .white
        deniedHintLabel.font = .preferredFont(forTextStyle: .footnote)
        deniedHintLabel.numberOfLines = 0
        deniedHintLabel.textAlignment = .center
        deniedHintLabel.text = "可以在「设置 → 隐私 → 相机」中允许 ArchiveSync 使用相机后重试；\n也可以直接关闭本页，手动输入服务器地址（效果相同）。"
        deniedHintLabel.isHidden = true
        deniedHintLabel.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(deniedHintLabel)

        let preview = AVCaptureVideoPreviewLayer(session: session)
        preview.videoGravity = .resizeAspectFill
        preview.frame = view.bounds
        previewLayer = preview
        // 预览层放最底，文案浮在上面。
        view.layer.insertSublayer(preview, at: 0)

        NSLayoutConstraint.activate([
            statusLabel.topAnchor.constraint(equalTo: view.safeAreaLayoutGuide.topAnchor, constant: 16),
            statusLabel.leadingAnchor.constraint(equalTo: view.layoutMarginsGuide.leadingAnchor),
            statusLabel.trailingAnchor.constraint(equalTo: view.layoutMarginsGuide.trailingAnchor),

            hintLabel.topAnchor.constraint(equalTo: statusLabel.bottomAnchor, constant: 12),
            hintLabel.leadingAnchor.constraint(equalTo: view.layoutMarginsGuide.leadingAnchor),
            hintLabel.trailingAnchor.constraint(equalTo: view.layoutMarginsGuide.trailingAnchor),

            deniedHintLabel.centerYAnchor.constraint(equalTo: view.centerYAnchor),
            deniedHintLabel.leadingAnchor.constraint(equalTo: view.layoutMarginsGuide.leadingAnchor, constant: 16),
            deniedHintLabel.trailingAnchor.constraint(equalTo: view.layoutMarginsGuide.trailingAnchor, constant: -16),
        ])
    }
}
