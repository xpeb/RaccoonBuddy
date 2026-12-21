package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestClientIP 守「入口 IP 不可被客户端伪造」。
//
// 生产入口是本机 nginx（X-Real-IP 用 $remote_addr 覆盖写、X-Forwarded-For 是
// $proxy_add_x_forwarded_for 追加链）：只能采信反代写入的那一跳，不能把客户端
// 自带的第一段当成入口 IP，也不能在直连时相信任何转发头。
func TestClientIP(t *testing.T) {
	cases := []struct {
		name   string
		remote string
		real   string
		xff    string
		want   string
	}{
		{"可信反代: X-Real-IP 优先于伪造的 XFF 第一段", "127.0.0.1:5555", "203.0.113.9", "6.6.6.6, 203.0.113.9", "203.0.113.9"},
		{"可信反代: 没有 X-Real-IP 时取 XFF 末段", "127.0.0.1:5555", "", "6.6.6.6, 198.51.100.7, 203.0.113.9", "203.0.113.9"},
		{"可信反代: 非法 X-Real-IP 忽略并回落 XFF", "127.0.0.1:5555", "not-an-ip", "6.6.6.6, 203.0.113.9", "203.0.113.9"},
		{"可信反代: 头全非法时回落对端", "127.0.0.1:5555", "999.1.1.1", "garbage,", "127.0.0.1"},
		{"可信反代: IPv6 回环", "[::1]:5555", "", "2001:db8::1", "2001:db8::1"},
		{"可信反代: 私网反代", "10.0.0.5:5555", "", "203.0.113.9", "203.0.113.9"},
		{"直连公网对端: 忽略伪造头", "203.0.113.50:5555", "1.2.3.4", "6.6.6.6", "203.0.113.50"},
		{"对端没有端口也能取", "127.0.0.1", "", "", "127.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			r.RemoteAddr = tc.remote
			if tc.real != "" {
				r.Header.Set("X-Real-IP", tc.real)
			}
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if got := clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q，期望 %q", got, tc.want)
			}
		})
	}
}
