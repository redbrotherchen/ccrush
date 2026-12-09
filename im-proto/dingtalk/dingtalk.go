// Package dingtalk 只用标准库实现钉钉机器人回调协议。
//
// 钉钉的两种接法：
//  1. 自定义机器人 Webhook（只出不进，最简单）
//  2. 企业内部应用的回调 / Stream 模式（能收消息）
//
// 回调模式的加解密与安全设置（官方「加解密说明」）：
//   - 签名 = Base64( HMAC-SHA256( AppSecret, timestamp+"\n"+AppSecret ) )
//   - 消息体签名校验用 header 的 timestamp + sign
///  - 群机器人消息加解密用 AES-256-CBC，key = Base64Decode(aes_key + "=")
//
// 这里实现回调侧的签名校验与消息解析，纯标准库。
package dingtalk

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

type Config struct {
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
	MsgType  string `json:"msgtype"`
	Text     struct {
		Content string `json:"content"`
	} `json:"text"`
	MsgID       string `json:"msgId"`
	CreateAt    int64  `json:"createAt"`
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

