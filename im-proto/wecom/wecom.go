// Package wecom 只用标准库实现企业微信（WeCom）回调协议。
//
// 企业微信的加密方案（官方「加解密方案说明」）：
//   密文 = Base64( AES-256-CBC( random16 + msgLen4 + msg + corpID ) )
//   key  = Base64Decode(EncodingAESKey + "=")   32 字节
//   IV   = key[:16]
//   签名 = SHA1( sort(token, timestamp, nonce, encrypt) 拼接 )
//
// 全部用标准库，无需官方 SDK。
package wecom

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

type Config struct {
	CorpID         string
	Token          string
	EncodingAESKey string // 43 字符，不含补位的 "="
}

// aesKey 把 43 字符的 EncodingAESKey 还原成 32 字节密钥。
func (c Config) aesKey() ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(c.EncodingAESKey + "=")
	if err != nil {
		return nil, fmt.Errorf("encoding aes key: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("aes key must be 32 bytes, got %d", len(raw))
	}
	return raw, nil
}

// signature 计算 SHA1(sort(token, timestamp, nonce, encrypt))。
func (c Config) signature(timestamp, nonce, encrypt string) string {
	parts := []string{c.Token, timestamp, nonce, encrypt}
	sort.Strings(parts)
	h := sha1.New()
	_, _ = io.WriteString(h, strings.Join(parts, ""))
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Decrypt 解开企业微信的 Encrypt 字段，返回明文 XML 与其中的 corpID。
func (c Config) Decrypt(encrypted string) (msg []byte, corpID string, err error) {
	key, err := c.aesKey()
	if err != nil {
		return nil, "", err
	}
	ct, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return nil, "", fmt.Errorf("base64: %w", err)
	}
	if len(ct) < aes.BlockSize || len(ct)%aes.BlockSize != 0 {
		return nil, "", fmt.Errorf("invalid ciphertext length %d", len(ct))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, "", fmt.Errorf("aes: %w", err)
	}
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, key[:16]).CryptBlocks(plain, ct)
	plain, err = pkcs7Unpad(plain)
	if err != nil {
		return nil, "", err
	}
	if len(plain) < 20 {
		return nil, "", fmt.Errorf("plaintext too short")
	}
	msgLen := int(binary.BigEndian.Uint32(plain[16:20]))
	if 20+msgLen > len(plain) {
		return nil, "", fmt.Errorf("bad msg length %d", msgLen)
	}
	return plain[20 : 20+msgLen], string(plain[20+msgLen:]), nil
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, fmt.Errorf("empty")
	}
	pad := int(b[len(b)-1])
	if pad < 1 || pad > 32 || pad > len(b) {
		return nil, fmt.Errorf("invalid padding")
	}
	return b[:len(b)-pad], nil
}

// Inbound 是解密后的企业微信入站消息。
type Inbound struct {
	XMLName      xml.Name `xml:"xml"`
	ToUserName   string   `xml:"ToUserName"`
	FromUserName string   `xml:"FromUserName"`
	CreateTime   int64    `xml:"CreateTime"`
	MsgType      string   `xml:"MsgType"`
	Content      string   `xml:"Content"`
	MsgID        string   `xml:"MsgId"`
	AgentID      string   `xml:"AgentID"`
}

// Handler 处理企业微信回调：GET 是配置时的验证握手，POST 是消息。
func Handler(cfg Config, onMessage func(*Inbound) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		timestamp, nonce := q.Get("timestamp"), q.Get("nonce")
		msgSig := q.Get("msg_signature")

		if r.Method == http.MethodGet {
			echostr := q.Get("echostr")
			if cfg.signature(timestamp, nonce, echostr) != msgSig {
				http.Error(w, "bad signature", http.StatusUnauthorized)
				return
			}
			msg, _, err := cfg.Decrypt(echostr)
			if err != nil {
				http.Error(w, "decrypt failed", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(msg)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		var enc struct {
			Encrypt string `xml:"Encrypt"`
		}
		if err := xml.Unmarshal(body, &enc); err != nil {
			http.Error(w, "bad xml", http.StatusBadRequest)
			return
		}
		if cfg.signature(timestamp, nonce, enc.Encrypt) != msgSig {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		msg, corpID, err := cfg.Decrypt(enc.Encrypt)
		if err != nil {
			http.Error(w, "decrypt failed", http.StatusBadRequest)
			return
		}
		// 官方要求校验 corpID，防止串号
		if cfg.CorpID != "" && corpID != cfg.CorpID {
			http.Error(w, "corpid mismatch", http.StatusBadRequest)
			return
		}

		// 企业微信要求 5 秒内回 200，且回空串
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(""))

		var in Inbound
		if err := xml.Unmarshal(msg, &in); err == nil && onMessage != nil {
			_ = onMessage(&in)
		}
	}
}
