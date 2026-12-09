package dingtalk

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSignStability(t *testing.T) {
	cfg := Config{AppSecret: "mysecret"}
	a := cfg.Sign("1700000000000")
	b := cfg.Sign("1700000000000")
	if a != b {
		t.Fatal("同输入签名不稳定")
	}
	if cfg.Sign("1700000000001") == a {
		t.Fatal("不同 timestamp 签名相同")
	}
}

func TestVerify(t *testing.T) {
	cfg := Config{AppSecret: "s"}
	ts := "1700000000000"
	if !cfg.Verify(ts, cfg.Sign(ts)) {
		t.Fatal("正确签名应当通过")
	}
	if cfg.Verify(ts, "wrong") {
		t.Fatal("错误签名不应通过")
	}
	if cfg.Verify("", "") {
		t.Fatal("空签名不应通过")
	}
}

func TestHandlerAcceptsSignedMessage(t *testing.T) {
	cfg := Config{AppSecret: "s"}
	ts := "1700000000000"
	body := `{"msgtype":"text","text":{"content":"你好钉钉"},"msgId":"m1","senderNick":"张三"}`

	var got string
	req := httptest.NewRequest("POST", "/dingtalk", strings.NewReader(body))
	req.Header.Set("timestamp", ts)
	req.Header.Set("sign", cfg.Sign(ts))
	rec := httptest.NewRecorder()
	Handler(cfg, func(m *Inbound) error { got = m.Body(); return nil })(rec, req)

	if rec.Code != 200 {
		t.Fatalf("状态码 %d", rec.Code)
	}
	if got != "你好钉钉" {
		t.Fatalf("正文错误: %q", got)
	}
}

func TestHandlerRejectsBadSignature(t *testing.T) {
	cfg := Config{AppSecret: "s"}
	body := `{"msgtype":"text","text":{"content":"x"}}`
	req := httptest.NewRequest("POST", "/dingtalk", strings.NewReader(body))
	req.Header.Set("timestamp", "1700000000000")
	req.Header.Set("sign", "bogus")
	rec := httptest.NewRecorder()
	Handler(cfg, func(m *Inbound) error { t.Fatal("不应触发回调"); return nil })(rec, req)
	if rec.Code != 401 {
		t.Fatalf("错误签名应 401，得到 %d", rec.Code)
	}
}

func TestChinesePreserved(t *testing.T) {
	cfg := Config{AppSecret: "s"}
	for _, text := range []string{"你好", "中文测试", "🚀", "混合 abc"} {
		body := `{"msgtype":"text","text":{"content":"` + text + `"}}`
		var got string
		req := httptest.NewRequest("POST", "/d", strings.NewReader(body))
		req.Header.Set("timestamp", "1")
		req.Header.Set("sign", cfg.Sign("1"))
		rec := httptest.NewRecorder()
		Handler(cfg, func(m *Inbound) error { got = m.Body(); return nil })(rec, req)
		if got != text {
			t.Fatalf("文本被破坏 got=%q want=%q", got, text)
		}
	}
}
