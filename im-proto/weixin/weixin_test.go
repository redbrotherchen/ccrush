package weixin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCleanInbound(t *testing.T) {
	cases := []struct{ in, want string }{
		{"你好", "你好"},
		{"你好，世界！", "你好，世界！"},
		{"🚀", "🚀"},
		{"第一行\n第二行", "第一行\n第二行"},
		{"带\t制表", "带\t制表"},
		{"  你好  ", "你好"},
		{"", ""},
		{"混合 abc 中文", "混合 abc 中文"},
	}
	for _, c := range cases {
		if got := cleanInbound(c.in); got != c.want {
			t.Fatalf("cleanInbound(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCleanInboundNoMojibake(t *testing.T) {
	got := cleanInbound("你好")
	if len(got) != 6 {
		t.Fatalf("字节长度异常: %d, want 6 (% x)", len(got), []byte(got))
	}
	if got != "你好" {
		t.Fatalf("中文被破坏: %q", got)
	}
}

// ---- 配额：每 token 每 24 小时 10 条 ----

func TestSendQuotaAllowsTenThenBlocks(t *testing.T) {
	q := NewSendQuota(Config{})
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// 前 10 条应当放行（平台上限就是 10）
	for i := 1; i <= 10; i++ {
		ok, used, limit := q.Allow(now)
		if !ok {
			t.Fatalf("第 %d 条就被拦下了（limit=%d）", i, limit)
		}
		if used != i-1 {
			t.Fatalf("第 %d 条时已用数记录错误: %d", i, used)
		}
		if limit != DefaultDailySendLimit {
			t.Fatalf("配额上限应为 %d，得到 %d", DefaultDailySendLimit, limit)
		}
		q.Consume(now)
	}

	// 第 11 条必须被拦
	ok, used, limit := q.Allow(now)
	if ok {
		t.Fatal("第 11 条应当被本地配额拦下")
	}
	if used != 10 || limit != 10 {
		t.Fatalf("状态应为 10/10，得到 %d/%d", used, limit)
	}
}

func TestSendQuotaWindowRollsOver(t *testing.T) {
	q := NewSendQuota(Config{})
	start := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		q.Consume(start)
	}
	if ok, _, _ := q.Allow(start); ok {
		t.Fatal("10 条用满后应被拦")
	}
	// 24 小时零 1 秒之后，窗口滑过，应重新可用
	later := start.Add(DefaultSendWindow + time.Second)
	if ok, used, _ := q.Allow(later); !ok {
		t.Fatalf("窗口滑过后应放行，used=%d", used)
	}
}

func TestSendQuotaAllowDoesNotConsume(t *testing.T) {
	q := NewSendQuota(Config{})
	now := time.Now()
	// 只 Allow 不 Consume，不该占额度（发送失败不该白扣）
	for i := 0; i < 20; i++ {
		if ok, _, _ := q.Allow(now); !ok {
			t.Fatalf("第 %d 次 Allow 就失败，说明 Allow 误扣了额度", i+1)
		}
	}
	if ok, used, _ := q.Allow(now); !ok || used != 0 {
		t.Fatalf("Allow 不应消耗配额，used=%d", used)
	}
}

func TestSendQuotaReset(t *testing.T) {
	q := NewSendQuota(Config{})
	now := time.Now()
	for i := 0; i < 10; i++ {
		q.Consume(now)
	}
	if ok, _, _ := q.Allow(now); ok {
		t.Fatal("用满后应被拦")
	}
	q.Reset() // 换新 token 时配额重置（配额是按 token 计的）
	if ok, used, _ := q.Allow(now); !ok || used != 0 {
		t.Fatalf("Reset 后应清零，used=%d", used)
	}
}

func TestSendQuotaCustomLimit(t *testing.T) {
	q := NewSendQuota(Config{DailySendLimit: 2})
	now := time.Now()
	q.Consume(now)
	q.Consume(now)
	if ok, _, _ := q.Allow(now); ok {
		t.Fatal("自定义 limit=2 时第 3 条应被拦")
	}
}

// ---- 两个 token 的过期语义 ----

// Bearer token 永不过期：无论配了多久，本地都不该判定它失效。
func TestBearerTokenNeverExpires(t *testing.T) {
	issued := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cfg := Config{Token: "t", TokenIssuedAt: issued}

	for _, d := range []time.Duration{time.Hour, 23 * time.Hour, 24 * time.Hour, 30 * 24 * time.Hour, 365 * 24 * time.Hour} {
		if cfg.TokenExpired(issued.Add(d)) {
			t.Fatalf("Bearer token 不应在 %v 后判定过期", d)
		}
	}
	// 没记签发时间也一样
	if (Config{Token: "t"}).TokenExpired(time.Now()) {
		t.Fatal("未记录签发时间时也不该判定过期")
	}
}

// context_token 由入站消息刷新，超过 24 小时没有新消息即失效。
func TestContextTokenExpiresAfter24h(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cs := NewContextStore()
	cs.Refresh("peer1", "ctx-abc", now)
	cfg := Config{Token: "t", Contexts: cs}

	if cfg.ContextExpired(now.Add(23*time.Hour), "peer1") {
		t.Fatal("23 小时内不该算过期")
	}
	if !cfg.ContextExpired(now.Add(24*time.Hour), "peer1") {
		t.Fatal("满 24 小时应当过期")
	}
	if !cfg.ContextExpired(now.Add(25*time.Hour), "peer1") {
		t.Fatal("25 小时应当过期")
	}
}

// 入站消息会刷新 context_token，过期判定跟着往后推。
func TestContextTokenRefreshExtends(t *testing.T) {
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cs := NewContextStore()
	cs.Refresh("peer1", "ctx-1", base)
	cs.Refresh("peer1", "ctx-2", base.Add(20*time.Hour))
	cfg := Config{Token: "t", Contexts: cs}

	if cfg.ContextExpired(base.Add(30*time.Hour), "peer1") {
		t.Fatal("刷新后 10 小时内不该过期")
	}
	if !cfg.ContextExpired(base.Add(45*time.Hour), "peer1") {
		t.Fatal("刷新后满 24 小时应当过期")
	}
}

// 没有记录过该对端时视为不可用（本来就发不出去）。
func TestContextExpiredUnknownPeer(t *testing.T) {
	cfg := Config{Token: "t", Contexts: NewContextStore()}
	if !cfg.ContextExpired(time.Now(), "nobody") {
		t.Fatal("没有 context_token 的陌生对端应视为不可用")
	}
	// Contexts 为 nil 时也不能假装可用
	if !(Config{Token: "t"}).ContextExpired(time.Now(), "nobody") {
		t.Fatal("Contexts 为 nil 时应视为不可用")
	}
}

func TestContextRemaining(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cs := NewContextStore()
	cs.Refresh("peer1", "ctx", now)
	cfg := Config{Token: "t", Contexts: cs}

	if got := cfg.ContextRemaining(now.Add(4*time.Hour), "peer1"); got != 20*time.Hour {
		t.Fatalf("剩余应为 20h，得到 %v", got)
	}
	if got := cfg.ContextRemaining(now.Add(30*time.Hour), "peer1"); got != 0 {
		t.Fatalf("过期后剩余应为 0，得到 %v", got)
	}
	if got := cfg.ContextRemaining(now, "nobody"); got != 0 {
		t.Fatalf("陌生对端剩余应为 0，得到 %v", got)
	}
}

// ---- 平台错误码映射 ----

func TestSendTextTokenExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "errcode": SessionExpiredErrcode})
	}))
	defer srv.Close()

	cfg := Config{Token: "t", BaseURL: srv.URL}
	_, err := cfg.SendText(context.Background(), nil, "wxid", "你好", "ct1")
	if err == nil {
		t.Fatal("errcode=-14 应报错")
	}
	if !isContextTokenExpired(err) {
		t.Fatalf("应识别为 token 过期: %v", err)
	}
}

func TestSendTextQuotaExceeded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": RetThrottled, "errmsg": "prepare failed"})
	}))
	defer srv.Close()

	cfg := Config{Token: "t", BaseURL: srv.URL}
	_, err := cfg.SendText(context.Background(), nil, "wxid", "你好", "ct1")
	if err == nil {
		t.Fatal("ret=-2 应报错")
	}
	if !strings.Contains(err.Error(), "10 条") || !strings.Contains(err.Error(), "24 小时") {
		t.Fatalf("错误信息应明确说明 10 条/24 小时的限制: %v", err)
	}
}

func TestGetUpdatesTokenExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "errcode": SessionExpiredErrcode})
	}))
	defer srv.Close()

	cfg := Config{Token: "t", BaseURL: srv.URL}
	_, err := cfg.getUpdates(context.Background(), nil, "", 100)
	if !isContextTokenExpired(err) {
		t.Fatalf("getUpdates 遇 -14 应识别为过期: %v", err)
	}
}

// Poll 遇 token 过期必须直接返回终态，不能无限重试
func TestPollStopsOnTokenExpired(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "errcode": SessionExpiredErrcode})
	}))
	defer srv.Close()

	cfg := Config{Token: "t", BaseURL: srv.URL, LongPollSeconds: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	err := cfg.Poll(ctx, nil, func(m *Message) error { return nil })
	elapsed := time.Since(start)

	if !isContextTokenExpired(err) {
		t.Fatalf("应返回 token 过期错误，得到: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("token 过期应立刻返回，实际耗时 %v", elapsed)
	}
	if calls > 2 {
		t.Fatalf("token 过期不该反复重试，实际请求 %d 次", calls)
	}
}

// 本地已判定过期时，Poll 连请求都不该发

// ---- 基础协议 ----

func TestGetUpdatesParses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 回归：这五个头缺一个服务端就静默 404（实测踩坑），必须齐全。
		if r.URL.Path != "/ilink/bot/getupdates" {
			t.Errorf("路径错误: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok1" {
			t.Errorf("鉴权错误: %s", r.Header.Get("Authorization"))
		}
		if r.Header.Get("iLink-App-Id") != iLinkAppID ||
			r.Header.Get("iLink-App-ClientVersion") != strconv.Itoa(iLinkClientVersion) ||
			r.Header.Get("AuthorizationType") != "ilink_bot_token" ||
			r.Header.Get("X-WECHAT-UIN") == "" {
			t.Errorf("ilink 专属头不全: %v", r.Header)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["get_updates_buf"] != "cursor0" {
			t.Errorf("get_updates_buf 未传递: %v", body)
		}
		bi, _ := body["base_info"].(map[string]any)
		if bi["channel_version"] != channelVersion {
			t.Errorf("base_info.channel_version 错误: %v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret": 0, "errcode": 0, "get_updates_buf": "cursor1",
			"msgs": []map[string]any{
				{
					"message_id": 123, "from_user_id": "wxid_a",
					"context_token": "ct1",
					"item_list": []map[string]any{
						{"type": messageItemTypeText, "text_item": map[string]string{"text": "你好微信"}},
					},
				},
			},
		})
	}))
	defer srv.Close()

	cfg := Config{Token: "tok1", BaseURL: srv.URL}
	resp, err := cfg.getUpdates(context.Background(), nil, "cursor0", 1000)
	if err != nil {
		t.Fatalf("getUpdates: %v", err)
	}
	if resp.GetUpdatesBuf != "cursor1" {
		t.Fatalf("游标错误: %q", resp.GetUpdatesBuf)
	}
	if len(resp.Msgs) != 1 || resp.Msgs[0].Content != "你好微信" || resp.Msgs[0].From != "wxid_a" {
		t.Fatalf("消息解析错误: %+v", resp.Msgs)
	}
	if resp.Msgs[0].ContextToken != "ct1" {
		t.Fatalf("context_token 未解析: %+v", resp.Msgs[0])
	}
}

func TestGetUpdatesHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer srv.Close()

	cfg := Config{Token: "t", BaseURL: srv.URL}
	if _, err := cfg.getUpdates(context.Background(), nil, "", 100); err == nil {
		t.Fatal("500 应返回错误")
	}
}

func TestSendTextOK(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ilink/bot/sendmessage" {
			t.Errorf("路径错误: %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "errcode": 0})
	}))
	defer srv.Close()

	cfg := Config{Token: "t", BaseURL: srv.URL}
	res, err := cfg.SendText(context.Background(), nil, "wxid_a", "你好微信", "ct1")
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if res.Ret != 0 {
		t.Fatalf("返回错误: %+v", res)
	}
	msg, _ := gotBody["msg"].(map[string]any)
	if msg["to_user_id"] != "wxid_a" || msg["context_token"] != "ct1" {
		t.Fatalf("请求体 msg 错误: %v", gotBody)
	}
	items, _ := msg["item_list"].([]any)
	if len(items) != 1 {
		t.Fatalf("item_list 应有一项: %v", gotBody)
	}
	item, _ := items[0].(map[string]any)
	ti, _ := item["text_item"].(map[string]any)
	if item["type"] != float64(messageItemTypeText) || ti["text"] != "你好微信" {
		t.Fatalf("文本项错误: %v", gotBody)
	}
}

func TestPollDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret": 0, "get_updates_buf": "c1",
			"msgs": []map[string]any{
				{
					"message_id": 1, "from_user_id": "wxid_a",
					"item_list": []map[string]any{
						{"type": messageItemTypeText, "text_item": map[string]string{"text": "第一条"}},
					},
				},
			},
		})
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	cfg := Config{Token: "t", BaseURL: srv.URL, LongPollSeconds: 1}
	var got []string
	_ = cfg.Poll(ctx, nil, func(m *Message) error {
		got = append(got, m.Content)
		if len(got) >= 2 {
			cancel()
		}
		return nil
	})
	if len(got) == 0 {
		t.Fatal("未收到任何消息")
	}
	if got[0] != "第一条" {
		t.Fatalf("内容错误: %v", got)
	}
}

func TestPollRequiresToken(t *testing.T) {
	cfg := Config{}
	if err := cfg.Poll(context.Background(), nil, nil); err == nil {
		t.Fatal("空 token 应报错")
	}
}

// ---- context_token vs 认证 token ----

// context_token 是发送必填项，缺了必须立刻报错而不是发出去再失败
func TestSendTextRequiresContextToken(t *testing.T) {
	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
	}))
	defer srv.Close()

	cfg := Config{Token: "auth", BaseURL: srv.URL}
	for _, ct := range []string{"", "   "} {
		_, err := cfg.SendText(context.Background(), nil, "wxid", "你好", ct)
		if err == nil {
			t.Fatalf("context_token=%q 时应报错", ct)
		}
		if !strings.Contains(err.Error(), "context_token") {
			t.Fatalf("错误应提到 context_token: %v", err)
		}
	}
	if called {
		t.Fatal("缺 context_token 不该真的发请求")
	}
}

// context_token 必须原样进请求体
func TestSendTextCarriesContextToken(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0})
	}))
	defer srv.Close()

	cfg := Config{Token: "auth", BaseURL: srv.URL}
	if _, err := cfg.SendText(context.Background(), nil, "wxid", "你好", "ct-abc"); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	msg, _ := gotBody["msg"].(map[string]any)
	if msg["context_token"] != "ct-abc" {
		t.Fatalf("context_token 未带上: %v", gotBody)
	}
}

// 入站消息自动刷新 context_token（这是它"自动续期"的唯一来源）
func TestContextStoreRefreshFromInbound(t *testing.T) {
	cs := NewContextStore()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	if cs.Get("wxid_a") != "" {
		t.Fatal("初始应为空")
	}
	if !cs.Refresh("wxid_a", "ct1", now) {
		t.Fatal("Refresh 应成功")
	}
	if got := cs.Get("wxid_a"); got != "ct1" {
		t.Fatalf("应存下 ct1，得到 %q", got)
	}
	// 收到新消息后应被覆盖为新值（这就是自动刷新）
	cs.Refresh("wxid_a", "ct2", now.Add(time.Hour))
	if got := cs.Get("wxid_a"); got != "ct2" {
		t.Fatalf("应刷新为 ct2，得到 %q", got)
	}
	if at, ok := cs.UpdatedAt("wxid_a"); !ok || !at.Equal(now.Add(time.Hour)) {
		t.Fatalf("刷新时间错误: %v", at)
	}
}

// 空 context_token 不能覆盖已有的有效值
func TestContextStoreIgnoresEmpty(t *testing.T) {
	cs := NewContextStore()
	now := time.Now()
	cs.Refresh("wxid_a", "ct1", now)
	if cs.Refresh("wxid_a", "", now) {
		t.Fatal("空值不该被接受")
	}
	if cs.Refresh("wxid_a", "   ", now) {
		t.Fatal("空白值不该被接受")
	}
	if got := cs.Get("wxid_a"); got != "ct1" {
		t.Fatalf("有效值被空值覆盖了: %q", got)
	}
}

func TestContextStorePeers(t *testing.T) {
	cs := NewContextStore()
	now := time.Now()
	cs.Refresh("a", "t1", now)
	cs.Refresh("b", "t2", now)
	peers := cs.Peers()
	if len(peers) != 2 {
		t.Fatalf("应有 2 个对端，得到 %v", peers)
	}
}

// Poll 收到消息时自动记录 context_token，之后 Send 能直接用
func TestPollAutoRefreshesContextToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret": 0, "get_updates_buf": "c1",
			"msgs": []map[string]any{
				{
					"message_id": 1, "from_user_id": "wxid_a", "context_token": "ct-from-inbound",
					"item_list": []map[string]any{
						{"type": messageItemTypeText, "text_item": map[string]string{"text": "你好"}},
					},
				},
			},
		})
	}))
	defer srv.Close()

	cs := NewContextStore()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	cfg := Config{Token: "auth", BaseURL: srv.URL, LongPollSeconds: 1, Contexts: cs}
	_ = cfg.Poll(ctx, nil, func(m *Message) error {
		cancel()
		return nil
	})

	if got := cs.Get("wxid_a"); got != "ct-from-inbound" {
		t.Fatalf("Poll 应自动记录入站 context_token，得到 %q", got)
	}
}

// Send 便利封装：有 context_token 才发得出去
func TestSendWrapper(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "msg_id": "s1"})
	}))
	defer srv.Close()

	cs := NewContextStore()
	cfg := Config{Token: "auth", BaseURL: srv.URL, Contexts: cs}

	// 尚未收到过入站消息 → 发不出去，且要说明原因
	if _, err := cfg.Send(context.Background(), nil, "wxid_a", "你好"); err == nil {
		t.Fatal("没有 context_token 时应报错")
	} else if !strings.Contains(err.Error(), "context_token") {
		t.Fatalf("错误应说明缺 context_token: %v", err)
	}

	// 收到入站消息后即可发送
	cs.Refresh("wxid_a", "ct1", time.Now())
	if _, err := cfg.Send(context.Background(), nil, "wxid_a", "你好"); err != nil {
		t.Fatalf("有 context_token 后应能发送: %v", err)
	}
	msg, _ := gotBody["msg"].(map[string]any)
	if msg["context_token"] != "ct1" {
		t.Fatalf("context_token 未带上: %v", gotBody)
	}
}

// 认证 token 过期(-14) 与 context_token 缺失是两回事，不能混为一谈
func TestTokenExpiredDistinctFromMissingContextToken(t *testing.T) {
	if ErrContextTokenExpired == ErrMissingContextToken {
		t.Fatal("这是两个不同的错误")
	}
	if strings.Contains(ErrMissingContextToken.Error(), "有效期") {
		t.Fatal("context_token 缺失不应表述为 token 过期")
	}
	if !strings.Contains(ErrContextTokenExpired.Error(), "24") {
		t.Fatal("认证 token 过期应说明 24 小时")
	}
}

// TestContextStorePersistsToDisk 验证 context_token 落盘并能读回。
//
// 【真机 bug 回归】只放内存的话，重启/改配置触发 reload 就丢，
// 表现为「刚收到消息却回不出去，报缺少 context_token」。
func TestContextStorePersistsToDisk(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/tokens.json"

	s := NewContextStoreAt(path)
	s.Refresh("peer-a", "ct-1", time.Now())

	// 新实例（模拟重启）应从磁盘读回。
	s2 := NewContextStoreAt(path)
	if got := s2.Get("peer-a"); got != "ct-1" {
		t.Fatalf("重启后 context_token 丢了: %q", got)
	}
}

func TestContextStoreMissingFileIsFine(t *testing.T) {
	s := NewContextStoreAt(t.TempDir() + "/not-exist.json")
	if s == nil {
		t.Fatal("文件不存在时不该返回 nil")
	}
	if len(s.Peers()) != 0 {
		t.Fatal("不该凭空有令牌")
	}
}
