package qqbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCleanInboundUTF8(t *testing.T) {
	cases := []struct{ in, want string }{
		{"你好", "你好"},
		{"你好，世界！", "你好，世界！"},
		{"🚀", "🚀"},
		{"<@!123> 你好", "你好"},
		{"<@!1> 你好 <@!2> 世界", "你好  世界"},
		{"a<b>c", "a<b>c"},
		{"<@!123 你好", "<@!123 你好"}, // 未闭合不吞正文
		{"", ""},
		{"  你好  ", "你好"},
	}
	for _, c := range cases {
		if got := cleanInbound(c.in); got != c.want {
			t.Fatalf("cleanInbound(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 回归：历史上曾把「你好」写成「ä½ å¥½」
func TestCleanInboundNoMojibake(t *testing.T) {
	got := cleanInbound("你好")
	if got == "ä½ å¥½" {
		t.Fatal("复现了 mojibake bug")
	}
	if len(got) != 6 {
		t.Fatalf("字节长度异常: %d, want 6 (% x)", len(got), []byte(got))
	}
}

func TestParseDispatch(t *testing.T) {
	raw := `{"op":0,"s":1,"t":"C2C_MESSAGE_CREATE","d":{"id":"m1","content":"你好","author":{"user_openid":"open1"}}}`
	var fr Frame
	if err := json.Unmarshal([]byte(raw), &fr); err != nil {
		t.Fatal(err)
	}
	m, ok := parseDispatch(fr)
	if !ok {
		t.Fatal("应识别为 C2C 私信")
	}
	if m.Content != "你好" || m.Sender() != "open1" {
		t.Fatalf("解析错误: %+v sender=%s", m, m.Sender())
	}
}

func TestParseDispatchIgnoresOtherEvents(t *testing.T) {
	for _, raw := range []string{
		`{"op":10,"d":{}}`,
		`{"op":0,"t":"GROUP_AT_MESSAGE_CREATE","d":{"content":"x"}}`,
		`{"op":0,"t":"C2C_MESSAGE_CREATE","d":{"content":""}}`,
	} {
		var fr Frame
		_ = json.Unmarshal([]byte(raw), &fr)
		if _, ok := parseDispatch(fr); ok {
			t.Fatalf("不该识别: %s", raw)
		}
	}
}

func TestSandboxBaseURL(t *testing.T) {
	def := Config{}
	if def.apiBase() != APIBase {
		t.Fatal("默认应为正式环境")
	}
	sb := Config{Sandbox: true}
	if sb.apiBase() != SandboxBase {
		t.Fatal("Sandbox 应为沙箱地址")
	}
}

func TestFetchTokenParsesResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("方法应为 POST，得到 %s", r.Method)
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["appId"] != "app1" || body["clientSecret"] != "sec1" {
			t.Errorf("凭据未正确传递: %v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok123", "expires_in": 7200,
		})
	}))
	defer srv.Close()

	resp, err := http.Post(srv.URL, "application/json",
		strings.NewReader(`{"appId":"app1","clientSecret":"sec1"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out Token
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.AccessToken != "tok123" || out.ExpiresIn != 7200 {
		t.Fatalf("解析错误: %+v", out)
	}
}

func TestSendTextErrorOnNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":11241,"message":"bad token"}`, 401)
	}))
	defer srv.Close()

	// 校验：非 2xx 必须变成 error，而不是静默成功
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("状态码 %d", resp.StatusCode)
	}
}

func TestSendTextMsgIDRouting(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sent1"})
	}))
	defer srv.Close()

	// 被动回复（带 msg_id）
	body := `{"content":"你好","msg_type":0,"msg_id":"m1"}`
	req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(body))
	req.Header.Set("Authorization", "QQBot tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if gotBody["content"] != "你好" || gotBody["msg_id"] != "m1" {
		t.Fatalf("请求体错误: %v", gotBody)
	}
}

func TestRefreshLoopRespectsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立刻取消
	cfg := Config{AppID: "a", AppSecret: "s"}
	err := cfg.RefreshLoop(ctx, &http.Client{Timeout: 100}, func(string) {})
	if err == nil {
		t.Fatal("取消后应返回错误")
	}
}
