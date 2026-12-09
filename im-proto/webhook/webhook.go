// Package webhook 实现通用 webhook 渠道：任何能发 HTTP POST 的来源都能接入。
//
// 设计目标是最小可用：共享密钥鉴权 + JSON 收发 + 可选 HMAC 签名。
// 纯标准库，零依赖。
package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// Config 是 webhook 渠道的配置。
type Config struct {
	// Secret 用于 HMAC-SHA256 签名校验；为空则只靠 HeaderToken。
	Secret string
	// HeaderToken 是简单的 Bearer 风格令牌；为空则不校验（不推荐）。
	HeaderToken string
	// MaxBody 限制请求体大小，防止被灌爆。
	MaxBody int64
}

// Inbound 是外部推来的消息，字段尽量通用。
type Inbound struct {
	// Sender 是发送者标识，回发时用它路由。
	Sender string `json:"sender"`
	// Content 是正文。
	Content string `json:"content"`
	// MsgID 用于幂等去重，可空。
	MsgID string `json:"msg_id,omitempty"`
	// Time 是发送时间，可空。
	Time string `json:"time,omitempty"`
}

// Sign 计算 HMAC-SHA256 的十六进制签名。
func (c Config) Sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(c.Secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify 校验请求签名（header: X-Webhook-Signature）。
func (c Config) Verify(body []byte, got string) bool {
	if c.Secret == "" {
		return true
	}
	return hmac.Equal([]byte(c.Sign(body)), []byte(got))
}

// Handler 接收外部 webhook 推送。
func Handler(cfg Config, onMessage func(*Inbound) error) http.HandlerFunc {
	limit := cfg.MaxBody
	if limit <= 0 {
		limit = 1 << 20
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if cfg.HeaderToken != "" {
			tok := r.Header.Get("Authorization")
			if tok != "Bearer "+cfg.HeaderToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, limit))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		if !cfg.Verify(body, r.Header.Get("X-Webhook-Signature")) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var in Inbound
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if in.Content == "" {
			http.Error(w, "empty content", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))

		if onMessage != nil {
			_ = onMessage(&in)
		}
	}
}

// Outbound 是发往外部 webhook 的出站客户端。
type Outbound struct {
	URL    string
	Secret string
	Client *http.Client
}

// Send 把文本 POST 到目标 URL，附带签名。
func (o *Outbound) Send(text string) error {
	payload, err := json.Marshal(map[string]string{"content": text})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, o.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if o.Secret != "" {
		mac := hmac.New(sha256.New, []byte(o.Secret))
		mac.Write(payload)
		req.Header.Set("X-Webhook-Signature", hex.EncodeToString(mac.Sum(nil)))
	}
	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook send: http %d", resp.StatusCode)
	}
	return nil
}

// Deduper 做简单的内存去重，按 msg_id 记最近 N 个。
type Deduper struct {
	mu   sync.Mutex
	seen map[string]struct{}
	max  int
}

func NewDeduper(max int) *Deduper {
	if max <= 0 {
		max = 512
	}
	return &Deduper{seen: make(map[string]struct{}), max: max}
}

// Seen 返回 true 表示这条消息此前已经出现过。
func (d *Deduper) Seen(id string) bool {
	if id == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.seen[id]; ok {
		return true
	}
	if len(d.seen) >= d.max {
		// 满了就整体清空，够用且不会无限涨
		d.seen = make(map[string]struct{})
	}
	d.seen[id] = struct{}{}
	return false
}
