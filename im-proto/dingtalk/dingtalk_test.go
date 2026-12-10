package dingtalk

import (
	"context"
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

// ---- Stream Mode ----
//
// Listen 需要真实 SDK 长连，无法在单测里直接跑；这里测它依赖的纯逻辑：
// session_webhook 的按会话缓存（回复全靠它），以及 Reply 对空 webhook 的拒绝。

func TestSessionWebhookStore(t *testing.T) {
	s := NewSessionWebhookStore()
	if got := s.Get("chat1"); got != "" {
		t.Fatalf("初始应为空，得到 %q", got)
	}
	if !s.Put("chat1", "https://oapi.dingtalk.com/xxx?token=1") {
		t.Fatal("Put 应成功")
	}
	if got := s.Get("chat1"); got != "https://oapi.dingtalk.com/xxx?token=1" {
		t.Fatalf("取回错误: %q", got)
	}
	// 新消息刷新同一会话的 webhook（旧的可能已过期）。
	s.Put("chat1", "https://oapi.dingtalk.com/xxx?token=2")
	if got := s.Get("chat1"); got != "https://oapi.dingtalk.com/xxx?token=2" {
		t.Fatalf("应刷新为新 webhook: %q", got)
	}
	// 不同会话互不干扰。
	s.Put("chat2", "webhook2")
	if s.Get("chat1") == s.Get("chat2") {
		t.Fatal("不同会话的 webhook 不该相同")
	}
}

func TestSessionWebhookStoreIgnoresEmpty(t *testing.T) {
	s := NewSessionWebhookStore()
	s.Put("chat1", "webhook1")
	if s.Put("chat1", "") || s.Put("chat1", "   ") {
		t.Fatal("空 webhook 不该被接受")
	}
	if s.Put("", "webhook2") {
		t.Fatal("空 chatID 不该被接受")
	}
	if got := s.Get("chat1"); got != "webhook1" {
		t.Fatalf("有效值被空值覆盖: %q", got)
	}
}

func TestReplyRejectsEmptyWebhook(t *testing.T) {
	if err := Reply(context.Background(), "", "你好"); err == nil {
		t.Fatal("空 session_webhook 应报错，而不是发出去再失败")
	}
}

func TestConfigClientCredentials(t *testing.T) {
	// Stream Mode 凭据字段（picoclaw 的 clientID/clientSecret）应独立保留。
	c := Config{ClientID: "dingabc", ClientSecret: "sec"}
	if c.ClientID != "dingabc" || c.ClientSecret != "sec" {
		t.Fatalf("凭据字段错误: %+v", c)
	}
}
