package captcha

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestMintLive 是联网 + 需要本机 Chrome 的手工测试（CI 默认跳过）：
//
//	XHX_CAPTCHA_LIVE=1 go test ./internal/captcha -run TestMintLive -v -count=1
//
// 只验证能否拿到通过后的 captchaVerifyParam（合法 JSON、长度正确），不消费积分。
func TestMintLive(t *testing.T) {
	if os.Getenv("XHX_CAPTCHA_LIVE") != "1" {
		t.Skip("设置 XHX_CAPTCHA_LIVE=1 才跑（需要本机 Chrome + 外网）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	param, err := Mint(ctx, Options{Timeout: 100 * time.Second})
	if err != nil {
		t.Fatalf("Mint 失败: %v", err)
	}
	if !json.Valid([]byte(param)) {
		t.Fatalf("返回值不是合法 JSON: %q", param[:min(120, len(param))])
	}
	if len(param) < 1500 {
		t.Fatalf("票据长度异常（%d 字节），像是无痕验证票据而不是滑块通过后的票据", len(param))
	}
	t.Logf("captcha param len=%d head=%s", len(param), param[:80])
}
