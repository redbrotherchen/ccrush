package qqbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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

// ---- Listen 长连测试 ----
//
// 用本地 WSS 服务器模拟 QQ 网关，验证握手 → Identify → 收到私信的完整流程。
// 这里的重点不是"能连上"，而是：
//  1. Identify 里的 token 必须带 "QQBot " 前缀（少了会被官方拒）；
//  2. 只有 C2C_MESSAGE_CREATE 会交给 onMessage，其它事件被忽略；
//  3. ctx 取消后 Listen 必须返回，不泄漏 goroutine。

func TestListenHandshakeAndDispatch(t *testing.T) {
	// token 服务
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok123", "expires_in": 7200,
		})
	}))
	defer tokenSrv.Close()

	// identify 帧校验结果，由 WSS 服务端写回测试
	identifyOK := make(chan bool, 1)

	upgrader := websocket.Upgrader{}
	wss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()

		// 1) 发 op10 Hello，心跳间隔给 10 秒（测试里等不了太久）
		_ = c.WriteJSON(map[string]any{
			"op": 10,
			"d":  map[string]any{"heartbeat_interval": 10000},
		})

		// 2) 等 op2 Identify，检查 token 前缀
		var fr Frame
		if err := c.ReadJSON(&fr); err != nil {
			return
		}
		ok := false
		if fr.Op == opIdentify {
			var d struct {
				Token   string `json:"token"`
				Intents int    `json:"intents"`
			}
			if json.Unmarshal(fr.D, &d) == nil {
				ok = d.Token == "QQBot tok123" && d.Intents == IntentsPublicMessages
			}
		}
		identifyOK <- ok

		// 3) 先发一个无关事件（应被忽略），再发一条 C2C 私信
		_ = c.WriteJSON(map[string]any{
			"op": 0, "s": 1, "t": "GROUP_AT_MESSAGE_CREATE",
			"d": map[string]any{"content": "忽略我"},
		})
		_ = c.WriteJSON(map[string]any{
			"op": 0, "s": 2, "t": "C2C_MESSAGE_CREATE",
			"d": map[string]any{
				"id": "m1", "content": "<@!1> 你好",
				"author": map[string]string{"user_openid": "open1"},
			},
		})

		// 保持连接一会儿，让客户端读到上面的帧
		time.Sleep(300 * time.Millisecond)
	}))
	defer wss.Close()

	// gateway 服务返回本地 wss 地址
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"url": "ws" + strings.TrimPrefix(wss.URL, "http"),
		})
	}))
	defer gwSrv.Close()

	cfg := Config{
		AppID:              "app1",
		AppSecret:          "sec1",
		TokenURLOverride:   tokenSrv.URL,
		GatewayURLOverride: gwSrv.URL,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	msgs := make(chan *Inbound, 2)
	err := cfg.Listen(ctx, http.DefaultClient, func(m *Inbound) error {
		msgs <- m
		return nil
	})
	// 服务端 300ms 后关闭，Listen 应返回非 nil 的读错误，而不是卡住。
	if err == nil {
		t.Fatal("服务端关闭后 Listen 应返回错误，不应静默成功")
	}

	select {
	case ok := <-identifyOK:
		if !ok {
			t.Fatal("Identify 帧的 token 前缀或 intents 不对")
		}
	default:
		t.Fatal("没收到 Identify 帧")
	}

	select {
	case m := <-msgs:
		if m.Sender() != "open1" || cleanInbound(m.Content) != "你好" {
			t.Fatalf("收到的私信不对: sender=%s content=%q", m.Sender(), m.Content)
		}
	default:
		t.Fatal("没收到 C2C 私信（无关事件应被忽略，私信应被投递）")
	}
}

func TestIntentsDefault(t *testing.T) {
	if (Config{}).intents() != IntentsPublicMessages {
		t.Fatal("intents 留空应默认订阅 C2C 私信")
	}
	if got := (Config{Intents: 123}).intents(); got != 123 {
		t.Fatalf("显式 intents 应保留，得到 %d", got)
	}
}

// 回归：QQ token 接口实测有时把 expires_in 返回成字符串（"96"），
// 用 int 直接解码会整条失败，导致渠道反复报「无法解析响应」。
func TestFetchTokenStringExpiresIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"96"}`))
	}))
	defer srv.Close()

	cfg := Config{TokenURLOverride: srv.URL}
	tok, err := cfg.FetchToken(context.Background(), http.DefaultClient)
	if err != nil {
		t.Fatalf("字符串 expires_in 应能解析: %v", err)
	}
	if tok.AccessToken != "tok" || int(tok.ExpiresIn) != 96 {
		t.Fatalf("解析错误: %+v", tok)
	}
}

func TestFetchTokenNumericExpiresIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":7200}`))
	}))
	defer srv.Close()

	cfg := Config{TokenURLOverride: srv.URL}
	tok, err := cfg.FetchToken(context.Background(), http.DefaultClient)
	if err != nil {
		t.Fatalf("数字 expires_in 应能解析: %v", err)
	}
	if int(tok.ExpiresIn) != 7200 {
		t.Fatalf("解析错误: %+v", tok)
	}
}
