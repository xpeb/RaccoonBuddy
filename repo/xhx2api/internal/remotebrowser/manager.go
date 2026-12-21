//go:build !iosgw

// Package remotebrowser 把服务端无头 Chromium 的画面与输入搬进面板。
//
// 定位对齐 login-adapter 的「远程浏览器」：必须人看屏幕才能过的步骤
// （滑块安全验证、手机号验证码、授权确认）不绕过，而是让用户在面板内嵌
// 的实时画面里亲手操作。CDP 链路只有两条：
//
//	Page.startScreencast → JPEG 帧（WebSocket 二进制帧）→ 前端 <canvas>
//	前端输入经 WebSocket JSON 命令 → Input.dispatchMouseEvent / dispatchKeyEvent / insertText
//
// 纪律（来自 login-adapter 的踩坑）：
//   - 全局单会话。浏览器很重（~200MB），多开会互相干扰，同一出口并发过验证
//     也会触发风控；
//   - 会话最长 10 分钟，断线保留 90 秒方便刷新重连；
//   - WebSocket 只认一次性 ticket（60 秒有效、验过即销毁），不把 api_key 放 URL；
//   - 渲染与事件回调里绝不同步调 CDP（会死锁）：帧和 ack 都只入队，由驱动循环消费。
//
// 本包不认识任何站点：起始 URL、页面脚本、完成轮询与提交回调都由调用方
// （panel / scheduler / captcha）以 Options 传入。
package remotebrowser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	// DefaultTimeout 单会话最长寿命。
	DefaultTimeout = 10 * time.Minute
	// TicketTTL 一次性连接票据的有效期。
	TicketTTL = 60 * time.Second
	// DetachGrace 页面断开后保留会话的宽限期（刷新/换标签页重连）。
	DetachGrace = 90 * time.Second
	// 远程视口固定 1280×800：与无头验证码浏览器同尺寸，面板按比例映射坐标。
	DefaultWidth  = 1280
	DefaultHeight = 800
)

// 错误值。
var (
	ErrSessionBusy   = errors.New("已有内嵌浏览器会话在进行中，请先完成或关闭它")
	ErrTicketInvalid = errors.New("ticket 无效或已过期，请重新打开")
	ErrClosed        = errors.New("会话已结束")
	ErrAttached      = errors.New("会话已被另一个页面连接")
)

// Viewport 是远程浏览器视口尺寸（也是 screencast 帧尺寸）。
type Viewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Options 描述一次内嵌浏览器会话。
type Options struct {
	// Key 标识「同一目标」：相同 Key 的活跃会话可被重新签发 ticket 复用
	// （面板刷新后重连），不同 Key 的新请求会被 ErrSessionBusy 拒绝。
	Key   string
	Kind  string // daily_claim / url
	Title string
	UID   string
	// ChromePath 为空时自动查找 chromium / chrome。
	ChromePath string
	// URL 是起始页面。
	URL string
	// SetupScript 在页面加载后求值（例如注入阿里云验证码 harness）。
	SetupScript string
	// ReadyScript 求值返回 {ready:bool, error:string}；就绪前会话保持 starting。
	ReadyScript string
	// ClickSelector 在就绪后用真实 CDP 鼠标事件点一次该元素（触发滑块弹出）。
	ClickSelector string
	// PollScript 周期求值，返回 {done:bool, error:string, data:any}。
	PollScript string
	// OnDone 在 PollScript 报 done 时同步调用；返回值合并进 result 事件发给前端。
	// retry=true 表示结果不可用（如验证码票据被拒），驱动会重新加载页面再等一次。
	OnDone func(ctx context.Context, data json.RawMessage) (payload map[string]any, retry bool)
	// OnClose 在会话彻底结束时调用一次（释放调度器闸门/单号锁）。
	OnClose func()
	// Timeout 为空时默认 10 分钟。
	Timeout time.Duration
}

// SessionInfo 是会话的外部快照（overview / 接口返回用）。
type SessionInfo struct {
	ID        string    `json:"session_id"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	UID       string    `json:"uid,omitempty"`
	State     string    `json:"state"`
	Meta      Viewport  `json:"meta"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// InputCommand 是前端发来的输入命令（字段名与 app.js 对齐）。
type InputCommand struct {
	T          string  `json:"t"`
	Type       string  `json:"type,omitempty"`
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	Button     string  `json:"button,omitempty"`
	Buttons    int     `json:"buttons,omitempty"`
	ClickCount int     `json:"clickCount,omitempty"`
	Modifiers  int     `json:"modifiers,omitempty"`
	DeltaX     float64 `json:"deltaX,omitempty"`
	DeltaY     float64 `json:"deltaY,omitempty"`
	Text       string  `json:"text,omitempty"`
	Key        string  `json:"key,omitempty"`
	Code       string  `json:"code,omitempty"`
	KeyCode    int     `json:"keyCode,omitempty"`
}

type ticketEntry struct {
	sessionID string
	expires   time.Time
}

// Manager 是单会话管理器（一个进程同一时间只允许一个内嵌浏览器）。
type Manager struct {
	mu      sync.Mutex
	active  *Session
	tickets map[string]ticketEntry
}

// NewManager 建一个空管理器。
func NewManager() *Manager {
	return &Manager{tickets: map[string]ticketEntry{}}
}

// Session 是一次远程浏览器会话。
type Session struct {
	id        string
	opt       Options
	createdAt time.Time
	timeout   time.Duration
	manager   *Manager

	mu         sync.Mutex
	state      string // starting / live / closed / error
	errMsg     string
	finished   bool
	attached   bool
	lastDetach time.Time
	events     [][]byte

	frameMu sync.Mutex
	frame   []byte

	// metaMu 保护真实视口尺寸：默认按 1280×800 声明，驱动启动后以页面
	// window.innerWidth/innerHeight 覆盖（无头 Chrome 的窗口高度含浏览器边框，
	// 实际视口比 WindowSize 小 ~140px；不校正的话前端把画面拉伸并反算出偏移的
	// 鼠标 y 坐标，点不中 40px 高的滑块手柄——线上 2026-12-16 实测偏移 66px）。
	metaMu sync.Mutex
	meta   Viewport

	notify   chan struct{}
	cmds     chan InputCommand
	acks     chan int64
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
}

// Start 创建会话并异步启动浏览器；返回会话与首个连接 ticket。
// 调用方应先用 Reattach 判断是否复用同 Key 的活跃会话。
func (m *Manager) Start(opt Options) (*Session, string, error) {
	if opt.URL == "" {
		return nil, "", errors.New("缺少目标页面 URL")
	}
	if opt.Timeout <= 0 {
		opt.Timeout = DefaultTimeout
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil && m.active.alive() {
		return nil, "", ErrSessionBusy
	}
	now := time.Now()
	m.gcTicketsLocked(now)
	s := &Session{
		id:        newSessionID(),
		opt:       opt,
		createdAt: now,
		timeout:   opt.Timeout,
		manager:   m,
		state:     "starting",
		notify:    make(chan struct{}, 1),
		cmds:      make(chan InputCommand, 256),
		acks:      make(chan int64, 256),
		stopCh:    make(chan struct{}),
		done:      make(chan struct{}),
	}
	runCtx, cancel := context.WithTimeout(context.Background(), opt.Timeout)
	s.cancel = cancel
	s.seedState("starting", "")
	m.active = s
	ticket := m.issueTicketLocked(s.id)
	go s.run(runCtx)
	return s, ticket, nil
}

// Reattach 在当前活跃会话的 Key 与 key 相同时签发新 ticket 复用会话。
func (m *Manager) Reattach(key string) (*SessionInfo, string, bool) {
	if key == "" {
		return nil, "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.active
	if s == nil || !s.alive() || s.opt.Key != key {
		return nil, "", false
	}
	m.gcTicketsLocked(time.Now())
	return s.info(), m.issueTicketLocked(s.id), true
}

// Active 返回当前活跃会话快照（没有则 nil）。
func (m *Manager) Active() *SessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || !m.active.alive() {
		return nil
	}
	return m.active.info()
}

// Stop 结束当前会话（sessionID 非空时须匹配）；返回是否命中会话。
func (m *Manager) Stop(sessionID string) bool {
	m.mu.Lock()
	s := m.active
	if s != nil && sessionID != "" && s.id != sessionID {
		s = nil
	}
	m.mu.Unlock()
	if s == nil {
		return false
	}
	s.stop()
	// 等驱动收尾（释放 OnClose 里的闸门），最多 2 秒：不让面板接口挂死。
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
	}
	return true
}

func (m *Manager) endSession(s *Session) {
	m.mu.Lock()
	if m.active == s {
		m.active = nil
	}
	m.mu.Unlock()
}

func (m *Manager) sessionByID(id string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil && m.active.id == id {
		return m.active
	}
	return nil
}

func (m *Manager) issueTicketLocked(sessionID string) string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand 不可用: " + err.Error())
	}
	t := hex.EncodeToString(b)
	m.tickets[t] = ticketEntry{sessionID: sessionID, expires: time.Now().Add(TicketTTL)}
	return t
}

// consumeTicket 验票并销毁（一次性）。
func (m *Manager) consumeTicket(ticket string) (string, bool) {
	if ticket == "" {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.tickets[ticket]
	if ok {
		delete(m.tickets, ticket)
	}
	if !ok || time.Now().After(e.expires) {
		return "", false
	}
	return e.sessionID, true
}

func (m *Manager) gcTicketsLocked(now time.Time) {
	for k, e := range m.tickets {
		if now.After(e.expires) {
			delete(m.tickets, k)
		}
	}
}

func newSessionID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand 不可用: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func defaultMeta() Viewport { return Viewport{Width: DefaultWidth, Height: DefaultHeight} }

// metaValue 返回当前视口尺寸（驱动拿到真实值前退回默认值）。
func (s *Session) metaValue() Viewport {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.meta.Width > 0 && s.meta.Height > 0 {
		return s.meta
	}
	return defaultMeta()
}

// setMeta 记录驱动从页面读到的真实视口尺寸。
func (s *Session) setMeta(vp Viewport) {
	if vp.Width <= 0 || vp.Height <= 0 {
		return
	}
	s.metaMu.Lock()
	s.meta = vp
	s.metaMu.Unlock()
}

func (s *Session) alive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.finished && s.state != "closed" && s.state != "error"
}

// Info 返回会话快照（面板接口响应用）。
func (s *Session) Info() *SessionInfo { return s.info() }

func (s *Session) info() *SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &SessionInfo{
		ID: s.id, Kind: s.opt.Kind, Title: s.opt.Title, UID: s.opt.UID,
		State: s.state, Meta: s.metaValue(),
		CreatedAt: s.createdAt, ExpiresAt: s.createdAt.Add(s.timeout),
	}
}

func (s *Session) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// emit 把事件 JSON 追加到待发队列（只保留最近 32 条，避免慢客户端吃内存）。
func (s *Session) emit(ev map[string]any) {
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.events = append(s.events, raw)
	if len(s.events) > 32 {
		s.events = s.events[len(s.events)-32:]
	}
	s.mu.Unlock()
	s.signal()
}

func (s *Session) seedState(state, msg string) {
	ev := map[string]any{"type": "state", "state": state, "meta": s.metaValue()}
	if msg != "" {
		ev["message"] = msg
	}
	raw, _ := json.Marshal(ev)
	s.mu.Lock()
	s.state = state
	s.events = append(s.events, raw)
	s.mu.Unlock()
}

// finish 结束会话并排入最终 state 事件（幂等）。
func (s *Session) finish(state, msg string) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.state = state
	s.errMsg = msg
	ev := map[string]any{"type": "state", "state": state, "meta": s.metaValue()}
	if msg != "" {
		ev["message"] = msg
	}
	raw, _ := json.Marshal(ev)
	s.events = append(s.events, raw)
	s.mu.Unlock()
	s.signal()
}

func (s *Session) markLive() {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.state = "live"
	raw, _ := json.Marshal(map[string]any{"type": "state", "state": "live", "meta": s.metaValue()})
	s.events = append(s.events, raw)
	s.mu.Unlock()
	s.signal()
}

func (s *Session) tryAttach() error {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return ErrClosed
	}
	if s.attached {
		s.mu.Unlock()
		return ErrAttached
	}
	s.attached = true
	s.lastDetach = time.Time{}
	// 新连接可能错过了之前的 state 事件：补发一条当前状态。
	ev := map[string]any{"type": "state", "state": s.state, "meta": s.metaValue()}
	if s.errMsg != "" {
		ev["message"] = s.errMsg
	}
	raw, _ := json.Marshal(ev)
	s.events = append(s.events, raw)
	s.mu.Unlock()
	s.signal()
	return nil
}

func (s *Session) detach() {
	s.mu.Lock()
	s.attached = false
	s.lastDetach = time.Now()
	s.mu.Unlock()
}

func (s *Session) detachExpired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attached {
		return false
	}
	ref := s.lastDetach
	if ref.IsZero() {
		ref = s.createdAt
	}
	return time.Since(ref) > DetachGrace
}

func (s *Session) stop() {
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		close(s.stopCh)
	})
}

func (s *Session) notice(msg string) {
	s.emit(map[string]any{"type": "notice", "message": msg})
}

func (s *Session) setFrame(b []byte) {
	if len(b) == 0 {
		return
	}
	s.frameMu.Lock()
	s.frame = b
	s.frameMu.Unlock()
	s.signal()
}

func (s *Session) popFrame() []byte {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	f := s.frame
	s.frame = nil
	return f
}

func (s *Session) popEvents() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) == 0 {
		return nil
	}
	out := s.events
	s.events = nil
	return out
}

func (s *Session) isFinishedDrained() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finished && len(s.events) == 0
}

func (s *Session) parseCommand(payload []byte) (InputCommand, error) {
	var c InputCommand
	if len(payload) > 64*1024 {
		return c, errors.New("命令过大")
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return c, err
	}
	if c.T == "" {
		return c, errors.New("缺少命令类型")
	}
	return c, nil
}
