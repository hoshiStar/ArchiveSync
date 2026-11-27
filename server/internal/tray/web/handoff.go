package web

// 接力处置页（任务卡 P0-4.2）：云端有另一台设备的更新存档时，用户在这里
// 三选一处置，不需要命令行。
//
//   - 卡片信息与 agent conflicts 输出同源（同一份 state.json 的 pending：
//     设备、时间、大小），文案由 internal/tray.BuildHandoffCard 统一生成，
//     保证与托盘提示一致且不出现内部枚举；
//   - 三个按钮对应 resolve 的 keep local/remote/both；执行期间卡片显示
//     「处置中」，完成后 agent 侧清 pending，卡片自然消失、托盘状态回「正常」；
//   - 「忽略」走托盘提示器的 24 小时静默（handoff-prompt.json 落盘），
//     本页与托盘菜单「查看接力」这个手动入口不受静默限制。
//
// 页面每 2 秒轮询一次列表：执行中自动刷新进度，完成后卡片消失。

import (
	"encoding/json"
	"fmt"
	"net/http"

	"archivesync/server/internal/tray"
)

// HandoffURL 生成接力处置页的入口 URL（带一次性 token，兑换后靠会话
// cookie 继续）。托盘菜单「查看接力」与接力出现时的自动打开都用它。
func (s *Server) HandoffURL() string {
	tok := randomToken()
	s.mu.Lock()
	s.token = tok
	s.mu.Unlock()
	return s.urlFor("/handoff", tok)
}

// urlFor 拼带入口 token 的本地 URL。
func (s *Server) urlFor(path, token string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s?token=%s", s.port(), path, token)
}

// handleHandoffPage 服务接力处置页面。
func (s *Server) handleHandoffPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(handoffPageHTML))
}

// handoffCardJSON 是 /api/handoff 里单张卡片的展示形状（不含内部 ID 之外
// 的任何内部枚举；target_id/rel 只用于回传处置请求，不展示）。
type handoffCardJSON struct {
	TargetID  string `json:"target_id"`
	Rel       string `json:"rel"`
	FileName  string `json:"file_name"`
	Message   string `json:"message"`
	Device    string `json:"device"`
	Executing bool   `json:"executing"`
	Error     string `json:"error,omitempty"`
	Suppress  bool   `json:"suppressed,omitempty"`
}

// handleHandoffList 返回当前待处置卡片与三个处置按钮。
func (s *Server) handleHandoffList(w http.ResponseWriter, _ *http.Request) {
	cards := []handoffCardJSON{}
	if s.opts.HandoffCards != nil {
		for _, v := range s.opts.HandoffCards() {
			cards = append(cards, handoffCardJSON{
				TargetID:  v.TargetID,
				Rel:       v.Rel,
				FileName:  v.FileName,
				Message:   v.Message,
				Device:    v.Device,
				Executing: v.Executing,
				Error:     v.Error,
				Suppress:  v.AutoSuppressed,
			})
		}
	}
	btns := []map[string]string{}
	for _, b := range tray.HandoffButtons() {
		btns = append(btns, map[string]string{"keep": b.Keep, "label": b.Label})
	}
	writeOK(w, map[string]any{
		"cards":       cards,
		"buttons":     btns,
		"empty_title": "没有待处置的接力",
	})
}

// handleHandoffChoose 执行一次处置（对应 resolve 的 keep 取值）。
// 失败时把错误原文带回页面展示，卡片保留可重试。
func (s *Server) handleHandoffChoose(w http.ResponseWriter, r *http.Request) {
	if s.opts.HandoffChoose == nil {
		writeOK(w, map[string]any{"ok": false, "message": "同步循环未就绪，处置暂不可用"})
		return
	}
	var req struct {
		TargetID string `json:"target_id"`
		Rel      string `json:"rel"`
		Keep     string `json:"keep"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOK(w, map[string]any{"ok": false, "message": "请求体必须是 JSON"})
		return
	}
	// keep 只接受卡面上三个按钮的取值；非法值不往下分发（与托盘
	// 提示器同口径），避免误触其他行为。
	valid := false
	for _, b := range tray.HandoffButtons() {
		if req.Keep == b.Keep {
			valid = true
			break
		}
	}
	if !valid {
		writeOK(w, map[string]any{"ok": false, "message": "处置选项不在三个按钮范围内"})
		return
	}
	if err := s.opts.HandoffChoose(r.Context(), req.TargetID, req.Rel, req.Keep); err != nil {
		writeOK(w, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeOK(w, nil)
}

// handleHandoffIgnore 忽略一条接力：24 小时内不再自动弹出，手动入口保留。
func (s *Server) handleHandoffIgnore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetID string `json:"target_id"`
		Rel      string `json:"rel"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOK(w, map[string]any{"ok": false, "message": "请求体必须是 JSON"})
		return
	}
	if s.opts.HandoffIgnore != nil {
		s.opts.HandoffIgnore(req.TargetID, req.Rel)
	}
	writeOK(w, nil)
}

// handoffPageHTML 是接力处置页的单文件页面：无外部资源，文案走术语表。
const handoffPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ArchiveSync 接力</title>
<style>
:root { --line:#d8dde5; --ink:#1d2430; --sub:#5b6575; --ok:#1a7f4f; --bad:#b3382c; --warn:#c96a11; }
* { box-sizing:border-box; }
body { font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif; color:var(--ink);
       background:#f4f6f9; margin:0; }
.wrap { max-width:720px; margin:0 auto; padding:24px 16px 64px; }
h1 { font-size:20px; margin:8px 0 4px; }
.sub { color:var(--sub); font-size:13px; margin-bottom:16px; }
.card { background:#fff; border:1px solid var(--line); border-left:4px solid var(--warn);
        border-radius:10px; padding:16px; margin-bottom:14px; }
.card h2 { font-size:15px; margin:0 0 10px; }
.msgline { font-size:14px; line-height:1.6; }
.err { color:var(--bad); font-size:13px; margin-top:8px; white-space:pre-wrap; }
.btns { display:flex; gap:8px; margin-top:12px; flex-wrap:wrap; }
button { background:#2456c8; color:#fff; border:0; border-radius:8px; padding:8px 16px;
         font-size:14px; cursor:pointer; }
button:disabled { opacity:.5; cursor:default; }
button.ghost { background:#eef1f6; color:var(--ink); }
.empty { color:var(--sub); font-size:14px; padding:24px; text-align:center; }
.sup { display:inline-block; font-size:11px; border:1px solid var(--line); border-radius:999px;
       padding:1px 8px; color:var(--sub); margin-left:6px; }
.run { color:var(--warn); font-size:13px; margin-top:8px; }
.hidden { display:none; }
</style>
</head>
<body>
<div class="wrap">
  <h1>接力待处置</h1>
  <div class="sub">云端有另一台设备保存的更新存档。选择要保留的版本后，卡片会自动消失，托盘图标回到「正常」。拿不准时选「两份都保留」，本机旧档会多存一份。</div>
  <div id="cards"></div>
  <div id="empty" class="empty hidden">没有待处置的接力。可以在稍后回到这里检查。</div>
</div>
<script>
let buttons = [];
async function refresh() {
  try {
    const res = await fetch('/api/handoff');
    const data = await res.json();
    buttons = data.buttons || [];
    render(data.cards || []);
  } catch (e) { /* 下次轮询重试 */ }
}
function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g,
    c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
}
function render(cards) {
  const box = document.getElementById('cards');
  document.getElementById('empty').classList.toggle('hidden', cards.length !== 0);
  box.innerHTML = cards.map(c => {
    const busy = !!c.executing;
    const btns = buttons.map(b =>
      '<button data-t="' + esc(c.target_id) + '" data-r="' + esc(c.rel) + '" data-k="' + esc(b.keep) +
      '"' + (busy ? ' disabled' : '') + '>' + esc(b.label) + '</button>').join('');
    return '<div class="card"><h2>' + esc(c.file_name) +
      (c.suppressed ? '<span class="sup">已忽略（24 小时内不自动提醒）</span>' : '') + '</h2>' +
      '<div class="msgline">' + esc(c.message) + '</div>' +
      (busy ? '<div class="run">处置中，请稍候…</div>' : '') +
      (c.error ? '<div class="err">' + esc(c.error) + '</div>' : '') +
      '<div class="btns">' + btns +
      '<button class="ghost" data-t="' + esc(c.target_id) + '" data-r="' + esc(c.rel) +
      '" data-k="__ignore__"' + (busy ? ' disabled' : '') + '>忽略</button></div></div>';
  }).join('');
}
document.getElementById('cards').addEventListener('click', async ev => {
  const btn = ev.target.closest('button');
  if (!btn || btn.disabled) return;
  const body = { target_id: btn.dataset.t, rel: btn.dataset.r };
  if (btn.dataset.k === '__ignore__') {
    await fetch('/api/handoff/ignore', { method:'POST',
      headers: {'Content-Type':'application/json'}, body: JSON.stringify(body) });
    refresh();
    return;
  }
  body.keep = btn.dataset.k;
  btn.disabled = true;
  await fetch('/api/handoff/choose', { method:'POST',
    headers: {'Content-Type':'application/json'}, body: JSON.stringify(body) });
  refresh();
});
refresh();
setInterval(refresh, 2000);
</script>
</body>
</html>`
