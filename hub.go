package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"ccrush/internal/crushapi"
	"ccrush/internal/events"
)

// ---- WebSocket 帧 ----

type wireEvent struct {
	Kind string `json:"kind"`
	SID  string `json:"sid,omitempty"`
	Data any    `json:"data,omitempty"`
	Seq  uint64 `json:"seq,omitempty"`
}

type wsConn struct {
	c      *websocket.Conn
	mu     sync.Mutex
	sid    string // "" = 系统通道
	closed bool
}

func (c *wsConn) send(ev wireEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	_ = c.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := c.c.WriteJSON(ev); err != nil {
		c.closed = true
		_ = c.c.Close()
	}
}

// ---- Hub ----

type hub struct {
	app      *app
	mu       sync.Mutex
	sessions map[string]*sessState
	sys      map[*wsConn]bool
	sse      map[string]bool // workspace id → SSE 已订阅
}

func newHub(a *app) *hub {
	return &hub{
		app:      a,
		sessions: map[string]*sessState{},
		sys:      map[*wsConn]bool{},
		sse:      map[string]bool{},
	}
}

type msgTrack struct {
	text  string
	think string
	done  bool
}

type sessState struct {
	h      *hub
	sid    string
	wsID   string
	epoch  string
	mu     sync.Mutex
	subs   map[*wsConn]bool
	seq    uint64
	sent   map[string]*msgTrack
	perms  map[string]crushapi.PermissionRequest
	busy   bool
	seeded bool
	pumped bool
}

func (h *hub) state(sid string) *sessState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if st, ok := h.sessions[sid]; ok {
		return st
	}
	st := &sessState{
		h:     h,
		sid:   sid,
		epoch: randHex(8),
		subs:  map[*wsConn]bool{},
		sent:  map[string]*msgTrack{},
		perms: map[string]crushapi.PermissionRequest{},
	}
	h.sessions[sid] = st
	return st
}

// emit 递增序号并广播到本会话的所有连接。
func (s *sessState) emit(kind string, data any) {
	s.mu.Lock()
	s.seq++
	seq := s.seq
	subs := make([]*wsConn, 0, len(s.subs))
	for c := range s.subs {
		subs = append(subs, c)
	}
	s.mu.Unlock()
	for _, c := range subs {
		c.send(wireEvent{Kind: kind, SID: s.sid, Data: data, Seq: seq})
	}
}

// emitNoSeq 用于不该推进重放水位的帧（如 pong 之外的提示）。
func (s *sessState) emitNoSeq(kind string, data any) {
	s.mu.Lock()
	subs := make([]*wsConn, 0, len(s.subs))
	for c := range s.subs {
		subs = append(subs, c)
	}
	s.mu.Unlock()
	for _, c := range subs {
		c.send(wireEvent{Kind: kind, SID: s.sid, Data: data})
	}
}

func (s *sessState) addSub(c *wsConn) {
	s.mu.Lock()
	s.subs[c] = true
	s.mu.Unlock()
}

func (s *sessState) removeSub(c *wsConn) {
	s.mu.Lock()
	delete(s.subs, c)
	s.mu.Unlock()
}

func (s *sessState) subCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs)
}

// ---- HTTP 入口 ----

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

func (a *app) handleWS(w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		return
	}
	conn := &wsConn{c: c, sid: r.URL.Query().Get("id")}

	if conn.sid == "" {
		// 系统通道：只回 pong / 广播 conversations.changed
		a.hub.mu.Lock()
		a.hub.sys[conn] = true
		a.hub.mu.Unlock()
	} else {
		st := a.hub.state(conn.sid)
		st.addSub(conn)
		st.sendSnapshot(conn)
		st.startPump()
	}

	a.readLoop(conn)
}

// readLoop 读上行帧直到断开。
func (a *app) readLoop(conn *wsConn) {
	defer func() {
		conn.mu.Lock()
		conn.closed = true
		_ = conn.c.Close()
		conn.mu.Unlock()
		if conn.sid == "" {
			a.hub.mu.Lock()
			delete(a.hub.sys, conn)
			a.hub.mu.Unlock()
			return
		}
		if st, ok := a.hub.lookup(conn.sid); ok {
			st.removeSub(conn)
		}
	}()

	_ = conn.c.SetReadDeadline(time.Now().Add(5 * time.Minute))
	for {
		var raw json.RawMessage
		if err := conn.c.ReadJSON(&raw); err != nil {
			return
		}
		_ = conn.c.SetReadDeadline(time.Now().Add(5 * time.Minute))

		var cmd struct {
			Kind        string          `json:"kind"`
			Text        string          `json:"text"`
			Priority    string          `json:"priority,omitempty"`
			Model       string          `json:"model,omitempty"`
			Mode        string          `json:"mode,omitempty"`
			RequestID   string          `json:"request_id,omitempty"`
			Allow       *bool           `json:"allow,omitempty"`
			UpdatedIn   json.RawMessage `json:"updated_input,omitempty"`
			Message     string          `json:"message,omitempty"`
			Since       uint64          `json:"since,omitempty"`
			Epoch       string          `json:"epoch,omitempty"`
			Attachments json.RawMessage `json:"attachments,omitempty"`
		}
		if err := json.Unmarshal(raw, &cmd); err != nil {
			continue
		}
		a.dispatch(conn, cmd.Kind, cmd.Text, cmd.Model, cmd.Mode, cmd.RequestID, cmd.Allow, cmd.Since, cmd.Epoch)
	}
}

func (h *hub) lookup(sid string) (*sessState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.sessions[sid]
	return st, ok
}

// dispatch 处理上行命令。
func (a *app) dispatch(conn *wsConn, kind, text, model, mode, reqID string, allow *bool, since uint64, epoch string) {
	if kind == "ping" {
		conn.send(wireEvent{Kind: "pong", SID: conn.sid})
		return
	}
	if conn.sid == "" {
		conn.send(wireEvent{Kind: "error", Data: map[string]string{"message": "系统通道不支持该命令"}})
		return
	}
	st := a.hub.state(conn.sid)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wsID, _, err := a.workspace(ctx)
	if err != nil {
		st.emitNoSeq("error", map[string]string{"message": err.Error()})
		return
	}

	switch kind {
	case "prompt":
		if strings.TrimSpace(text) == "" {
			st.emitNoSeq("error", map[string]string{"message": "消息为空"})
			return
		}
		err = a.crush.SendMessage(ctx, wsID, crushapi.AgentMessage{SessionID: conn.sid, Prompt: text})
		if err != nil {
			st.emitNoSeq("error", map[string]string{"message": "发送失败：" + err.Error()})
			return
		}
		// 广播回显（ccweb 按 last user bubble 去重，自己那条不会重复画）
		st.emit("prompt.echo", map[string]any{"text": text})

	case "interrupt":
		if err := a.crush.CancelSession(ctx, wsID, conn.sid); err != nil {
			st.emitNoSeq("error", map[string]string{"message": "取消失败：" + err.Error()})
		}

	case "model":
		prov := a.providerOf(ctx, model)
		err := a.crush.SetModel(ctx, wsID, "large", crushapi.ScopeWorkspace, crushapi.SelectedModelInfo{Provider: prov, Model: model})
		if err != nil {
			st.emitNoSeq("error", map[string]string{"message": "切换模型失败：" + err.Error()})
			return
		}
		a.mu.Lock()
		a.state.SelectedProv, a.state.SelectedModel = prov, model
		a.mu.Unlock()
		a.saveState()

	case "permission_mode":
		if err := a.setPermissionMode(ctx, mode); err != nil {
			st.emitNoSeq("error", map[string]string{"message": "切换权限模式失败：" + err.Error()})
			return
		}
		st.emit("session.state", map[string]any{"id": conn.sid, "mode": a.permissionMode(ctx)})

	case "permission":
		st.mu.Lock()
		req, ok := st.perms[reqID]
		st.mu.Unlock()
		if !ok {
			st.emitNoSeq("error", map[string]string{"message": "审批请求已失效"})
			return
		}
		action := "deny"
		if allow != nil && *allow {
			action = "allow"
		}
		if _, err := a.crush.GrantPermission(ctx, wsID, crushapi.PermissionGrant{Permission: req, Action: action}); err != nil {
			st.emitNoSeq("error", map[string]string{"message": "审批失败：" + err.Error()})
			return
		}
		st.mu.Lock()
		delete(st.perms, reqID)
		st.mu.Unlock()
		st.emitNoSeq("permission.resolved", map[string]string{"request_id": reqID})

	case "sync":
		// 后端不维护重放缓冲：直接让客户端整份重放转录（行为等价且不会漏）。
		st.mu.Lock()
		seq, epochNow := st.seq, st.epoch
		st.mu.Unlock()
		conn.send(wireEvent{Kind: "session.resync", SID: st.sid, Data: map[string]any{"seq": seq, "epoch": epochNow}})

	default:
		st.emitNoSeq("error", map[string]string{"message": "未知命令：" + kind})
	}
}

// ---- 快照 ----

func (s *sessState) sendSnapshot(c *wsConn) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a := s.h.app

	wsID, wsPath, err := a.workspace(ctx)
	if err == nil {
		s.mu.Lock()
		s.wsID = wsID
		s.mu.Unlock()
	}

	state := "ready"
	var title string
	var isBusy bool
	if err == nil {
		if sess, err := a.crush.GetSession(ctx, wsID, s.sid); err == nil {
			isBusy = sess.IsBusy
			title = sess.Title
		}
	}
	if isBusy {
		state = "busy"
	}
	s.mu.Lock()
	s.busy = isBusy
	s.mu.Unlock()

	mode := a.permissionMode(ctx)
	prov, mdl := a.selectedModel(ctx)

	s.mu.Lock()
	perms := make([]map[string]any, 0, len(s.perms))
	for _, p := range s.perms {
		perms = append(perms, permissionPayload(p))
	}
	seq, epoch := s.seq, s.epoch
	s.mu.Unlock()

	init := map[string]any{
		"claude_code_version":    "crush",
		"current_permission_mode": mode,
		"commands":               []any{},
		"output_style":           "",
		"models":                 []any{},
	}
	if prov != "" && mdl != "" {
		init["models"] = []map[string]any{{"value": prov + "/" + mdl, "displayName": mdl}}
	}

	c.send(wireEvent{Kind: "session.snapshot", SID: s.sid, Data: map[string]any{
		"info": map[string]any{
			"id":    s.sid,
			"cwd":   wsPath,
			"state": state,
			"mode":  mode,
			"title": title,
		},
		"init":        init,
		"permissions": perms,
		"tasks":       []any{},
		"busy":        map[string]any{"compacting": false, "hooks": []any{}},
		"seq":         seq,
		"epoch":       epoch,
	}})
	c.send(wireEvent{Kind: "session.ready", SID: s.sid, Data: map[string]any{"init": init}})
}

// permissionPayload 把 crush 的 PermissionRequest 转成 ccweb 的 PermissionPayload。
func permissionPayload(p crushapi.PermissionRequest) map[string]any {
	name := p.ToolName
	if name == "" {
		name = "tool"
	}
	return map[string]any{
		"request_id":   p.ID,
		"tool_name":    name,
		"display_name": name,
		"description":  p.Description,
		"input":        p.Params,
		"blocked_path": p.Path,
		"tool_use_id":  p.ToolCallID,
	}
}

// ---- 轮询泵：消息增量 / 忙闲状态 ----

func (s *sessState) startPump() {
	s.mu.Lock()
	if s.pumped {
		s.mu.Unlock()
		return
	}
	s.pumped = true
	s.mu.Unlock()
	go s.pump()
}

func (s *sessState) pump() {
	for {
		if s.subCount() == 0 {
			time.Sleep(2 * time.Second)
			continue
		}
		s.tick()
		time.Sleep(700 * time.Millisecond)
	}
}

func (s *sessState) tick() {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	a := s.h.app

	wsID, _, err := a.workspace(ctx)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.wsID = wsID
	seeded := s.seeded
	s.mu.Unlock()

	sess, err := a.crush.GetSession(ctx, wsID, s.sid)
	if err != nil {
		return
	}
	msgs, err := a.crush.GetSessionMessages(ctx, wsID, s.sid)
	if err != nil {
		return
	}
	sortMessages(msgs)

	// 首轮：把已有消息全部标记为已完成（历史由 /api/history/transcript 铺），
	// 只同步忙闲状态，不重复推消息。
	if !seeded {
		s.mu.Lock()
		for _, m := range msgs {
			s.sent[m.ID] = &msgTrack{text: messageText(m), think: messageThinking(m), done: true}
		}
		s.seeded = true
		s.busy = sess.IsBusy
		s.mu.Unlock()
		state := "ready"
		if sess.IsBusy {
			state = "busy"
		}
		s.emitNoSeq("session.state", map[string]any{"id": s.sid, "state": state})
		return
	}

	lastID := ""
	if len(msgs) > 0 {
		lastID = msgs[len(msgs)-1].ID
	}

	// 逐条对比，产出增量与完整帧
	var lines []map[string]any
	s.mu.Lock()
	for _, m := range msgs {
		tr := s.sent[m.ID]
		if tr == nil {
			tr = &msgTrack{}
			s.sent[m.ID] = tr
		}
		if tr.done {
			continue
		}
		text := messageText(m)
		think := messageThinking(m)
		if strings.HasPrefix(text, tr.text) && len(text) > len(tr.text) {
			s.streamDelta(m, text[len(tr.text):], "text")
			tr.text = text
		}
		if strings.HasPrefix(think, tr.think) && len(think) > len(tr.think) {
			s.streamDelta(m, think[len(tr.think):], "thinking")
			tr.think = think
		}
		// 完成判据：有 finish part / 已不是最后一条 / 会话空闲
		if messageFinished(m) || m.ID != lastID || !sess.IsBusy {
			if line, ok := claudeLine(m, s.sid, ""); ok {
				lines = append(lines, line)
			}
			tr.done = true
		}
	}
	busyChanged := s.busy != sess.IsBusy
	s.busy = sess.IsBusy
	s.mu.Unlock()

	for _, line := range lines {
		s.emit("cli", line)
	}
	if busyChanged {
		state := "ready"
		if sess.IsBusy {
			state = "busy"
		} else {
			s.emit("cli", map[string]any{"type": "result", "subtype": "success", "is_error": false})
		}
		s.emit("session.state", map[string]any{"id": s.sid, "state": state})
	}
}

// streamDelta 发一条流式增量（前端只认 content_block_delta）。
func (s *sessState) streamDelta(m crushapi.Message, piece, kind string) {
	delta := map[string]any{"type": "text_delta", "text": piece}
	if kind == "thinking" {
		delta = map[string]any{"type": "thinking_delta", "thinking": piece}
	}
	s.emit("cli", map[string]any{
		"type":       "stream_event",
		"uuid":       m.ID,
		"session_id": s.sid,
		"event": map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": delta,
		},
	})
}

// ---- SSE：审批请求 ----

// subscribeSSE 订阅 workspace 事件流，处理 permission_request。每个
// workspace 只订阅一次。
func (h *hub) subscribeSSE(wsID string) {
	h.mu.Lock()
	if h.sse[wsID] {
		h.mu.Unlock()
		return
	}
	h.sse[wsID] = true
	h.mu.Unlock()

	go func() {
		for {
			ctx, cancel := context.WithCancel(context.Background())
			ch, err := events.Subscribe(ctx, h.app.crush.BaseURL(), wsID)
			if err != nil {
				log.Printf("sse subscribe: %v", err)
				cancel()
				time.Sleep(3 * time.Second)
				continue
			}
			for ev := range ch {
				h.handleEvent(ev)
			}
			cancel()
			time.Sleep(2 * time.Second)
		}
	}()
}

// handleEvent 处理单条 SSE 事件。
func (h *hub) handleEvent(ev events.Event) {
	// 内层信封：{"type": ..., "payload": {...}}
	var inner struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(ev.Payload, &inner); err != nil {
		return
	}
	payload := ev.Payload
	if len(inner.Payload) > 0 {
		payload = inner.Payload
	}

	switch ev.Type {
	case events.EventPermissionRequest:
		var req crushapi.PermissionRequest
		if err := json.Unmarshal(payload, &req); err != nil || req.ID == "" {
			return
		}
		st, ok := h.lookup(req.SessionID)
		if !ok {
			st = h.state(req.SessionID)
		}
		st.mu.Lock()
		st.perms[req.ID] = req
		st.mu.Unlock()
		st.emit("permission", permissionPayload(req))

	case events.EventQuestionRequest:
		// crush 的 AskUserQuestion 批处理：ccweb 的问卷面板形状不同，MVP 先
		// 提示并跳过（可在 TUI 里回答）。agent 会一直等到有答案，属已知限制。
		var req struct {
			SessionID string `json:"session_id"`
			Questions []struct {
				Question string `json:"question"`
			} `json:"questions"`
		}
		if json.Unmarshal(payload, &req) == nil {
			msg := "crush 提出了问题（AskUserQuestion），当前 Web 端暂不支持回答，请到 TUI 处理"
			if st, ok := h.lookup(req.SessionID); ok {
				st.emitNoSeq("error", map[string]string{"message": msg})
			}
		}

	case events.EventRunComplete:
		var p struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(payload, &p)
		if st, ok := h.lookup(p.SessionID); ok {
			st.mu.Lock()
			st.busy = false
			st.mu.Unlock()
		}
	}
}

// broadcastSys 给系统通道广播（侧栏强制刷新用）。
func (h *hub) broadcastSys(kind string, data any) {
	h.mu.Lock()
	subs := make([]*wsConn, 0, len(h.sys))
	for c := range h.sys {
		subs = append(subs, c)
	}
	h.mu.Unlock()
	for _, c := range subs {
		c.send(wireEvent{Kind: kind, Data: data})
	}
}
