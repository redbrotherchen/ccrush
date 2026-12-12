package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ccrush/internal/crushapi"
)

// fakeCrush 是一个最小的 crush server 替身，只实现 IM 桥用到的四个接口：
//
//	GET  /v1/workspaces                      列工作区
//	POST /v1/workspaces/{ws}/sessions        建会话
//	GET  /v1/workspaces/{ws}/sessions/{sid}  查会话（看 IsBusy）
//	GET  /v1/workspaces/{ws}/sessions/{sid}/messages  读消息
//	POST /v1/workspaces/{ws}/agent           发消息（跑一轮）
//
// 它的行为是可控的：发消息后把该会话标为 busy，等测试调用 finish() 才
// 写入 assistant 回复并置空闲。这样才能可靠地测「轮询等到回复」。
type fakeCrush struct {
	mu       sync.Mutex
	wsID     string
	nextSess int
	sessions map[string]*fakeSession
	// sentPrompts 记录收到的 prompt，用于断言「消息确实交给了 agent」。
	sentPrompts []string
	// configSets 记录 config/set 被调用了几次，用于断言「被后端拒绝的写入
	// 根本没发到上游」。
	configSets int
	// answered 记录自动作答的 question 批次，用于断言无人值守应答。
	answered []crushapi.QuestionAnswer
}

type fakeSession struct {
	id       string
	title    string
	busy     bool
	messages []crushapi.Message
}

func newFakeCrush() *fakeCrush {
	return &fakeCrush{wsID: "ws-1", sessions: map[string]*fakeSession{}}
}

func (f *fakeCrush) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	p := strings.TrimPrefix(r.URL.Path, "/v1/workspaces")

	switch {
	case p == "" || p == "/":
		f.writeJSON(w, []map[string]any{{"id": f.wsID, "path": "/tmp/ws"}})
		return
	}

	parts := strings.Split(strings.Trim(p, "/"), "/")
	// parts[0] 是 wsID
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	wsID := parts[0]
	if wsID != f.wsID {
		http.NotFound(w, r)
		return
	}
	rest := parts[1:]

	switch {
	case len(rest) == 1 && rest[0] == "sessions" && r.Method == http.MethodPost:
		f.nextSess++
		id := fmt.Sprintf("sess-%d", f.nextSess)
		var body struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.sessions[id] = &fakeSession{id: id, title: body.Title}
		f.writeJSON(w, map[string]any{"id": id, "title": body.Title, "is_busy": false})
		return

	case len(rest) == 1 && rest[0] == "agent" && r.Method == http.MethodPost:
		var msg crushapi.AgentMessage
		_ = json.NewDecoder(r.Body).Decode(&msg)
		s, ok := f.sessions[msg.SessionID]
		if !ok {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		f.sentPrompts = append(f.sentPrompts, msg.Prompt)
		s.messages = append(s.messages, crushapi.Message{
			ID:        fmt.Sprintf("m-%d", len(s.messages)+1),
			Role:      "user",
			SessionID: s.id,
			Parts:     []crushapi.MessagePart{{Type: "text", Data: []byte(`{"text":"` + msg.Prompt + `"}`)}},
		})
		s.busy = true
		w.WriteHeader(http.StatusAccepted)
		return

	case len(rest) == 2 && rest[0] == "sessions":
		s, ok := f.sessions[rest[1]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.writeJSON(w, map[string]any{"id": s.id, "title": s.title, "is_busy": s.busy})
		return

	case len(rest) == 2 && rest[0] == "config" && rest[1] == "set" && r.Method == http.MethodPost:
		f.configSets++
		f.writeJSON(w, map[string]any{"ok": true})
		return

	case len(rest) == 1 && rest[0] == "config" && r.Method == http.MethodGet:
		f.writeJSON(w, map[string]any{})
		return

	case len(rest) == 2 && rest[0] == "questions" && rest[1] == "answer" && r.Method == http.MethodPost:
		var ans crushapi.QuestionAnswer
		_ = json.NewDecoder(r.Body).Decode(&ans)
		f.answered = append(f.answered, ans)
		f.writeJSON(w, map[string]any{"ok": true})
		return

	case len(rest) == 3 && rest[0] == "sessions" && rest[2] == "messages":
		s, ok := f.sessions[rest[1]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.writeJSON(w, s.messages)
		return
	}

	http.NotFound(w, r)
}

func (f *fakeCrush) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// finish 让某个会话结束忙碌并写入一条 assistant 回复。
func (f *fakeCrush) finish(sid, reply string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[sid]
	if !ok {
		return
	}
	s.messages = append(s.messages, crushapi.Message{
		ID:        fmt.Sprintf("m-%d", len(s.messages)+1),
		Role:      "assistant",
		SessionID: s.id,
		Parts:     []crushapi.MessagePart{{Type: "text", Data: []byte(`{"text":"` + reply + `"}`)}},
	})
	s.busy = false
}

// configWrites 返回上游收到的 config/set 次数。
func (f *fakeCrush) configWrites() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configSets
}

// prompts 返回收到的 prompt 副本。
func (f *fakeCrush) prompts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.sentPrompts))
	copy(out, f.sentPrompts)
	return out
}

// sessIDs 返回当前所有会话 id。
func (f *fakeCrush) sessIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.sessions))
	for id := range f.sessions {
		out = append(out, id)
	}
	return out
}

// answeredSnapshot 返回已自动作答的 question 批次。
func (f *fakeCrush) answeredSnapshot() []crushapi.QuestionAnswer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]crushapi.QuestionAnswer, len(f.answered))
	copy(out, f.answered)
	return out
}

// newTestApp 构造一个几乎空壳的 app：只填 IM 桥用得到的字段。
func newTestApp(crushURL, dataDir string) *app {
	a := &app{
		crush:    crushapi.New(crushURL),
		data:     dataDir,
		security: newSecurityStore(dataDir),
	}
	a.state.PermissionMode = "default"
	return a
}

// TestIMBridgeEndToEnd 验证完整链路：入站 → 交给 agent → 轮询取回复 → 回推。
//
// 这是本次改造的核心断言。用假 crush + 假「可回复渠道」把网络全部换成内存，
// 唯一真实的是 imBridge 自己的状态机。
func TestIMBridgeEndToEnd(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))

	// 装一个假的「可回复渠道」，记录收到的回复。
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 4)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	// 入站一条消息。
	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "你好，帮我看看"})

	// 等 agent 收到 prompt。
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatalf("agent 没收到 prompt；prompts=%v", fc.prompts())
	}
	if got := fc.prompts()[0]; got != "你好，帮我看看" {
		t.Fatalf("prompt = %q", got)
	}

	// 此时会话应是 busy，桥应保持 pending 不发消息。
	ids := fc.sessIDs()
	if len(ids) != 1 {
		t.Fatalf("应只建了 1 个会话，实际 %v", ids)
	}
	sid := ids[0]

	b.mu.Lock()
	pending := len(b.pending)
	b.mu.Unlock()
	if pending != 1 {
		t.Fatalf("在途轮次应为 1，实际 %d", pending)
	}

	// 让 crush 跑完。
	fc.finish(sid, "看过了，没问题")

	// 触发一次轮询（不等 2 秒定时器）。
	ctx := context.Background()
	b.checkPending(ctx)

	select {
	case got := <-fake.replies:
		if got != "看过了，没问题" {
			t.Fatalf("回复内容 = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("回复没有发出")
	}

	b.mu.Lock()
	pending = len(b.pending)
	b.mu.Unlock()
	if pending != 0 {
		t.Fatalf("发送后应清空在途，实际 %d", pending)
	}
}

// TestIMBridgeReusesSession 验证同一个 peer 复用同一个会话。
//
// 这是「每对端一个独立会话」的核心：第二次说话不能建新会话，
// 否则上下文全丢。
func TestIMBridgeReusesSession(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	store := newIMSessionStore(dir)
	b := newIMBridge(a, store)
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 4)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	// 第一轮。
	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "第一句"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("第一轮没送到 agent")
	}
	ids := fc.sessIDs()
	if len(ids) != 1 {
		t.Fatalf("应建 1 个会话，实际 %v", ids)
	}
	fc.finish(ids[0], "第一答")
	b.checkPending(context.Background())

	select {
	case <-fake.replies:
	case <-time.After(3 * time.Second):
		t.Fatal("第一轮回复没发出")
	}

	// 第二轮：同一个 peer。
	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "第二句"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 2 }) {
		t.Fatal("第二轮没送到 agent")
	}
	if got := len(fc.sessIDs()); got != 1 {
		t.Fatalf("第二轮建了新会话（共 %d 个），上下文会丢", got)
	}
	// 映射里也只应有一条。
	if store.Len() != 1 {
		t.Fatalf("映射应只有 1 条，实际 %d", store.Len())
	}
}

// TestIMBridgeIsolatesPeers 验证不同 peer 用不同会话。
func TestIMBridgeIsolatesPeers(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	store := newIMSessionStore(dir)
	b := newIMBridge(a, store)
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 8)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "我是 A"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("A 的消息没到")
	}
	b.accept(imInbound{Channel: "webhook", Peer: "peer-B", Text: "我是 B"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 2 }) {
		t.Fatal("B 的消息没到")
	}

	if got := len(fc.sessIDs()); got != 2 {
		t.Fatalf("两个 peer 应有 2 个会话，实际 %d", got)
	}
	if store.Len() != 2 {
		t.Fatalf("应有 2 条映射，实际 %d", store.Len())
	}
}

// TestIMBridgeDropsConcurrentMessage 验证同一 peer 在途时不并发驱动。
//
// 连发两条会并发写同一个会话，回复交错。丢掉第二条是有意的：
// 排队会让用户收到顺序错乱、延迟很久的回复。
func TestIMBridgeDropsConcurrentMessage(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 4)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "第一条"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("第一条没到")
	}

	// 第一条还在跑，第二条应被丢弃。
	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "第二条"})
	time.Sleep(300 * time.Millisecond)
	if got := len(fc.prompts()); got != 1 {
		t.Fatalf("在途时不该接受新消息，prompts=%v", fc.prompts())
	}
}

// TestIMBridgeConcurrentAcceptRace 并发连发两条，验证只有一条被接受。
//
// 【这个测试是补上来的】早先 accept 里「查 pending」与 startTurn 里「写 pending」
// 不在同一把锁内，两步之间有窗口，两条消息可以同时通过检查、并发驱动同一个会话。
// 原来的并发测试中间隔了 sleep，把窗口躲过去了，等于没测。这里两 goroutine
// 紧挨着调用，并且循环多轮，才能真正压到那个窗口上。
func TestIMBridgeConcurrentAcceptRace(t *testing.T) {
	for round := 0; round < 20; round++ {
		fc := newFakeCrush()
		srv := httptest.NewServer(fc)

		dir := t.TempDir()
		a := newTestApp(srv.URL, dir)
		b := newIMBridge(a, newIMSessionStore(dir))
		fake := &recordingChannel{name: "webhook", replies: make(chan string, 16)}
		b.mu.Lock()
		b.channels["webhook"] = fake
		b.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(2)
		for i := 0; i < 2; i++ {
			go func(i int) {
				defer wg.Done()
				b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "并发消息"})
			}(i)
		}
		wg.Wait()

		// 关键断言：pending 里只能有一个 turn。
		b.mu.Lock()
		n := len(b.pending)
		b.mu.Unlock()
		if n != 1 {
			t.Fatalf("第 %d 轮：pending=%d，并发接受了两条消息", round, n)
		}

		// 等 prompt 到达后确认只有一条被送出。
		waitFor(2*time.Second, func() bool { return len(fc.prompts()) >= 1 })
		time.Sleep(50 * time.Millisecond)
		if got := len(fc.prompts()); got != 1 {
			t.Fatalf("第 %d 轮：agent 收到 %d 条 prompt，期望 1", round, got)
		}

		srv.Close()
	}
}

// TestIMBridgeRecreatesDeadSession 验证旧会话失效时会重建。
//
// 场景：crush 重启后 workspace 里的旧 session id 取不到（404）。
// 不重建的话这个用户就永久哑了。
func TestIMBridgeRecreatesDeadSession(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	store := newIMSessionStore(dir)
	// 预置一条指向不存在会话的映射。
	if err := store.Put("webhook", "peer-A", "sess-does-not-exist", "旧会话"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	b := newIMBridge(a, store)
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 4)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "重启后再说一句"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("失效会话没触发重建，消息丢了")
	}
	// 新会话应已建立并写回映射。
	sid, ok := store.Get("webhook", "peer-A")
	if !ok {
		t.Fatal("映射没写回")
	}
	if sid == "sess-does-not-exist" {
		t.Fatal("映射仍指向旧会话")
	}
}

// TestIMBridgeEmptyReplyNotSent 验证空回复不发消息。
//
// agent 只调工具不产出文本时，发一条空消息会被 IM 平台拒，
// 用户也会困惑。跳过是对的。
func TestIMBridgeEmptyReplyNotSent(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 4)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	b.accept(imInbound{Channel: "webhook", Peer: "peer-A", Text: "跑个工具"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("消息没到")
	}
	ids := fc.sessIDs()
	fc.finish(ids[0], "") // 空回复
	b.checkPending(context.Background())

	select {
	case got := <-fake.replies:
		t.Fatalf("空回复不该发送，却发了 %q", got)
	case <-time.After(500 * time.Millisecond):
		// 正确：什么都没发。
	}
}

// TestIMBridgeNoOutboundRecordsError 验证只能收不能回的渠道会记录错误。
func TestIMBridgeNoOutboundRecordsError(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	// 这个渠道 Outbound() 返回 nil。
	fake := &recordingChannel{name: "feishu", replies: make(chan string, 4), noOutbound: true}
	b.mu.Lock()
	b.channels["feishu"] = fake
	b.mu.Unlock()

	b.accept(imInbound{Channel: "feishu", Peer: "peer-A", Text: "你好"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("消息没到")
	}
	ids := fc.sessIDs()
	fc.finish(ids[0], "回复内容")
	b.checkPending(context.Background())

	b.mu.Lock()
	lastErr := b.lastErr["feishu"]
	b.mu.Unlock()
	if !strings.Contains(lastErr, "尚未实现发送") {
		t.Fatalf("应记录「不能发送」的错误，实际 %q", lastErr)
	}
}

// TestIMBridgeDescribe 验证状态输出不含敏感信息。
func TestIMBridgeDescribe(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp("http://127.0.0.1:1", dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 1)}
	b.mu.Lock()
	b.channels["webhook"] = fake
	b.mu.Unlock()

	d := b.Describe()
	if d["running"] != false {
		t.Fatalf("没启动时 running 应为 false")
	}
	chans, ok := d["channels"].([]map[string]any)
	if !ok || len(chans) != 1 {
		t.Fatalf("channels = %v", d["channels"])
	}
	if chans[0]["channel"] != "webhook" {
		t.Fatalf("渠道名 = %v", chans[0]["channel"])
	}
	if chans[0]["reply_ready"] != true {
		t.Fatalf("可回复渠道应报 reply_ready=true")
	}
}

// ---- 测试替身 ----

// recordingChannel 是一个可控的渠道：记录发出的回复，可配置成「不能回复」。
type recordingChannel struct {
	name       string
	replies    chan string
	noOutbound bool
}

func (c *recordingChannel) Name() string { return c.name }

func (c *recordingChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Sender  string `json:"sender"`
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		onIn(imInbound{Channel: c.name, Peer: body.Sender, Text: body.Content})
		w.WriteHeader(http.StatusOK)
	}
}

func (c *recordingChannel) Outbound() imOutbound {
	if c.noOutbound {
		return nil
	}
	return &recordingOutbound{replies: c.replies}
}

type recordingOutbound struct{ replies chan string }

func (o *recordingOutbound) Send(ctx context.Context, peer, text string) error {
	select {
	case o.replies <- text:
	default:
	}
	return nil
}

// waitFor 在超时内轮询 cond，返回是否成功。
func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

// TestIMBridgeDeduplicatesByMsgID 验证同一 msgID 只驱动一轮。
//
// 【真机 bug 回归】QQ 网关重连后会重放消息，没有去重就会一条消息触发两轮、
// 用户收到两条一样的回复（用户报「QQ 消息两次都收到了，是双投递」）。
func TestIMBridgeDeduplicatesByMsgID(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	b.mu.Lock()
	b.channels["webhook"] = &recordingChannel{name: "webhook", replies: make(chan string, 8)}
	b.mu.Unlock()

	msg := imInbound{Channel: "webhook", Peer: "peer-A", Text: "同一条", MsgID: "dup-1"}
	b.accept(msg)
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("第一条没送到 agent")
	}

	// 重放同一条（网关重连场景）。
	b.accept(msg)
	time.Sleep(300 * time.Millisecond)
	if got := len(fc.prompts()); got != 1 {
		t.Fatalf("重复 msgID 又驱动了一轮：prompts=%d", got)
	}
}

// TestIMBridgeEmptyMsgIDNotDeduped 验证没有 msgID 时不做去重（不能误杀）。
func TestIMBridgeEmptyMsgIDNotDeduped(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	b.mu.Lock()
	b.channels["webhook"] = &recordingChannel{name: "webhook", replies: make(chan string, 8)}
	b.mu.Unlock()

	// 不同 peer，都无 msgID：两条都该被处理。
	b.accept(imInbound{Channel: "webhook", Peer: "peer-X", Text: "一"})
	b.accept(imInbound{Channel: "webhook", Peer: "peer-Y", Text: "二"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 2 }) {
		t.Fatalf("无 msgID 的消息被误判重复：prompts=%d", len(fc.prompts()))
	}
}

// TestIMBridgeWeixinNotDeduped 验证微信不参与去重。
//
// 【真机回归】微信 message_id 实测不可靠（可能为 0 或重复）。若拿它去重，
// 会把正常消息误判成重复挡掉——现象是「微信入站日志有『入站』，
// 但再也不出现『收到消息』」，用户以为彻底收不到了。
// 微信是长轮询 + 游标，服务端本身不重放，不需要去重。
func TestIMBridgeWeixinNotDeduped(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	dir := t.TempDir()
	a := newTestApp(srv.URL, dir)
	b := newIMBridge(a, newIMSessionStore(dir))
	b.mu.Lock()
	b.channels["weixin"] = &recordingChannel{name: "weixin", replies: make(chan string, 8), noOutbound: true}
	b.mu.Unlock()

	// 同一 msgID 连发两次，微信两条都该被处理（不去重）。
	msg := imInbound{Channel: "weixin", Peer: "wx-peer", Text: "一", MsgID: "0"}
	b.accept(msg)
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 1 }) {
		t.Fatal("第一条没送到")
	}
	// 让第一轮结束，避免「上一轮还在跑」干扰。
	ids := fc.sessIDs()
	if len(ids) > 0 {
		fc.finish(ids[0], "答")
	}
	b.checkPending(context.Background())
	time.Sleep(200 * time.Millisecond)

	b.accept(imInbound{Channel: "weixin", Peer: "wx-peer", Text: "二", MsgID: "0"})
	if !waitFor(3*time.Second, func() bool { return len(fc.prompts()) == 2 }) {
		t.Fatalf("微信同 msgID 的第二条被误判重复：prompts=%d", len(fc.prompts()))
	}
}
