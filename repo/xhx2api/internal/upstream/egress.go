// 按账号绑定本机公网 IP 的本地出口（local egress）。
//
// 对齐 ips 出口机（ips-1..4）上 todayai2api/phanthy2api 的做法：一个账号固定
// 一个本机公网 IP，出站时用 net.Dialer.LocalAddr 把源地址钉死在这个 IP 上，
// 账号按最小负载均匀铺到 IP 池里。相比共享 SOCKS5 代理池，本机绑定没有
// 「供应商没开通某个用户名」这种外部故障面，也天然把「同一出口打多个号」
// 的识别面收敛回单账号。
//
// 分配是粘性的：已有绑定保留，新账号交给当前账号数最少的 IP；账号被移除时
// 释放名额，并在负载差 > 1 时做最小重平衡。绑定结果落盘（state 同目录的
// egress.json），重启后保持同一账号同一出口——换出口本身就可能触发上游风控。
package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// EgressConfig 是本地多 IP 出口配置（对应 config.json 的 upstream.egress）。
type EgressConfig struct {
	// Mode: "local" 启用；"" 或 "off" 关闭。
	Mode string
	// LocalIPs 本机公网 IP 池（按最少负载均匀分配给账号）。
	LocalIPs []string
	// IdentitySource 账号身份来源；目前只支持 uid（空 = uid）。
	IdentitySource string
	// StateFile 绑定落盘路径（空 = 不落盘，重启后重新分配）。
	StateFile string
}

// normalizedIPs 过滤非法 IPv4 并去重，保留配置顺序。
func (c EgressConfig) normalizedIPs() []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(c.LocalIPs))
	for _, raw := range c.LocalIPs {
		ip := parseIPv4(strings.TrimSpace(raw))
		if ip == nil {
			continue
		}
		s := ip.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// enabled 报告这份配置是否该启用本地多 IP 出口。
//
// mode=local 但 IP 池为空（或全是非法地址）不启用：面板把 IP 清空是想「先关掉」，
// 这里静默回落原有出口而不是让整站起不来。
func (c EgressConfig) enabled() bool {
	if strings.ToLower(strings.TrimSpace(c.Mode)) != "local" {
		return false
	}
	return len(c.normalizedIPs()) > 0
}

// parseIPv4 解析 IPv4 地址（None = 非法或 IPv6）。
func parseIPv4(s string) net.IP {
	ip := net.ParseIP(s)
	if ip == nil {
		return nil
	}
	return ip.To4()
}

// egressState 是 egress.json 的顶层形状。
type egressState struct {
	SavedAt time.Time         `json:"saved_at"`
	Assign  map[string]string `json:"assign"`
}

// localEgress 持有绑定表、负载计数与每账号的 transport。
//
// transport 必须按账号分开：源地址是拨号阶段（LocalAddr）决定的，而
// http.Transport 的连接池会复用连接，不能跨账号共享，否则第二个账号会
// 搭上第一个账号的连接、出口串号。
type localEgress struct {
	mu       sync.Mutex
	cfg      EgressConfig
	ips      []string
	ipSet    map[string]bool
	assign   map[string]string
	counts   map[string]int
	trs      map[string]*http.Transport
	cursor   int
	active   bool
	restored bool
	dirty    bool
}

func newLocalEgress() *localEgress {
	return &localEgress{
		assign: map[string]string{},
		counts: map[string]int{},
		trs:    map[string]*http.Transport{},
	}
}

// configure 热更新本地出口配置并做一次账号对齐。
//
// IP 池变化或开关切换时清空全部 transport 缓存：旧连接绑的是旧源地址，
// 留着继续用等于「改了配置没生效」。池没变时保留已有绑定（粘性）。
func (m *localEgress) configure(cfg EgressConfig, uids []string) {
	ips := cfg.normalizedIPs()
	active := cfg.enabled()

	m.mu.Lock()
	defer m.mu.Unlock()

	poolChanged := !equalStrings(m.ips, ips)
	if poolChanged || m.active != active {
		m.trs = map[string]*http.Transport{}
		m.cursor = 0
	}
	m.cfg = cfg
	m.ips = ips
	m.ipSet = make(map[string]bool, len(ips))
	for _, ip := range ips {
		m.ipSet[ip] = true
	}
	m.active = active
	if m.assign == nil {
		m.assign = map[string]string{}
	}
	if !active {
		if len(m.assign) > 0 {
			m.assign = map[string]string{}
			m.counts = map[string]int{}
			m.dirty = true
		}
		return
	}
	// 旧绑定里 IP 已不在池中的作废。
	for uid, ip := range m.assign {
		if !m.ipSet[ip] {
			delete(m.assign, uid)
			m.dirty = true
		}
	}
	if !m.restored {
		m.restored = true
		if err := m.mergeStateLocked(); err != nil {
			log.Printf("[egress] 读取出口绑定失败（按新分配处理）：%v", err)
		}
	}
	m.recountLocked()
	m.reconcileLocked(uids)
	if err := m.saveLocked(); err != nil {
		log.Printf("[egress] 保存出口绑定失败：%v", err)
	}
}

// reconcile 让绑定表与当前账号集合对齐（账号增删后由 pool 回调触发）。
func (m *localEgress) reconcile(uids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return
	}
	m.reconcileLocked(uids)
	if err := m.saveLocked(); err != nil {
		log.Printf("[egress] 保存出口绑定失败：%v", err)
	}
}

// reconcileLocked 是 reconcile 的真实实现（调用方持锁）。
//
// 顺序：先回收已不在池里的 uid，再按 uid 排序从小到大给未绑定的账号挑
// 负载最小的 IP（排序是为了让同一份账号集合每次得到同一张映射表），
// 最后做一次最小重平衡把各 IP 的账号数压到差 ≤ 1。
func (m *localEgress) reconcileLocked(uids []string) {
	if len(m.ips) == 0 {
		return
	}
	set := make(map[string]bool, len(uids))
	for _, u := range uids {
		if u != "" {
			set[u] = true
		}
	}
	for uid := range m.assign {
		if !set[uid] {
			delete(m.assign, uid)
			m.dirty = true
		}
	}
	m.recountLocked()

	pending := make([]string, 0)
	for uid := range set {
		if _, ok := m.assign[uid]; !ok {
			pending = append(pending, uid)
		}
	}
	sort.Strings(pending)
	for _, uid := range pending {
		m.assignLocked(uid)
	}
	m.rebalanceLocked()
}

// recountLocked 按绑定表重算负载计数。
func (m *localEgress) recountLocked() {
	counts := make(map[string]int, len(m.ips))
	for _, ip := range m.ips {
		counts[ip] = 0
	}
	for _, ip := range m.assign {
		if counts[ip] >= 0 {
			counts[ip]++
		}
	}
	m.counts = counts
}

// assignLocked 为 uid 挑一个出口 IP（已绑定则原样返回）。
//
// 选当前账号数最少的 IP；同负载时从 cursor 起按池顺序轮转（否则所有新号
// 在首个 0 负载 IP 上堆到满，分布会偏向左端）。选完把 cursor 推到这个 IP
// 的下一位，下一次的平手从下一位开始看。
func (m *localEgress) assignLocked(uid string) string {
	if ip, ok := m.assign[uid]; ok && m.ipSet[ip] {
		return ip
	}
	if len(m.ips) == 0 {
		return ""
	}
	if m.counts == nil {
		m.counts = map[string]int{}
	}
	n := len(m.ips)
	best := m.ips[m.cursor%n]
	bestCount := -1
	for i := 0; i < n; i++ {
		cand := m.ips[(m.cursor+i)%n]
		c := m.counts[cand]
		if bestCount < 0 || c < bestCount {
			best = cand
			bestCount = c
		}
		if bestCount == 0 {
			break
		}
	}
	m.assign[uid] = best
	m.counts[best]++
	for i, ip := range m.ips {
		if ip == best {
			m.cursor = (i + 1) % n
			break
		}
	}
	m.dirty = true
	return best
}

// rebalanceLocked 把「负载最高的 IP」上的一个账号挪到「负载最低的 IP」，
// 反复直到各 IP 的账号数差 ≤ 1。
//
// 只在 IP 池变更（新增的 IP 从 0 开始）或删除后出现不均衡时触发；常态下
// assignLocked 已经保证均匀，这里的循环不会进入。
func (m *localEgress) rebalanceLocked() {
	if len(m.assign) == 0 || len(m.ips) == 0 {
		return
	}
	limit := len(m.assign) + len(m.ips) + 1
	for step := 0; step < limit; step++ {
		maxIP, minIP := "", ""
		maxCount, minCount := -1, -1
		for _, ip := range m.ips {
			c := m.counts[ip]
			if c > maxCount {
				maxCount, maxIP = c, ip
			}
			if minCount < 0 || c < minCount {
				minCount, minIP = c, ip
			}
		}
		if maxCount-minCount <= 1 || maxIP == "" || minIP == "" || maxIP == minIP || maxCount == 0 {
			return
		}
		// 从负载最高的 IP 里挑 uid 最小的账号挪走：确定性、可重现。
		move := ""
		for _, uid := range sortedKeys(m.assign) {
			if m.assign[uid] == maxIP {
				move = uid
				break
			}
		}
		if move == "" {
			return
		}
		m.assign[move] = minIP
		m.counts[maxIP]--
		m.counts[minIP]++
		m.dropTransportsLocked(move)
		m.dirty = true
	}
}

// dropTransportsLocked 丢弃某账号缓存的所有 transport（换了出口 IP）。
func (m *localEgress) dropTransportsLocked(uid string) {
	prefix := uid + "|"
	for key, tr := range m.trs {
		if strings.HasPrefix(key, prefix) {
			tr.CloseIdleConnections()
			delete(m.trs, key)
		}
	}
}

// mergeStateLocked 从落盘文件恢复「内存里还没有」的绑定。
//
// 只补缺、不覆盖：进程内的绑定是更新的（例如刚热更新加完新账号）。
func (m *localEgress) mergeStateLocked() error {
	path := strings.TrimSpace(m.cfg.StateFile)
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var st egressState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	for uid, ip := range st.Assign {
		if uid == "" || !m.ipSet[ip] {
			continue
		}
		if _, ok := m.assign[uid]; ok {
			continue
		}
		m.assign[uid] = ip
		m.dirty = true
	}
	return nil
}

// saveLocked 原子落盘绑定表（写 .tmp 再 rename，与其它状态文件同规）。
func (m *localEgress) saveLocked() error {
	path := strings.TrimSpace(m.cfg.StateFile)
	if path == "" || !m.dirty {
		return nil
	}
	raw, err := json.MarshalIndent(egressState{SavedAt: time.Now(), Assign: m.assign}, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	m.dirty = false
	return nil
}

// usable 报告本地多 IP 出口当前是否生效。
func (m *localEgress) usable() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// ipFor 返回账号绑定的出口 IP；未绑定时现场分配（给还没走过 reconcile 的账号兜底）。
func (m *localEgress) ipFor(uid string) string {
	if uid == "" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return ""
	}
	if ip, ok := m.assign[uid]; ok && m.ipSet[ip] {
		return ip
	}
	ip := m.assignLocked(uid)
	if ip == "" {
		return ""
	}
	if err := m.saveLocked(); err != nil {
		log.Printf("[egress] 保存出口绑定失败：%v", err)
	}
	return ip
}

// assignOf 返回绑定表快照（测试/诊断用）。
func (m *localEgress) assignOf(uid string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.assign[uid]
}

// clientFor 给某账号造一个绑定其出口 IP 的 http.Client。
func (m *localEgress) clientFor(uid string, headerTimeout, totalTimeout time.Duration) (*http.Client, error) {
	tr, err := m.transportFor(uid, headerTimeout)
	if err != nil {
		return nil, err
	}
	return &http.Client{Timeout: totalTimeout, Transport: tr}, nil
}

// transportFor 取（并缓存）某账号专属的 transport。
func (m *localEgress) transportFor(uid string, headerTimeout time.Duration) (*http.Transport, error) {
	key := fmt.Sprintf("%s|%s", uid, headerTimeout)
	m.mu.Lock()
	if tr, ok := m.trs[key]; ok {
		m.mu.Unlock()
		return tr, nil
	}
	m.mu.Unlock()

	ip := m.ipFor(uid)
	if ip == "" {
		return nil, fmt.Errorf("账号 %s 未分配到本地出口 IP", uid)
	}
	parsed := parseIPv4(ip)
	if parsed == nil {
		return nil, fmt.Errorf("出口 IP 非法：%q", ip)
	}
	local := &net.TCPAddr{IP: parsed}

	tr := newTransport(headerTimeout)
	// 按账号的连接池收窄，理由同 proxyManager.transportFor。
	tr.MaxIdleConns = 16
	tr.MaxIdleConnsPerHost = 8
	// 显式关掉环境变量代理：出口只能由本配置决定，容器里一个 HTTP_PROXY
	// 就能把出站悄悄挪回共享来源，分散等于没做。
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
			LocalAddr: local,
		}
		conn, derr := d.DialContext(ctx, network, addr)
		if derr != nil {
			// 绑不上源地址 / 目标不可达都是链路问题，不能算到账号头上：
			// 复用 proxyDialError ⇒ 网关分类为 gateway（不罚号）并由上层回落直连。
			return nil, &proxyDialError{uid: uid, addr: addr, err: derr}
		}
		return conn, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.trs[key]; ok {
		return existing, nil
	}
	if m.trs == nil {
		m.trs = map[string]*http.Transport{}
	}
	m.trs[key] = tr
	return tr, nil
}

// ---------------------------------------------------------------------------
// 辅助

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
