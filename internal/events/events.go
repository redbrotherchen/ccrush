package events

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 事件类型判别值,与 crush internal/pubsub/events.go 的 PayloadType 全集
// 一一对应(已核对,见 docs/tickets/00-index.md §B)。
const (
	EventMessage                = "message"
	EventRunComplete            = "run_complete"
	EventSession                = "session"
	EventPermissionRequest      = "permission_request"
	EventPermissionNotification = "permission_notification"
	EventQuestionRequest        = "question_batch_request"
	EventQuestionNotification   = "question_batch_notification"
	EventFile                   = "file"
	EventAgentEvent             = "agent_event"
	EventLSPEvent               = "lsp_event"
	EventMCPEvent               = "mcp_event"
	EventConfigChanged          = "config_changed"
	EventSkillsEvent            = "skills_event"
	EventUpdateAvailable        = "update_available"
	EventShellProgress          = "shell_progress"
	EventPromptQueueChanged     = "prompt_queue_changed"
	EventTerminal               = "terminal"
	EventResync                 = "resync"
)

// Event 是 crush 事件流的一个外层信封。Payload 为内层 JSON 原样字节,不在此
// 解析(内层有自己的 {type, payload});raw 是外层信封的原始字节,转发时原样使用。
type Event struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`

	raw json.RawMessage
}

// Subscribe 订阅 crush server 的 /v1/workspaces/{wsID}/events SSE 流并返回
// 事件 channel。每次调用生成一个新 UUIDv4 作为 client_id query 参数;首个
// 连接非 200 时返回错误。流断开(EOF/网络错误)后自动按指数退避重连
// (1s 起,×2,上限 30s);ctx 取消时立即退出并关闭 channel。
func Subscribe(ctx context.Context, crushURL, wsID string) (<-chan Event, error) {
	clientID, err := newUUIDv4()
	if err != nil {
		return nil, fmt.Errorf("generate client_id: %w", err)
	}
	streamURL := strings.TrimRight(crushURL, "/") + "/v1/workspaces/" + url.PathEscape(wsID) + "/events?client_id=" + clientID

	hc := &http.Client{Timeout: 0}
	resp, err := dial(ctx, hc, streamURL, "")
	if err != nil {
		return nil, fmt.Errorf("connect to events stream: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("events stream: unexpected status %d", resp.StatusCode)
	}

	ch := make(chan Event)
	go readLoop(ctx, hc, streamURL, resp, ch)
	return ch, nil
}

// dial 向 streamURL 发起 GET,带上上一次收到的 SSE 事件 ID 以支持断线续传;
// 请求绑定 ctx,ctx 取消时立即中断。
func dial(ctx context.Context, hc *http.Client, streamURL, lastEventID string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return nil, err
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	return hc.Do(req)
}

// readLoop 消费 SSE 连接并把事件发到 ch;连接断开后按退避重连,直到 ctx 取消。
// 重连时带上最后收到的事件 ID(crush v1.2.0 起支持 Last-Event-ID 续传),
// 避免旧版「断线即丢事件」的问题。
func readLoop(ctx context.Context, hc *http.Client, streamURL string, resp *http.Response, ch chan<- Event) {
	defer close(ch)

	backoff := time.Second
	lastEventID := ""
	for {
		if resp == nil {
			if !wait(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)

			var err error
			resp, err = dial(ctx, hc, streamURL, lastEventID)
			if err != nil {
				resp = nil
				continue
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				resp = nil
				continue
			}
			backoff = time.Second
		}

		lastEventID = stream(ctx, resp, ch, lastEventID)
		resp.Body.Close()
		resp = nil
		if ctx.Err() != nil {
			return
		}
	}
}

// stream 读取一个 SSE 连接上的所有帧并发送到 ch,直到连接断开或 ctx 取消。
// 返回本次连接最后收到的事件 ID(包括心跳帧的 ID),供重连续传使用。
func stream(ctx context.Context, resp *http.Response, ch chan<- Event, lastEventID string) string {
	reader := bufio.NewReader(resp.Body)
	var dataLines []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return lastEventID
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			// 空行 = 一帧结束
			if len(dataLines) == 0 {
				continue
			}
			frame := strings.Join(dataLines, "\n")
			dataLines = dataLines[:0]
			ev, ok := parseFrame([]byte(frame))
			if !ok {
				continue
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return lastEventID
			}
		case strings.HasPrefix(line, "id:"):
			lastEventID = strings.TrimSpace(line[len("id:"):])
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(line[len("data:"):]))
		default:
			// 忽略 event:/retry:/注释行等其他 SSE 行
		}
	}
}

// parseFrame 解析一个外层信封;JSON 非法或缺 type 时返回 ok=false。
func parseFrame(raw []byte) (Event, bool) {
	var env struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return Event{}, false
	}
	if env.Type == "" {
		return Event{}, false
	}
	return Event{Type: env.Type, Payload: env.Payload, raw: raw}, true
}

// rawFrame 返回外层信封的原始 JSON 字节;手动构造的 Event(无 raw)则重新序列化。
func (e Event) rawFrame() []byte {
	if len(e.raw) > 0 {
		return e.raw
	}
	b, err := json.Marshal(e)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// wait 等待退避时长;返回 false 表示 ctx 已取消。
func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// nextBackoff 按 ×2 增长退避,上限 30s。
func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

// newUUIDv4 用 crypto/rand 生成 RFC 4122 v4 UUID 字符串,不依赖第三方库。
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// Handler 返回浏览器 SSE handler:订阅 crush 事件流并原样转发。wsID 从路由
// 参数 {id} 取;每帧写 data: <外层信封 JSON>\n\n 并 flush。
func Handler(crushURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wsID := r.PathValue("id")
		if wsID == "" {
			http.Error(w, "missing workspace id", http.StatusBadRequest)
			return
		}
		ch, err := Subscribe(r.Context(), crushURL, wsID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher := http.NewResponseController(w).Flush
		flusher() // 立即 flush 响应头,让浏览器尽快建立 EventSource
		for ev := range ch {
			if _, err := w.Write([]byte("data: " + string(ev.rawFrame()) + "\n\n")); err != nil {
				return
			}
			flusher()
		}
	}
}
