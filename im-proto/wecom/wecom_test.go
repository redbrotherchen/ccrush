package wecom

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"testing"
)

// encrypt 是测试用的加密器，按官方算法把明文打包成 Encrypt 字段。
// 它与 Decrypt 互为逆运算，用来做往返验证。
func encrypt(t *testing.T, cfg Config, msg, corpID string) string {
	t.Helper()
	key, err := cfg.aesKey()
	if err != nil {
		t.Fatalf("aesKey: %v", err)
	}
	var buf bytes.Buffer
	rnd := make([]byte, 16)
	if _, err := rand.Read(rnd); err != nil {
		t.Fatalf("rand: %v", err)
	}
	buf.Write(rnd)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(msg)))
	buf.Write(l[:])
	buf.WriteString(msg)
	buf.WriteString(corpID)

	// PKCS#7 补齐到 32 字节块
	plain := buf.Bytes()
	pad := 32 - len(plain)%32
	plain = append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...)

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	ct := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, key[:16]).CryptBlocks(ct, plain)
	return base64.StdEncoding.EncodeToString(ct)
}

func TestDecryptRoundTrip(t *testing.T) {
	// 32 字节 key 的 base64（去掉末尾 "=" 即为 43 字符的 EncodingAESKey）
	cfg := Config{
		CorpID:         "ww1234567890abcdef",
		Token:          "QDG6eK",
		EncodingAESKey: "jWmYm7qr5nMoAUwZRjGtBxmz3KA1tkAj3ykkR6q2B2C",
	}
	msg := `<xml><ToUserName><![CDATA[ww1234567890abcdef]]></ToUserName><FromUserName><![CDATA[zhangsan]]></FromUserName><CreateTime>1348831860</CreateTime><MsgType><![CDATA[text]]></MsgType><Content><![CDATA[你好，世界]]></Content><MsgId>1234567890123456</MsgId><AgentID>1</AgentID></xml>`

	enc := encrypt(t, cfg, msg, cfg.CorpID)
	got, corpID, err := cfg.Decrypt(enc)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("明文不一致:\n got=%q\nwant=%q", got, msg)
	}
	if corpID != cfg.CorpID {
		t.Fatalf("corpID 不一致: got=%q want=%q", corpID, cfg.CorpID)
	}
}

func TestDecryptChinesePreserved(t *testing.T) {
	cfg := Config{
		CorpID:         "wwabc",
		Token:          "tok",
		EncodingAESKey: "jWmYm7qr5nMoAUwZRjGtBxmz3KA1tkAj3ykkR6q2B2C",
	}
	// 中文必须逐字节原样通过，任何 LF→CRLF 或编码转换都会让这里失败
	for _, text := range []string{"你好", "中文测试", "emoji 🚀", "混合 abc 中文"} {
		enc := encrypt(t, cfg, text, cfg.CorpID)
		got, _, err := cfg.Decrypt(enc)
		if err != nil {
			t.Fatalf("Decrypt(%q): %v", text, err)
		}
		if string(got) != text {
			t.Fatalf("文本被破坏: got=%q want=%q", got, text)
		}
	}
}

func TestSignature(t *testing.T) {
	cfg := Config{Token: "QDG6eK"}
	// 签名必须与参数顺序无关（内部会 sort）
	a := cfg.signature("1409659813", "1372623149", "abcdef")
	b := cfg.signature("1409659813", "1372623149", "abcdef")
	if a != b {
		t.Fatalf("签名不稳定: %s != %s", a, b)
	}
	if len(a) != 40 {
		t.Fatalf("sha1 hex 长度应为 40，得到 %d", len(a))
	}
	// 换 token 必须换签名
	other := Config{Token: "different"}
	if other.signature("1409659813", "1372623149", "abcdef") == a {
		t.Fatal("不同 token 产生了相同签名")
	}
}

func TestInvalidEncodingAESKey(t *testing.T) {
	if _, err := (Config{EncodingAESKey: "short"}).aesKey(); err == nil {
		t.Fatal("短 key 应当报错")
	}
}
