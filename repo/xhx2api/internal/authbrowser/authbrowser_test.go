package authbrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/captcha"
)

func TestCallbackCapture(t *testing.T) {
	c := &callbackCapture{}
	c.note("https://xiaohuanxiong.com/api/web/llm/v2/chat")
	if _, ok := c.result(); ok {
		t.Fatal("普通 URL 不应被当成回调")
	}
	c.note("https://xhx2api.1task.cn/auth/callback?code=ac_1&state=st_1")
	res, ok := c.result()
	if !ok || res.Code != "ac_1" || res.State != "st_1" {
		t.Fatalf("http 回调解析不对: %+v ok=%v", res, ok)
	}
	// 先到先得：后续回调不覆盖。
	c.note("office-raccoon://auth/callback?code=ac_2")
	if res, _ := c.result(); res.Code != "ac_1" {
		t.Fatalf("已有 code 不应被覆盖: %+v", res)
	}

	c2 := &callbackCapture{}
	c2.note("office-raccoon://auth/callback?code=ac_9")
	if res, ok := c2.result(); !ok || res.Code != "ac_9" || res.State != "" {
		t.Fatalf("office-raccoon 回调解析不对: %+v ok=%v", res, ok)
	}
}

const mockAuthorizePage = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>客户端授权</title>
<style>
.track { position: fixed; left: 100px; top: 200px; width: 320px; height: 40px; background: #d0d3da; }
.slider { position: fixed; left: 100px; top: 200px; width: 40px; height: 40px; background: #e35d2f; cursor: grab; }
#sliderWrap { display: none; }
#status { margin-top: 80px; }
</style></head>
<body>
<h1>授权 商汤小浣熊客户端</h1>
<p>此应用希望使用你的账号登录。请确认当前账号后继续。</p>
<button id="confirm">确认授权</button>
<div id="status"></div>
<div id="sliderWrap">
  <div class="track aliyunCaptcha-sliding-text-box"></div>
  <div id="aliyunCaptcha-sliding-slider" class="aliyunCaptcha-sliding-slider slider"></div>
</div>
<script>
document.getElementById('confirm').addEventListener('click', () => {
  document.getElementById('status').textContent = '正在授权...';
  setTimeout(() => { document.getElementById('sliderWrap').style.display = 'block'; }, 200);
});
const slider = document.getElementById('aliyunCaptcha-sliding-slider');
let down = false, startX = 0;
slider.addEventListener('mousedown', e => { down = true; startX = e.clientX; e.preventDefault(); });
document.addEventListener('mousemove', e => {
  if (!down) return;
  const left = Math.max(100, Math.min(380, 100 + (e.clientX - startX)));
  slider.style.left = left + 'px';
  if (left >= 376) { down = false; window.location.href = '/auth/callback?code=ac_local_001&state=state-abc'; }
});
document.addEventListener('mouseup', () => { down = false; });
</script>
</body></html>`

const mockNeedLoginPage = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>客户端授权</title></head>
<body>
<h1>授权 商汤小浣熊客户端</h1>
<p>此应用希望使用你的账号登录。请确认当前账号后继续。</p>
<p>请先登录，再确认是否授权此应用。</p>
<button id="login">登录并继续</button>
</body></html>`

// requireChrome 决定是否跑真实 Chrome 测试：本机有 Chrome 就跑；CI（GitHub runner）
// 上 Chrome 冷启动常超过 chromedp 的 20 秒 ws 超时导致误报（2026-12-16 实测两个用例
// 各卡 20s 失败），默认跳过，需要时设 XHX_BROWSER_TESTS=1 强制运行。
func requireChrome(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") != "" && os.Getenv("XHX_BROWSER_TESTS") != "1" {
		t.Skip("CI 上默认跳过真实 Chrome 测试（设 XHX_BROWSER_TESTS=1 强制运行）")
	}
	if _, err := captcha.FindChrome(""); err != nil {
		t.Skip("本机没有 Chrome，跳过真实浏览器自动化测试")
	}
}

// TestAutoAuthorizeLocalPage 用真实 Chrome 跑本地模拟授权页（无 Chrome 的环境自动跳过）：
// 校验 xhx_token cookie 被带上 → 等「确认授权」→ 点击 → 等滑块 → 人类轨迹拖过 →
// 捕获回调 URL 里的 code/state。
func TestAutoAuthorizeLocalPage(t *testing.T) {
	requireChrome(t)
	var cookieSeen atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/code/authorize":
			if strings.Contains(r.Header.Get("Cookie"), "xhx_token=test-token") {
				cookieSeen.Store(true)
			} else {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(mockNeedLoginPage))
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mockAuthorizePage))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := Run(ctx, Options{
		AuthorizeURL: srv.URL + "/code/authorize?login_source=desktop&appname=test",
		Token:        "test-token",
		Origin:       srv.URL,
		Timeout:      45 * time.Second,
	})
	if err != nil {
		t.Fatalf("自动授权失败: %v", err)
	}
	if !cookieSeen.Load() {
		t.Fatal("授权页请求没有带 xhx_token cookie")
	}
	if res.Code != "ac_local_001" || res.State != "state-abc" {
		t.Fatalf("结果不对: %+v", res)
	}
	if !strings.Contains(res.CallbackURL, "/auth/callback?code=ac_local_001") {
		t.Fatalf("回调 URL 不对: %q", res.CallbackURL)
	}
}

// TestAutoAuthorizeNeedLogin：cookie 不被接受时授权页显示「请先登录 / 登录并继续」，
// 应在等待按钮阶段快速报错（转人工），而不是卡到超时。
func TestAutoAuthorizeNeedLogin(t *testing.T) {
	requireChrome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(mockNeedLoginPage))
	}))
	defer srv.Close()

	start := time.Now()
	_, err := Run(context.Background(), Options{
		AuthorizeURL: srv.URL + "/code/authorize",
		Token:        "bad-token",
		Origin:       srv.URL,
		Timeout:      20 * time.Second,
	})
	if err == nil {
		t.Fatal("未登录页应报错")
	}
	if !strings.Contains(err.Error(), "需要登录") {
		t.Fatalf("错误文案应提示需要登录，实得: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("未登录页应快速失败，实际耗时 %v", elapsed)
	}
}
