package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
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
	timers map[string]*time.Timer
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
		h:      h,
		sid:    sid,
		epoch:  randHex(8),
		subs:   map[*wsConn]bool{},
		sent:   map[string]*msgTrack{},
		perms:  map[string]crushapi.PermissionRequest{},
		timers: map[string]*time.Timer{},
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

// ---- 审批卡：自动放行 / 超时保护 / 跨客户端同步 ----

// permTimeout 是审批卡的等待上限。超过后前端卡片撤掉、服务端收到
// deny，agent 的下一次工具调用会拿到「权限被拒」，由它自己决定是
// 终止任务还是换个工具继续。默认 600 秒，可用 CCRUSH_PERM_TIMEOUT
// （time.ParseDuration 格式，如 20s）在测试环境缩短。
var permTimeout = func() time.Duration {
	if v := os.Getenv("CCRUSH_PERM_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return 600 * time.Second
}()

// autoApproveTools 是「在工作目录内可以直接放行」的工具。这些都是
// 文件读写类：Path 已经指到要动的目录，工作目录内的改动本来就是
// 用户点开发的那个目录，不该再让人点一次。
var autoApproveTools = map[string]bool{
	"write":    true,
	"edit":     true,
	"multiedit": true,
}

// insideDir 判断 p 是否落在 dir 之内（或就是 dir）。p 可能是相对路径
// （crush 对工作目录内文件用相对 Path），一律按 dir 解析。
func insideDir(dir, p string) bool {
	if p == "" || dir == "" {
		return false
	}
	d := filepath.Clean(dir)
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(d, abs)
	}
	abs = filepath.Clean(abs)
	if abs == d {
		return true
	}
	return strings.HasPrefix(abs, d+string(filepath.Separator))
}

// shouldAutoApprove 判断一条审批请求能否直接放行：工具是文件读写类、
// 服务端没标危险、且目标目录在当前 workspace 之内。
func (h *hub) shouldAutoApprove(req crushapi.PermissionRequest) bool {
	if !autoApproveTools[strings.ToLower(req.ToolName)] {
		return false
	}
	if req.Danger != "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, wsPath, err := h.app.workspace(ctx)
	if err != nil || wsPath == "" {
		return false
	}
	return insideDir(wsPath, req.Path)
}

// grantAuto 在后台会话级放行一条请求（不弹卡）。失败只记日志：前端
// 之后若仍收到这张卡，用户手动点一次即可。
func (h *hub) grantAuto(req crushapi.PermissionRequest) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wsID, _, err := h.app.workspace(ctx)
		if err != nil {
			log.Printf("auto approve: workspace: %v", err)
			return
		}
		if _, err := h.app.crush.GrantPermission(ctx, wsID, crushapi.PermissionGrant{
			Permission: req, Action: "allow_session",
		}); err != nil {
			log.Printf("auto approve %s: %v", req.ID, err)
		}
	}()
}

// armPerm 记录一条待审批请求并为它起一个 permTimeout 定时器。
func (s *sessState) armPerm(req crushapi.PermissionRequest) {
	s.mu.Lock()
	s.perms[req.ID] = req
	if t, ok := s.timers[req.ID]; ok {
		t.Stop()
	}
	s.timers[req.ID] = time.AfterFunc(permTimeout, func() { s.expirePerm(req.ID) })
	s.mu.Unlock()
}

// clearPerm 取出并删除一条待审批请求（顺带停掉它的定时器）。
func (s *sessState) clearPerm(id string) (crushapi.PermissionRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.perms[id]
	if ok {
		delete(s.perms, id)
	}
	if t, ok := s.timers[id]; ok {
		t.Stop()
		delete(s.timers, id)
	}
	return req, ok
}

// clearPermByToolCall 按 tool_call_id 找到请求并删除（crush 的
// permission_notification 只带 tool_call_id）。
func (s *sessState) clearPermByToolCall(toolCallID string) (crushapi.PermissionRequest, bool) {
	if toolCallID == "" {
		return crushapi.PermissionRequest{}, false
	}
	s.mu.Lock()
	id := ""
	for pid, req := range s.perms {
		if req.ToolCallID == toolCallID {
			id = pid
			break
		}
	}
	s.mu.Unlock()
	if id == "" {
		return crushapi.PermissionRequest{}, false
	}
	return s.clearPerm(id)
}

// clearAllPerms 清空本会话全部待审批请求并广播撤卡（run_complete 时
// agent 已经不在等审批了，留着只会变成一地僵尸卡）。
func (s *sessState) clearAllPerms() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.perms))
	for id := range s.perms {
		ids = append(ids, id)
		delete(s.perms, id)
	}
	for id, t := range s.timers {
		t.Stop()
		delete(s.timers, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.emitNoSeq("permission.resolved", map[string]string{"request_id": id})
	}
}

// expirePerm 处理一条超时未决的审批：回传 deny（agent 收到「权限被拒」
// 自行决定后续动作），撤掉所有客户端上的卡片，并把会话状态刷新一遍。
func (s *sessState) expirePerm(id string) {
	req, ok := s.clearPerm(id)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	wsID, _, werr := s.h.app.workspace(ctx)
	if werr == nil {
		if _, err := s.h.app.crush.GrantPermission(ctx, wsID, crushapi.PermissionGrant{
			Permission: req, Action: "deny",
		}); err != nil {
			log.Printf("permission timeout deny %s: %v", id, err)
		}
	}

	s.emitNoSeq("permission.resolved", map[string]string{"request_id": id})
	s.emitNoSeq("error", map[string]string{
		"message": "审批等待超过 10 分钟，已自动拒绝；agent 会收到 deny 并自行决定结束任务或改用其它工具",
	})

	if werr != nil {
		return
	}
	if sess, err := s.h.app.crush.GetSession(ctx, wsID, s.sid); err == nil {
		state := "ready"
		if sess.IsBusy {
			state = "busy"
		}
		s.mu.Lock()
		s.busy = sess.IsBusy
		s.mu.Unlock()
		s.emitNoSeq("session.state", map[string]any{"id": s.sid, "state": state})
	}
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
		a.dispatch(conn, cmd.Kind, cmd.Text, cmd.Model, cmd.Mode, cmd.RequestID, cmd.Allow, cmd.Since, cmd.Epoch, cmd.Attachments)
	}
}

func (h *hub) lookup(sid string) (*sessState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.sessions[sid]
	return st, ok
}

// parseAttachments 把 ccweb 的 WireAttachment（name/media_type/data=base64）
// 转成 crush 的 Attachment。crush 的 Content 字段本身在 JSON 里就是 base64，
// 所以这里只校验、不解码。
func parseAttachments(raw json.RawMessage) ([]crushapi.Attachment, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var incoming []struct {
		Name      string `json:"name"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	}
	if err := json.Unmarshal(raw, &incoming); err != nil {
		return nil, fmt.Errorf("JSON 格式错误：%w", err)
	}
	out := make([]crushapi.Attachment, 0, len(incoming))
	for _, a := range incoming {
		if a.Name == "" || a.Data == "" {
			continue
		}
		if _, err := base64.StdEncoding.DecodeString(a.Data); err != nil {
			return nil, fmt.Errorf("%s：%w", a.Name, err)
		}
		out = append(out, crushapi.Attachment{
			FilePath: a.Name, FileName: a.Name, MimeType: a.MediaType, Content: a.Data,
		})
	}
	return out, nil
}

// dispatch 处理上行命令。
func (a *app) dispatch(conn *wsConn, kind, text, model, mode, reqID string, allow *bool, since uint64, epoch string, rawAttachments json.RawMessage) {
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
		// /compact 是 crush 服务端真实存在的「手动压缩」能力，不是普通提示词，
		// 必须拦下来走 /summarize；否则模型只会把 "/compact" 当一句话读。
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), "/compact") {
			if err := a.crush.SummarizeSession(ctx, wsID, conn.sid); err != nil {
				st.emitNoSeq("error", map[string]string{"message": "压缩失败：" + err.Error()})
				return
			}
			st.emit("cli", map[string]any{
				"type":    "result",
				"subtype": "compact",
				"message": "上下文已压缩",
			})
			return
		}
		atts, aerr := parseAttachments(rawAttachments)
		if aerr != nil {
			st.emitNoSeq("error", map[string]string{"message": "附件解析失败：" + aerr.Error()})
			return
		}
		err = a.crush.SendMessage(ctx, wsID, crushapi.AgentMessage{
			SessionID: conn.sid, Prompt: text, Attachments: atts,
		})
		if err != nil {
			st.emitNoSeq("error", map[string]string{"message": "发送失败：" + err.Error()})
			return
		}
		// 广播回显（ccweb 按 last user bubble 去重，自己那条不会重复画）
		st.emit("prompt.echo", map[string]any{"text": text})

	case "interrupt":
		if err := a.crush.CancelSession(ctx, wsID, conn.sid); err != nil {
			st.emitNoSeq("error", map[string]string{"message": "取消失败：" + err.Error()})
			return
		}
		// cancel 成功后立刻给前端一次反馈,不依赖 SSE run_complete 的时序:
		// 先本地确认会话真的空闲了,再推 ready,按钮才会从「停止」复位。
		if sess, err := a.crush.GetSession(ctx, wsID, conn.sid); err == nil && !sess.IsBusy {
			st.mu.Lock()
			st.busy = false
			st.mu.Unlock()
			st.emit("cli", map[string]any{"type": "result", "subtype": "success", "is_error": false})
			st.emit("session.state", map[string]any{"id": st.sid, "state": "ready"})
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
		req, ok := st.clearPerm(reqID)
		if !ok {
			st.emitNoSeq("error", map[string]string{"message": "审批请求已失效（可能已被其它客户端处理或已超时）"})
			return
		}
		action := "deny"
		if allow != nil && *allow {
			// 用 allow_session 而不是 allow：同会话内同工具/同目录的后续
			// 请求不再逐条弹卡，这是「反复弹窗」的直接克星。
			action = "allow_session"
		}
		if _, err := a.crush.GrantPermission(ctx, wsID, crushapi.PermissionGrant{Permission: req, Action: action}); err != nil {
			// 授权失败就把请求放回去，让用户还能再点一次。
			st.armPerm(req)
			st.emitNoSeq("error", map[string]string{"message": "审批失败：" + err.Error()})
			return
		}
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
		// 建立会话时订阅该 workspace 的 crush 事件流，否则 permission_request
		// 永远不会转成 WS 的 permission 帧，前端审批弹窗也就不会出现。
		a.hub.subscribeSSE(wsID)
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
		// 单次 tick 出错不能带死整个推流协程：panic 会被吞掉、协程退出，
		// 表现就是「以后再也不推任何东西」，极难排查。这里兜住并打日志。
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("pump panic (session %s): %v", s.sid, r)
				}
			}()
			s.tick()
		}()
		time.Sleep(700 * time.Millisecond)
	}
}

func (s *sessState) tick() {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	a := s.h.app

	wsID, _, err := a.workspace(ctx)
	if err != nil {
		log.Printf("tick workspace (session %s): %v", s.sid, err)
		return
	}
	s.mu.Lock()
	s.wsID = wsID
	seeded := s.seeded
	s.mu.Unlock()

	sess, err := a.crush.GetSession(ctx, wsID, s.sid)
	if err != nil {
		log.Printf("tick session (session %s): %v", s.sid, err)
		return
	}
	msgs, err := a.crush.GetSessionMessages(ctx, wsID, s.sid)
	if err != nil {
		log.Printf("tick messages (session %s): %v", s.sid, err)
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

	// 逐条对比，产出增量与完整帧。
	//
	// **不能在持锁时调 emit**：Go 的 sync.Mutex 不可重入，emit 内部还要拿
	// 同一把 s.mu，会当场自锁死——正是「回答已经出来了、页面却一直不动、
	// 切走标签再回来才显示」的根因（推流协程第一次发增量就永久卡死）。
	// 所以这里先把要发的东西攒进切片，解锁后再统一推送。
	type pendingDelta struct {
		msg   crushapi.Message
		piece string
		kind  string
	}
	var (
		dels  []pendingDelta
		lines []map[string]any
	)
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
		// 只对非 user 消息做增量：user 回显由 prompt.echo 负责，
		// 否则用户自己那句话会被逐字画进助手气泡里。
		if m.Role != "user" {
			text := messageText(m)
			think := messageThinking(m)
			if strings.HasPrefix(text, tr.text) && len(text) > len(tr.text) {
				dels = append(dels, pendingDelta{m, text[len(tr.text):], "text"})
				tr.text = text
			}
			if strings.HasPrefix(think, tr.think) && len(think) > len(tr.think) {
				dels = append(dels, pendingDelta{m, think[len(tr.think):], "thinking"})
				tr.think = think
			}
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

	for _, d := range dels {
		s.streamDelta(d.msg, d.piece, d.kind)
	}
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

// loopSubscribe 在后台周期性地确保当前 workspace 的 SSE 已经订阅。
// workspace id 每次 crush server 重启都会变，所以不是订阅一次就完事；
// subscribeSSE 自身按 wsID 幂等，重复调用无副作用。
func (h *hub) loopSubscribe() {
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			wsID, _, err := h.app.workspace(ctx)
			cancel()
			if err == nil && wsID != "" {
				h.subscribeSSE(wsID)
			}
			time.Sleep(15 * time.Second)
		}
	}()
}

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
		// 工作目录内的文件读写直接放行，不往任何客户端弹卡。
		if h.shouldAutoApprove(req) {
			h.grantAuto(req)
			return
		}
		st, ok := h.lookup(req.SessionID)
		if !ok {
			st = h.state(req.SessionID)
		}
		st.armPerm(req)
		st.emit("permission", permissionPayload(req))

	case events.EventPermissionNotification:
		// 任意客户端（本 web、crush-web、TUI）解决了一条审批，服务端都会
		// 发这条通知。按 tool_call_id 撤掉所有客户端上的对应卡片，多个
		// 标签页/设备之间就不会堆一排僵尸卡。
		var n struct {
			SessionID  string `json:"session_id"`
			ToolCallID string `json:"tool_call_id"`
			Granted    bool   `json:"granted"`
			Denied     bool   `json:"denied"`
			Cancelled  bool   `json:"cancelled"`
		}
		if err := json.Unmarshal(payload, &n); err != nil {
			return
		}
		st, ok := h.lookup(n.SessionID)
		if !ok {
			return
		}
		req, ok := st.clearPermByToolCall(n.ToolCallID)
		if !ok {
			return
		}
		st.emitNoSeq("permission.resolved", map[string]string{"request_id": req.ID})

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
			// 不能只翻内部 busy:下一轮 tick 里 s.busy 和 sess.IsBusy 都是
			// false,busyChanged 判不出来,就再也不推 session.state 了,
			// 前端会一直卡在「运行中」、停止/发送按钮都不复位。这里必须
			// 主动把 ready 推下去(用户点停止后就是靠它退出的)。
			st.clearAllPerms()
			st.mu.Lock()
			wasBusy := st.busy
			st.busy = false
			st.mu.Unlock()
			if wasBusy {
				st.emit("cli", map[string]any{"type": "result", "subtype": "success", "is_error": false})
				st.emit("session.state", map[string]any{"id": st.sid, "state": "ready"})
			}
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
