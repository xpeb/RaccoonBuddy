package main

import (
	"io"
	"net/http"
)

// panelShellHandler 统一面板壳：/panel/ 提供标签页切换，内嵌两个子网关面板。
//
//	/panel/                 普通访问：顶栏切换 WorkBuddy / Raccoon
//	/panel/?tab=xhx          默认选中某个标签
//	/panel/?tab=wb&embed=1   嵌入模式（隐藏顶栏，只显示指定子面板，供 App 原生标签页使用）
//	/panel/?key=xxx          把 api_key 写入同源 localStorage（两个面板共用）
func panelShellHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panel" {
			http.Redirect(w, r, "/panel/", http.StatusMovedPermanently)
			return
		}
		if r.URL.Path != "/panel/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, panelShellHTML)
	})
}

const panelShellHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>RaccoonBuddy 统一网关</title>
<style>
  :root { --bg: #0c0e14; --bar: #14171f; --line: #262c3a; --ink: #e8ebf2; --btn: #1a1e28; --btn-ink: #a8b0c2; --muted: #94a3b8; }
  @media (prefers-color-scheme: light) {
    :root { --bg: #f4f5f8; --bar: #ffffff; --line: #e2e5ec; --ink: #14171f; --btn: #f8f9fb; --btn-ink: #545c6e; --muted: #8b93a5; }
  }
  * { box-sizing: border-box; }
  html, body { margin: 0; height: 100%; background: var(--bg); color: var(--ink);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif; }
  body { display: flex; flex-direction: column; }
  #bar { height: 46px; flex: 0 0 46px; display: flex; align-items: center; gap: 8px;
    padding: 0 12px; background: var(--bar); border-bottom: 1px solid var(--line); }
  #bar .brand { font-weight: 600; font-size: 14px; margin-right: auto; white-space: nowrap; }
  #bar button { appearance: none; border: 1px solid var(--line); background: var(--btn); color: var(--btn-ink);
    border-radius: 8px; padding: 6px 12px; font-size: 13px; cursor: pointer; }
  #bar button.on { background: #2563eb; border-color: #2563eb; color: #fff; }
  #bar .hint { font-size: 11px; color: var(--muted); white-space: nowrap; }
  main { flex: 1 1 auto; min-height: 0; position: relative; }
  iframe { position: absolute; inset: 0; width: 100%; height: 100%; border: 0; background: var(--bg);
    display: none; }
  iframe.on { display: block; }
  html.embed #bar { display: none; }
  html.embed main { height: 100vh; }
  @media (max-width: 520px) { #bar .hint { display: none; } }
</style>
</head>
<body>
<header id="bar">
  <span class="brand">RaccoonBuddy 统一网关</span>
  <button type="button" data-tab="wb" class="on">WorkBuddy</button>
  <button type="button" data-tab="xhx">Raccoon</button>
  <span class="hint">API: /v1</span>
</header>
<main>
  <iframe id="f-wb" title="WorkBuddy"></iframe>
  <iframe id="f-xhx" title="Raccoon"></iframe>
</main>
<script>
(function () {
  var q = new URLSearchParams(location.search);
  var key = q.get('key') || '';
  if (key) {
    try {
      localStorage.setItem('wb2api.key', key);
      localStorage.setItem('xhx_key', key);
    } catch (e) {}
  }
  var embed = q.get('embed') === '1';
  if (embed) document.documentElement.classList.add('embed');
  var tab = q.get('tab') === 'xhx' ? 'xhx' : 'wb';
  var wbFrame = document.getElementById('f-wb');
  var xhxFrame = document.getElementById('f-xhx');

  function ensureFrame(name) {
    var f = name === 'xhx' ? xhxFrame : wbFrame;
    if (f.dataset.loaded === '1') return f;
    f.dataset.loaded = '1';
    if (name === 'xhx') {
      var src = '/xhx/panel/';
      if (key) src += '?key=' + encodeURIComponent(key);
      f.src = src;
    } else {
      f.src = '/wb/panel/';
    }
    return f;
  }

  function show(name) {
    tab = name === 'xhx' ? 'xhx' : 'wb';
    var buttons = document.querySelectorAll('button[data-tab]');
    for (var i = 0; i < buttons.length; i++) {
      buttons[i].classList.toggle('on', buttons[i].getAttribute('data-tab') === tab);
    }
    wbFrame.classList.toggle('on', tab === 'wb');
    xhxFrame.classList.toggle('on', tab === 'xhx');
    ensureFrame(tab);
    try {
      var params = new URLSearchParams(location.search);
      params.set('tab', tab);
      if (embed) params.set('embed', '1');
      history.replaceState(null, '', location.pathname + '?' + params.toString());
    } catch (e) {}
  }

  var buttons = document.querySelectorAll('button[data-tab]');
  for (var i = 0; i < buttons.length; i++) {
    buttons[i].addEventListener('click', function () { show(this.getAttribute('data-tab')); });
  }
  // 宿主 App（单 WebView）通过 JS 切换标签，不重载页面。
  window.__rbShowTab = show;
  window.__rbPreload = function () { ensureFrame('wb'); ensureFrame('xhx'); };
  window.__rbReloadTab = function (name) {
    var f = name === 'xhx' ? xhxFrame : wbFrame;
    f.dataset.loaded = '';
    if (f.classList.contains('on')) ensureFrame(name);
  };
  show(tab);
})();
</script>
</body>
</html>
`
