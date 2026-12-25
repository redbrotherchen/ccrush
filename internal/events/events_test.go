package events

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// uuidV4Re 匹配 RFC 4122 v4 UUID(含版本 4 与 variant 位)。
var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestEventTypeConstants 断言判别值常量与 crush internal/pubsub/events.go
// 的 PayloadType 全集一一对应(2026-08-10 二次核对)。
func TestEventTypeConstants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"EventMessage", EventMessage, "message"},
		{"EventRunComplete", EventRunComplete, "run_complete"},
		{"EventSession", EventSession, "session"},
		{"EventPermissionRequest", EventPermissionRequest, "permission_request"},
		{"EventPermissionNotification", EventPermissionNotification, "permission_notification"},
		{"EventQuestionRequest", EventQuestionRequest, "question_batch_request"},
		{"EventQuestionNotification", EventQuestionNotification, "question_batch_notification"},
		{"EventFile", EventFile, "file"},
		{"EventAgentEvent", EventAgentEvent, "agent_event"},
		{"EventLSPEvent", EventLSPEvent, "lsp_event"},
		{"EventMCPEvent", EventMCPEvent, "mcp_event"},
		{"EventConfigChanged", EventConfigChanged, "config_changed"},
		{"EventSkillsEvent", EventSkillsEvent, "skills_event"},
		{"EventUpdateAvailable", EventUpdateAvailable, "update_available"},
		{"EventShellProgress", EventShellProgress, "shell_progress"},
		{"EventPromptQueueChanged", EventPromptQueueChanged, "prompt_queue_changed"},
		{"EventTerminal", EventTerminal, "terminal"},
		{"EventResync", EventResync, "resync"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

// newUpstream 启动 mock SSE 上游;handler 每次连接被调用一次,测试结束关闭。
func newUpstream(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// holdUpstream 返回一个通道,供上游 handler 挂起连接保持打开;测试结束时先
// 关闭它再关服务器,避免 handler 未返回导致 Close 阻塞。
func holdUpstream(t *testing.T) chan struct{} {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	return done
}

// sseWrite 以 SSE 帧格式写一帧并 flush。
func sseWrite(w http.ResponseWriter, frame string) {
	fmt.Fprint(w, "data: "+frame+"\n\n")
	http.NewResponseController(w).Flush()
}

// sseWriteWithID 写带 id: 行的 SSE 帧并 flush(crush v1.2.0 起事件带 ID)。
func sseWriteWithID(w http.ResponseWriter, id, frame string) {
	fmt.Fprintf(w, "id: %s\ndata: %s\n\n", id, frame)
	http.NewResponseController(w).Flush()
}

// readEvent 从事件 channel 读一个事件,超时则测试失败。
func readEvent(t *testing.T, ch <-chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("channel closed while waiting for event")
		}
		return ev
	case <-time.After(timeout):
		t.Fatal("timed out waiting for event")
		return Event{}
	}
}

// TestSubscribeParsesFrames 断言多帧解析、payload 原样保留、malformed 帧跳过。
func TestSubscribeParsesFrames(t *testing.T) {
	t.Parallel()
	frames := []string{
		`{"type":"message","payload":{"type":"created","payload":{"id":"m1","text":"hi"}}}`,
		`not-json`, // malformed:非法 JSON,跳过
		`{"type":"session","payload":{"id":"s1"}}`,
		`{"type":123}`, // malformed:type 非字符串,跳过
		`{"type":"run_complete","payload":{"run_id":"r1"}}`,
		``, // malformed:空 data,跳过
	}
	var hold chan struct{}
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		for _, f := range frames {
			sseWrite(w, f)
		}
		<-hold
	})
	hold = holdUpstream(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := Subscribe(ctx, srv.URL, "w1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	ev1 := readEvent(t, ch, 3*time.Second)
	if ev1.Type != EventMessage {
		t.Errorf("ev1.Type = %q, want %q", ev1.Type, EventMessage)
	}
	if got := string(ev1.Payload); got != `{"type":"created","payload":{"id":"m1","text":"hi"}}` {
		t.Errorf("ev1.Payload = %q, 内层应原样保留", got)
	}
	if got := string(ev1.raw); got != frames[0] {
		t.Errorf("ev1.raw = %q, 外层信封应原样保留", got)
	}

	ev2 := readEvent(t, ch, 3*time.Second)
	if ev2.Type != EventSession {
		t.Errorf("ev2.Type = %q, want %q", ev2.Type, EventSession)
	}

	ev3 := readEvent(t, ch, 3*time.Second)
	if ev3.Type != EventRunComplete {
		t.Errorf("ev3.Type = %q, want %q", ev3.Type, EventRunComplete)
	}
}

// TestSubscribeSendsUUIDClientID 断言请求路径与 client_id 为合法 UUIDv4。
func TestSubscribeSendsUUIDClientID(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		path   string
		client string
	)
	var hold chan struct{}
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path = r.URL.Path
		client = r.URL.Query().Get("client_id")
		mu.Unlock()
		sseWrite(w, `{"type":"message","payload":{}}`)
		<-hold
	})
	hold = holdUpstream(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := Subscribe(ctx, srv.URL+"/", "w1") // 带尾部斜杠也应可用
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	readEvent(t, ch, 3*time.Second) // 确保请求已到达

	mu.Lock()
	defer mu.Unlock()
	if path != "/v1/workspaces/w1/events" {
		t.Errorf("path = %q, want /v1/workspaces/w1/events", path)
	}
	if !uuidV4Re.MatchString(client) {
		t.Errorf("client_id %q 不是合法 UUIDv4", client)
	}
}

// TestSubscribeNon200 断言首个连接非 200 时返回错误。
func TestSubscribeNon200(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	if _, err := Subscribe(context.Background(), srv.URL, "w1"); err == nil {
		t.Fatal("want error for non-200 response")
	}
}

// TestSubscribeReconnects 断言断线后自动重连:首帧后服务端关闭连接,客户端
// 经 ≥1s 退避重连并收到后续帧。
func TestSubscribeReconnects(t *testing.T) {
	t.Parallel()
	var conns atomic.Int32
	var hold chan struct{}
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if conns.Add(1) == 1 {
			// 首个连接:发一帧后立即返回(关闭连接),模拟断线。
			sseWrite(w, `{"type":"run_complete","payload":{"run_id":"r1"}}`)
			return
		}
		sseWrite(w, `{"type":"message","payload":{"id":"m2"}}`)
		<-hold
	})
	hold = holdUpstream(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := Subscribe(ctx, srv.URL, "w1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	start := time.Now()
	ev1 := readEvent(t, ch, 3*time.Second)
	if ev1.Type != EventRunComplete {
		t.Errorf("ev1.Type = %q, want %q", ev1.Type, EventRunComplete)
	}
	ev2 := readEvent(t, ch, 10*time.Second)
	if ev2.Type != EventMessage {
		t.Errorf("ev2.Type = %q, want %q", ev2.Type, EventMessage)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("重连间隔 = %v,期望 ≥1s 指数退避", elapsed)
	}
	if n := conns.Load(); n != 2 {
		t.Errorf("连接数 = %d,期望 2(断线后重连)", n)
	}
}

// TestSubscribeResumesWithLastEventID 断言重连时带上最后收到的 SSE 事件 ID,
// 以便 crush v1.2.0 起的服务端补发断线期间的事件。
func TestSubscribeResumesWithLastEventID(t *testing.T) {
	t.Parallel()
	var (
		mu        sync.Mutex
		seenIDs   []string
		clientIDs []string
	)
	var hold chan struct{}
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenIDs = append(seenIDs, r.Header.Get("Last-Event-ID"))
		clientIDs = append(clientIDs, r.URL.Query().Get("client_id"))
		mu.Unlock()
		if len(seenIDs) == 1 {
			sseWriteWithID(w, "3f9a1c07b2e4-42", `{"type":"message","payload":{}}`)
			return
		}
		sseWriteWithID(w, "3f9a1c07b2e4-43", `{"type":"session","payload":{}}`)
		<-hold
	})
	hold = holdUpstream(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := Subscribe(ctx, srv.URL, "w1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	ev1 := readEvent(t, ch, 3*time.Second)
	if ev1.Type != EventMessage {
		t.Errorf("ev1.Type = %q, want %q", ev1.Type, EventMessage)
	}
	ev2 := readEvent(t, ch, 10*time.Second)
	if ev2.Type != EventSession {
		t.Errorf("ev2.Type = %q, want %q", ev2.Type, EventSession)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenIDs) != 2 || seenIDs[0] != "" || seenIDs[1] != "3f9a1c07b2e4-42" {
		t.Errorf("Last-Event-ID = %v, want [\"\", \"3f9a1c07b2e4-42\"]", seenIDs)
	}
	if len(clientIDs) != 2 || clientIDs[0] == "" || clientIDs[0] != clientIDs[1] {
		t.Errorf("client_id 应在重连时保持一致: %v", clientIDs)
	}
}

// TestSubscribeCtxCancel 断言 ctx 取消后 channel 立即关闭退出。
func TestSubscribeCtxCancel(t *testing.T) {
	t.Parallel()
	var hold chan struct{}
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		sseWrite(w, `{"type":"message","payload":{}}`)
		<-hold
	})
	hold = holdUpstream(t)

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := Subscribe(ctx, srv.URL, "w1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	readEvent(t, ch, 3*time.Second)

	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("ctx 取消后 channel 未关闭")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ctx 取消后 channel 未在 3s 内关闭")
	}
}

// readLine 从响应流读一行,超时则测试失败(断言首帧即时 flush)。
func readLine(t *testing.T, r *bufio.Reader, timeout time.Duration) string {
	t.Helper()
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := r.ReadString('\n')
		ch <- result{line, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read line: %v", res.err)
		}
		return res.line
	case <-time.After(timeout):
		t.Fatalf("读取超时(%v):帧未及时 flush", timeout)
		return ""
	}
}

// TestHandlerForwardsFrames 断言 Handler 输出帧原样转发、Content-Type 正确、
// 首帧立即 flush(上游保持连接打开,读不到帧即超时失败)。
func TestHandlerForwardsFrames(t *testing.T) {
	t.Parallel()
	frame1 := `{"type":"message","payload":{"type":"created","payload":{"id":"m1"}}}`
	frame2 := `{"type":"run_complete","payload":{"run_id":"r1"}}`
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		sseWrite(w, frame1)
		sseWrite(w, frame2)
		return // 关闭连接,触发客户端重连(测试不依赖重连,只读前两帧)
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /workspaces/{id}/events/stream", Handler(upstream.URL))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/workspaces/w1/events/stream")
	if err != nil {
		t.Fatalf("GET events stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", cc)
	}

	r := bufio.NewReader(resp.Body)

	line1 := readLine(t, r, 3*time.Second)
	if want := "data: " + frame1 + "\n"; line1 != want {
		t.Errorf("第一帧 = %q, want %q(原样转发)", line1, want)
	}
	if blank := readLine(t, r, 3*time.Second); blank != "\n" {
		t.Errorf("第一帧后空行 = %q, want \\n", blank)
	}

	line2 := readLine(t, r, 3*time.Second)
	if want := "data: " + frame2 + "\n"; line2 != want {
		t.Errorf("第二帧 = %q, want %q(原样转发)", line2, want)
	}
	if blank := readLine(t, r, 3*time.Second); blank != "\n" {
		t.Errorf("第二帧后空行 = %q, want \\n", blank)
	}
}
