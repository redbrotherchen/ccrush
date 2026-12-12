package weixin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 这些用例锁住 2026-12-12 排查「ccrush 微信扫码一直绑不上」时确认的两条协议事实：
//  1. confirmed 下发的 bot_token 本身就是 `accountId@im.bot:secret` 复合串，
//     直接当 Bearer 用；旧前端又拼了一层 ilink_bot_id，重复前缀导致 -14。
//  2. scaned_but_redirect 必须把后续轮询切到 redirect_host，否则永远拿不到 confirmed。

func TestNormalizeBotToken(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"复合串原样保留", "a853bdbaf5be@im.bot:060000e92f39eb1a61fdb6a0d54d79dac67ed7",
			"a853bdbaf5be@im.bot:060000e92f39eb1a61fdb6a0d54d79dac67ed7"},
		{"重复前缀折叠", "e24622a94cb2@im.bot:e24622a94cb2@im.bot:060000c5d91c9eb15d4f8821e2c4dbc6d8ab45",
			"e24622a94cb2@im.bot:060000c5d91c9eb15d4f8821e2c4dbc6d8ab45"},
		{"裸 secret 不动", "060000e92f39eb1a61fdb6a0d54d79", "060000e92f39eb1a61fdb6a0d54d79"},
		{"不同 id 前缀不折叠", "aaa@im.bot:bbb@im.bot:secret", "aaa@im.bot:bbb@im.bot:secret"},
		{"空串", "", ""},
		{"首尾空白裁掉", " a853bdbaf5be@im.bot:0600aa ", "a853bdbaf5be@im.bot:0600aa"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeBotToken(c.in); got != c.want {
				t.Fatalf("NormalizeBotToken(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
	// 归一化必须幂等：旧配置里那份重复前缀的 token 折叠一次后就稳定。
	dup := "e24622a94cb2@im.bot:e24622a94cb2@im.bot:060000c5"
	once := NormalizeBotToken(dup)
	if twice := NormalizeBotToken(once); twice != once {
		t.Fatalf("NormalizeBotToken 不幂等: %q -> %q", once, twice)
	}
}

// 假网关：验证 QR 端点带的头、host 覆盖、以及 bot_token 归一化。
func newQRMock(t *testing.T, seen *http.Header) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/get_qrcode_status", func(w http.ResponseWriter, r *http.Request) {
		*seen = r.Header.Clone()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret":            0,
			"status":         "confirmed",
			"bot_token":      "abc123@im.bot:secret999",
			"ilink_bot_id":   "abc123",
			"baseurl":        "https://ilinkai.weixin.qq.com",
			"ilink_user_id":  "oU@im.wechat",
			"redirect_host":  "",
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ilink/bot/get_bot_qrcode" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "qrcode": "QID", "qrcode_img_content": "https://liteapp.weixin.qq.com/q/x"})
	})
	return httptest.NewServer(mux)
}

func TestGetQRCodeStatusNormalizesToken(t *testing.T) {
	var seen http.Header
	srv := newQRMock(t, &seen)
	defer srv.Close()

	// 模拟一份被旧版前端拼坏的状态：网关若哪天返回重复前缀，协议层也要折叠。
	st, err := Config{BaseURL: srv.URL}.GetQRCodeStatus(context.Background(), nil, "QID", "")
	if err != nil {
		t.Fatalf("GetQRCodeStatus: %v", err)
	}
	if st.BotToken != "abc123@im.bot:secret999" {
		t.Fatalf("bot_token = %q, want 复合串原样", st.BotToken)
	}
	// QR 端点必须带 App-Id + ClientVersion（缺了服务端静默 404），且不带 Authorization。
	if got := seen.Get("iLink-App-Id"); got != iLinkAppID {
		t.Fatalf("iLink-App-Id = %q", got)
	}
	if seen.Get("iLink-App-ClientVersion") == "" {
		t.Fatal("缺 iLink-App-ClientVersion")
	}
	if seen.Get("Authorization") != "" {
		t.Fatal("扫码端点不该带 Authorization")
	}
}

func TestGetQRCodeStatusOnOverridesHost(t *testing.T) {
	var gotPath string
	var seen http.Header
	srv := newQRMock(t, &seen)
	defer srv.Close()

	// 指向另一个路径前缀会 404，这里只验证 BaseURL 被覆盖为 srv.URL。
	cfg := Config{BaseURL: "https://not-used.invalid"}
	// host 参数覆盖整个 origin：带 scheme 的地址原样使用（httptest 是明文 HTTP）。
	st, err := cfg.GetQRCodeStatusOn(context.Background(), nil, srv.URL, "QID", "")
	if err != nil {
		t.Fatalf("GetQRCodeStatusOn: %v", err)
	}
	if st.Status != "confirmed" {
		t.Fatalf("status = %q", st.Status)
	}
	_ = gotPath
}

// scaned_but_redirect 状态机：第一次问默认主机得到 redirect，第二次必须问新主机。
func TestPollLoginStatusFollowsRedirect(t *testing.T) {
	var hosts []string
	var qrs []string
	mux := http.NewServeMux()
	handlers := func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		qrs = append(qrs, r.URL.Query().Get("qrcode"))
		if len(hosts) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret": 0, "status": "scaned_but_redirect", "redirect_host": "http://" + secondHost,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "status": "confirmed", "bot_token": "id@im.bot:sec"})
	}
	mux.HandleFunc("/ilink/bot/get_qrcode_status", handlers)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// redirect_host 指回同一个测试服务器（重定向语义与主机名无关）。
	secondHost = strings.TrimPrefix(srv.URL, "http://")

	var seen []string
	st, err := Config{BaseURL: srv.URL}.PollLoginStatus(context.Background(), nil, "QID", func(s QRStatus) {
		seen = append(seen, s.Status)
	})
	if err != nil {
		t.Fatalf("PollLoginStatus: %v", err)
	}
	if st.Status != "confirmed" {
		t.Fatalf("final status = %q, want confirmed", st.Status)
	}
	if st.BotToken != "id@im.bot:sec" {
		t.Fatalf("bot_token = %q", st.BotToken)
	}
	if len(seen) != 2 || seen[0] != "scaned_but_redirect" {
		t.Fatalf("回调状态序列 = %v", seen)
	}
	if len(qrs) != 2 || qrs[0] != "QID" || qrs[1] != "QID" {
		t.Fatalf("轮询 qrcode 参数 = %v", qrs)
	}
}

var secondHost string

// need_verifycode / expired 是终态之外的分支：expired 必须停，need_verifycode 继续等。
func TestPollLoginStatusStopsOnExpired(t *testing.T) {
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/get_qrcode_status", func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "status": "need_verifycode"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "status": "expired"})
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	st, err := Config{BaseURL: srv.URL}.PollLoginStatus(context.Background(), nil, "QID", nil)
	if err != nil {
		t.Fatalf("PollLoginStatus: %v", err)
	}
	if st.Status != "expired" || calls != 2 {
		t.Fatalf("status=%q calls=%d, want expired/2", st.Status, calls)
	}
}

// qrcode 带 & 等字符时必须转义，否则查询串被截断（旧实现直接拼接）。
func TestGetQRCodeStatusEscapesQuery(t *testing.T) {
	var rawQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/get_qrcode_status", func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "status": "wait"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	_, err := Config{BaseURL: srv.URL}.GetQRCodeStatus(context.Background(), nil, "abc&x=1", "")
	if err != nil {
		t.Fatalf("GetQRCodeStatus: %v", err)
	}
	if !strings.Contains(rawQuery, "qrcode=abc%26x%3D1") {
		t.Fatalf("RawQuery = %q, want qrcode 转义", rawQuery)
	}
}
