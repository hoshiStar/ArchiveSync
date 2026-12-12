package web

// pageHTML 是本地设置页（3 步向导）的单文件页面：无外部资源，
// 与服务端只通过下面的 JSON 接口交互。文案遵循任务卡术语表：
// 只用「备份 / 同步中 / 待同步 / 有问题 / 检查点 / 已固定 / 接力 / 恢复 / 撤销」。
const pageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ArchiveSync 设置</title>
<style>
:root { --line:#d8dde5; --ink:#1d2430; --sub:#5b6575; --ok:#1a7f4f; --bad:#b3382c; }
* { box-sizing:border-box; }
body { font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif; color:var(--ink);
       background:#f4f6f9; margin:0; }
.wrap { max-width:720px; margin:0 auto; padding:24px 16px 64px; }
h1 { font-size:20px; margin:8px 0 4px; }
.sub { color:var(--sub); font-size:13px; margin-bottom:16px; }
.card { background:#fff; border:1px solid var(--line); border-radius:10px; padding:16px; margin-bottom:14px; }
.card h2 { font-size:15px; margin:0 0 10px; }
.card h2 .step { color:var(--sub); font-weight:normal; margin-right:6px; }
.row { margin:10px 0; }
label { display:block; font-size:13px; color:var(--sub); margin-bottom:4px; }
input[type=text], input[type=password], select {
  width:100%; padding:8px 10px; border:1px solid var(--line); border-radius:8px; font-size:14px; }
button { background:#2456c8; color:#fff; border:0; border-radius:8px; padding:8px 16px;
         font-size:14px; cursor:pointer; }
button:disabled { opacity:.5; cursor:default; }
button.ghost { background:#eef1f6; color:var(--ink); }
.msg { font-size:13px; margin-top:8px; white-space:pre-wrap; }
.msg.ok { color:var(--ok); } .msg.bad { color:var(--bad); }
.cand { display:flex; gap:8px; align-items:flex-start; padding:8px 0; border-bottom:1px dashed var(--line); }
.cand:last-child { border-bottom:0; }
.cand input { margin-top:4px; }
.cand .meta { font-size:12px; color:var(--sub); }
.pill { display:inline-block; font-size:11px; border:1px solid var(--line); border-radius:999px;
        padding:1px 8px; color:var(--sub); margin-left:6px; }
a { color:#2456c8; }
.state { font-size:13px; padding:10px 12px; border-radius:8px; margin-bottom:14px; }
.state.ok { background:#e8f4ee; color:var(--ok); }
.state.bad { background:#fdecea; color:var(--bad); }
table { width:100%; border-collapse:collapse; font-size:13px; }
td, th { text-align:left; padding:6px 8px; border-bottom:1px solid var(--line); }
.hidden { display:none; }
</style>
</head>
<body>
<div class="wrap">
  <h1>ArchiveSync 设置</h1>
  <div class="sub">首次使用只需三步：连接服务器 → 选择游戏存档 → 开始备份。全程不需要手写 JSON 或填写目录编号。
    出门在外想连回来？<a href="/remote">设置远程访问</a>。</div>

  <div id="stateBanner" class="state hidden"></div>

  <div class="card" id="step1">
    <h2><span class="step">第 1 步</span>连接服务器</h2>
    <div class="row"><label>服务器地址（如 https://192.168.1.10 或 https://sync.example.com）</label>
      <input type="text" id="baseURL" placeholder="https://sync.example.com"></div>
    <div class="row"><label>8 位配对码（在服务端「生成配对码」处获取，只能用一次）</label>
      <input type="text" id="code" placeholder="00000000" maxlength="8" inputmode="numeric"></div>
    <button id="btnConnect">连接测试与配对</button>
    <div id="msg1" class="msg"></div>
  </div>

  <div class="card" id="step2">
    <h2><span class="step">第 2 步</span>选择要备份的目录</h2>
    <button id="btnScan" class="ghost">扫描本机游戏存档</button>
    <div id="cands" class="row"></div>
    <div class="row"><label>没有找到？手动选择目录（会照常备份，不会被扫描结果覆盖）</label>
      <input type="text" id="manualDir" placeholder="/Users/xxx/Saves/MyGame"></div>
    <button id="btnAddManual" class="ghost">添加目录</button>
    <div id="manualList" class="row"></div>
  </div>

  <div class="card" id="step3">
    <h2><span class="step">第 3 步</span>确认备份方式</h2>
    <div class="row"><label>保留策略</label>
      <select id="retention">
        <option value="tiered" selected>分层保留（推荐：最近的 20 个版本 + 每 10 分钟 / 每小时 / 每天各留检查点）</option>
        <option value="count">固定保留 5 个版本（适合普通文档）</option>
      </select></div>
    <div class="row"><label>游戏运行时暂停的进程名（逗号分隔，如 eldenring.exe,Stardew Valley.exe）</label>
      <input type="text" id="pauseNames" placeholder="可选"></div>
    <div class="row"><label><input type="checkbox" id="autostart"> 开机自动启动托盘（默认关闭）</label>
      <div id="autostartState" class="sub" style="margin:4px 0 0 24px;"></div></div>
    <button id="btnSubmit">开始备份</button>
    <div id="msg3" class="msg"></div>
  </div>

  <div class="card" id="current">
    <h2>当前配置</h2>
    <div id="curBody" class="sub">加载中…</div>
  </div>
</div>

<script>
var manualDirs = [];
var $ = function(id){ return document.getElementById(id); };
function setMsg(id, text, ok){ var el=$(id); el.textContent=text; el.className='msg '+(ok?'ok':'bad'); }

function loadState(){
  fetch('/api/state').then(function(r){ return r.json(); }).then(function(d){
    var b = $('stateBanner');
    if (!d.config_ok) {
      b.textContent = '配置文件有问题：' + (d.config_error||'') + '。托盘已降级运行；请用下方向导完成一次「开始备份」即可修复。';
      b.className = 'state bad';
    } else {
      b.textContent = '配置正常：已连接 ' + (d.base_url||'') + '，共 ' + ((d.targets||[]).length) + ' 个备份目标。';
      b.className = 'state ok';
    }
    b.classList.remove('hidden');
    $('autostart').checked = !!d.autostart;
    renderAutostart(d.autostart_status);
    renderCurrent(d);
  });
}

// renderAutostart 回显开机自启的系统注册状态：已注册 / 未注册 / 失败原因。
// 服务端未注入同步器（autostart_status 缺失）时不显示。
function renderAutostart(st){
  var el = $('autostartState');
  if (!st) { el.textContent = ''; return; }
  if (!st.supported) { el.textContent = '当前平台不支持开机自启。'; return; }
  var text;
  if (st.error) {
    text = '注册失败：' + st.error + '（只影响开机自启，不影响托盘与备份）';
  } else if (st.registered) {
    text = '已注册：登录系统后会自动启动托盘。';
  } else {
    text = '未注册：需要手动打开托盘。';
  }
  el.textContent = text;
}

function humanBytes(n){
  n = Number(n)||0;
  if (n < 1024) return n + ' B';
  var units = ['KB','MB','GB','TB'], v = n, i = -1;
  do { v /= 1024; i++; } while (v >= 1024 && i < units.length-1);
  return v.toFixed(1) + ' ' + units[i];
}

function targetAction(id, action, btn){
  btn.disabled = true;
  fetch('/api/targets/' + encodeURIComponent(id) + '/' + action, {method:'POST'})
    .then(function(r){ return r.json().then(function(d){ return {status:r.status, d:d}; }); })
    .then(function(o){
      if (o.status === 409) {
        var b = o.d.blocking||{};
        alert(o.d.message || ('这个文件夹里还有 ' + (b.objects||0) + ' 个文件、' + (b.child_folders||0) + ' 个子文件夹。请先删除或清空它们。'));
        btn.disabled = false; return;
      }
      if (o.status >= 400) { alert(o.d.error || o.d.message || '操作失败'); btn.disabled = false; return; }
      location.reload();
    })
    .catch(function(e){ alert('请求失败：' + e); btn.disabled = false; });
}

function renderCurrent(d){
  var html = '';
  if (!d.config_ok) { html = '<span>配置损坏，尚未修复。</span>'; }
  else {
    var rows = (d.targets||[]).map(function(t){
      var acts = '';
      if (t.can_pause) acts += '<button class="ghost" data-act="' + (t.paused?'resume':'pause') +
        '" onclick="targetAction(' + JSON.stringify(t.id) + ',' + JSON.stringify(t.paused?'resume':'pause') + ',this)">' +
        (t.paused?'恢复':'暂停') + '</button> ';
      if (t.can_release) acts += '<button class="ghost" onclick="targetAction(' + JSON.stringify(t.id) + ',\'release\',this)">清理本机副本</button> ';
      if (t.can_restore) acts += '<button class="ghost" onclick="targetAction(' + JSON.stringify(t.id) + ',\'restore\',this)">重新同步</button> ';
      if (t.can_delete) acts += '<button class="ghost" onclick="targetAction(' + JSON.stringify(t.id) + ',\'delete\',this)">删除云端目录</button> ';
      if (t.can_remove) acts += '<button class="ghost" onclick="targetAction(' + JSON.stringify(t.id) + ',\'remove\',this)">停止同步此目录</button>';
      return '<tr><td>' + esc(t.local_path) + '</td><td>' + esc(t.remote_logical_path) + '</td><td>' +
        (t.retention==='tiered' ? '分层' : '固定 5 版') + '</td><td>' +
        (t.paused ? '已暂停' : '同步中') + '</td><td>' +
        humanBytes(t.local_usage_bytes) + '（' + (t.local_file_count||0) + ' 个文件）</td><td>' + acts + '</td></tr>';
    }).join('');
    html += '<table><tr><th>本机目录</th><th>远端位置</th><th>保留策略</th><th>状态</th><th>本机占用</th><th>操作</th></tr>' + rows + '</table>';
  }
  $('curBody').innerHTML = html;
}

function esc(s){ var d=document.createElement('div'); d.textContent=s==null?'':String(s); return d.innerHTML; }

$('btnConnect').onclick = function(){
  var btn = this; btn.disabled = true;
  setMsg('msg1', '正在连接…', true);
  fetch('/api/connect', {method:'POST', headers:{'Content-Type':'application/json'},
    body: JSON.stringify({base_url: $('baseURL').value, code: $('code').value.trim()})})
  .then(function(r){ return r.json(); })
  .then(function(d){
    btn.disabled = false;
    if (d.ok) {
      setMsg('msg1', '已连接，设备「' + ((d.device&&d.device.name)||'本机') + '」配对成功。', true);
    } else {
      var why = {unreachable:'服务器不可达（检查地址与网络）', cert:'证书未信任（先在系统里信任服务端证书）',
                 auth:'配对码不对或已过期（服务端重新生成一个）', server:'服务端出错（稍后再试）'}[d.reason] || '';
      setMsg('msg1', (d.message||'连接失败') + (why ? '\n（' + why + '）' : ''), false);
    }
  })
  .catch(function(e){ btn.disabled=false; setMsg('msg1','请求失败：'+e, false); });
};

$('btnScan').onclick = function(){
  var btn = this; btn.disabled = true;
  $('cands').innerHTML = '<div class="sub">正在扫描…（只读本机常见目录，不联网）</div>';
  fetch('/api/scan', {method:'POST'}).then(function(r){ return r.json(); }).then(function(d){
    btn.disabled = false;
    if (!d.ok) { $('cands').innerHTML = '<div class="msg bad">'+esc(d.message||'扫描失败')+'</div>'; return; }
    var list = d.candidates || [];
    if (!list.length) { $('cands').innerHTML = '<div class="sub">没有发现常见游戏的存档目录；请用下方的手动选择。</div>'; return; }
    var html = '';
    list.forEach(function(c, i){
      html += '<div class="cand"><input type="checkbox" data-idx="'+i+'" checked>'
        + '<div><div>' + esc(c.name||c.local_path)
        + '<span class="pill">' + (c.confidence==='high'?'已找到存档':'目录存在') + '</span></div>'
        + '<div class="meta">' + esc(c.local_path) + '</div></div></div>';
    });
    $('cands').innerHTML = html;
    $('cands').dataset.raw = JSON.stringify(list);
  }).catch(function(e){ btn.disabled=false; $('cands').innerHTML='<div class="msg bad">'+e+'</div>'; });
};

$('btnAddManual').onclick = function(){
  var v = $('manualDir').value.trim();
  if (!v) return;
  if (manualDirs.indexOf(v) >= 0) { setMsg('msg3', '该目录已在列表里。', false); return; }
  manualDirs.push(v);
  $('manualDir').value = '';
  renderManual();
};

function renderManual(){
  var html = '';
  manualDirs.forEach(function(p, i){
    html += '<div class="cand"><input type="checkbox" data-manual="'+i+'" checked>'
      + '<div><div>' + esc(p.split('/').pop()||p) + '<span class="pill">手动添加</span></div>'
      + '<div class="meta">' + esc(p) + '</div></div></div>';
  });
  $('manualList').innerHTML = html;
}

$('btnSubmit').onclick = function(){
  var btn = this; btn.disabled = true;
  setMsg('msg3', '正在创建远端目录并写入配置…', true);
  var checked = document.querySelectorAll('#cands input:checked');
  var raw = [];
  try { raw = JSON.parse($('cands').dataset.raw || '[]'); } catch(e) {}
  var cands = [];
  checked.forEach(function(cb){ if (raw[cb.dataset.idx]) cands.push(raw[cb.dataset.idx]); });
  var keeps = document.querySelectorAll('#manualList input:checked');
  var manual = [];
  keeps.forEach(function(cb){ manual.push(manualDirs[cb.dataset.manual]); });
  if (!cands.length && !manual.length) {
    btn.disabled = false;
    setMsg('msg3', '至少要选择一个目录（勾选候选，或手动添加）。', false);
    return;
  }
  var pause = $('pauseNames').value.split(',').map(function(s){ return s.trim(); }).filter(Boolean);
  fetch('/api/submit', {method:'POST', headers:{'Content-Type':'application/json'},
    body: JSON.stringify({candidates: cands, manual_dirs: manual,
      retention: $('retention').value, pause_names: pause, autostart: $('autostart').checked})})
  .then(function(r){ return r.json(); })
  .then(function(d){
    btn.disabled = false;
    if (d.ok) {
      setMsg('msg3', '完成！配置已写入。托盘会在下一轮自动开始备份；可以关闭此页面。', true);
      renderAutostart(d.autostart_status);
      loadState();
    } else {
      setMsg('msg3', d.message || '提交失败。', false);
    }
  })
  .catch(function(e){ btn.disabled=false; setMsg('msg3','请求失败：'+e, false); });
};

loadState();
</script>
</body>
</html>
`
