//go:build !iosgw

// ws.go 内嵌浏览器的 WebSocket 桥：把会话帧/事件写给前端，把前端输入转成命令。
//
// 协议（与 login-adapter 的 remote 路由同形，前端只写一次）：
//
//	服务端 → 文本帧 JSON：{"type":"state","state":"starting|live|closed|error","meta":{…}}
//	                        {"type":"notice","message":"…"}
//	                        {"type":"result","ok":true,"status":"ok","message":"…",…}
//	服务端 → 二进制帧：JPEG 画面
//	客户端 → 文本帧 JSON：InputCommand（mouse / wheel / text / key / reload / back / stop）
//
// ticket 一次性校验在升级握手之前完成；同一会话只允许一个连接（防止两个标签页
// 同时拖同一个滑块）。
package remotebrowser

import (
	"errors"
	"net"
	"net/http"
	"sync"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// WSHandler 返回挂到面板路由上的 WebSocket 处理函数。
// 鉴权完全靠 start 接口签发的一次性 ticket，调用方无需再套 api_key 中间件。
func (m *Manager) WSHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sid, ok := m.consumeTicket(r.URL.Query().Get("ticket"))
		if !ok {
			http.Error(w, ErrTicketInvalid.Error(), http.StatusUnauthorized)
			return
		}
		sess := m.sessionByID(sid)
		if sess == nil {
			http.Error(w, ErrClosed.Error(), http.StatusGone)
			return
		}
		if err := sess.tryAttach(); err != nil {
			status := http.StatusConflict
			if errors.Is(err, ErrClosed) {
				status = http.StatusGone
			}
			http.Error(w, err.Error(), status)
			return
		}
		defer sess.detach()

		conn, brw, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()

		var writeMu sync.Mutex
		readDone := make(chan struct{})
		go sess.wsRead(brw, conn, &writeMu, readDone)
		sess.wsWrite(conn, &writeMu, readDone)
	}
}

func (s *Session) wsRead(brw interface {
	Read([]byte) (int, error)
}, conn net.Conn, writeMu *sync.Mutex, readDone chan struct{}) {
	defer close(readDone)
	for {
		msgs, err := wsutil.ReadClientMessage(brw, nil)
		if err != nil {
			return
		}
		for _, msg := range msgs {
			if msg.OpCode.IsControl() {
				writeMu.Lock()
				_ = wsutil.HandleClientControlMessage(conn, msg)
				writeMu.Unlock()
				if msg.OpCode == ws.OpClose {
					return
				}
				continue
			}
			if msg.OpCode != ws.OpText {
				continue
			}
			cmd, perr := s.parseCommand(msg.Payload)
			if perr != nil {
				continue
			}
			select {
			case s.cmds <- cmd:
			default:
				// 队列满：丢最旧的输入（保留最新拖动坐标比攒着旧坐标更有用）。
				select {
				case <-s.cmds:
				default:
				}
				select {
				case s.cmds <- cmd:
				default:
				}
			}
		}
	}
}

func (s *Session) wsWrite(conn net.Conn, writeMu *sync.Mutex, readDone <-chan struct{}) {
	write := func(op ws.OpCode, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsutil.WriteServerMessage(conn, op, payload)
	}
	for {
		for _, raw := range s.popEvents() {
			if err := write(ws.OpText, raw); err != nil {
				return
			}
		}
		if frame := s.popFrame(); frame != nil {
			if err := write(ws.OpBinary, frame); err != nil {
				return
			}
		}
		if s.isFinishedDrained() {
			_ = write(ws.OpClose, ws.NewCloseFrameBody(ws.StatusNormalClosure, ""))
			return
		}
		select {
		case <-s.notify:
		case <-readDone:
			return
		}
	}
}
