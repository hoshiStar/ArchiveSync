package web

// P1-1.2 远程向导接入：设置页「远程访问」路由。
//
//   - GET  /remote            远程访问页（单文件内嵌 HTML，见 page_remote.go）
//   - GET  /api/remote/status 调 tailscale 检测，四态展示（未安装 / 未登录 /
//                             节点离线 / 就绪，外加 DNS 未生效与探活失败细分）
//   - GET  /api/remote/qr     远程地址二维码 PNG（skip2/go-qrcode）
//   - POST /api/remote/apply  校验就绪且探活通过 → 旧地址存 server.previous_base_url
//                             → 覆写 base_url 为 https://<MagicDNS>:<端口> →
//                             原子写盘 → OnConfigSaved 重载同步循环
//   - POST /api/remote/revert 切回局域网地址（previous_base_url 还原后清空）
//
// 硬性边界：探活不通过（含证书 SAN 不匹配）一律拒绝切换，文案指向证书
// 章节，不静默降级为明文 http；二维码只含服务器地址，配对码不进二维码。

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/tailscale"

	qrcode "github.com/skip2/go-qrcode"
)

// RemoteDetector 跑一次 Tailscale 检测。参数 port 是从当前 base_url 解析出的
// 端口（沿用当前端口）；生产实现调 tailscale.Detect，测试注入替身。
type RemoteDetector func(ctx context.Context, port int) *tailscale.Result

// QRGenerator 把内容编码成 PNG。默认实现用 skip2/go-qrcode（MIT、零传递依赖），
// 测试注入替身捕获内容做逐字符一致性断言。
type QRGenerator func(content string) ([]byte, error)

// qrSize 是二维码像素尺寸（页面展示与手机扫码的平衡值）。
const qrSize = 256

// remoteDetect 执行一次检测（注入点优先，生产走 tailscale.Detect）。
func (s *Server) remoteDetect(ctx context.Context, port int) *tailscale.Result {
	if s.opts.RemoteDetect != nil {
		return s.opts.RemoteDetect(ctx, port)
	}
	return tailscale.Detect(ctx, tailscale.Options{Port: port})
}

// portFromBaseURL 从 base_url 取端口；无端口 / 解析失败返回 0
//（tailscale 包按默认端口 8443 处理）。
func portFromBaseURL(baseURL string) int {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return 0
	}
	return portOf(u)
}

func portOf(u *url.URL) int {
	p := u.Port()
	if p == "" {
		return 0
	}
	var n int
	if _, err := fmt.Sscanf(p, "%d", &n); err != nil {
		return 0
	}
	return n
}

// handleRemotePage 服务远程访问页。
func (s *Server) handleRemotePage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(remotePageHTML))
}

// handleRemoteStatus 检测 + 现状回显。配置损坏时检测照常进行
//（远程页不依赖配置有效性），只是不回显地址。
func (s *Server) handleRemoteStatus(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"config_ok":     false,
		"remote_active": false,
	}
	base, previous := "", ""
	if cfg, err := agent.LoadConfig(s.opts.ConfigPath); err == nil {
		base, previous = cfg.Server.BaseURL, cfg.Server.PreviousBaseURL
		out["config_ok"] = true
		out["base_url"] = base
		if previous != "" {
			out["previous_base_url"] = previous
			out["remote_active"] = true
		}
	} else {
		out["config_error"] = err.Error()
	}
	res := s.remoteDetect(r.Context(), portFromBaseURL(base))
	out["status"] = string(res.Status)
	out["ready"] = res.OK()
	out["magic_dns"] = res.MagicDNS
	if res.Status == tailscale.StatusReady {
		out["remote_base_url"] = res.RemoteBaseURL()
	}
	if res.Failure != tailscale.FailureNone {
		out["failure"] = string(res.Failure)
		out["reason"] = res.Reason
		out["hint"] = res.Hint
	}
	writeOK(w, out)
}

// handleRemoteApply 切换到远程地址。顺序固定：读配置 → 检测并要求
// 「就绪且探活通过」→ 旧地址存 previous_base_url → 覆写 base_url →
// 原子写盘 → OnConfigSaved 重载同步循环。任一步失败配置不动。
func (s *Server) handleRemoteApply(w http.ResponseWriter, r *http.Request) {
	cfg, err := agent.LoadConfig(s.opts.ConfigPath)
	if err != nil {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "config_error",
			"message": "配置文件不可用：" + err.Error() + "（请先回到设置首页，用向导完成一次「开始备份」修复）",
		})
		return
	}
	res := s.remoteDetect(r.Context(), portFromBaseURL(cfg.Server.BaseURL))
	if !res.OK() {
		msg := res.Reason
		if res.Hint != "" {
			msg += "\n" + res.Hint
		}
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "not_ready",
			"status":  string(res.Status),
			"failure": string(res.Failure),
			"message": msg,
		})
		return
	}
	remote := res.RemoteBaseURL()
	if remote == "" {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "not_ready",
			"message": "Tailscale 已就绪，但没有拿到魔术域名，无法生成远程地址。请稍后重试。",
		})
		return
	}
	// 幂等：已在远程地址时不重复切换，previous_base_url 保留最早的局域网地址。
	if cfg.Server.BaseURL == remote {
		out := map[string]any{"base_url": remote}
		if cfg.Server.PreviousBaseURL != "" {
			out["previous_base_url"] = cfg.Server.PreviousBaseURL
		}
		writeOK(w, out)
		return
	}
	previous := cfg.Server.BaseURL
	if cfg.Server.PreviousBaseURL != "" {
		previous = cfg.Server.PreviousBaseURL
	}
	cfg.Server.PreviousBaseURL = previous
	cfg.Server.BaseURL = remote
	if err := agent.SaveConfig(s.opts.ConfigPath, cfg); err != nil {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "save_failed",
			"message": "写入配置失败：" + err.Error() + "（配置未改动，可直接重试）",
		})
		return
	}
	if s.opts.OnConfigSaved != nil {
		s.opts.OnConfigSaved(cfg)
	}
	writeOK(w, map[string]any{
		"base_url":          remote,
		"previous_base_url": previous,
	})
}

// handleRemoteRevert 一键切回局域网地址：previous_base_url 还原为 base_url，
// 还原后清空（落盘省略，旧版本客户端可读）。不需要 Tailscale 检测。
func (s *Server) handleRemoteRevert(w http.ResponseWriter, _ *http.Request) {
	cfg, err := agent.LoadConfig(s.opts.ConfigPath)
	if err != nil {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "config_error",
			"message": "配置文件不可用：" + err.Error() + "（请先回到设置首页，用向导完成一次「开始备份」修复）",
		})
		return
	}
	if cfg.Server.PreviousBaseURL == "" {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "not_remote",
			"message": "当前没有切换过远程地址，无需切回。",
		})
		return
	}
	previous, err := NormalizeBaseURL(cfg.Server.PreviousBaseURL)
	if err != nil {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "save_failed",
			"message": "记录的局域网地址不合法，无法切回：" + err.Error(),
		})
		return
	}
	cfg.Server.BaseURL = previous
	cfg.Server.PreviousBaseURL = ""
	if err := agent.SaveConfig(s.opts.ConfigPath, cfg); err != nil {
		writeOK(w, map[string]any{
			"ok":      false,
			"reason":  "save_failed",
			"message": "写入配置失败：" + err.Error() + "（配置未改动，可直接重试）",
		})
		return
	}
	if s.opts.OnConfigSaved != nil {
		s.opts.OnConfigSaved(cfg)
	}
	writeOK(w, map[string]any{"base_url": previous})
}

// handleRemoteQR 生成远程地址二维码 PNG：
//   - 已切换远程（previous_base_url 非空）→ 编码当前 base_url；
//   - 未切换但检测就绪且探活通过 → 编码检测给出的远程地址；
//   - 都没有 → 404，不给空图。
//
// 二维码只含服务器地址（配对码是一次性的、10 分钟过期，不进二维码——
// App 扫到地址后自行请求新配对码）。
func (s *Server) handleRemoteQR(w http.ResponseWriter, r *http.Request) {
	content := ""
	cfg, cfgErr := agent.LoadConfig(s.opts.ConfigPath)
	if cfgErr == nil && cfg.Server.PreviousBaseURL != "" {
		content = cfg.Server.BaseURL
	} else {
		base := ""
		port := 0
		if cfgErr == nil {
			base = cfg.Server.BaseURL
			port = portFromBaseURL(base)
		}
		if res := s.remoteDetect(r.Context(), port); res.OK() {
			content = res.RemoteBaseURL()
		}
	}
	if content == "" {
		writeErr(w, http.StatusNotFound, "暂无可展示的远程地址：请先完成 Tailscale 检测，或切换到远程地址后再看二维码")
		return
	}
	png, err := s.encodeQR(content)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成二维码失败："+err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// encodeQR 用注入的生成器（测试）或 skip2/go-qrcode（生产）编码。
func (s *Server) encodeQR(content string) ([]byte, error) {
	if s.opts.QRGenerator != nil {
		return s.opts.QRGenerator(content)
	}
	return qrcode.Encode(content, qrcode.Medium, qrSize)
}
