package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"ccrush/internal/crushapi"
	"ccrush/internal/events"
)

// questionFrame 按 crush SSE 的双层信封格式构造一帧 question_batch_request。
// 内层 payload 就是文档 §B 约定的 {id, session_id, tool_call_id, questions:[...]}。
func questionFrame(t *testing.T, id, sid string) events.Event {
	t.Helper()
	inner := map[string]any{
		"id":          id,
		"session_id":  sid,
		"tool_call_id": "tc-1",
		"questions": []any{
			map[string]any{
				"id":       "q1",
				"type":     "single_choice",
				"question": "选一个",
				"choices": []any{
					map[string]any{"id": "a", "label": "A"},
					map[string]any{"id": "b", "label": "B"},
				},
			},
		},
	}
	payload, _ := json.Marshal(map[string]any{
		"type":    events.EventQuestionRequest,
		"payload": inner,
	})
	return events.Event{Type: events.EventQuestionRequest, Payload: payload}
}

// TestQuestionEventReachesClient 是 question 弹窗 bug 的复现测试：
// 一帧合法的双层 question_batch_request 打进 handleEvent 后，客户端必须收到
// kind=question，且 data 里的 request_id/questions 与事件一致。
//
// 之前「没弹窗/没收到选项」查不出根因，是因为只靠 grep 字符串推断（不可靠）。
// 这个测试把整条 emit 链路跑通，任何一环静默丢弃都会在这里红。
func TestQuestionEventReachesClient(t *testing.T) {
	h := newHub(nil)
	st := h.state("sess-q")
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		st.addSub(&wsConn{c: c})
		<-r.Context().Done()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer c.Close()

	// 等服务端把 conn 加进 subs（Upgrade 在 goroutine 里）。
	deadline := time.Now().Add(2 * time.Second)
	for st.subCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if st.subCount() == 0 {
		t.Fatal("ws connection never subscribed")
	}

	h.handleEvent(questionFrame(t, "qb-42", "sess-q"), "ws-1")

	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < 5; i++ { // markBusy 可能先发 session.state/resync，往后找 question。
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read ws: %v", err)
		}
		var ev wireEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("unmarshal ws frame: %v", err)
		}
		if ev.Kind != "question" {
			continue
		}
		got, ok := ev.Data.(map[string]any)
		if !ok {
			t.Fatalf("question data not object: %#v", ev.Data)
		}
		if got["request_id"] != "qb-42" {
			t.Fatalf("request_id = %v, want qb-42", got["request_id"])
		}
		qs, ok := got["questions"].([]any)
		if !ok || len(qs) != 1 {
			t.Fatalf("questions = %#v, want 1 item", got["questions"])
		}
		return // 收到合法的 question 帧，链路通。
	}
	t.Fatal("no question frame received")
}

// TestAutoAnswerQuestion 断言无人值守应答的取值规则：
// yes_no 选「是」、单选/多选选第一个选项、free_text 用填空串。
func TestAutoAnswerQuestion(t *testing.T) {
	req := crushapi.QuestionRequest{
		ID: "qb-1",
		Questions: []crushapi.QuestionItem{
			{ID: "q1", Type: "yes_no", Question: "继续？"},
			{ID: "q2", Type: "single_choice", Question: "选一个", Choices: []crushapi.QuestionChoice{
				{ID: "a", Label: "A"}, {ID: "b", Label: "B"},
			}},
			{ID: "q3", Type: "multi_choice", Question: "多选", Choices: []crushapi.QuestionChoice{
				{ID: "x", Label: "X"}, {ID: "y", Label: "Y"},
			}},
			{ID: "q4", Type: "free_text", Question: "输入"},
		},
	}
	ans := autoAnswerQuestion(req)
	if ans.BatchRequestID != "qb-1" || len(ans.Responses) != 4 {
		t.Fatalf("bad answer envelope: %+v", ans)
	}
	if ans.Responses[0].Yes == nil || !*ans.Responses[0].Yes {
		t.Fatalf("yes_no 应答不是「是」: %+v", ans.Responses[0])
	}
	if got := ans.Responses[1].SelectedIDs; len(got) != 1 || got[0] != "a" {
		t.Fatalf("single_choice 未选第一个: %+v", ans.Responses[1])
	}
	if got := ans.Responses[2].SelectedIDs; len(got) != 1 || got[0] != "x" {
		t.Fatalf("multi_choice 未选第一个: %+v", ans.Responses[2])
	}
	if ans.Responses[3].FillInText != "" {
		t.Fatalf("free_text 应填空串: %+v", ans.Responses[3])
	}
}

// TestScheduledQuestionAutoAnswered 验证自动化任务无人值守的核心场景：
// 投递会话收到 question_batch_request 时，hub 自动作答、不往前端弹卡。
// 之前「没弹 question 窗口、没收到选项」正是这条路径缺失——自动化会话没有
// 前端 WS，卡片无人可点，模型永久挂在等答案上。
func TestScheduledQuestionAutoAnswered(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()
	a := newTestApp(srv.URL, t.TempDir())
	a.schedRun = newScheduleRunner(a)
	a.schedRun.track("sess-q", fc.wsID)
	h := newHub(a)

	// 挂一个订阅者：自动化会话平时没有前端连接，这里用来断言「没有 question 帧」。
	st := h.state("sess-q")
	up := websocket.Upgrader{}
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		st.addSub(&wsConn{c: c})
		<-r.Context().Done()
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for st.subCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	h.handleEvent(questionFrame(t, "qb-auto", "sess-q"), fc.wsID)

	// 自动作答是异步的：等 fakeCrush 收到 answer。
	deadline = time.Now().Add(3 * time.Second)
	for len(fc.answeredSnapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	answered := fc.answeredSnapshot()
	if len(answered) != 1 {
		t.Fatalf("question 未自动作答: answered=%d", len(answered))
	}
	if answered[0].BatchRequestID != "qb-auto" || len(answered[0].Responses) != 1 {
		t.Fatalf("应答内容不对: %+v", answered[0])
	}
	want := answered[0].Responses[0]
	if got := want.SelectedIDs; len(got) != 1 || got[0] != "a" {
		t.Fatalf("未自动选第一个选项: %+v", want)
	}

	// 自动化会话不应该收到 question 卡（无人值守）。
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	for {
		_, data, err := c.ReadMessage()
		if err != nil {
			break // 超时 = 没有更多帧，符合预期。
		}
		var ev wireEvent
		if json.Unmarshal(data, &ev) == nil && ev.Kind == "question" {
			t.Fatal("自动化会话不应向前端弹 question 卡")
		}
	}
}

// TestSubscribeAllWorkspaces 是「ccrush 没弹窗、crush-web 能弹」的回归测试。
//
// 根因：引擎上有多个 workspace，question_batch_request 只走 SSE；旧代码只订阅
// 当前 preferred 的那一个 workspace，用户在别的工作区里触发提问时卡片收不到。
// 断言 subscribeAllWorkspaces 会把全部 workspace 都纳入订阅集合。
func TestSubscribeAllWorkspaces(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/workspaces"):
			fakeWorkspaces := []map[string]any{
				{"id": "ws-a", "path": "/a"},
				{"id": "ws-b", "path": "/b"},
				{"id": "ws-c", "path": "/c"},
			}
			b, _ := json.Marshal(fakeWorkspaces)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		case strings.Contains(r.URL.Path, "/events"):
			// 保持连接打开，避免订阅 goroutine 忙重试。
			w.Header().Set("Content-Type", "text/event-stream")
			fl, ok := w.(http.Flusher)
			if ok {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newTestApp(srv.URL, t.TempDir())
	h := newHub(a)
	h.subscribeAllWorkspaces()

	h.mu.Lock()
	got := len(h.sse)
	_, hasA := h.sse["ws-a"]
	_, hasB := h.sse["ws-b"]
	_, hasC := h.sse["ws-c"]
	h.mu.Unlock()
	if got != 3 || !hasA || !hasB || !hasC {
		t.Fatalf("应订阅全部 3 个工作区，实际 got=%d a=%v b=%v c=%v", got, hasA, hasB, hasC)
	}
}

// TestQuestionRemembersSourceWorkspace 钉住「作答回到事件来源工作区」：
// 会话可能不在 preferred 工作区（ccrush 只订一个时正是漏卡的根因），
// handleEvent 必须记住事件来自哪个 wsID，供后续 answer/cancel 使用。
func TestQuestionRemembersSourceWorkspace(t *testing.T) {
	h := newHub(nil)
	h.handleEvent(questionFrame(t, "qb-src", "sess-src"), "ws-source-42")

	st, ok := h.lookup("sess-src")
	if !ok {
		t.Fatal("会话状态未建立")
	}
	st.mu.Lock()
	got := st.eventWsID
	st.mu.Unlock()
	if got != "ws-source-42" {
		t.Fatalf("eventWsID = %q, want ws-source-42", got)
	}
}

// TestSubscribeAllWorkspacesPrunesDead 断言引擎重启换 wsID 后，旧订阅被清理。
// 旧行为：h.sse 只增不减，旧 id 的 goroutine 永远重连 404，订阅数越滚越大。
func TestSubscribeAllWorkspacesPrunesDead(t *testing.T) {
	var mu sync.Mutex
	ws := []map[string]any{
		{"id": "old-1", "path": "/a"},
		{"id": "old-2", "path": "/b"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/workspaces"):
			mu.Lock()
			b, _ := json.Marshal(ws)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		case strings.Contains(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newTestApp(srv.URL, t.TempDir())
	h := newHub(a)
	h.subscribeAllWorkspaces()

	h.mu.Lock()
	first := len(h.sse)
	h.mu.Unlock()
	if first != 2 {
		t.Fatalf("首轮应订阅 2 个，got %d", first)
	}

	// 引擎重启：两个 wsID 都换了新 id。
	mu.Lock()
	ws = []map[string]any{
		{"id": "new-1", "path": "/a"},
		{"id": "new-2", "path": "/b"},
	}
	mu.Unlock()
	h.subscribeAllWorkspaces()

	h.mu.Lock()
	got := len(h.sse)
	_, oldStill := h.sse["old-1"]
	_, newOK := h.sse["new-1"]
	h.mu.Unlock()
	if got != 2 {
		t.Fatalf("重启后应仍是 2 个（旧的被清理、新的加入），got %d", got)
	}
	if oldStill {
		t.Fatal("旧 wsID 的订阅未被清理")
	}
	if !newOK {
		t.Fatal("新 wsID 未被订阅")
	}
}
