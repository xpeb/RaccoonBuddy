package remotebrowser

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

type rwPair struct {
	io.Reader
	io.Writer
}

func TestWSHandlerProtocol(t *testing.T) {
	m := NewManager()
	s := &Session{
		id: "sid-ws", state: "live", manager: m, createdAt: time.Now(), timeout: DefaultTimeout,
		notify: make(chan struct{}, 1), cmds: make(chan InputCommand, 8), acks: make(chan int64, 8),
		stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	m.active = s
	ticket := m.issueTicketLocked("sid-ws")

	srv := httptest.NewServer(m.WSHandler())
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?ticket="

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, br, _, err := ws.Dial(ctx, wsBase+ticket)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	// ws.Dial 在服务端握手后没立刻附带数据时 br 返回 nil（pbufio.PutReader 的分支，
	// CI 上曾因直接塞进 io.Reader 得到 nil *bufio.Reader 而 SIGSEGV）；没有缓冲就读 conn。
	var reader io.Reader = conn
	if br != nil {
		reader = br
	}
	rw := rwPair{Reader: reader, Writer: conn}

	// 首个事件必须是 state（attach 时补发的当前状态）。
	payload, op, err := wsutil.ReadServerData(rw)
	if err != nil || op != ws.OpText {
		t.Fatalf("读 state 事件失败: op=%v err=%v", op, err)
	}
	var ev map[string]any
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatalf("事件不是 JSON: %s", payload)
	}
	if ev["type"] != "state" || ev["state"] != "live" {
		t.Fatalf("期望 state=live，得到 %s", payload)
	}

	// 客户端输入命令应进入会话命令队列。
	if err := wsutil.WriteClientText(conn, []byte(`{"t":"mouse","type":"mouseMoved","x":12,"y":34}`)); err != nil {
		t.Fatalf("写命令失败: %v", err)
	}
	select {
	case cmd := <-s.cmds:
		if cmd.T != "mouse" || cmd.X != 12 || cmd.Y != 34 {
			t.Fatalf("命令解析不对: %+v", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("命令未进入队列")
	}

	// 帧应以二进制下发。
	go s.setFrame([]byte{0xff, 0xd8, 0x01})
	payload, op, err = wsutil.ReadServerData(rw)
	if err != nil || op != ws.OpBinary {
		t.Fatalf("读帧失败: op=%v err=%v", op, err)
	}
	if len(payload) != 3 || payload[0] != 0xff {
		t.Fatalf("帧内容不对: %v", payload)
	}

	// ticket 一次性：第二次连接被 401 拒绝。
	if conn2, _, _, err := ws.Dial(ctx, wsBase+ticket); err == nil {
		conn2.Close()
		t.Fatal("同一 ticket 第二次连接必须失败")
	}
	// 同一会话已连接时，新 ticket 也被拒（HTTP 409）。
	ticket2 := m.issueTicketLocked("sid-ws")
	if conn3, _, _, err := ws.Dial(ctx, wsBase+ticket2); err == nil {
		conn3.Close()
		t.Fatal("同一会话不允许第二个连接")
	}
}
