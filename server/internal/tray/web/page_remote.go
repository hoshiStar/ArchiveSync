package web

// remotePageHTML 是「远程访问」页（P1-1.2）的单文件页面：沿用向导页风格，
// 无外部资源，与设置页共用同一套会话（从托盘菜单「打开设置」进入后可直接访问）。
//
// 四态展示（未安装 / 未登录 / 节点离线 / 就绪）每态给下一步动作与文档指引，
// 就绪但探活失败再细分（防火墙拦截 / 证书不匹配）。文案遵循术语表：
// 用「魔术域名」不用 FQDN；不出现 device_command / payload / restore_request。
const remotePageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ArchiveSync 远程访问</title>
<style>
:root { --line:#d8dde5; --ink:#1d2430; --sub:#5b6575; --ok:#1a7f4f; --bad:#b3382c; }
* { box-sizing:border-box; }
body { font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif; color:var(--ink);
       background:#f4f6f9; margin:0; }
.wrap { max-width:720px; margin:0 auto; padding:24px 16px 64px; }
h1 { font-size:20px; margin:8px 0 4px; }
.sub { color:var(--sub); font-size:13px; margin-bottom:16px; }
a { color:#2456c8; }
.card { background:#fff; border:1px solid var(--line); border-radius:10px; padding:16px; margin-bottom:14px; }
.card h2 { font-size:15px; margin:0 0 10px; }
.row { margin:10px 0; }
button { background:#2456c8; color:#fff; border:0; border-radius:8px; padding:8px 16px;
         font-size:14px; cursor:pointer; }
button:disabled { opacity:.5; cursor:default; }
button.ghost { background:#eef1f6; color:var(--ink); }
.msg { font-size:13px; margin-top:8px; white-space:pre-wrap; }
.msg.ok { color:var(--ok); } .msg.bad { color:var(--bad); }
.state { font-size:13px; padding:12px 14px; border-radius:8px; margin-bottom:6px; line-height:1.6; }
.state.ok { background:#e8f4ee; color:var(--ok); }
.state.bad { background:#fdecea; color:var(--bad); }
.state.wait { background:#fdf6e8; color:#8a6116; }
.addr { font-family:ui-monospace,Menlo,Consolas,monospace; font-size:14px; word-break:break-all; }
.qr { text-align:center; margin:12px 0 4px; }
.qr img { width:256px; height:256px; border:1px solid var(--line); border-radius:8px; background:#fff; }
.pill { display:inline-block; font-size:11px; border:1px solid var(--line); border-radius:999px;
        padding:1px 8px; color:var(--sub); margin-left:6px; }
.hidden { display:none; }
</style>
</head>
<body>
<div class="wrap">
  <h1>远程访问</h1>
  <div class="sub">出门在外也能备份与恢复：通过 Tailscale 组网，把同步地址切换到本机的魔术域名。
    <a href="/">← 返回设置</a></div>

  <div class="card">
    <h2>第 1 步 · 检测本机 Tailscale</h2>
    <div id="stateBox" class="state wait">正在检测…</div>
    <div id="stateExtra" class="sub"></div>
    <div class="row">
      <button id="btnDetect" class="ghost">重新检测</button>
    </div>
    <div id="msg1" class="msg"></div>
  </div>

  <div class="card hidden" id="switchCard">
    <h2>第 2 步 · 切换到远程地址</h2>
    <div id="remoteInfo" class="row"></div>
    <div class="row">
      <button id="btnApply">切换到远程地址</button>
    </div>
    <div id="msg2" class="msg"></div>
  </div>

  <div class="card hidden" id="qrCard">
    <h2>手机扫码连接</h2>
    <div class="qr"><img id="qrImg" alt="服务器地址二维码"></div>
    <div class="row sub addr" id="qrText"></div>
    <div class="row sub">二维码只包含服务器地址。配对码不进二维码（一次性、10 分钟过期），
      App 扫到地址后会自行请求新的配对码。</div>
    <div class="row">
      <button id="btnRevert" class="ghost">切回局域网地址</button>
    </div>
    <div id="msg3" class="msg"></div>
  </div>

  <div class="card">
    <h2>说明与文档</h2>
    <div class="sub">
      <p>· 安装与登录 Tailscale：<a href="https://tailscale.com/download" target="_blank" rel="noreferrer">tailscale.com/download</a></p>
      <p>· 组网与证书配置：见服务器上的部署文档（server/deploy/README.md）「远程访问（Tailscale）」章节。</p>
      <p>· 红线：不要把服务端口做端口映射或 DDNS 直接暴露公网。</p>
    </div>
  </div>
</div>

<script>
var $ = function(id){ return document.getElementById(id); };
function setMsg(id, text, ok){ var el=$(id); el.textContent=text||''; el.className='msg '+(ok?'ok':'bad'); }

var stateTitles = {
  not_installed: ['未安装', 'bad'],
  not_logged_in: ['未登录', 'bad'],
  node_offline:  ['节点离线', 'bad'],
  dns_pending:   ['就绪中', 'wait'],
  ready:         ['已就绪', 'ok']
};

function renderState(d){
  var box = $('stateBox'), extra = $('stateExtra');
  var t = stateTitles[d.status] || ['未知状态', 'bad'];
  box.textContent = t[0];
  box.className = 'state ' + t[1];
  var extraHtml = '';
  if (d.status === 'ready' && !d.ready) {
    // 就绪但探活不通过：细分（防火墙 / 证书）。
    box.textContent = '已就绪，但连不上服务端';
    box.className = 'state bad';
    extraHtml = esc(d.reason||'') + (d.hint ? '<br>下一步：' + esc(d.hint) : '');
  } else if (d.reason) {
    extraHtml = esc(d.reason) + (d.hint ? '<br>下一步：' + esc(d.hint) : '');
  }
  if (d.status === 'ready' && d.ready) {
    extraHtml = '魔术域名：<span class="addr">' + esc(d.magic_dns||'') + '</span>' +
      (d.remote_base_url ? '<br>远程地址：<span class="addr">' + esc(d.remote_base_url) + '</span>' : '');
  }
  if (!d.config_ok) {
    extraHtml += '<br>（当前配置文件有问题：' + esc(d.config_error||'') +
      '。检测不受影响；切换地址前请先用设置首页的向导修复。）';
  }
  extra.innerHTML = extraHtml;
}

function renderSwitch(d){
  var card = $('switchCard');
  if (d.status === 'ready') {
    card.classList.remove('hidden');
    var info = $('remoteInfo');
    if (d.remote_active) {
      info.innerHTML = '当前已使用远程地址：<span class="addr">' + esc(d.base_url||'') + '</span>' +
        '<br><span class="sub">原来连接的局域网地址已记住，随时可一键切回（见下方）。</span>';
    } else if (d.base_url) {
      info.innerHTML = '当前连接：<span class="addr">' + esc(d.base_url) + '</span><br>' +
        '切换后连接：<span class="addr">' + esc(d.remote_base_url||'') + '</span>' +
        '<span class="pill">端口不变</span><br><span class="sub">只改连接地址，已备份的内容与设备身份不变，不会重新上传。</span>';
    } else {
      info.innerHTML = '切换后连接：<span class="addr">' + esc(d.remote_base_url||'') + '</span>';
    }
    $('btnApply').disabled = !d.ready || d.remote_active;
    $('btnApply').textContent = d.remote_active ? '已在远程地址' : '切换到远程地址';
  } else {
    card.classList.add('hidden');
  }
}

function renderQR(d){
  var card = $('qrCard');
  if (d.remote_active) {
    card.classList.remove('hidden');
    $('qrImg').src = '/api/remote/qr';
    $('qrText').textContent = d.base_url || '';
    $('btnRevert').classList.remove('hidden');
  } else if (d.status === 'ready' && d.ready && d.remote_base_url) {
    // 未切换也先给二维码预览（内容与展示地址一致）。
    card.classList.remove('hidden');
    $('qrImg').src = '/api/remote/qr';
    $('qrText').textContent = d.remote_base_url;
    $('btnRevert').classList.add('hidden');
  } else {
    card.classList.add('hidden');
  }
}

function esc(s){ var d=document.createElement('div'); d.textContent=s==null?'':String(s); return d.innerHTML; }

function loadStatus(){
  $('btnDetect').disabled = true;
  fetch('/api/remote/status').then(function(r){ return r.json(); }).then(function(d){
    $('btnDetect').disabled = false;
    if (!d.ok) { setMsg('msg1', d.message || '检测失败。', false); return; }
    renderState(d);
    renderSwitch(d);
    renderQR(d);
  }).catch(function(e){
    $('btnDetect').disabled = false;
    setMsg('msg1', '请求失败：' + e, false);
  });
}

$('btnDetect').onclick = loadStatus;

$('btnApply').onclick = function(){
  var btn = this; btn.disabled = true;
  setMsg('msg2', '正在检测并切换…', true);
  fetch('/api/remote/apply', {method:'POST', headers:{'Content-Type':'application/json'}, body:'{}'})
  .then(function(r){ return r.json(); })
  .then(function(d){
    btn.disabled = false;
    if (d.ok) {
      setMsg('msg2', '完成！连接地址已切换为远程地址，同步已自动重载；手机扫下方二维码即可连接。', true);
      loadStatus();
    } else {
      setMsg('msg2', d.message || '切换失败。', false);
    }
  })
  .catch(function(e){ btn.disabled=false; setMsg('msg2','请求失败：'+e, false); });
};

$('btnRevert').onclick = function(){
  var btn = this; btn.disabled = true;
  setMsg('msg3', '正在切回局域网地址…', true);
  fetch('/api/remote/revert', {method:'POST', headers:{'Content-Type':'application/json'}, body:'{}'})
  .then(function(r){ return r.json(); })
  .then(function(d){
    btn.disabled = false;
    if (d.ok) {
      setMsg('msg3', '已切回局域网地址：' + (d.base_url||'') + '。同步已自动重载。', true);
      loadStatus();
    } else {
      setMsg('msg3', d.message || '切回失败。', false);
    }
  })
  .catch(function(e){ btn.disabled=false; setMsg('msg3','请求失败：'+e, false); });
};

loadStatus();
</script>
</body>
</html>
`
