package remotebrowser

import (
	"testing"
	"time"
)

func TestTicketOneTimeAndExpiry(t *testing.T) {
	m := NewManager()
	tk := m.issueTicketLocked("sid-1")
	sid, ok := m.consumeTicket(tk)
	if !ok || sid != "sid-1" {
		t.Fatalf("首次验票应成功: ok=%v sid=%q", ok, sid)
	}
	if _, ok := m.consumeTicket(tk); ok {
		t.Fatal("ticket 是一次性的，第二次必须失败")
	}
	m.tickets["expired"] = ticketEntry{sessionID: "sid-2", expires: time.Now().Add(-time.Second)}
	if _, ok := m.consumeTicket("expired"); ok {
		t.Fatal("过期 ticket 必须失败")
	}
	if _, ok := m.consumeTicket(""); ok {
		t.Fatal("空 ticket 必须失败")
	}
}

func TestReattachOnlySameKey(t *testing.T) {
	m := NewManager()
	s := &Session{
		id: "sid-a", opt: Options{Key: "daily_claim:1", Kind: "daily_claim"}, state: "starting",
		createdAt: time.Now(), timeout: DefaultTimeout, manager: m,
		notify: make(chan struct{}, 1), cmds: make(chan InputCommand, 1), acks: make(chan int64, 1),
		stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	m.active = s

	info, tk, ok := m.Reattach("daily_claim:1")
	if !ok || info == nil || info.ID != "sid-a" || tk == "" {
		t.Fatalf("同 Key 应可重连: ok=%v info=%+v tk=%q", ok, info, tk)
	}
	if sid, ok := m.consumeTicket(tk); !ok || sid != "sid-a" {
		t.Fatalf("重连 ticket 应指向原会话: ok=%v sid=%q", ok, sid)
	}
	if _, _, ok := m.Reattach("daily_claim:2"); ok {
		t.Fatal("不同 Key 不应复用会话")
	}
	if _, _, err := m.Start(Options{URL: "https://example.com", Key: "other"}); err != ErrSessionBusy {
		t.Fatalf("已有活跃会话时 Start 应返回 ErrSessionBusy，得到 %v", err)
	}
}

func TestAttachSingleConnectionAndClosed(t *testing.T) {
	s := &Session{
		id: "sid", state: "live", manager: NewManager(),
		notify: make(chan struct{}, 1), stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	if err := s.tryAttach(); err != nil {
		t.Fatalf("首次连接应成功: %v", err)
	}
	if err := s.tryAttach(); err != ErrAttached {
		t.Fatalf("第二个连接应被拒: %v", err)
	}
	s.detach()
	if err := s.tryAttach(); err != nil {
		t.Fatalf("断开后重连应成功: %v", err)
	}
	s.finish("closed", "")
	if err := s.tryAttach(); err != ErrClosed {
		t.Fatalf("已结束会话应返回 ErrClosed: %v", err)
	}
}

func TestDetachExpired(t *testing.T) {
	s := &Session{
		state: "live", createdAt: time.Now().Add(-2 * DetachGrace),
		notify: make(chan struct{}, 1), stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	// 从未连接过：超过宽限期按创建时间算。
	if !s.detachExpired() {
		t.Fatal("从未连接且超时应判过期")
	}
	s.createdAt = time.Now()
	if s.detachExpired() {
		t.Fatal("刚创建不应判过期")
	}
	s.lastDetach = time.Now().Add(-DetachGrace - time.Second)
	if !s.detachExpired() {
		t.Fatal("断开超过宽限期应判过期")
	}
	s.attached = true
	if s.detachExpired() {
		t.Fatal("连接期间不应判过期")
	}
}

func TestEmitKeepsLatestEvents(t *testing.T) {
	s := &Session{
		state: "live", notify: make(chan struct{}, 1), stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	for i := 0; i < 40; i++ {
		s.emit(map[string]any{"type": "notice", "i": i})
	}
	evs := s.popEvents()
	if len(evs) != 32 {
		t.Fatalf("事件队列应保留最近 32 条，得到 %d", len(evs))
	}
	if len(s.popEvents()) != 0 {
		t.Fatal("popEvents 应清空队列")
	}
	s.finish("closed", "")
	if s.isFinishedDrained() {
		t.Fatal("finish 排入 closed 事件后，排空前不应算 drained")
	}
	if n := len(s.popEvents()); n != 1 {
		t.Fatalf("finish 应只排入 1 条 closed 事件，得到 %d", n)
	}
	if !s.isFinishedDrained() {
		t.Fatal("排空事件后才算 drained")
	}
}

func TestCommandAndKeyMapping(t *testing.T) {
	s := &Session{}
	if _, err := s.parseCommand([]byte(`{"t":"mouse","x":1}`)); err != nil {
		t.Fatalf("合法命令不应报错: %v", err)
	}
	if _, err := s.parseCommand([]byte(`{"x":1}`)); err == nil {
		t.Fatal("缺少 t 应报错")
	}
	if _, err := s.parseCommand([]byte(`{bad`)); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	if _, ok := mouseType("mouseWheel"); ok {
		t.Fatal("滚轮应走 wheel 命令，不应被当普通 mouse 事件")
	}
	if got := mouseButton(""); got.String() != "none" {
		t.Fatalf("默认按钮应为 none，得到 %s", got)
	}
	if _, ok := keyType("keyDown"); !ok {
		t.Fatal("keyDown 应受支持")
	}
	if _, ok := keyType("bogus"); ok {
		t.Fatal("未知键盘事件类型应拒绝")
	}
}
