// Package qqbot 只用标准库 + gorilla/websocket 实现 QQ 官方机器人协议。
//
// 这是 qqgw 走的同一条路（官方「QQ 机器人开放平台」），也是 goim 的
// bridge/platform/qqbot 的协议：
//  1. 用 AppID + AppSecret 换 access_token（POST /app/getAppAccessToken）
//  2. 取 WebSocket 网关地址（GET /gateway）
//  3. wss 长连：op10 Hello → op2 Identify → op1 心跳 / op6 Resume
//  4. 事件 op0 C2C_MESSAGE_CREATE 是私信
//  5. 回复走 POST /v2/users/{openid}/messages（被动回复需带 msg_id）
//
// Listen 负责第 3、4 步的长连：握手、心跳、读帧，直到断线或 ctx 取消。
// 它一次调用只维持一条连接；断线后由调用方重连（每次重连会重新换 token，
// 因此长跑不会因 token 过期掉线）。
//
// 注意：goim 的 qqbot 另有一个 bridge/platform/qq 是 OneBot v11（NapCat 风格），
// 那是第三方协议、需要用户自己跑 NapCat，不是官方机器人。
package qqbot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	APIBase     = "https://api.sgroup.qq.com"
	SandboxBase = "https://sandbox.api.sgroup.qq.com"
	TokenURL    = "https://bots.qq.com/app/getAppAccessToken"

	// IntentsPublicMessages 只订阅 C2C 私信（1<<25）。
	// qqgw 用的就是这个值；群聊 @ 需要另加 intent 与事件处理。
	IntentsPublicMessages = 1 << 25

	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11
)

// Config 是 QQ 机器人的凭据。AppID/AppSecret 就是用户要在设置面板里填的。
type Config struct {
	AppID     string
	AppSecret string
	// Sandbox 为 true 时走沙箱环境，调试用。
	Sandbox bool
	// Intents 留空则用 IntentsPublicMessages。
	Intents int

	// 下面两个字段仅供测试注入本地服务器地址；生产环境留空即用官方地址。
	// 不加它们就得靠改全局常量来测，那会让并行测试互相干扰。
	TokenURLOverride   string
	GatewayURLOverride string
}

func (c Config) apiBase() string {
	if c.Sandbox {
		return SandboxBase
	}
	return APIBase
}

// Token 换取 access_token。有效期约 7200 秒，调用方应提前刷新。
type Token struct {
	AccessToken string  `json:"access_token"`
	ExpiresIn   flexInt `json:"expires_in"`
}

// flexInt 兼容 QQ token 接口把 expires_in 返回成字符串（"96"）或数字（96）两种情况。
// 实测同一个凭据不同时间返回类型不同，用 int 直接解码会整条失败。
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	// 字符串形式：去掉引号再转数字。
	if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*f = 0
			return nil
		}
		var n int
		if err := json.Unmarshal([]byte(s), &n); err != nil {
			return err
		}
		*f = flexInt(n)
		return nil
	}
	// 数字形式；null 当 0。
	if string(b) == "null" {
		*f = 0
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexInt(n)
	return nil
}

// FetchToken 用 AppID + AppSecret 换 access_token。
//
// 请求体只带 appId + clientSecret，返回 access_token 与 expires_in。
// 纯标准库，不需要任何 QQ SDK。
func (c Config) FetchToken(ctx context.Context, client *http.Client) (*Token, error) {
	body, err := json.Marshal(map[string]string{
		"appId":        c.AppID,
		"clientSecret": c.AppSecret,
	})
	if err != nil {
		return nil, err
	}
	tokenURL := c.TokenURLOverride
	if tokenURL == "" {
		tokenURL = TokenURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("qqbot token: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out Token
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qqbot token: 无法解析响应 %s", truncate(string(raw), 200))
	}
	if out.AccessToken == "" {
		// 平台会用 100016/100017 等错误码表示凭据错误
		return nil, fmt.Errorf("qqbot token: 空 token，响应 %s", truncate(string(raw), 200))
	}
	return &out, nil
}

// Gateway 取 wss 连接地址。
func (c Config) Gateway(ctx context.Context, client *http.Client, accessToken string) (string, error) {
	gwURL := c.GatewayURLOverride
	if gwURL == "" {
		gwURL = c.apiBase() + "/gateway"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gwURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "QQBot "+accessToken)
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("qqbot gateway: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("qqbot gateway: %w", err)
	}
	if out.URL == "" {
		return "", fmt.Errorf("qqbot gateway: 空 url")
	}
	return out.URL, nil
}

// Inbound 是 C2C 私信事件。
type Inbound struct {
	MsgID   string `json:"id"`
	Content string `json:"content"`
	Author  struct {
		ID       string `json:"id"`
		UserOpen string `json:"user_openid"`
	} `json:"author"`
}

// Sender 返回用于回发的 openid。
func (m *Inbound) Sender() string {
	if m.Author.UserOpen != "" {
		return m.Author.UserOpen
	}
	return m.Author.ID
}

// SendResult 是发消息的响应。
//
// Timestamp 实测是 RFC3339 字符串（"2026-12-10T02:16:12+08:00"），不是数字；
// 写成 int64 会让整条响应解析失败，把「已经发送成功」误判成失败（真机踩过）。
type SendResult struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	ExtInfo   any    `json:"ext_info,omitempty"`
}

// SendText 发一条 C2C 私信。
//
// msgID 非空时走「被动回复」（5 分钟内有效、不受频次限制）；
// 为空则是主动消息，受平台频次限制。
func (c Config) SendText(ctx context.Context, client *http.Client, accessToken, openid, content, msgID string) (*SendResult, error) {
	payload := map[string]any{
		"content":  content,
		"msg_type": 0,
	}
	if msgID != "" {
		payload["msg_id"] = msgID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/v2/users/%s/messages", c.apiBase(), openid)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "QQBot "+accessToken)
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("qqbot send: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("qqbot send: http %d %s", resp.StatusCode, truncate(string(raw), 200))
	}
	// 【不再因解析失败而报错】2xx 就代表消息已经发出去了。
	// 早期这里把解析失败当发送失败，导致「用户收到了、日志却报错」，
	// 上层还可能因此重试造成重复投递。ID 只是附加信息，拿不到就算了。
	var out SendResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return &SendResult{}, nil
	}
	return &out, nil
}

// RefreshLoop 按 expires_in 提前 5 分钟刷新 token，直到 ctx 取消。
func (c Config) RefreshLoop(ctx context.Context, client *http.Client, onNew func(string)) error {
	first, err := c.FetchToken(ctx, client)
	if err != nil {
		return err
	}
	onNew(first.AccessToken)
	tk := first
	for {
		exp := int(tk.ExpiresIn)
		if exp <= 0 {
			exp = 7200
		}
		wait := time.Duration(exp-300) * time.Second
		if wait < time.Minute {
			wait = time.Minute
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		next, err := c.FetchToken(ctx, client)
		if err != nil {
			// 刷新失败不退出，退避后重试，避免瞬时网络问题打挂长连
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(30 * time.Second):
			}
			continue
		}
		tk = next
		onNew(tk.AccessToken)
	}
}

// Frame 是网关上的一个 op 帧。
type Frame struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
	ID string          `json:"id,omitempty"`
}

// parseDispatch 从 op0 帧里取出 C2C 私信。
func parseDispatch(fr Frame) (*Inbound, bool) {
	if fr.Op != opDispatch || fr.T != "C2C_MESSAGE_CREATE" {
		return nil, false
	}
	var m Inbound
	if err := json.Unmarshal(fr.D, &m); err != nil {
		return nil, false
	}
	if m.Content == "" {
		return nil, false
	}
	return &m, true
}

// intents 返回要订阅的 intents，留空用默认值（C2C 私信）。
func (c Config) intents() int {
	if c.Intents == 0 {
		return IntentsPublicMessages
	}
	return c.Intents
}

// Listen 连一次 QQ 网关，持续把 C2C 私信交给 onMessage，直到断线或 ctx 取消。
//
// 【为什么返回 error 而不是内部自动重连】
// 重连策略（退避、要不要记日志、要不要重启整条链）属于调用方的业务决策，
// 协议层不该替它做。这里只保证「一条连接从握手到读帧」的完整生命周期，
// 断线就把原因返回去——和 weixin.Poll 的语义一致：调用方拿到 error 后决定
// 退避多久、何时重连。每次重新调用 Listen 都会 FetchToken + Gateway，
// 所以 token 过期、网关地址变化都能自然处理，不需要单独的 RefreshLoop。
//
// 心跳与 ACK：
//   - 读帧循环收到 op10 Hello 后按其 heartbeat_interval 定时发 op1 心跳；
//   - 心跳 payload 带上最近一次的 sequence（没有则 null）；
//   - 超过 2 个心跳周期没收到 op11 ACK 就主动断线，让调用方重连。
//     这条很重要：静默断网时 ReadMessage 会一直阻塞，心跳写却可能"成功"
//     （数据进了内核缓冲），只有主动检测 ACK 缺失才能发现连接已死。
func (c Config) Listen(ctx context.Context, client *http.Client, onMessage func(*Inbound) error) error {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	tok, err := c.FetchToken(ctx, client)
	if err != nil {
		return err
	}
	wsURL, err := c.Gateway(ctx, client, tok.AccessToken)
	if err != nil {
		return err
	}

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("qqbot dial: %w", err)
	}
	defer conn.Close()

	// --- 握手：等 op10 Hello，拿心跳间隔 ---
	conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	interval := 41 * time.Second
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("qqbot hello: %w", err)
		}
		var fr Frame
		if json.Unmarshal(data, &fr) != nil {
			continue
		}
		if fr.Op == opHello {
			var hello struct {
				HeartbeatInterval int64 `json:"heartbeat_interval"`
			}
			if fr.D != nil {
				_ = json.Unmarshal(fr.D, &hello)
			}
			if hello.HeartbeatInterval > 0 {
				interval = time.Duration(hello.HeartbeatInterval) * time.Millisecond
			}
			break
		}
	}
	conn.SetReadDeadline(time.Time{})

	// --- op2 Identify ---
	// token 必须带 "QQBot " 前缀，和 HTTP API 的 Authorization 头一致；
	// 少了前缀服务端会直接 invalid session。
	identify := map[string]any{
		"op": opIdentify,
		"d": map[string]any{
			"token":   "QQBot " + tok.AccessToken,
			"intents": c.intents(),
			"properties": map[string]string{
				"$os":      "linux",
				"$browser": "ccrush",
				"$device":  "ccrush",
			},
		},
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteJSON(identify); err != nil {
		return fmt.Errorf("qqbot identify: %w", err)
	}

	// --- 心跳 + 读帧 ---
	var mu sync.Mutex
	var seq int64 // 0 表示还没收到过 sequence
	lastACK := time.Now()

	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				mu.Lock()
				stale := time.Since(lastACK) > 2*interval
				var payload any
				if seq > 0 {
					payload = seq
				}
				mu.Unlock()

				if stale {
					// 主动断开，唤醒阻塞中的 ReadMessage，触发调用方重连。
					_ = conn.Close()
					return
				}
				hm := map[string]any{"op": opHeartbeat, "d": payload}
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := conn.WriteJSON(hm); err != nil {
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("qqbot read: %w", err)
		}
		var fr Frame
		if json.Unmarshal(data, &fr) != nil {
			continue
		}
		if fr.S != nil {
			mu.Lock()
			seq = *fr.S
			mu.Unlock()
		}
		switch fr.Op {
		case opDispatch:
			m, ok := parseDispatch(fr)
			if !ok || onMessage == nil {
				continue
			}
			// 单条消息处理失败不打断整条连接：一条坏消息不该让机器人掉线。
			// 调用方（适配层）自己保证不会返回 error。
			_ = onMessage(m)
		case opHeartbeatACK:
			mu.Lock()
			lastACK = time.Now()
			mu.Unlock()
		case opReconnect, opInvalidSession:
			return fmt.Errorf("qqbot 服务端要求重连（op %d）", fr.Op)
		}
	}
}

// cleanInbound 剥离 <@...> 占位符。
//
// 关键：**纯字节操作**，绝不逐字节转 rune。曾经写成
// `rune(s[i])` 把 UTF-8 拆成 Latin-1，中文「你好」落盘成「ä½ å¥½」。
// CleanContent 剥离消息里的 <@...> 占位符并去掉首尾空白。
// 供适配层在把 Inbound 转成通用消息时调用——QQ 私信正文里 @机器人会带这个占位符。
func CleanContent(s string) string { return cleanInbound(s) }

func cleanInbound(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if s[i] == '<' && i+1 < len(s) && s[i+1] == '@' {
			if j := bytes.IndexByte([]byte(s[i:]), '>'); j >= 0 {
				i += j + 1
				continue
			}
		}
		out = append(out, s[i])
		i++
	}
	return string(bytes.TrimSpace(out))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
