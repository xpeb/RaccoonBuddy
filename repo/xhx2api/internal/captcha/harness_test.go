package captcha

import (
	"strings"
	"testing"
)

// TestHarnessGuardsTracelessTicket 守人工 harness 的两个防误判约定：
//  1. 回调只有在「滑块出现过」之后才接受（否则第一次无痕/重复点击的无痕票据会被
//     当成通过票据，提交上游判 captcha_invalid）；
//  2. 再次点击触发按钮要重置 __sliderSeen，新一轮验证仍走「无痕拒绝→弹滑块」；
//  3. PollScript 返回 notice 供面板显示阶段提示（让用户知道滑块已弹出/未完成）。
func TestHarnessGuardsTracelessTicket(t *testing.T) {
	script := HarnessScript("", "", "")
	for _, want := range []string{
		"window.__sliderSeen = false",
		"if (!window.__sliderSeen)",
		"captchaResult: false",
		"btn.addEventListener('click'",
		"window.__lastClickAt = Date.now()",
		"setInterval(",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("HarnessScript 缺少 %q", want)
		}
	}
	poll := HarnessPollScript()
	for _, want := range []string{"done", "notice", "param:", "滑块已弹出"} {
		if !strings.Contains(poll, want) {
			t.Errorf("HarnessPollScript 缺少 %q", want)
		}
	}
}

// TestMintGuardsTracelessTicket 守自动 Mint 的同样约定（等实例就绪 + 滑块见过才接受）。
func TestMintGuardsTracelessTicket(t *testing.T) {
	init := initJS(DefaultSceneID)
	for _, want := range []string{"window.__inst = !!instance", "window.__sliderSeen", "if (!window.__sliderSeen)"} {
		if !strings.Contains(init, want) {
			t.Errorf("initJS 缺少 %q", want)
		}
	}
	setup := setupJS(DefaultPrefix)
	for _, want := range []string{"window.__inst = false", "window.__sliderSeen = false", "setInterval("} {
		if !strings.Contains(setup, want) {
			t.Errorf("setupJS 缺少 %q", want)
		}
	}
}
