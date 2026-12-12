package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/discover"
	"archivesync/server/internal/tray"
)

// sessionCookie 是入口 token 兑换后的本地会话 cookie。
const sessionCookie = "archivesync_settings"

// sessionTTL 会话有效期：向导通常几分钟走完，30 分钟足够宽裕。
const sessionTTL = 30 * time.Minute

// Options 是本地设置页的依赖注入。
type Options struct {
	// ConfigPath 是 config.json 路径：读取现状（GUI 读）与向导写盘（GUI 写）共用。
	ConfigPath string
	// Scan 返回本机候选存档目录；nil 用 discover 默认扫描（有界、只读、不联网）。
	Scan func() ([]discover.Candidate, error)
	// Platform 配对时的设备平台名；空取 runtime.GOOS。
	Platform string
	// OnConfigSaved 在向导成功写盘后回调，托盘据此重载配置与同步循环
	//（GUI → config.json → 托盘状态机的双向同步闭环）。
	OnConfigSaved func(cfg *agent.Config)
	// 接力处置页（P0-4.2）：卡片列表与处置动作由托盘侧注入
	//（接 internal/tray.HandoffPrompter），页面只做展示与回传。
	// HandoffCards 返回当前待处置卡片；HandoffChoose 执行三选一处置；
	// HandoffIgnore 忽略一条接力（24 小时不再自动弹出）。nil 时页面显示空。
	HandoffCards  func() []tray.HandoffCardView
	HandoffChoose func(ctx context.Context, targetID, rel, keep string) error
	HandoffIgnore func(targetID, rel string)
	// Autostart 是开机自启同步器（P0-1.4）：向导提交后把勾选同步到系统，
	// /api/state 回显当前注册状态（已注册 / 未注册 / 失败原因）。nil 时页面不回显。
	Autostart AutostartSyncer
	// RemoteDetect 跑一次 Tailscale 检测（P1-1.2）；参数是当前 base_url 的端口。
	// nil 用 tailscale.Detect（真实 CLI + 探活，只读）。nil 时检测也安全：
	// 包内不登录、不改状态、不写 config。
	RemoteDetect RemoteDetector
	// QRGenerator 把内容编码为 PNG（P1-1.2 二维码）；nil 用 skip2/go-qrcode。
	// 注入点供测试捕获内容做逐字符一致性断言。
	QRGenerator QRGenerator

	// ----- P2-S4 桌面端目标管理动作注入点 -----
	// 六个回调由托盘侧接 agent 实现；nil 时对应动作返回 501，
	// 页面据此隐藏按钮。每个回调只接收 targetID，动作结果在返回后
	// 统一触发 OnConfigSaved(cfg) + WakeNow()（与 handleSubmit 一致）。
	ReleaseTarget     func(targetID string) (int, error)
	RestoreTarget     func(targetID string) (int, error)
	DeleteTargetRemote func(targetID string) error
	RemoveTarget      func(targetID string) error
	PauseTarget       func(targetID string, paused bool) error
	WakeNow           func()
}

// wizardSession 是一次「打开设置」的会话：入口 token 兑换后建立，
// 第 1 步配对成功后填充令牌（只在内存，不落盘）。
type wizardSession struct {
	BaseURL    string
	Token      string
	DeviceID   string
	DeviceName string
	CreatedAt  time.Time
}

// Server 是本地 Web 设置页：监听 127.0.0.1 随机端口，URL 带一次性 token，
// 仅本机可访问（任务卡 P0-1.3 第 1 条）。
type Server struct {
	opts Options
	ln   net.Listener
	srv  *http.Server
	mux  *http.ServeMux

	mu       sync.Mutex
	token    string // 当前一次性入口 token；兑换后清空
	sessions map[string]*wizardSession
}

// New 创建设置页服务（尚未监听）。
func New(opts Options) *Server {
	if opts.Platform == "" {
		opts.Platform = runtime.GOOS
	}
	s := &Server{
		opts:     opts,
		sessions: map[string]*wizardSession{},
	}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /{$}", s.handlePage)
	s.mux.HandleFunc("GET /handoff", s.handleHandoffPage)
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("GET /api/handoff", s.handleHandoffList)
	s.mux.HandleFunc("POST /api/handoff/choose", s.handleHandoffChoose)
	s.mux.HandleFunc("POST /api/handoff/ignore", s.handleHandoffIgnore)
	s.mux.HandleFunc("POST /api/scan", s.handleScan)
	s.mux.HandleFunc("POST /api/connect", s.handleConnect)
	s.mux.HandleFunc("POST /api/submit", s.handleSubmit)
	s.mux.HandleFunc("GET /remote", s.handleRemotePage)
	s.mux.HandleFunc("GET /api/remote/status", s.handleRemoteStatus)
	s.mux.HandleFunc("GET /api/remote/qr", s.handleRemoteQR)
	s.mux.HandleFunc("POST /api/remote/apply", s.handleRemoteApply)
	s.mux.HandleFunc("POST /api/remote/revert", s.handleRemoteRevert)
	s.mux.HandleFunc("POST /api/targets/{id}/pause", s.handleTargetPause)
	s.mux.HandleFunc("POST /api/targets/{id}/resume", s.handleTargetResume)
	s.mux.HandleFunc("POST /api/targets/{id}/release", s.handleTargetRelease)
	s.mux.HandleFunc("POST /api/targets/{id}/restore", s.handleTargetRestore)
	s.mux.HandleFunc("POST /api/targets/{id}/delete", s.handleTargetDelete)
	s.mux.HandleFunc("POST /api/targets/{id}/remove", s.handleTargetRemove)
	return s
}

// Start 在 127.0.0.1 随机端口开始监听并服务。只绑 loopback：
// 其他主机在 TCP 层就不可达，与 URL token 一起构成双重限制。
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("监听本地端口失败: %w", err)
	}
	s.ln = ln
	s.srv = &http.Server{Handler: s}
	go func() { _ = s.srv.Serve(ln) }()
	return nil
}

// Close 停止服务。
func (s *Server) Close() error {
	if s.srv == nil {
		return nil
	}
	return s.srv.Close()
}

// SettingsURL 生成带一次性 token 的设置页 URL；每次调用作废上一个 token。
// 托盘菜单「打开设置」每次点击都调它。
func (s *Server) SettingsURL() string {
	tok := randomToken()
	s.mu.Lock()
	s.token = tok
	s.mu.Unlock()
	return fmt.Sprintf("http://127.0.0.1:%d/?token=%s", s.port(), tok)
}

func (s *Server) port() int {
	if s.ln == nil {
		return 0
	}
	return s.ln.Addr().(*net.TCPAddr).Port
}

// baseURLForTest 返回不带 token 的本地基址（测试用）。
func (s *Server) baseURLForTest() string {
	return fmt.Sprintf("http://127.0.0.1:%d", s.port())
}

// randomToken 生成 32 字节熵的 hex token（入口 token 与会话 cookie 共用）。
func randomToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("读取随机数失败: %w", err))
	}
	return hex.EncodeToString(b[:])
}

// ServeHTTP 是最外层守卫：先验「本机来源 + 有效会话/入口 token」，
// 通过后才进 mux。会话放进 context 传给 handler。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sess := s.auth(w, r)
	if sess == nil {
		return
	}
	ctx := context.WithValue(r.Context(), sessionKey{}, sess)
	s.mux.ServeHTTP(w, r.WithContext(ctx))
	s.pruneSessions()
}

type sessionKey struct{}

func sessionFrom(r *http.Request) *wizardSession {
	sess, _ := r.Context().Value(sessionKey{}).(*wizardSession)
	return sess
}

// auth 校验并返回会话；失败时已写好 403。入口 ?token= 只能用一次：
// 兑换成功即清空并种会话 cookie，之后靠 cookie 继续访问。浏览器刷新/历史
// 书签会重发已被消费的入口 token，此时只要会话 cookie 仍有效就放行，
// 两者都无效才拒绝。
func (s *Server) auth(w http.ResponseWriter, r *http.Request) *wizardSession {
	if !isLoopbackRequest(r) {
		writeErr(w, http.StatusForbidden, "只允许本机访问设置页")
		return nil
	}
	hadEntryToken := false
	if tok := r.URL.Query().Get("token"); tok != "" {
		hadEntryToken = true
		s.mu.Lock()
		matched := s.token != "" && tok == s.token
		if matched {
			s.token = ""
		}
		s.mu.Unlock()
		if matched {
			sess := &wizardSession{CreatedAt: time.Now()}
			cookie := randomToken()
			s.mu.Lock()
			s.sessions[cookie] = sess
			s.mu.Unlock()
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookie,
				Value:    cookie,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
			})
			return sess
		}
		// token 无效：不立即拒绝，回退查会话 cookie。
	}
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		s.mu.Lock()
		sess := s.sessions[c.Value]
		s.mu.Unlock()
		if sess != nil {
			return sess
		}
	}
	if hadEntryToken {
		writeErr(w, authFailureStatus(r), "设置链接已失效，请从托盘菜单重新打开设置")
		return nil
	}
	writeErr(w, authFailureStatus(r), "请从托盘菜单的「打开设置」进入")
	return nil
}

// authFailureStatus 让 P2-S4 目标管理路由在无会话时返回 401（任务卡口径），
// 其余既有路由保持 403 零回归（旧测试与既有调用方都按 403 判断）。
func authFailureStatus(r *http.Request) int {
	if strings.HasPrefix(r.URL.Path, "/api/targets/") {
		return http.StatusUnauthorized
	}
	return http.StatusForbidden
}

// isLoopbackRequest 要求连接来源是本机 loopback（与监听地址互为双保险）。
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// pruneSessions 清理过期会话（每次请求顺带做，量小无需定时器）。
func (s *Server) pruneSessions() {
	cutoff := time.Now().Add(-sessionTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, sess := range s.sessions {
		if sess.CreatedAt.Before(cutoff) {
			delete(s.sessions, k)
		}
	}
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "message": msg})
}

func writeOK(w http.ResponseWriter, out map[string]any) {
	if out == nil {
		out = map[string]any{}
	}
	if _, has := out["ok"]; !has {
		out["ok"] = true
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(out)
}

// handlePage 服务向导页面。
func (s *Server) handlePage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(pageHTML))
}

// targetView 是 /api/state 里单条目标的展示形状（config → GUI 方向）。
type targetView struct {
	ID                string   `json:"id"`
	LocalPath         string   `json:"local_path"`
	RemoteLogicalPath string   `json:"remote_logical_path"`
	Mode              string   `json:"mode"`
	Kind              string   `json:"kind"`
	Retention         string   `json:"retention"`
	ConflictPolicy    string   `json:"conflict_policy"`
	PauseWhenRunning  []string `json:"pause_when_running,omitempty"`
	// P2-S4：目标级暂停 + 本机占用（供表格「暂停/恢复」与「本机占用」列）。
	Paused           bool  `json:"paused"`
	LocalUsageBytes  int64 `json:"local_usage_bytes"`
	LocalFileCount   int   `json:"local_file_count"`
	// 动作可用性：托盘未注入对应回调时页面隐藏该按钮。
	CanRelease     bool `json:"can_release"`
	CanRestore     bool `json:"can_restore"`
	CanDelete      bool `json:"can_delete"`
	CanRemove      bool `json:"can_remove"`
	CanPause       bool `json:"can_pause"`
}

// handleState 返回当前配置状态：正常时列出现有目标；损坏时给出错误原文，
// 页面据此显示「配置损坏，可走下方向导修复」（设计文档 §12 修复入口）。
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{}
	cfg, err := agent.LoadConfig(s.opts.ConfigPath)
	if err != nil {
		writeOK(w, map[string]any{"config_ok": false, "config_error": err.Error()})
		return
	}
	// P2-S4：本机占用从 state 里「云端已确认同步过」的记录统计（与 CLI 同口径）。
	stateDir, err := cfg.StateDirPath(s.opts.ConfigPath)
	if err != nil {
		stateDir = filepath.Dir(s.opts.ConfigPath)
	}
	state, _ := agent.LoadState(stateDir)
	views := make([]targetView, 0, len(cfg.Targets))
	for _, t := range cfg.Targets {
		usage, count := agent.TargetLocalUsage(t, state)
		views = append(views, targetView{
			ID:                t.ID,
			LocalPath:         t.LocalPath,
			RemoteLogicalPath: t.RemoteLogicalPath,
			Mode:              t.NormalizedMode(),
			Kind:              t.TargetKind(),
			Retention:         t.TargetRetention(),
			ConflictPolicy:    t.Policy(),
			PauseWhenRunning:  t.PauseWhenRunning,
			Paused:            t.Paused,
			LocalUsageBytes:   usage,
			LocalFileCount:    count,
			CanRelease:        s.opts.ReleaseTarget != nil,
			CanRestore:        s.opts.RestoreTarget != nil,
			CanDelete:         s.opts.DeleteTargetRemote != nil,
			CanRemove:         s.opts.RemoveTarget != nil,
			CanPause:          s.opts.PauseTarget != nil,
		})
	}
	out["config_ok"] = true
	out["base_url"] = cfg.Server.BaseURL
	out["targets"] = views
	out["autostart"] = cfg.Tray.Autostart
	// 开机自启注册状态回显（P0-1.4）：GET 只读探测系统里的自启项，不写系统；
	// 对齐动作在提交（Submit）与托盘启动时做。失败原因由 Sync 留在同步器里，这里带回。
	if s.opts.Autostart != nil {
		out["autostart_status"] = s.opts.Autostart.Status(cfg.Tray.Autostart)
	}
	writeOK(w, out)
}

// handleScan 跑一次本机扫描，返回候选列表（第 2 步的数据来源）。
func (s *Server) handleScan(w http.ResponseWriter, _ *http.Request) {
	scan := s.opts.Scan
	if scan == nil {
		scan = defaultScan
	}
	cands, err := scan()
	if err != nil {
		writeOK(w, map[string]any{"ok": false, "message": "扫描失败: " + err.Error()})
		return
	}
	if cands == nil {
		cands = []discover.Candidate{}
	}
	writeOK(w, map[string]any{"candidates": cands})
}

// defaultScan 用 discover 包的默认扫描（有界根 + 3 秒超时，只读不联网）。
func defaultScan() ([]discover.Candidate, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	roots := discover.DefaultRoots("", home, nil, nil)
	return discover.Scan(discover.Options{Roots: roots, Timeout: discover.DefaultScanTimeout})
}

// precheckClient 是第 1 步预检/配对用的 HTTP 客户端：10 秒超时，
// 与 Precheck 的默认值一致；测试注入替身时不用它。
var precheckClient = &http.Client{Timeout: precheckTimeout}

// handleConnect 处理第 1 步：healthz 预检 + 配对换令牌。
// 成功把令牌存进会话（内存）；失败给分类原因。这一步不写任何磁盘文件。
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	var req struct {
		BaseURL string `json:"base_url"`
		Code    string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOK(w, map[string]any{"ok": false, "message": "请求体必须是 JSON"})
		return
	}
	res, err := Precheck(r.Context(), precheckClient, req.BaseURL, req.Code, deviceName(), s.opts.Platform, s.existingFingerprint())
	if err != nil {
		var pe *PrecheckError
		if asPrecheck(err, &pe) {
			writeOK(w, map[string]any{"ok": false, "reason": string(pe.Kind), "message": pe.Message})
			return
		}
		writeOK(w, map[string]any{"ok": false, "reason": string(PrecheckUnreachable), "message": err.Error()})
		return
	}
	sess.BaseURL = res.BaseURL
	sess.Token = res.Token
	sess.DeviceID = res.DeviceID
	sess.DeviceName = res.DeviceName
	writeOK(w, map[string]any{
		"device": map[string]string{"id": res.DeviceID, "name": res.DeviceName},
	})
}

// handleSubmit 处理第 3 步：校验 → 建远端目录（幂等）→ 原子写配置 → 回调托盘。
// 会话里没有令牌（第 1 步没走完）时拒绝，保证「配对成功才写配置」。
func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	var req struct {
		Candidates []discover.Candidate `json:"candidates"`
		ManualDirs []string             `json:"manual_dirs"`
		Retention  string               `json:"retention"`
		PauseNames []string             `json:"pause_names"`
		Autostart  bool                 `json:"autostart"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOK(w, map[string]any{"ok": false, "message": "请求体必须是 JSON"})
		return
	}
	if sess.Token == "" {
		writeOK(w, map[string]any{"ok": false, "reason": "need_connect",
			"message": "请先完成第 1 步：连接服务器并输入配对码"})
		return
	}
	client := agent.NewClient(sess.BaseURL, sess.Token)
	cfg, autoSt, err := Submit(r.Context(), s.opts.ConfigPath, client, SubmitRequest{
		BaseURL:    sess.BaseURL,
		Token:      sess.Token,
		Candidates: req.Candidates,
		ManualDirs: req.ManualDirs,
		Retention:  req.Retention,
		PauseNames: req.PauseNames,
		Autostart:  req.Autostart,
		Registrar:  s.opts.Autostart,
	})
	if err != nil {
		writeOK(w, map[string]any{"ok": false, "reason": "submit_failed", "message": err.Error()})
		return
	}
	if s.opts.OnConfigSaved != nil {
		s.opts.OnConfigSaved(cfg)
	}
	// 自启注册失败不影响提交成功：状态随响应回显，页面提示失败原因（P0-1.4）。
	if s.opts.Autostart != nil {
		writeOK(w, map[string]any{"autostart_status": autoSt})
		return
	}
	writeOK(w, nil)
}

// existingFingerprint 读现有配置里的设备指纹（复用设备身份，基线 47a1028）；
// 配置损坏或为空时返回空串，配对端按新设备处理。
func (s *Server) existingFingerprint() string {
	cfg, err := agent.LoadConfig(s.opts.ConfigPath)
	if err != nil {
		return ""
	}
	return cfg.Server.Fingerprint
}

// deviceName 取主机名当配对设备名；取不到用固定文案。
func deviceName() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "本机"
}

// asPrecheck 是 errors.As 的局部封装（避免每个 handler 都 import errors）。
func asPrecheck(err error, target **PrecheckError) bool {
	for err != nil {
		if pe, ok := err.(*PrecheckError); ok {
			*target = pe
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// ---------------------------------------------------------------------------
// P2-S4 桌面端目标管理路由
// ---------------------------------------------------------------------------

// targetActionError 把动作错误映射为任务卡约定的 HTTP 状态与 JSON：
// 409 folder_not_empty（带 blocking 计数）透传，400 用户错误，500 其余。
func targetActionError(w http.ResponseWriter, err error) {
	var fne *agent.FolderNotEmptyError
	if errors.As(err, &fne) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":    "folder_not_empty",
			"message":  fne.Message,
			"blocking": fne.Blocking,
		})
		return
	}
	var apiErr *agent.APIError
	if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr.Code, "message": apiErr.Message})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
}

// afterTargetAction 统一回调托盘（重载配置）+ 唤醒同步循环，与 handleSubmit 一致。
func (s *Server) afterTargetAction() {
	cfg, err := agent.LoadConfig(s.opts.ConfigPath)
	if err == nil && s.opts.OnConfigSaved != nil {
		s.opts.OnConfigSaved(cfg)
	}
	if s.opts.WakeNow != nil {
		s.opts.WakeNow()
	}
}

func (s *Server) handleTargetPause(w http.ResponseWriter, r *http.Request)  { s.handleTargetSetPaused(w, r, true) }
func (s *Server) handleTargetResume(w http.ResponseWriter, r *http.Request) { s.handleTargetSetPaused(w, r, false) }

func (s *Server) handleTargetSetPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	if s.opts.PauseTarget == nil {
		writeNotImplemented(w)
		return
	}
	id := r.PathValue("id")
	if err := s.opts.PauseTarget(id, paused); err != nil {
		targetActionError(w, err)
		return
	}
	word := "已暂停"
	if !paused {
		word = "已恢复"
	}
	s.afterTargetAction()
	writeOK(w, map[string]any{"message": fmt.Sprintf("目标 %s %s", id, word)})
}

func (s *Server) targetCountAction(w http.ResponseWriter, fn func(string) (int, error), id, msgFmt string) {
	if fn == nil {
		writeNotImplemented(w)
		return
	}
	n, err := fn(id)
	if err != nil {
		targetActionError(w, err)
		return
	}
	s.afterTargetAction()
	writeOK(w, map[string]any{"message": fmt.Sprintf(msgFmt, n), "affected": n})
}

func (s *Server) handleTargetRelease(w http.ResponseWriter, r *http.Request) {
	s.targetCountAction(w, s.opts.ReleaseTarget, r.PathValue("id"), "已清理本机副本，释放 %d 个文件")
}

func (s *Server) handleTargetRestore(w http.ResponseWriter, r *http.Request) {
	s.targetCountAction(w, s.opts.RestoreTarget, r.PathValue("id"), "已重新同步 %d 个文件")
}

func (s *Server) handleTargetDelete(w http.ResponseWriter, r *http.Request) {
	if s.opts.DeleteTargetRemote == nil {
		writeNotImplemented(w)
		return
	}
	id := r.PathValue("id")
	if err := s.opts.DeleteTargetRemote(id); err != nil {
		targetActionError(w, err)
		return
	}
	s.afterTargetAction()
	writeOK(w, map[string]any{"message": "云端目录已删除", "affected": 0})
}

func (s *Server) handleTargetRemove(w http.ResponseWriter, r *http.Request) {
	if s.opts.RemoveTarget == nil {
		writeNotImplemented(w)
		return
	}
	id := r.PathValue("id")
	if err := s.opts.RemoveTarget(id); err != nil {
		targetActionError(w, err)
		return
	}
	s.afterTargetAction()
	writeOK(w, map[string]any{"message": "已停止同步此目录", "affected": 0})
}

func writeNotImplemented(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotImplemented)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": "not_implemented", "message": "托盘未接入该动作"})
}
