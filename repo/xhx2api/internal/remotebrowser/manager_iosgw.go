//go:build iosgw

package remotebrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// iOS 版不包含无头 Chrome 远程浏览器，仅保留接口占位。
var ErrSessionBusy = errors.New("当前版本不支持内嵌浏览器")

type Viewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type Options struct {
	Key           string
	Kind          string
	Title         string
	UID           string
	ChromePath    string
	URL           string
	SetupScript   string
	ReadyScript   string
	ClickSelector string
	PollScript    string
	OnDone        func(ctx context.Context, data json.RawMessage) (payload map[string]any, retry bool)
	OnClose       func()
	Timeout       time.Duration
}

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

type Session struct{ info SessionInfo }

func (s *Session) Info() *SessionInfo { return &s.info }

type Manager struct{}

func NewManager() *Manager { return &Manager{} }

func (m *Manager) Start(opt Options) (*Session, string, error) {
	return nil, "", errors.New("当前版本不支持内嵌浏览器")
}

func (m *Manager) Reattach(key string) (*SessionInfo, string, bool) { return nil, "", false }

func (m *Manager) Active() *SessionInfo { return nil }

func (m *Manager) Stop(sessionID string) bool { return false }

func (m *Manager) WSHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not supported", http.StatusNotImplemented)
	}
}
