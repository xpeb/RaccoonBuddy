package upstream

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// ipRange 造 n 个互不相同的 IPv4（测试用，不要求真能绑定）。
func ipRange(n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("127.1.%d.%d", i/250+1, i%250+1)
	}
	return out
}

func TestEgressConfigEnabled(t *testing.T) {
	cases := []struct {
		name string
		cfg  EgressConfig
		want bool
	}{
		{"off", EgressConfig{Mode: "off", LocalIPs: []string{"127.0.0.2"}}, false},
		{"empty-mode", EgressConfig{LocalIPs: []string{"127.0.0.2"}}, false},
		{"local-no-ips", EgressConfig{Mode: "local"}, false},
		{"local-invalid-ips", EgressConfig{Mode: "local", LocalIPs: []string{"not-an-ip", "::1"}}, false},
		{"local-ok", EgressConfig{Mode: "local", LocalIPs: []string{"127.0.0.2", "127.0.0.3"}}, true},
		{"local-upper", EgressConfig{Mode: " LOCAL ", LocalIPs: []string{"127.0.0.2"}}, true},
	}
	for _, tc := range cases {
		if got := tc.cfg.enabled(); got != tc.want {
			t.Fatalf("%s: enabled() = %v, want %v", tc.name, got, tc.want)
		}
	}
	got := EgressConfig{Mode: "local", LocalIPs: []string{" 127.0.0.2 ", "127.0.0.2", "bad", "::1"}}.normalizedIPs()
	if len(got) != 1 || got[0] != "127.0.0.2" {
		t.Fatalf("normalizedIPs 应去重并过滤非法项，实得 %v", got)
	}
}

// 均匀：6 个账号 32 个 IP ⇒ 各占一个不同 IP；8 个账号 3 个 IP ⇒ 每 IP 差 ≤ 1。
func TestLocalEgressAssignsEvenly(t *testing.T) {
	m := newLocalEgress()
	ips := ipRange(32)
	uids := []string{"u1", "u2", "u3", "u4", "u5", "u6"}
	m.configure(EgressConfig{Mode: "local", LocalIPs: ips}, uids)

	seen := map[string]string{}
	for _, uid := range uids {
		ip := m.assignOf(uid)
		if ip == "" {
			t.Fatalf("%s 未分配出口", uid)
		}
		if prev, dup := seen[ip]; dup {
			t.Fatalf("%s 与 %s 共用出口 %s（应一账号一 IP）", uid, prev, ip)
		}
		seen[ip] = uid
	}
	// 重复对账不改绑定
	for _, uid := range uids {
		want := m.assignOf(uid)
		m.reconcile(uids)
		if got := m.assignOf(uid); got != want {
			t.Fatalf("重复 reconcile 不应移动 %s：%s -> %s", uid, want, got)
		}
	}

	// 账号多于 IP：负载差 ≤ 1
	m2 := newLocalEgress()
	smallIPs := []string{"127.1.0.1", "127.1.0.2", "127.1.0.3"}
	m2uids := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	m2.configure(EgressConfig{Mode: "local", LocalIPs: smallIPs}, m2uids)
	counts := map[string]int{}
	for _, uid := range m2uids {
		ip := m2.assignOf(uid)
		if ip == "" {
			t.Fatalf("%s 未分配出口", uid)
		}
		counts[ip]++
	}
	maxC, minC := 0, 1<<30
	for _, ip := range smallIPs {
		if counts[ip] > maxC {
			maxC = counts[ip]
		}
		if counts[ip] < minC {
			minC = counts[ip]
		}
	}
	if maxC-minC > 1 || maxC+minC == 0 {
		t.Fatalf("8 个账号 3 个 IP 应均匀分布，实得 %v", counts)
	}
}

// 粘性 + 增删：老账号不因新号加入而换出口；删除后释放绑定并给新号复用。
func TestLocalEgressStickyOnAccountChange(t *testing.T) {
	m := newLocalEgress()
	ips := []string{"127.1.0.1", "127.1.0.2", "127.1.0.3"}
	cfg := EgressConfig{Mode: "local", LocalIPs: ips}
	m.configure(cfg, []string{"u1", "u2", "u3"})
	before := map[string]string{}
	for _, uid := range []string{"u1", "u2", "u3"} {
		before[uid] = m.assignOf(uid)
	}

	// 新增 u4：老账号不动，u4 落在负载最低（此时 3 个 IP 都 1 个 → 差 1）
	m.reconcile([]string{"u1", "u2", "u3", "u4"})
	for uid, want := range before {
		if got := m.assignOf(uid); got != want {
			t.Fatalf("新增账号不应移动老账号 %s：%s -> %s", uid, want, got)
		}
	}
	if m.assignOf("u4") == "" {
		t.Fatal("新账号应拿到出口")
	}

	// 删除 u3、u4：绑定回收
	m.reconcile([]string{"u1", "u2"})
	if m.assignOf("u3") != "" || m.assignOf("u4") != "" {
		t.Fatal("已删除账号的绑定应被回收")
	}

	// 再加 u5：应复用空出来的 IP（3 个 IP 2 个号，必然落到第三个 IP）
	m.reconcile([]string{"u1", "u2", "u5"})
	used := map[string]bool{m.assignOf("u1"): true, m.assignOf("u2"): true}
	if ip := m.assignOf("u5"); ip == "" || used[ip] {
		t.Fatalf("u5 应落到空出来的 IP，实得 %q（已用 %v）", ip, used)
	}
}

// IP 池缩小后旧绑定全部失效，重分配仍应均匀。
func TestLocalEgressRebalancesOnPoolShrink(t *testing.T) {
	m := newLocalEgress()
	all := ipRange(4)
	uids := []string{"u1", "u2", "u3", "u4"}
	m.configure(EgressConfig{Mode: "local", LocalIPs: all}, uids)

	shrunk := all[:2]
	m.configure(EgressConfig{Mode: "local", LocalIPs: shrunk}, uids)
	counts := map[string]int{}
	for _, uid := range uids {
		ip := m.assignOf(uid)
		if ip != shrunk[0] && ip != shrunk[1] {
			t.Fatalf("%s 拿到已移除的 IP %q", uid, ip)
		}
		counts[ip]++
	}
	if counts[shrunk[0]] != 2 || counts[shrunk[1]] != 2 {
		t.Fatalf("4 个账号 2 个 IP 应各 2 个，实得 %v", counts)
	}
}

// 绑定落盘：重启（新 manager）后同一账号仍是同一出口。
func TestLocalEgressPersistsAssignments(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "egress.json")
	cfg := EgressConfig{Mode: "local", LocalIPs: ipRange(8), StateFile: stateFile}
	uids := []string{"u1", "u2", "u3"}
	m := newLocalEgress()
	m.configure(cfg, uids)

	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("绑定应落盘到 %s: %v", stateFile, err)
	}
	raw, _ := os.ReadFile(stateFile)
	for _, uid := range uids {
		if !strings.Contains(string(raw), uid) {
			t.Fatalf("state 文件缺 %s: %s", uid, raw)
		}
	}

	want := map[string]string{}
	for _, uid := range uids {
		want[uid] = m.assignOf(uid)
	}
	// 模拟重启：新的 manager，传入不同顺序的 uid 列表
	m2 := newLocalEgress()
	m2.configure(cfg, []string{"u3", "u1", "u2"})
	for uid, ip := range want {
		if got := m2.assignOf(uid); got != ip {
			t.Fatalf("重启后 %s 出口变了：%s -> %s", uid, ip, got)
		}
	}
}

// 绑源地址：请求真的从绑定 IP 发出（服务端看到的对端地址就是它）。
//
// 用 127.0.0.2（loopback 段）而不是公网地址：测试机不一定有公网附加 IP，
// 但 Linux/macOS 的 loopback 都覆盖 127.0.0.0/8，可作为「指定源地址」的证据。
func TestLocalEgressBindsLocalAddr(t *testing.T) {
	// macOS 默认只允许绑 127.0.0.1（loopback 段其余地址绑定报 EADDRNOTAVAIL）；
	// Linux（CI）整段 loopback 都可绑。没有额外地址就跳过——「LocalAddr 生效」
	// 另由 TestLocalEgressDialFailureFallsBackToDirect 用不可绑地址间接验证。
	bindIP := ""
	for _, cand := range []string{"127.0.0.2", "127.0.0.3"} {
		if ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP(cand), Port: 0}); err == nil {
			ln.Close()
			bindIP = cand
			break
		}
	}
	if bindIP == "" {
		t.Skip("本机没有可用的额外 loopback IPv4 地址，跳过绑定 IP 断言")
	}
	peerCh := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil {
			peerCh <- host
		}
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}))
	defer srv.Close()

	c := New()
	c.SetEgress(EgressConfig{Mode: "local", LocalIPs: []string{bindIP}}, []string{"7001"})
	a := &auth.Auth{Data: auth.Data{UID: "7001", AccessToken: "t"}}
	if _, err := c.doJSON(context.Background(), a, http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
		t.Fatalf("经绑定 IP 请求失败: %v", err)
	}
	select {
	case peer := <-peerCh:
		if peer != bindIP {
			t.Fatalf("服务端看到的对端 = %q，应为绑定 IP %s", peer, bindIP)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("请求没有到达测试服务端")
	}
}

// 绑定源地址失败不能算账号的错：应按 gateway 回落直连（而不是判 server 罚号）。
func TestLocalEgressDialFailureFallsBackToDirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}))
	defer srv.Close()

	c := New()
	// 192.0.2.0/24 是 TEST-NET-1，本机网卡上没有这个地址 ⇒ bind 必然失败
	c.SetEgress(EgressConfig{Mode: "local", LocalIPs: []string{"192.0.2.1"}}, []string{"7002"})
	a := &auth.Auth{Data: auth.Data{UID: "7002", AccessToken: "t"}}
	if _, err := c.doJSON(context.Background(), a, http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
		t.Fatalf("绑定失败应回落直连而不是直接失败: %v", err)
	}
}

// 本地出口生效时优先于 SOCKS5 代理（一个请求只能从一个源地址出去）。
func TestLocalEgressTakesPriorityOverProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}))
	defer srv.Close()
	addr, rec := startSOCKS5(t)

	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:  true,
		Template: "socks5h://u-{account}:pw@" + addr,
		Scope:    ProxyScopeAll,
	})
	c.SetEgress(EgressConfig{Mode: "local", LocalIPs: []string{"127.0.0.2"}}, []string{"7003"})
	a := &auth.Auth{Data: auth.Data{UID: "7003", AccessToken: "t"}}
	if _, err := c.doJSON(context.Background(), a, http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	if _, dials := rec.snapshot(); dials != 0 {
		t.Fatalf("本地出口生效时不应再走 SOCKS5 代理，实际拨号 %d 次", dials)
	}
}

// 出口展示方法（EgressIP / ProxySource / ProxyRoute）在本地模式下直接给绑定 IP。
func TestEgressRouteAndIP(t *testing.T) {
	c := New()
	if c.ProxyEnabled() {
		t.Fatal("未配置任何出口时 ProxyEnabled 应为 false")
	}
	c.SetEgress(EgressConfig{Mode: "local", LocalIPs: []string{"127.0.0.2", "127.0.0.3"}}, []string{"u1"})
	if !c.ProxyEnabled() || !c.EgressActive() {
		t.Fatal("egress local 生效后应报告已启用")
	}
	ip := c.EgressIP(context.Background(), "u1")
	if ip != "127.0.0.2" && ip != "127.0.0.3" {
		t.Fatalf("EgressIP = %q，应为池内 IP", ip)
	}
	if got := c.ProxySource("u1"); got != "local:"+ip {
		t.Fatalf("ProxySource = %q，应为 local:%s", got, ip)
	}
	route := c.ProxyRoute(context.Background(), "u1")
	if !strings.Contains(route, "来源=local:"+ip) || !strings.Contains(route, "出口="+ip) {
		t.Fatalf("ProxyRoute 没带上绑定出口: %s", route)
	}
	// 关闭后回到未启用（并清掉绑定）
	c.SetEgress(EgressConfig{Mode: "off", LocalIPs: []string{"127.0.0.2"}}, []string{"u1"})
	if c.ProxyEnabled() {
		t.Fatal("关掉后 ProxyEnabled 应为 false")
	}
}

// EgressIPFast 只读已知出口：本地模式给绑定 IP，未配置出口时为空，
// 且不能因为查一次出口去发探测请求（请求路径上的埋点靠它）。
func TestEgressIPFastIsReadOnly(t *testing.T) {
	c := New()
	if got := c.EgressIPFast("u1"); got != "" {
		t.Fatalf("未配置出口时 EgressIPFast = %q，应为空", got)
	}
	c.SetEgress(EgressConfig{Mode: "local", LocalIPs: []string{"127.0.0.2", "127.0.0.3"}}, []string{"u1"})
	want := c.EgressIP(context.Background(), "u1")
	if got := c.EgressIPFast("u1"); got != want || got == "" {
		t.Fatalf("EgressIPFast = %q，应为已绑定出口 %q", got, want)
	}
	if got := c.EgressIPFast(""); got != "" {
		t.Fatalf("空 uid 应返回空，实得 %q", got)
	}
	// 未绑定过的 uid 只读返回空，不现场分配也不落盘。
	if got := c.EgressIPFast("nobody"); got != "" {
		t.Fatalf("未绑定 uid 应返回空，实得 %q", got)
	}
	// 代理模式且尚未探测：只读返回空，不触发同步回显探测。
	c2 := New()
	c2.SetProxy(ProxyConfig{Enabled: true, Template: "socks5h://u-{account}:pw@127.0.0.1:1", Scope: ProxyScopeAll})
	if got := c2.EgressIPFast("u1"); got != "" {
		t.Fatalf("代理未探测时 EgressIPFast = %q，应为空", got)
	}
}
