package webhook

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerBasic(t *testing.T) {
	var got *Inbound
	cfg := Config{}
	body := `{"sender":"u1","content":"你好 webhook","msg_id":"m1"}`
	req := httptest.NewRequest("POST", "/hook", strings.NewReader(body))
	rec := httptest.NewRecorder()
	Handler(cfg, func(m *Inbound) error { got = m; return nil })(rec, req)

	if rec.Code != 200 {
		t.Fatalf("状态码 %d, body=%s", rec.Code, rec.Body.String())
	}
	if got == nil || got.Content != "你好 webhook" {
		t.Fatalf("正文错误: %+v", got)
	}
}

func TestHandlerHMACSignature(t *testing.T) {
	cfg := Config{Secret: "topsecret"}
	body := []byte(`{"sender":"u","content":"签名消息"}`)

	// 正确签名
	req := httptest.NewRequest("POST", "/hook", strings.NewReader(string(body)))
	req.Header.Set("X-Webhook-Signature", cfg.Sign(body))
	rec := httptest.NewRecorder()
	var called bool
	Handler(cfg, func(m *Inbound) error { called = true; return nil })(rec, req)
	if !called || rec.Code != 200 {
		t.Fatalf("正确签名应通过，code=%d", rec.Code)
	}

	// 错误签名
	req2 := httptest.NewRequest("POST", "/hook", strings.NewReader(string(body)))
	req2.Header.Set("X-Webhook-Signature", "deadbeef")
	rec2 := httptest.NewRecorder()
	Handler(cfg, func(m *Inbound) error { t.Fatal("不应触发"); return nil })(rec2, req2)
	if rec2.Code != 401 {
		t.Fatalf("错误签名应 401，得到 %d", rec2.Code)
	}
}

func TestHandlerToken(t *testing.T) {
	cfg := Config{HeaderToken: "tok123"}
	body := `{"content":"x"}`
	req := httptest.NewRequest("POST", "/hook", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok123")
	rec := httptest.NewRecorder()
	Handler(cfg, nil)(rec, req)
	if rec.Code != 200 {
		t.Fatalf("正确 token 应通过，得到 %d", rec.Code)
	}

	req2 := httptest.NewRequest("POST", "/hook", strings.NewReader(body))
	req2.Header.Set("Authorization", "Bearer wrong")
	rec2 := httptest.NewRecorder()
	Handler(cfg, nil)(rec2, req2)
	if rec2.Code != 401 {
		t.Fatalf("错误 token 应 401，得到 %d", rec2.Code)
	}
}

func TestHandlerRejectsBadInput(t *testing.T) {
	// 非 POST
	req := httptest.NewRequest("GET", "/hook", nil)
	rec := httptest.NewRecorder()
	Handler(Config{}, nil)(rec, req)
	if rec.Code != 405 {
		t.Fatalf("GET 应 405，得到 %d", rec.Code)
	}
	// 空 content
	req2 := httptest.NewRequest("POST", "/hook", strings.NewReader(`{"sender":"u"}`))
	rec2 := httptest.NewRecorder()
	Handler(Config{}, nil)(rec2, req2)
	if rec2.Code != 400 {
		t.Fatalf("空 content 应 400，得到 %d", rec2.Code)
	}
	// 坏 JSON
	req3 := httptest.NewRequest("POST", "/hook", strings.NewReader(`{not json`))
	rec3 := httptest.NewRecorder()
	Handler(Config{}, nil)(rec3, req3)
	if rec3.Code != 400 {
		t.Fatalf("坏 JSON 应 400，得到 %d", rec3.Code)
	}
}

func TestChinesePreserved(t *testing.T) {
	for _, text := range []string{"你好", "中文测试", "🚀", "混合 abc 中文"} {
		body := `{"sender":"u","content":"` + text + `"}`
		var got string
		req := httptest.NewRequest("POST", "/hook", strings.NewReader(body))
		rec := httptest.NewRecorder()
		Handler(Config{}, func(m *Inbound) error { got = m.Content; return nil })(rec, req)
		if got != text {
			t.Fatalf("文本被破坏 got=%q want=%q", got, text)
		}
	}
}

func TestDeduper(t *testing.T) {
	d := NewDeduper(3)
	if d.Seen("a") {
		t.Fatal("首次不应算重复")
	}
	if !d.Seen("a") {
		t.Fatal("第二次应算重复")
	}
	if d.Seen("") {
		t.Fatal("空 id 不应算重复")
	}
	// 塞满后应自动清理且不 panic
	for i := 0; i < 10; i++ {
		d.Seen(string(rune('b' + i)))
	}
}
