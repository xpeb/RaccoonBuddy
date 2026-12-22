package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
)

// prefixWriter 给子网关发出的站内重定向补前缀，并透传流式/升级能力。
type prefixWriter struct {
	http.ResponseWriter
	prefix string
}

func (w *prefixWriter) WriteHeader(code int) {
	if loc := w.Header().Get("Location"); strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") &&
		!strings.HasPrefix(loc, w.prefix+"/") && loc != w.prefix {
		w.Header().Set("Location", w.prefix+loc)
	}
	w.ResponseWriter.WriteHeader(code)
}

// Flush 透传 http.Flusher，保证 SSE 流式响应不被包装层缓冲。
func (w *prefixWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack 透传 http.Hijacker，供面板内嵌浏览器的 WebSocket 升级使用。
func (w *prefixWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

// Unwrap 让 http.ResponseController 能取到原始 ResponseWriter。
func (w *prefixWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// captureWriter 收集内部子请求的响应（仅用于 /v1/models 聚合与图片回退）。
type captureWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newCaptureWriter() *captureWriter { return &captureWriter{header: make(http.Header)} }

func (c *captureWriter) Header() http.Header { return c.header }

func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

func (c *captureWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

func (c *captureWriter) copyTo(w http.ResponseWriter) {
	for k, vv := range c.header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	status := c.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(c.body.Bytes())
}

// unifiedAPI 统一 /v1 入口：按模型前缀路由到两个子网关。
//   - model 以 "xhx/" 开头 → 去掉前缀交给Raccoon网关
//   - 其余（含 WorkBuddy 原生模型名）→ WorkBuddy 网关
//   - 也可用请求头 X-Backend: wb|xhx 或查询参数 ?backend=xhx 强制指定
//   - GET /v1/models 聚合两边模型：WorkBuddy 保持原名，Raccoon统一加 "xhx/" 前缀
type unifiedAPI struct {
	wb  http.Handler
	xhx func() http.Handler
}

func (u *unifiedAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/models" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		u.models(w, r)
		return
	}

	backend := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Backend")))
	if q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("backend"))); q != "" {
		backend = q
	}

	var body []byte
	model := ""
	jsonBody := false
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if ct == "" || strings.Contains(ct, "application/json") {
			b, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "read request body: "+err.Error())
				return
			}
			body = b
			jsonBody = true
			var probe struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(body, &probe) == nil {
				model = probe.Model
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
	}

	if backend == "" && strings.HasPrefix(model, "xhx/") {
		backend = "xhx"
	}
	if backend == "" {
		backend = "wb"
	}

	if backend == "xhx" {
		h := u.xhx()
		if h == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "xhx gateway starting")
			return
		}
		if jsonBody && strings.HasPrefix(model, "xhx/") {
			if newBody, ok := rewriteJSONModel(body, strings.TrimPrefix(model, "xhx/")); ok {
				r.Body = io.NopCloser(bytes.NewReader(newBody))
				r.ContentLength = int64(len(newBody))
			}
		}
		h.ServeHTTP(w, r)
		return
	}

	// WorkBuddy：GET /v1/images/<id> 先试 WorkBuddy，404 再试Raccoon。
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/images/") {
		cap := newCaptureWriter()
		u.wb.ServeHTTP(cap, r)
		if cap.status >= 400 {
			if h := u.xhx(); h != nil {
				cap2 := newCaptureWriter()
				h.ServeHTTP(cap2, r)
				if cap2.status >= 200 && cap2.status < 400 {
					cap2.copyTo(w)
					return
				}
			}
		}
		cap.copyTo(w)
		return
	}
	u.wb.ServeHTTP(w, r)
}

func (u *unifiedAPI) models(w http.ResponseWriter, r *http.Request) {
	type backendResult struct {
		ok      bool
		status  int
		data    []any
		header  http.Header
		errText string
	}
	fetch := func(h http.Handler, prefix string) backendResult {
		if h == nil {
			return backendResult{errText: "gateway starting"}
		}
		req := r.Clone(r.Context())
		req.Method = http.MethodGet
		req.URL.Path = "/v1/models"
		req.URL.RawPath = ""
		req.Body = nil
		req.ContentLength = 0
		req.RequestURI = ""
		req.Header = r.Header.Clone()
		req.Header.Set("Accept-Encoding", "identity")
		cap := newCaptureWriter()
		h.ServeHTTP(cap, req)
		status := cap.status
		if status == 0 {
			status = http.StatusOK
		}
		if status < 200 || status >= 300 {
			return backendResult{status: status, errText: strings.TrimSpace(cap.body.String())}
		}
		var parsed map[string]any
		if err := json.Unmarshal(cap.body.Bytes(), &parsed); err != nil {
			return backendResult{errText: "invalid models response"}
		}
		items, _ := parsed["data"].([]any)
		if prefix != "" {
			for _, it := range items {
				if m, ok := it.(map[string]any); ok {
					if id, _ := m["id"].(string); id != "" && !strings.HasPrefix(id, prefix) {
						m["id"] = prefix + id
					}
				}
			}
		}
		return backendResult{ok: true, status: status, data: items, header: cap.header.Clone()}
	}

	wbRes := fetch(u.wb, "")
	var xhxH http.Handler
	if u.xhx != nil {
		xhxH = u.xhx()
	}
	xhxRes := fetch(xhxH, "xhx/")
	if !wbRes.ok && !xhxRes.ok {
		if wbRes.status == http.StatusUnauthorized && xhxRes.status == http.StatusUnauthorized {
			writeJSONError(w, http.StatusUnauthorized, "invalid_api_key")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "no backend available: wb="+wbRes.errText+" xhx="+xhxRes.errText)
		return
	}
	all := make([]any, 0, len(wbRes.data)+len(xhxRes.data))
	all = append(all, wbRes.data...)
	all = append(all, xhxRes.data...)
	for _, h := range []http.Header{wbRes.header, xhxRes.header} {
		for k, vv := range h {
			if (strings.HasPrefix(k, "Access-Control-") || k == "Vary") && w.Header().Get(k) == "" {
				for _, v := range vv {
					w.Header().Add(k, v)
				}
			}
		}
	}
	anthropic := r.Header.Get("anthropic-version") != "" || r.URL.Query().Has("beta")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if anthropic {
		// Anthropic SDK / Claude Code 的 models.list() 要 type/display_name/created_at + has_more/first_id/last_id。
		data := make([]map[string]any, 0, len(all))
		for _, it := range all {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" {
				continue
			}
			name, _ := m["display_name"].(string)
			if name == "" {
				name, _ = m["name"].(string)
			}
			if name == "" {
				name = id
			}
			data = append(data, map[string]any{
				"type":         "model",
				"id":           id,
				"display_name": name,
				"created_at":   "2025-01-01T00:00:00Z",
			})
		}
		body := map[string]any{"data": data, "has_more": false, "first_id": nil, "last_id": nil}
		if len(data) > 0 {
			body["first_id"] = data[0]["id"]
			body["last_id"] = data[len(data)-1]["id"]
		}
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": all})
}

func rewriteJSONModel(body []byte, newModel string) ([]byte, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil || m == nil {
		return body, false
	}
	raw, err := json.Marshal(newModel)
	if err != nil {
		return body, false
	}
	m["model"] = raw
	out, err := json.Marshal(m)
	if err != nil {
		return body, false
	}
	return out, true
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": "gateway_error"}})
}

// unifiedRouter 统一网关总路由（单端口 7890）。
//
//	/panel/     统一面板（标签页内嵌 /wb/panel/ 与 /xhx/panel/）
//	/v1/…       统一 API（按模型前缀路由，/v1/models 聚合）
//	/wb/…       WorkBuddy 子网关（面板、API、healthz）
//	/xhx/…      Raccoon子网关（面板、API、healthz）
//	/xhx/captcha/… App 验证码桥（主网关处理）
//	/healthz    WorkBuddy 健康检查（统一探针）
//	/auth/callback Raccoon浏览器授权回调（根路径，上游只认 /auth/callback）
//	其余路径仍交给 WorkBuddy
func unifiedRouter(wb http.Handler, apiKey string) http.Handler {
	api := &unifiedAPI{wb: wb, xhx: xhxHandler}
	shell := panelShellHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/xhx/captcha/"):
			handleAppCaptcha(w, r, apiKey)
		case p == xhxBasePath || strings.HasPrefix(p, xhxBasePath+"/"):
			servePrefix(w, r, xhxBasePath, xhxHandler(), "xhx gateway starting")
		case p == "/wb" || strings.HasPrefix(p, "/wb/"):
			servePrefix(w, r, "/wb", wb, "")
		case p == "/v1" || strings.HasPrefix(p, "/v1/"):
			api.ServeHTTP(w, r)
		case p == "/panel" || strings.HasPrefix(p, "/panel/"):
			shell.ServeHTTP(w, r)
		case p == "/auth/callback":
			// Raccoon浏览器授权回调必须落在根路径 /auth/callback（上游只认这个形状）。
			if h := xhxHandler(); h != nil {
				h.ServeHTTP(&prefixWriter{ResponseWriter: w, prefix: xhxBasePath}, r)
			} else {
				writeJSONError(w, http.StatusServiceUnavailable, "xhx gateway starting")
			}
		case p == "/healthz":
			wb.ServeHTTP(w, r)
		case p == "/":
			http.Redirect(w, r, "/panel/", http.StatusFound)
		default:
			wb.ServeHTTP(w, r)
		}
	})
}

func servePrefix(w http.ResponseWriter, r *http.Request, prefix string, h http.Handler, startingMsg string) {
	if h == nil {
		writeJSONError(w, http.StatusServiceUnavailable, startingMsg)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
	if r2.URL.Path == "" {
		r2.URL.Path = "/"
	}
	r2.URL.RawPath = ""
	h.ServeHTTP(&prefixWriter{ResponseWriter: w, prefix: prefix}, r2)
}
