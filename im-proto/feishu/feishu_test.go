package feishu

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// encryptForTest 按飞书官方算法加密：key=SHA256(EncryptKey)，IV 前置，PKCS#7。
func encryptForTest(t *testing.T, encryptKey, plain string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	iv := sum[:16]
	p := []byte(plain)
	pad := aes.BlockSize - len(p)%aes.BlockSize
	p = append(p, bytes.Repeat([]byte{byte(pad)}, pad)...)
	ct := make([]byte, len(p))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, p)
	return base64.StdEncoding.EncodeToString(append(append([]byte{}, iv...), ct...))
}

func TestDecryptRoundTrip(t *testing.T) {
	key := "test-encrypt-key"
	plain := `{"schema":"2.0","header":{"event_id":"e1","event_type":"im.message.receive_v1"},"event":{"message":{"content":"{\"text\":\"你好\"}"}}}`
	enc := encryptForTest(t, key, plain)
	got, err := Decrypt(key, enc)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if string(got) != plain {
		t.Fatalf("不一致:\n got=%q\nwant=%q", got, plain)
	}
}

func TestDecryptChinesePreserved(t *testing.T) {
	key := "k"
	for _, s := range []string{"你好", "中文测试", "🚀emoji", "mixed abc 中文"} {
		enc := encryptForTest(t, key, s)
		got, err := Decrypt(key, enc)
		if err != nil {
			t.Fatalf("Decrypt(%q): %v", s, err)
		}
		if string(got) != s {
			t.Fatalf("文本被破坏 got=%q want=%q", got, s)
		}
	}
}

func TestDecryptWrongKeyFails(t *testing.T) {
	enc := encryptForTest(t, "right-key", "secret content here")
	if _, err := Decrypt("wrong-key", enc); err == nil {
		// 错误的 key 解密出的 padding 极可能非法；若偶然合法，
		// 至少内容不该等于原文
		if out, _ := Decrypt("wrong-key", enc); string(out) == "secret content here" {
			t.Fatal("错误 key 竟然解出了原文")
		}
	}
}

func TestHandlerURLVerification(t *testing.T) {
	cfg := Config{VerificationToken: "vt"}
	body := `{"type":"url_verification","challenge":"abc123","token":"vt"}`
	req := httptest.NewRequest("POST", "/feishu", strings.NewReader(body))
	rec := httptest.NewRecorder()
	Handler(cfg, nil)(rec, req)
	if rec.Code != 200 {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 JSON: %s", rec.Body.String())
	}
	if resp["challenge"] != "abc123" {
		t.Fatalf("challenge 未回显: %v", resp)
	}
}

func TestHandlerBadToken(t *testing.T) {
	cfg := Config{VerificationToken: "correct"}
	body := `{"type":"url_verification","challenge":"x","token":"wrong"}`
	req := httptest.NewRequest("POST", "/feishu", strings.NewReader(body))
	rec := httptest.NewRecorder()
	Handler(cfg, nil)(rec, req)
	if rec.Code != 401 {
		t.Fatalf("错误 token 应 401，得到 %d", rec.Code)
	}
}

func TestHandlerEncryptedMessage(t *testing.T) {
	cfg := Config{EncryptKey: "ek", VerificationToken: "vt"}
	inner := `{"schema":"2.0","header":{"event_type":"im.message.receive_v1"},"event":{"message":{"message_id":"m1","chat_type":"p2p","message_type":"text","content":"{\"text\":\"你好世界\"}"}}}`
	enc := encryptForTest(t, "ek", inner)
	body := `{"encrypt":"` + enc + `"}`
	req := httptest.NewRequest("POST", "/feishu", strings.NewReader(body))
	rec := httptest.NewRecorder()

	var got string
	Handler(cfg, func(m *MessageReceive) error {
		got = m.Text()
		return nil
	})(rec, req)

	if got != "你好世界" {
		t.Fatalf("回调未拿到正确文本: got=%q", got)
	}
}

func TestMessageReceiveText(t *testing.T) {
	var m MessageReceive
	m.Message.Content = `{"text":"来自飞书的消息"}`
	if got := m.Text(); got != "来自飞书的消息" {
		t.Fatalf("Text() = %q", got)
	}
}
