// Package dingtalk 实现钉钉机器人接入。
//
// 【权威方式：Stream Mode（WebSocket 长连）】
// picoclaw 的 pkg/channels/dingtalk 用官方 SDK dingtalk-stream-sdk-go 走 Stream Mode：
// client.NewStreamClient + RegisterChatBotCallbackRouter + Start；收消息靠 SDK 推，
// 发消息靠入站消息里的 SessionWebhook（chatbot.NewChatbotReplier().SimpleReplyMarkdown）。
// 凭据就是企业内部机器人的 ClientID/ClientSecret（AppKey/AppSecret）。
// 这是能收能回的正路，本包的 Config.Listen / Reply 就是照它实现的。
//
// 下面保留的 Sign/Verify/Handler/SendText 是早期「HTTP 回调 + 群机器人 webhook」
// 那套接法，只作为兼容保留：回调那套只能收、SendText 走的是另一个 access_token
// （群机器人），和企业内部机器人凭据不是一回事。新接入请用 Stream Mode。

// 钉钉的两种接法：
//  1. 自定义机器人 Webhook（只出不进，最简单）
//  2. 企业内部应用的回调 / Stream 模式（能收消息）
//
// 回调模式的加解密与安全设置（官方「加解密说明」）：
//   - 签名 = Base64( HMAC-SHA256( AppSecret, timestamp+"\n"+AppSecret ) )
//   - 消息体签名校验用 header 的 timestamp + sign
//
// /  - 群机器人消息加解密用 AES-256-CBC，key = Base64Decode(aes_key + "=")
//
// 这里实现回调侧的签名校验与消息解析，纯标准库。
package dingtalk

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
)

type Config struct {
	// Stream Mode 凭据（企业内部机器人的 AppKey/AppSecret，picoclaw 叫 clientID/clientSecret）。
	ClientID     string
	ClientSecret string

	// 下面三项是早期 HTTP 回调接法用的，兼容保留。
	AppKey    string
	AppSecret string
	// RobotCode 是企业内部机器人的标识，回调里用来路由。
	RobotCode string
}

// Sign 计算钉钉要求的签名：Base64(HMAC-SHA256(AppSecret, timestamp+"\n"+AppSecret))。
func (c Config) Sign(timestamp string) string {
	mac := hmac.New(sha256.New, []byte(c.AppSecret))
	_, _ = io.WriteString(mac, timestamp+"\n"+c.AppSecret)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Verify 校验回调请求里的 timestamp + sign。
func (c Config) Verify(timestamp, sign string) bool {
	if timestamp == "" || sign == "" {
		return false
	}
	return hmac.Equal([]byte(c.Sign(timestamp)), []byte(sign))
}

// Inbound 是钉钉回调推送的消息体。
type Inbound struct {
	MsgType string `json:"msgtype"`
	Text    struct {
		Content string `json:"content"`
	} `json:"text"`
	MsgID          string `json:"msgId"`
	CreateAt       int64  `json:"createAt"`
	ConversationID string `json:"conversationId"`
	SenderStaffID  string `json:"senderStaffId"`
	SenderNick     string `json:"senderNick"`
	RobotCode      string `json:"robotCode"`
}

// Body 取出正文。
func (m *Inbound) Body() string { return m.Text.Content }

// Handler 处理钉钉回调。
func Handler(cfg Config, onMessage func(*Inbound) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 钉钉用这两个 header 传签名
		timestamp := r.Header.Get("timestamp")
		sign := r.Header.Get("sign")
		if cfg.AppSecret != "" && !cfg.Verify(timestamp, sign) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		var in Inbound
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		// 钉钉要求先回 200 再处理，超时会重推
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))

		if onMessage != nil {
			_ = onMessage(&in)
		}
	}
}

// SendText 是「自定义机器人 Webhook」的出站调用（只出不进那条路）。
// access_token 从群机器人设置页拿到。
func SendText(client *http.Client, accessToken, text string) error {
	body, err := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": text},
	})
	if err != nil {
		return err
	}
	url := "https://oapi.dingtalk.com/robot/send?access_token=" + accessToken
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("dingtalk send: http %d", resp.StatusCode)
	}
	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	if out.ErrCode != 0 {
		return fmt.Errorf("dingtalk send: %d %s", out.ErrCode, out.ErrMsg)
	}
	return nil
}

// ---- Stream Mode（picoclaw 权威方式）----

// StreamInbound 是 Stream Mode 收到的一条消息（字段对齐 SDK 的 BotCallbackDataModel）。
type StreamInbound struct {
	MsgID      string
	Text       string
	SenderID   string
	SenderNick string
	ChatID     string
	ChatType   string // "direct" / "group"
	// SessionWebhook 是这条消息带来的临时回复地址，必须缓存下来用于回复。
	// 它有时效（SessionWebhookExpiredTime），过期后要等对方再发一条新消息。
	SessionWebhook string
}

// SessionWebhookStore 按会话缓存 session_webhook，供回复时用。
//
// 为什么必须缓存：imOutbound 的接口是 Send(ctx, peer, text)，只有 peer 一个
// 定位符；而钉钉回复用的是入站消息里带来的一次性 webhook，不在凭据里。
// 所以收到消息时按 chatID 存下 webhook，回复时按同一个 chatID 取。
// （picoclaw 的 sessionWebhooks sync.Map 就是干这个的。）
type SessionWebhookStore struct {
	mu       sync.RWMutex
	webhooks map[string]string
}

// NewSessionWebhookStore 创建空缓存。
func NewSessionWebhookStore() *SessionWebhookStore {
	return &SessionWebhookStore{webhooks: map[string]string{}}
}

// Put 记录某会话的 webhook。空值忽略。
func (s *SessionWebhookStore) Put(chatID, webhook string) bool {
	chatID, webhook = strings.TrimSpace(chatID), strings.TrimSpace(webhook)
	if chatID == "" || webhook == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.webhooks == nil {
		s.webhooks = map[string]string{}
	}
	s.webhooks[chatID] = webhook
	return true
}

// Get 取某会话的 webhook。
func (s *SessionWebhookStore) Get(chatID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.webhooks[chatID]
}

// Listen 用 Stream Mode 连钉钉，把每条消息交给 onMessage，直到 ctx 取消或断线。
//
// 用官方 SDK（dingtalk-stream-sdk-go）而不是自己拼 WebSocket——Stream Mode 的
// 握手、鉴权、重连、心跳都由 SDK 负责，picoclaw 也是这么做的。
// 返回 error 表示连接断开，调用方应退避重连（SDK 内部有 WithAutoReconnect，
// 但 Start 返回后仍需外层重建 client，这里把策略留给调用方）。
func (c Config) Listen(ctx context.Context, onMessage func(*StreamInbound) error) error {
	cred := client.NewAppCredentialConfig(c.ClientID, c.ClientSecret)
	// 用 SDK v0.9.2-beta.1：它修了 v0.9.1 里两个会打死进程的 panic
	// （读帧 goroutine 的 send-on-closed-channel / nil-conn SIGSEGV），
	// 并给读 goroutine 加了 recover。所以这里恢复自动重连与正常 Close，
	// 让断线在 SDK 内部就地恢复，不需要外层反复重建 client。
	stream := client.NewStreamClient(
		client.WithAppCredential(cred),
		client.WithAutoReconnect(true),
	)
	stream.RegisterChatBotCallbackRouter(
		func(ctx context.Context, data *chatbot.BotCallbackDataModel) ([]byte, error) {
			if data == nil {
				return nil, nil
			}
			text := strings.TrimSpace(data.Text.Content)
			if text == "" {
				if m, ok := data.Content.(map[string]any); ok {
					if t, ok := m["content"].(string); ok {
						text = strings.TrimSpace(t)
					}
				}
			}
			if text == "" {
				return nil, nil
			}
			sender := strings.TrimSpace(data.SenderStaffId)
			if sender == "" {
				sender = strings.TrimSpace(data.SenderId)
			}
			chatID := strings.TrimSpace(data.ConversationId)
			chatType := "group"
			if data.ConversationType == "1" {
				chatType = "direct"
				if chatID == "" {
					chatID = sender
				}
			}
			if chatID == "" {
				return nil, nil
			}
			if onMessage != nil {
				_ = onMessage(&StreamInbound{
					MsgID:          data.MsgId,
					Text:           text,
					SenderID:       sender,
					SenderNick:     data.SenderNick,
					ChatID:         chatID,
					ChatType:       chatType,
					SessionWebhook: data.SessionWebhook,
				})
			}
			// 返回 nil 表示异步处理完成；回复走 message bus，不在这里同步回。
			return nil, nil
		},
	)
	// v0.9.2 的 Close() 会 cancel 内部生命周期并等读 goroutine 优雅退出，
	// 不再有 v0.9.1 的置 nil 竞态；这里正常 Close 释放连接。
	defer stream.Close()
	return stream.Start(ctx)
}

// Reply 用入站带来的 session_webhook 回一条 markdown 消息。
//
// 这是 Stream Mode 的正路回复方式（picoclaw SendDirectReply 同款）。
// webhook 有时效，过期后服务端会报错，调用方应提示「让对方再发一条消息」。
func Reply(ctx context.Context, sessionWebhook, text string) error {
	if strings.TrimSpace(sessionWebhook) == "" {
		return fmt.Errorf("dingtalk reply: 缺少 session_webhook（需先收到该会话的一条消息）")
	}
	replier := chatbot.NewChatbotReplier()
	return replier.SimpleReplyMarkdown(ctx, sessionWebhook, []byte("CCrush"), []byte(text))
}
