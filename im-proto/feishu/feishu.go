// Package feishu 只用标准库实现飞书开放平台的事件订阅协议。
//
// 飞书的官方 Go SDK（larksuite/oapi-sdk-go/v3）实际只做三件事：
//  1. 校验请求签名 / 解密 encrypt 字段（AES-256-CBC + SHA256）
//  2. url_verification 握手：把 challenge 原样返回
//  3. JSON 反序列化事件体
//
// 三件都能用标准库完成，不需要任何第三方依赖。
package feishu

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// Config 是飞书自建应用的凭据。
type Config struct {
	AppID     string
	AppSecret string
	// EncryptKey 在开放平台「事件订阅」里配置；留空表示不加密。
	EncryptKey string
	// VerificationToken 用于校验请求来源。
	VerificationToken string
}

// Event 是解密后的飞书事件信封。
type Event struct {
	Schema string          `json:"schema"`
	Header *EventHeader    `json:"header"`
	Event  json.RawMessage `json:"event"`
}

type EventHeader struct {
	EventID    string `json:"event_id"`
	EventType  string `json:"event_type"`
	CreateTime string `json:"create_time"`
	AppID      string `json:"app_id"`
	TenantKey  string `json:"tenant_key"`
}

// MessageReceive 是 im.message.receive_v1 的事件体。
type MessageReceive struct {
	Sender struct {
		SenderID struct {
			OpenID  string `json:"open_id"`
			UnionID string `json:"union_id"`
			UserID  string `json:"user_id"`
		} `json:"sender_id"`
		SenderType string `json:"sender_type"`
	} `json:"sender"`
	Message struct {
		MessageID  string `json:"message_id"`
		ChatID     string `json:"chat_id"`
		ChatType   string `json:"chat_type"` // p2p / group
		MessageType string `json:"message_type"`
		Content    string `json:"content"` // JSON 字符串，如 {"text":"你好"}
	} `json:"message"`
}

// Text 取出纯文本内容。
func (m *MessageReceive) Text() string {
	var v struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(m.Message.Content), &v); err != nil {
		return m.Message.Content
	}
	return v.Text
}

// Decrypt 解开飞书的 AES-256-CBC 加密事件体。
//
// 算法（官方文档「事件订阅-加密策略」）：key = SHA256(EncryptKey)，
// base64 解码后前 16 字节是 IV，其余是密文，PKCS#7 填充。
func Decrypt(encryptKey, encrypted string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return nil, fmt.Errorf("base64: %w", err)
	}
	if len(raw) < aes.BlockSize {
		return nil, fmt.Errorf("ciphertext too short")
	}
	sum := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, fmt.Errorf("aes: %w", err)
	}
	iv, ct := raw[:aes.BlockSize], raw[aes.BlockSize:]
	if len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("invalid ciphertext length")
	}
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ct)
	return pkcs7Unpad(plain)
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, fmt.Errorf("empty plaintext")
	}
	pad := int(b[len(b)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(b) {
		return nil, fmt.Errorf("invalid padding")
	}
	return b[:len(b)-pad], nil
}

// Handler 处理飞书推来的事件：自动区分 url_verification 握手与加密事件。
func Handler(cfg Config, onMessage func(*MessageReceive) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		var envelope struct {
			Encrypt   string `json:"encrypt"`
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
			Token     string `json:"token"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		payload := body
		if envelope.Encrypt != "" {
			if cfg.EncryptKey == "" {
				http.Error(w, "encrypted event but no EncryptKey", http.StatusBadRequest)
				return
			}
			plain, err := Decrypt(cfg.EncryptKey, envelope.Encrypt)
			if err != nil {
				http.Error(w, "decrypt failed", http.StatusBadRequest)
				return
			}
			payload = plain
		}

		// url_verification 握手：把 challenge 原样回给飞书
		var probe struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
			Token     string `json:"token"`
		}
		_ = json.Unmarshal(payload, &probe)
		if probe.Type == "url_verification" {
			if cfg.VerificationToken != "" && probe.Token != cfg.VerificationToken {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": probe.Challenge})
			return
		}

		var ev Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		// 飞书要求 3 秒内返回 200，业务异步处理；这里简化成同步但先回包。
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0}`))

		if ev.Header != nil && ev.Header.EventType == "im.message.receive_v1" && onMessage != nil {
			var msg MessageReceive
			if err := json.Unmarshal(ev.Event, &msg); err == nil {
				_ = onMessage(&msg)
			}
		}
	}
}
