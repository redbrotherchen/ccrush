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
}

func (c Config) apiBase() string {
	if c.Sandbox {
		return SandboxBase
	}
	return APIBase
}

// Token 换取 access_token。有效期约 7200 秒，调用方应提前刷新。
type Token struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, bytes.NewReader(body))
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase()+"/gateway", nil)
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
type SendResult struct {
	ID        string `json:"id"`
	Timestamp int64  `json:"timestamp"`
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
	var out SendResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qqbot send: 解析响应 %s", truncate(string(raw), 200))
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
		exp := tk.ExpiresIn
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

// cleanInbound 剥离 <@...> 占位符。
//
// 关键：**纯字节操作**，绝不逐字节转 rune。曾经写成
// `rune(s[i])` 把 UTF-8 拆成 Latin-1，中文「你好」落盘成「ä½ å¥½」。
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

// mu 仅为将来复用预留，当前无共享状态
var _ = sync.Mutex{}
