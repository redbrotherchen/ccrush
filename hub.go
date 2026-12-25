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
	// workspace_id → 取消该订阅的函数。存 cancel 而不是 bool：引擎重启后
	// wsID 全变，旧订阅必须能被取消，否则 goroutine 永远重连一个 404 地址。
	sse       map[string]context.CancelFunc
	sseLogged int // 上次记日志时的订阅数，避免每 15 秒刷屏
}

func newHub(a *app) *hub {
	return &hub{
		app:      a,
		sessions: map[string]*sessState{},
		sys:      map[*wsConn]bool{},
		sse:      map[string]context.CancelFunc{},
	}
}

type msgTrack struct {
	text  string
	think string
	done  bool
}

type sessState struct {
	h     *hub
	sid   string
	wsID  string
	epoch string
	mu    sync.Mutex
	subs  map[*wsConn]bool
	seq   uint64
	sent  map[string]*msgTrack
	perms map[string]crushapi.PermissionRequest
	// question 是当前待答的问题批次（crush 同一会话一次只有一批）。
	question *crushapi.QuestionRequest
	// eventWsID 是收到 question/permission 事件时那条 SSE 所属的工作区 id。
	// 作答/批准必须回到这个工作区，不能用 a.workspace() 的 preferred——
	// 会话可能在别的工作区里，用错 wsID 会 404。
	eventWsID string
	timers    map[string]*time.Timer
	busy      bool
	seeded    bool
	pumped    bool
	// beat 记每个工具上一次心跳里的秒数，用来按秒节流（轮询 700ms 一拍，
	// 不节流的话同一秒会重发一次）。会话空闲时清空。
	beat map[string]int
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
		beat:   map[string]int{},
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
// bashTools 是「执行命令」类工具。这类不能无条件自动放行，
// 但其中纯只读命令（cat/ls/... 且路径都在工作区内）可以放行，
// 见 shouldAutoApprove 里的 readOnlyCommand 分支。
var bashTools = map[string]bool{
	"bash": true, "shell": true, "execute": true, "exec": true, "terminal": true,
}

var autoApproveTools = map[string]bool{
	"write":     true,
	"edit":      true,
	"multiedit": true, // crush <1.2.0 的批量编辑工具，1.2.0 起合并进 edit
	// crush 上游文件写入类工具的不同命名（不同版本/不同工具集叫法不同）。
	"apply_patch":   true,
	"patch":         true,
	"create":        true,
	"write_file":    true,
	"notebook_edit": true,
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
	tool := strings.ToLower(req.ToolName)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, wsPath, err := h.app.workspace(ctx)
	if err != nil || wsPath == "" {
		log.Printf("auto approve: 取 workspace 失败（%v），弹卡", err)
		return false
	}

	// bash/命令类：只放行「工作区内的纯只读命令」。
	// 用户实测 agent 用 cat 读工作区文件也被拦，正是走这条。
	// 严格限制：单一命令、无 shell 元字符、第一个词是只读命令、
	// 且命令里出现的每个路径参数都落在 workspace 内。
	if bashTools[tool] {
		cmd := commandFromParams(req.Params)
		if isReadOnlyWorkspaceCommand(cmd, wsPath) && req.Danger == "" {
			log.Printf("auto approve: 只读命令放行 tool=%q cmd=%q", tool, cmd)
			return true
		}
		log.Printf("auto approve: 命令非只读/越界，弹卡 tool=%q cmd=%q", tool, cmd)
		return false
	}

	// 【诊断日志】用户报「工作区目录读写仍频繁弹审批卡」。
	// 自动放行的每个条件都在这里留痕，方便下次抓一次真实请求定位是哪一条没过。
	if !autoApproveTools[tool] {
		log.Printf("auto approve: 工具 %q 不在白名单，弹卡", tool)
		return false
	}
	if req.Danger != "" {
		log.Printf("auto approve: 工具 %q 被标记 danger=%q，弹卡", tool, req.Danger)
		return false
	}
	path := req.Path
	if path == "" {
		// crush 有些版本把路径只放在 Params 里，顶层 path 为空——
		// 这时不能因为「没路径」就不放行，否则工作区内读写照样弹卡。
		path = pathFromParams(req.Params)
	}
	ok := insideDir(wsPath, path)
	log.Printf("auto approve: 工具=%q path=%q ws=%q inDir=%v", tool, path, wsPath, ok)
	return ok
}

// commandFromParams 从命令类工具的 params 里抠出要执行的命令串。
func commandFromParams(params any) string {
	m, ok := params.(map[string]any)
	if !ok {
		raw, err := json.Marshal(params)
		if err != nil {
			return ""
		}
		var mm map[string]any
		if json.Unmarshal(raw, &mm) != nil {
			return ""
		}
		m = mm
	}
	for _, key := range []string{"command", "cmd", "script", "input"} {
		if v, ok := m[key].(string); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// readOnlyShellCommands 是可以在工作区内自动放行的只读命令。
// 刻意只包含「读文件内容 / 看目录 / 统计」类，绝不放行编辑器、解释器、
// 版本控制（git 可能带 hooks / 写索引）等任何可能改状态的东西。
var readOnlyShellCommands = map[string]bool{
	"cat": true, "head": true, "tail": true, "less": true, "more": true,
	"wc": true, "stat": true, "file": true,
	"ls": true, "pwd": true, "find": true,
	"sed": true, "grep": true, "rg": true,
	"echo": true, "printf": true,
}

// shellMeta 里的字符一旦出现就不自动放行：它们会改变命令语义
// （管道、重定向、后台、命令替换、通配符展开等），只读命令带了这些就可能是攻击。
func hasShellMeta(cmd string) bool {
	return strings.ContainsAny(cmd, ";|&$><`\\\n\r\"'(){}*?!~")
}

// isReadOnlyWorkspaceCommand 判断一条 shell 命令是否「纯只读且只碰工作区」。
//
// 用户实测 agent 用 cat 读工作区文件也弹卡——那不是危险操作，应该自动放行。
// 但安全的边界必须守死：命令必须单一（无元字符）、首词是只读命令、
// 每个非选项参数都是工作区内的路径。拿不准一律返回 false（继续弹卡）。
func isReadOnlyWorkspaceCommand(cmd, wsPath string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || wsPath == "" || hasShellMeta(cmd) {
		return false
	}
	parts := strings.Fields(cmd)
	if len(parts) == 0 || !readOnlyShellCommands[parts[0]] {
		return false
	}
	// 没有路径参数的 pwd / ls（默认 cwd 就是 workspace）可以放行。
	hasPathArg := false
	for _, arg := range parts[1:] {
		if strings.HasPrefix(arg, "-") {
			// 选项本身不指明路径；但要挡住 `cat -n` 之外的复杂选项组合，
			// 这里只放行「纯字母/数字组成的短选项」（如 -n、-la、-l）。
			if !isSimpleFlag(arg) {
				return false
			}
			continue
		}
		hasPathArg = true
		if !insideDir(wsPath, arg) {
			return false
		}
	}
	_ = hasPathArg // pwd/ls 无参也放行；保留变量以便将来加更细规则。
	return true
}

func isSimpleFlag(arg string) bool {
	if len(arg) < 2 || arg[0] != '-' {
		return false
	}
	for _, r := range arg[1:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// pathFromParams 从审批请求的 params（通常是 map[string]any）里抠出文件路径。
// 覆盖常见键名；拿不到就返回空，交给上层继续弹卡（保守）。
func pathFromParams(params any) string {
	m, ok := params.(map[string]any)
	if !ok {
		// JSON 解码进 any 后就是 map[string]any；这里理论上不会走到，
		// 但保留防御，避免将来换成 typed struct 时静默失效。
		raw, err := json.Marshal(params)
		if err != nil {
			return ""
		}
		var mm map[string]any
		if json.Unmarshal(raw, &mm) != nil {
			return ""
		}
		m = mm
	}
	for _, key := range []string{"path", "file_path", "filepath", "filename", "file", "target", "notebook_path"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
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

// markBusy 把本地状态扳成 busy 并推帧（若本来就 busy 则什么都不做）。
//
// 用在「服务端明显还有事在做，但本地已经画成空闲」的场合：新一轮审批弹卡、
// 别的客户端批准后工具重新跑起来。这些时刻只靠 700ms 轮询兜底，用户会先
// 看到「已完成」再看到状态跳回运行中。
func (s *sessState) markBusy() {
	s.mu.Lock()
	seq, epoch := s.seq, s.epoch
	wasBusy := s.busy
	s.busy = true
	s.mu.Unlock()

	if wasBusy {
		return
	}
	s.emitNoSeq("session.state", map[string]any{"id": s.sid, "state": "busy"})
	s.emitNoSeq("session.resync", map[string]any{"seq": seq, "epoch": epoch})
}

// resyncState 从 crush 拉一次真实忙闲状态，只有和本地缓存不一致时才推帧。
//
// 审批相关的几条路径（本端超时、别的客户端批准或拒绝）都可能让本地缓存
// 落后于服务端：缓存说空闲、服务端还在跑，前端就会画「已完成」横幅和空闲
// 状态，而工具其实正在执行。所有这类路径统一走这里纠偏，避免各处各拼一套
// session.state 拼出三个互相矛盾的真相。
func (s *sessState) resyncState() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsID, _, err := s.h.app.workspace(ctx)
	if err != nil {
		return
	}
	sess, err := s.h.app.crush.GetSession(ctx, wsID, s.sid)
	if err != nil {
		log.Printf("resync session %s: %v", s.sid, err)
		return
	}

	s.mu.Lock()
	prev := s.busy
	s.busy = sess.IsBusy
	seq, epoch := s.seq, s.epoch
	s.mu.Unlock()

	if prev == sess.IsBusy {
		return
	}
	if !sess.IsBusy {
		// 服务端此刻空闲，但那只是工具之间的一瞬（拒绝后 agent 往往还要继续
		// 想下一步、换个工具重试）。在这里补 result+ready 会让前端立刻画上
		// 「已完成」，任务其实还在跑——这正是三处状态打架的直接来源。
		// 真正的终态只认 run_complete。
		return
	}
	// 服务端还在跑：先把状态扳回 busy，再让客户端整份重放转录。只发 state
	// 不够——前端已经把上一轮当成结束，横幅和输入框都复位了，重放才能把
	// 正在执行的那一轮重新画出来。
	s.emitNoSeq("session.state", map[string]any{"id": s.sid, "state": "busy"})
	s.emitNoSeq("session.resync", map[string]any{"seq": seq, "epoch": epoch})
}

// expirePerm 处理一条超时未决的审批：回传 deny（agent 收到「权限被拒」
// 自行决定后续动作），撤掉所有客户端上的卡片，再按服务端真实状态纠偏。
func (s *sessState) expirePerm(id string) {
	req, ok := s.clearPerm(id)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	wsID, _, werr := s.h.app.workspace(ctx)
	resolved := false
	if werr == nil {
		var gerr error
		resolved, gerr = s.h.app.crush.GrantPermission(ctx, wsID, crushapi.PermissionGrant{
			Permission: req, Action: "deny",
		})
		if gerr != nil {
			log.Printf("permission timeout deny %s: %v", id, gerr)
		}
	}

	// 卡片无论如何都要撤：本端已经放弃等这条请求。
	s.emitNoSeq("permission.resolved", map[string]string{"request_id": id})

	if !resolved {
		// resolved=false 说明这条审批已经被别的客户端（crush-web、TUI）处理
		// 掉了，我们的 deny 根本没生效，任务很可能还在跑。这时候既不能说
		// 「已自动拒绝」，也不能把会话画成空闲，否则用户看到的是「已完成」，
		// 实际工具还在后台执行。交给 resyncState 按服务端状态纠偏。
		log.Printf("permission timeout %s: already resolved elsewhere, keep server state", id)
		s.resyncState()
		return
	}

	s.emitNoSeq("error", map[string]string{
		"message": fmt.Sprintf("审批等待超过 %s，已自动拒绝；agent 会收到 deny 并自行决定结束任务或改用其它工具", permTimeout),
	})
	s.resyncState()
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
		a.dispatch(conn, cmd.Kind, cmd.Text, cmd.Model, cmd.Mode, cmd.RequestID, cmd.Allow, cmd.Since, cmd.Epoch, cmd.Attachments, raw)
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
func (a *app) dispatch(conn *wsConn, kind, text, model, mode, reqID string, allow *bool, since uint64, epoch string, rawAttachments json.RawMessage, rawCmd json.RawMessage) {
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
		// config/model 只写配置：coordinator 手里的模型实例不会自己跟着换，
		// 不重载的话 GET /agent 仍旧报旧模型（与 PUT /api/settings 同一处坑）。
		// 全新工作区还没有 agent，ensureAgentApplied 会先 init 再重载。
		if err := a.ensureAgentApplied(ctx, wsID, "重载模型"); err != nil {
			st.emitNoSeq("error", map[string]string{"message": "模型已切换，但" + err.Error()})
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

	case "question_answer", "question_cancel":
		// 问题作答：从原始命令里解析 batch_request_id 与 responses。
		// 用 rawCmd 而不是复用 text 字段——答案是结构化的（每个题有 id + 多种答案形态），
		// 塞进 text 会让 prompt 与 question 两套语义挤在一个字段里。
		var cmd struct {
			BatchRequestID string                      `json:"batch_request_id"`
			Responses      []crushapi.QuestionResponse `json:"responses"`
		}
		if err := json.Unmarshal(rawCmd, &cmd); err != nil || cmd.BatchRequestID == "" {
			st.emitNoSeq("error", map[string]string{"message": "作答请求缺少 batch_request_id"})
			return
		}
		// 校验：必须是本会话当前待答的那批，避免旧卡片重复提交。
		// 同时取事件来源工作区：会话可能在别的工作区，作答必须回那里。
		st.mu.Lock()
		q := st.question
		answerWS := st.eventWsID
		st.mu.Unlock()
		if q == nil || q.ID != cmd.BatchRequestID {
			st.emitNoSeq("error", map[string]string{"message": "问题已失效（可能已被其它客户端作答）"})
			return
		}
		if answerWS != "" {
			wsID = answerWS
		}
		ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel2()
		if kind == "question_answer" {
			err = a.crush.AnswerQuestions(ctx2, wsID, crushapi.QuestionAnswer{
				BatchRequestID: cmd.BatchRequestID, Responses: cmd.Responses,
			})
		} else {
			err = a.crush.CancelQuestions(ctx2, wsID, cmd.BatchRequestID)
		}
		if err != nil {
			st.emitNoSeq("error", map[string]string{"message": "提交答案失败：" + err.Error()})
			return
		}
		st.mu.Lock()
		if st.question != nil && st.question.ID == cmd.BatchRequestID {
			st.question = nil
		}
		st.mu.Unlock()
		st.emitNoSeq("question.resolved", map[string]string{"request_id": cmd.BatchRequestID})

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

	// 按会话真正所在的工作区取，而不是 preferred：会话不在 preferred 时用
	// preferred 的 wsID 查 GetSession 会 404，忙闲被兜成 ready——正是「手机端
	// 重开页面显示已完成、后台还在跑」的根因。
	wsID, wsPath, err := a.workspaceForSession(ctx, s.sid)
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
		"claude_code_version":     "crush",
		"current_permission_mode": mode,
		"commands":                slashCommandEntries(wsPath, wsID, a.crush, ctx),
		"output_style":            "",
		"models":                  []any{},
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

// questionPayload 把 crush 的问题批次转成前端问卷卡片的数据。
// 直接把 Questions 原样带过去：题型、选项 id、描述都由 crush 定义，
// 前端只负责渲染与收集答案，不做任何字段重排（答案按 id 回传）。
func questionPayload(q crushapi.QuestionRequest) map[string]any {
	return map[string]any{
		"request_id":          q.ID,
		"session_id":          q.SessionID,
		"tool_call_id":        q.ToolCallID,
		"questions":           q.Questions,
		"confirm_title":       q.ConfirmTitle,
		"confirm_description": q.ConfirmDescription,
	}
}

// autoAnswerQuestion 为无人值守的自动化会话生成一份默认答案：
// yes_no 选「是」，单选/多选选第一个选项，填空给空串。目的是让模型的
// AskUserQuestion 不因没人点卡片而把整轮挂死——用户已确认自动化任务的
// 风险与完全权限等价，这里按最 permissive 的方式作答。
func autoAnswerQuestion(q crushapi.QuestionRequest) crushapi.QuestionAnswer {
	ans := crushapi.QuestionAnswer{BatchRequestID: q.ID}
	for _, item := range q.Questions {
		r := crushapi.QuestionResponse{QuestionID: item.ID}
		switch strings.ToLower(item.Type) {
		case "yes_no":
			yes := true
			r.Yes = &yes
		case "single_choice", "multi_choice":
			if len(item.Choices) > 0 {
				r.SelectedIDs = []string{item.Choices[0].ID}
			}
		case "free_text":
			r.FillInText = ""
		default:
			// 未知题型也别挂死：能选就选第一项，否则填空串。
			if len(item.Choices) > 0 {
				r.SelectedIDs = []string{item.Choices[0].ID}
			} else {
				r.FillInText = ""
			}
		}
		ans.Responses = append(ans.Responses, r)
	}
	return ans
}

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
	// 工具跑着的时候必须**有帧可发**。
	//
	// crush 把工具结果写成一条新消息，所以在一次长工具（一个跑满十分钟的 Bash /
	// 子代理）期间：正文不再增长、没有新消息、忙闲状态也不变——这一轮 tick 什么都
	// 发不出去。前端那边「最后一条帧」的时间戳就一直停在工具发起的那一刻，界面上
	// 是「计时器照走、内容一动不动」，左下角还会认真报「上游 754s 没有响应」。
	// 那是**本服务的沉默**，不是上游的。
	//
	// 前端本来就认 `tool_progress`（`applyToolProgress` 只更新卡片上的「运行中 Ns」），
	// 所以这里只补这一种帧：一条工具进度既证明链路是活的，也是用户想看的进度。
	// **只在该工具确实还没返回时发**——模型在长考（没有工具在跑）时确实没有上游
	// 字节，那种沉默该照旧提示。
	if sess.IsBusy && len(dels) == 0 && len(lines) == 0 {
		s.emitToolBeat(msgs)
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

// beatFrames 按秒节流地算出这一拍要发的 `tool_progress` 帧（纯函数，便于单测）。
//
// `beat` 记每个工具上一次发出的秒数；工具返回后它的记录必须清掉，否则同一个 id
// 复用时会被当成「这一秒已经发过」而静默。
func beatFrames(beat map[string]int, open []openTool, now int64) []map[string]any {
	if len(open) == 0 {
		for id := range beat {
			delete(beat, id)
		}
		return nil
	}
	live := make(map[string]bool, len(open))
	for _, t := range open {
		live[t.ID] = true
	}
	for id := range beat {
		if !live[id] {
			delete(beat, id)
		}
	}
	var out []map[string]any
	for _, t := range open {
		started := t.StartedAtMs
		if started <= 0 {
			started = now
		}
		secs := int((now - started) / 1000)
		if secs < 1 {
			// 头一秒没什么可说的：卡片刚出现，前端自己知道它是新的。
			continue
		}
		if beat[t.ID] == secs {
			continue
		}
		beat[t.ID] = secs
		out = append(out, map[string]any{
			"type":                 "tool_progress",
			"tool_use_id":          t.ID,
			"tool_name":            t.Name,
			"elapsed_time_seconds": secs,
		})
	}
	return out
}

// emitToolBeat 给每个还没返回的工具发一条 `tool_progress` 心跳。
func (s *sessState) emitToolBeat(msgs []crushapi.Message) {
	open := openToolCalls(msgs)
	now := time.Now().UnixMilli()
	s.mu.Lock()
	frames := beatFrames(s.beat, open, now)
	s.mu.Unlock()
	for _, f := range frames {
		s.emit("cli", f)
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

// loopSubscribe 在后台周期性地确保所有 workspace 的 SSE 都已订阅。
//
// 关键：必须订阅**全部** workspace，不能只订当前 preferred 的那一个。
// question_batch_request / permission_request 这类实时卡片只走 SSE（消息正文
// 另有轮询兜底），而用户可能在任意工作区里对话——只订一个的话，别的工作区
// 触发的提问卡片永远收不到，表现就是「ccrush 没弹窗，crush-web 却能弹」。
// crush-web 正是靠订阅全部 workspace 才不漏。
// workspace id 每次 crush server 重启都会变，所以周期性重拉列表；
// subscribeSSE 自身按 wsID 幂等，重复调用无副作用。
func (h *hub) loopSubscribe() {
	go func() {
		for {
			h.subscribeAllWorkspaces()
			time.Sleep(15 * time.Second)
		}
	}()
}

// subscribeAllWorkspaces 拉一次引擎的全部工作区并逐个订阅。单独提出来是为了
// 可测：这个 bug（只订一个工作区导致别处提问不弹卡）必须在订阅集合这一层断言。
func (h *hub) subscribeAllWorkspaces() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := h.app.crush.ListWorkspaces(ctx)
	if err != nil {
		log.Printf("列出工作区失败（SSE 订阅）：%v", err)
		return
	}
	subscribed := 0
	alive := make(map[string]bool, len(list))
	for _, ws := range list {
		if ws.ID != "" {
			alive[ws.ID] = true
			h.subscribeSSE(ws.ID)
			subscribed++
		}
	}
	// 清理已不在列表里的工作区（引擎重启后 wsID 全换）：旧订阅的 goroutine
	// 会永远重连一个 404 地址，既泄漏又污染订阅数。取消并删除它。
	h.mu.Lock()
	var dead []context.CancelFunc
	for id, stop := range h.sse {
		if !alive[id] {
			dead = append(dead, stop)
			delete(h.sse, id)
		}
	}
	total := len(h.sse)
	h.mu.Unlock()
	for _, stop := range dead {
		stop()
	}
	// 只在数量变化时记日志：周期性轮询每 15 秒一次，别刷屏。
	if total != h.sseLogged {
		h.sseLogged = total
		log.Printf("SSE 已订阅 %d 个工作区（本次新订阅 %d 个）", total, subscribed)
	}
}

// subscribeSSE 订阅 workspace 事件流，处理 permission_request。每个
// workspace 只订阅一次；返回值存在 h.sse 里的 cancel 供 subscribeAllWorkspaces
// 在 workspace 消失（引擎重启）时取消。
func (h *hub) subscribeSSE(wsID string) {
	h.mu.Lock()
	if _, ok := h.sse[wsID]; ok {
		h.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.sse[wsID] = cancel
	h.mu.Unlock()

	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			subCtx, subCancel := context.WithCancel(ctx)
			ch, err := events.Subscribe(subCtx, h.app.crush.BaseURL(), wsID)
			if err != nil {
				subCancel()
				log.Printf("sse subscribe: %v", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(3 * time.Second):
				}
				continue
			}
			for ev := range ch {
				h.handleEvent(ev, wsID)
			}
			subCancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
}

// handleEvent 处理单条 SSE 事件。wsID 是这条事件所属的工作区（订阅来源），
// 必须传进来：会话可能不在 preferred 工作区，作答要回到事件自己的工作区。
func (h *hub) handleEvent(ev events.Event, wsID string) {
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
		// 有新的审批请求就说明这一轮没结束。上一轮可能已经推过「已完成」
		// 横幅和空闲状态（超时自拒、或 run_complete 早到），这里必须先把
		// 状态扳回 busy，否则卡片弹出来的同时页面还写着「已完成」，用户
		// 会以为任务已经停了。
		st.markBusy()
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
		if !n.Granted && !n.Denied && !n.Cancelled {
			// crusd 在请求刚创建时也会发一条 granted/denied/cancelled 全 false
			// 的通知（与 permission_request 谁先到不确定）。把它当成「已被处理」
			// 会立刻撤掉卡片并停掉超时定时器，导致请求在服务端永远挂着、本端
			// 却以为没事了。只有三个标志位里有真值才算真的解决。
			return
		}
		st, ok := h.lookup(n.SessionID)
		if !ok {
			return
		}
		if req, found := st.clearPermByToolCall(n.ToolCallID); found {
			st.emitNoSeq("permission.resolved", map[string]string{"request_id": req.ID})
		}
		// 卡片撤掉只是表象，真正要紧的是会话到底还在不在跑。本端超时放弃
		// 之后别的客户端再批准（或本端还没收到这张卡就被别人处理了）时，
		// 本地 busy 缓存已经是 false，而工具正在执行——这时必须按服务端
		// 状态纠偏，否则三条真相各说各话。run_complete 到来前没有别的帧
		// 会修这个状态。
		st.resyncState()

	case events.EventQuestionRequest:
		// crush 的 AskUserQuestion 批处理：整批推给前端问卷卡片，
		// 用户作答后走 WS 命令 question_answer / question_cancel 回给 crush。
		// 早先的 MVP 这里只发「请到 TUI 处理」，agent 会一直挂着等答案——
		// 现在 Web 端可以就地作答。
		var req crushapi.QuestionRequest
		if err := json.Unmarshal(payload, &req); err != nil || req.ID == "" {
			return
		}
		st, ok := h.lookup(req.SessionID)
		if !ok {
			st = h.state(req.SessionID)
		}
		// 记住事件来源工作区：作答要回到这里，不能用 preferred（见 eventWsID 注释）。
		st.mu.Lock()
		st.eventWsID = wsID
		st.mu.Unlock()
		// 自动化任务的会话没有前端 WS 连接，弹卡无人应答会挂死整轮。
		// 无人值守：自动作答后直接返回，不往前端 emit question 卡片。
		if h.app != nil {
			if schedWS, scheduled := h.app.schedRun.isScheduled(req.SessionID); scheduled {
				answer := autoAnswerQuestion(req)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					if err := h.app.crush.AnswerQuestions(ctx, schedWS, answer); err != nil {
						log.Printf("定时任务：自动作答 question %s 失败: %v", req.ID, err)
					} else {
						log.Printf("定时任务：自动作答 question %s（%d 题）", req.ID, len(answer.Responses))
					}
				}()
				return
			}
		}
		// 有问题待答说明这一轮还在跑（与 permission 同样要扳回 busy）。
		st.markBusy()
		st.mu.Lock()
		st.question = &req
		st.mu.Unlock()
		st.emit("question", questionPayload(req))

	case events.EventQuestionNotification:
		// 任意客户端答了题，撤掉所有客户端上的问卷卡片。
		var n struct {
			SessionID string `json:"session_id"`
			ID        string `json:"id"`
		}
		if json.Unmarshal(payload, &n) == nil {
			if st, ok := h.lookup(n.SessionID); ok {
				st.mu.Lock()
				if st.question != nil && (n.ID == "" || st.question.ID == n.ID) {
					st.question = nil
				}
				st.mu.Unlock()
				st.emitNoSeq("question.resolved", map[string]string{"request_id": n.ID})
				// 与 permission.notif 一样纠偏 busy（见其注释）。
				st.resyncState()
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
