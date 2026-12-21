// harness.go 人工过验证用的页面脚本：与 Mint 的自动拖滑块共用同一套
// 阿里云验证码 2.0 场景，但把「拖动」留给内嵌浏览器里真实的人。
//
// 为什么不能直接复用 Mint：Mint 在拿到滑块位置后自己算轨迹拖过去；遇到
// 风控升级（滑块不弹 / 票据被判无效 / 页面换成「请完成安全验证」弹层）时
// 自动轨迹不被接受，必须让用户在面板里看着画面手动过一次。这里导出三段
// 自包含 JS，由 internal/remotebrowser 的会话依次执行：
//
//	HarnessScript    注入容器 + 加载 SDK + initAliyunCaptcha（首次回调固定返回 false 逼出滑块）
//	HarnessReadyScript 轮询 SDK 是否就绪（失败时带出 __err）
//	HarnessPollScript 轮询用户是否已拖过（done=true 时把 param 放进 data）
//
// 约定：脚本里绝不把票据打印到日志；票据只经 CDP 求值回传给网关进程。
package captcha

import (
	"encoding/json"
	"fmt"
)

// HarnessScript 返回人工验证页面的初始化脚本。
//
// 页面必须是真实站点（阿里云按域名校验），默认就是 /work?lang=zh。脚本会：
//  1. 注入「点此开始安全验证」触发按钮（#capbtn）与容器（#cap）；
//  2. 加载阿里云验证码 SDK，并在 onload 后 initAliyunCaptcha；
//  3. 只有「滑块真的弹出过」之后通过的回调才被接受（__sliderSeen），其余回调一律
//     回 false 逼 SDK 弹滑块——既保证第一次无痕票据不被当成通过，也防止用户重复
//     点触发按钮时把第二次无痕票据误当通过票据（上游会判 captcha_invalid）；
//  4. 用户拖动通过后第二次回调把 captchaVerifyParam 写进 window.__param。
func HarnessScript(sceneID, prefix, scriptURL string) string {
	sceneJSON, _ := json.Marshal(orDefault(sceneID, DefaultSceneID))
	prefixJSON, _ := json.Marshal(orDefault(prefix, DefaultPrefix))
	urlJSON, _ := json.Marshal(orDefault(scriptURL, DefaultScriptURL))
	return fmt.Sprintf(`(() => {
		window.__calls = 0; window.__param = ''; window.__done = false;
		window.__err = ''; window.__sdkReady = false; window.__inited = false; window.__inst = false;
		window.__sliderSeen = false; window.__lastClickAt = 0;
		for (const id of ['capbtn', 'cap']) { const el = document.getElementById(id); if (el) el.remove(); }
		const btn = document.createElement('button');
		btn.id = 'capbtn'; btn.type = 'button'; btn.textContent = '点此开始安全验证';
		btn.style.cssText = 'position:fixed;right:16px;bottom:16px;z-index:2147483647;padding:7px 12px;border-radius:6px;border:0;background:#c2410c;color:#fff;font:600 12px/1.2 system-ui,sans-serif;cursor:pointer;opacity:.9;box-shadow:0 2px 8px rgba(0,0,0,.25)';
		document.body.appendChild(btn);
		// 用户（或网关）再次点触发按钮 = 开启新一轮验证：重置「滑块见过」标记，
		// 这样新一轮的无痕回调仍会被拒、重新弹滑块，而不是被当成通过。
		btn.addEventListener('click', () => {
			window.__lastClickAt = Date.now();
			if (!window.__done) { window.__sliderSeen = false; }
		}, true);
		const host = document.createElement('div');
		host.id = 'cap'; host.style.cssText = 'position:fixed;left:0;top:0;z-index:2147483647';
		document.body.appendChild(host);
		window.AliyunCaptchaConfig = {region: 'cn', prefix: %s};
		const s = document.createElement('script');
		s.src = %s;
		s.onload = () => {
			window.__sdkReady = true;
			try {
				window.initAliyunCaptcha({
					SceneId: %s, mode: 'popup', element: '#cap', button: '#capbtn', language: 'cn',
					slideStyle: {width: 320, height: 40},
					getInstance(instance) { window.__inst = !!instance; },
					captchaVerifyCallback(param) {
						window.__calls++;
						// 滑块没弹出过 → 这是无痕验证票据（上游必判 captcha_invalid）：
						// 回 false 让 SDK 弹滑块。只有滑块出现过之后的回调才是通过的票据。
						if (!window.__sliderSeen) {
							return Promise.resolve({captchaResult: false, bizResult: false});
						}
						window.__param = param;
						window.__done = true;
						return Promise.resolve({captchaResult: true, bizResult: true});
					},
					onBizResultCallback() {},
					onError(e) { window.__err = String(e); },
					onClose() {},
				});
				window.__inited = true;
			} catch (e) {
				window.__err = String(e);
			}
		};
		s.onerror = () => { window.__err = 'sdk_load_failed'; };
		document.head.appendChild(s);
		// 120ms 轮询滑块是否可见：滑块从弹出到用户拖完至少几百毫秒，足够打标。
		window.__sliderWatch = setInterval(() => {
			if (window.__done) { clearInterval(window.__sliderWatch); return; }
			const el = document.getElementById('aliyunCaptcha-sliding-slider') || document.querySelector('.aliyunCaptcha-sliding-slider');
			if (el) { const r = el.getBoundingClientRect(); if (r.width > 0 && r.height > 0) { window.__sliderSeen = true; } }
		}, 120);
		return true;
	})()`, prefixJSON, urlJSON, sceneJSON)
}

// HarnessReadyScript 返回验证码 SDK 是否就绪；返回对象 {ready, error}。
func HarnessReadyScript() string {
	return `(() => {
		if (window.__err) return {ready: false, error: String(window.__err)};
		return {ready: !!(window.__sdkReady && window.__inited && window.__inst), error: ''};
	})()`
}

// HarnessClickSelector 是自动点一次触发按钮的选择器（与 Mint 一样用真实
// CDP 鼠标事件点击，确保 SDK 认为是用户手势）。
const HarnessClickSelector = "#capbtn"

// HarnessPollScript 返回人工过验证状态：{done, error, notice, data}。
//
// notice 是给用户看的状态提示（只有文案变化时驱动才推给前端）：
// 滑块弹出后提示「请按住滑块拖到最右侧」；滑块关闭/未通过时提示重新点「弹出验证码」；
// 验证通过时 done=true，data.param 是 captchaVerifyParam。
func HarnessPollScript() string {
	return `(() => {
		const done = window.__done === true;
		let slider = false;
		try {
			const el = document.getElementById('aliyunCaptcha-sliding-slider') || document.querySelector('.aliyunCaptcha-sliding-slider');
			if (el) { const r = el.getBoundingClientRect(); slider = r.width > 0 && r.height > 0; }
		} catch (e) {}
		const calls = window.__calls || 0;
		const err = done ? '' : String(window.__err || '');
		let notice = '';
		if (!done) {
			if (err) {
				notice = '页面提示：' + err;
			} else if (slider) {
				notice = '滑块已弹出：请按住最右侧的滑块手柄，拖到轨道最右边';
			} else if (calls === 0) {
				notice = '等待验证码组件响应…（若长时间没有滑块，请点下方「弹出验证码」）';
			} else if (Date.now() - (window.__lastClickAt || 0) < 4000) {
				notice = '正在弹出验证码…';
			} else {
				notice = '验证未完成（滑块未通过或已关闭）：请点下方「弹出验证码」或「刷新页面」重试';
			}
		}
		return {
			done,
			error: err,
			notice,
			data: done ? {param: String(window.__param || '')} : null,
		};
	})()`
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
