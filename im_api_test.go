package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// newAPITestApp 造一个带 IM 桥的 app，用于测 HTTP 端点。
func newAPITestApp(t *testing.T) *app {
	t.Helper()
	dir := t.TempDir()
	a := newTestApp("http://127.0.0.1:1", dir)
	a.im = newIMBridge(a, newIMSessionStore(dir))
	return a
}

// TestHandleIMStatusMethodGuard 验证 status 只接受 GET。
func TestHandleIMStatusMethodGuard(t *testing.T) {
	a := newAPITestApp(t)
	rec := httptest.NewRecorder()
	a.handleIMStatus(rec, httptest.NewRequest(http.MethodPost, "/api/im/status", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 %d，期望 405", rec.Code)
	}
}

// TestHandleIMStatusOK 验证正常返回 JSON。
func TestHandleIMStatusOK(t *testing.T) {
	a := newAPITestApp(t)
	rec := httptest.NewRecorder()
	a.handleIMStatus(rec, httptest.NewRequest(http.MethodGet, "/api/im/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200", rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是合法 JSON：%v", err)
	}
	for _, k := range []string{"running", "channels", "pending", "sessions"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("缺少字段 %q：%v", k, out)
		}
	}
}

// TestHandleIMStatusNilBridge 验证桥未初始化时返回 503 而不是 panic。
func TestHandleIMStatusNilBridge(t *testing.T) {
	a := newTestApp("http://127.0.0.1:1", t.TempDir())
	a.im = nil
	rec := httptest.NewRecorder()
	a.handleIMStatus(rec, httptest.NewRequest(http.MethodGet, "/api/im/status", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("状态码 %d，期望 503", rec.Code)
	}
}

// TestHandleIMControlMethodGuard 验证控制接口只接受 POST。
//
// 这个约束是安全相关：GET 请求可以被链接预取、图片标签等触发，
// 「启停」这种有副作用的操作不能允许 GET。
func TestHandleIMControlMethodGuard(t *testing.T) {
	a := newAPITestApp(t)
	for _, op := range []string{"start", "stop", "reload"} {
		rec := httptest.NewRecorder()
		a.handleIMControl(rec, httptest.NewRequest(http.MethodGet, "/api/im/"+op, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s：GET 状态码 %d，期望 405", op, rec.Code)
		}
	}
}

// TestHandleIMControlUnknownOp 验证未知操作返回 404。
func TestHandleIMControlUnknownOp(t *testing.T) {
	a := newAPITestApp(t)
	rec := httptest.NewRecorder()
	a.handleIMControl(rec, httptest.NewRequest(http.MethodPost, "/api/im/bogus", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 %d，期望 404", rec.Code)
	}
}

// TestHandleIMControlStop 验证 stop 在没启动时不报错（幂等）。
func TestHandleIMControlStop(t *testing.T) {
	a := newAPITestApp(t)
	rec := httptest.NewRecorder()
	a.handleIMControl(rec, httptest.NewRequest(http.MethodPost, "/api/im/stop", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200", rec.Code)
	}
}

// TestHandleIMHookUnknownChannel 验证未启用的渠道返回 404 而不是 503。
//
// 这一点很重要：IM 平台看到 5xx 会重试，而「这个渠道没配」是确定性状态，
// 重试永远不会成功。4xx 才是正确语义。
func TestHandleIMHookUnknownChannel(t *testing.T) {
	a := newAPITestApp(t)
	rec := httptest.NewRecorder()
	a.handleIMHook(rec, httptest.NewRequest(http.MethodPost, "/api/im/hook/feishu", strings.NewReader("{}")))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 %d，期望 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "未启用") {
		t.Fatalf("错误信息不清：%s", rec.Body.String())
	}
}

// TestHandleIMHookMissingChannel 验证路径里没渠道名时返回 400。
func TestHandleIMHookMissingChannel(t *testing.T) {
	a := newAPITestApp(t)
	rec := httptest.NewRecorder()
	a.handleIMHook(rec, httptest.NewRequest(http.MethodPost, "/api/im/hook/", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d，期望 400", rec.Code)
	}
}

// TestHandleIMHookDispatches 验证已启用渠道的回调被正确分发。
func TestHandleIMHookDispatches(t *testing.T) {
	a := newAPITestApp(t)
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 1)}
	a.im.mu.Lock()
	a.im.channels["webhook"] = fake
	a.im.running = true
	a.im.mu.Unlock()

	body := `{"sender":"peer-1","content":"你好"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/im/hook/webhook", strings.NewReader(body))
	a.handleIMHook(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200", rec.Code)
	}
}

// TestHandleIMHookCaseInsensitive 验证渠道名大小写不敏感。
//
// IM 平台的回调 URL 是用户手填的，写成 /api/im/hook/Feishu 很常见。
func TestHandleIMHookCaseInsensitive(t *testing.T) {
	a := newAPITestApp(t)
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 1)}
	a.im.mu.Lock()
	a.im.channels["webhook"] = fake
	a.im.running = true
	a.im.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/im/hook/WEBHOOK", strings.NewReader(`{"sender":"p","content":"x"}`))
	a.handleIMHook(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200（大小写应不敏感）", rec.Code)
	}
}

// TestSecuritySaveTriggersIMReload 验证保存凭据会重建渠道。
//
// 这是「配了没用」那个坑的回归测试：渠道对象是启动时按凭据构造的，
// 保存凭据后不重建，用户填的 appId 永远不会生效。
func TestSecuritySaveTriggersIMReload(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp("http://127.0.0.1:1", dir)
	a.im = newIMBridge(a, newIMSessionStore(dir))

	// 初始：没有渠道。
	a.im.mu.Lock()
	before := len(a.im.channels)
	a.im.mu.Unlock()
	if before != 0 {
		t.Fatalf("初始不该有渠道，实际 %d", before)
	}

	// 保存一份完整凭据。
	body := `{"webhook":{"secret":"s3cr3t","url":"http://127.0.0.1:9/hook"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/security", strings.NewReader(body))
	a.handleSecurity(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败：%d %s", rec.Code, rec.Body.String())
	}

	// 渠道应已重建出来。
	a.im.mu.Lock()
	after := len(a.im.channels)
	a.im.mu.Unlock()
	if after != 1 {
		t.Fatalf("保存后应重建出 1 个渠道，实际 %d", after)
	}
}

// TestSecuritySaveBrokenCredentialMarked 验证配置不全时渠道被标为坏而不是消失。
func TestSecuritySaveBrokenCredentialMarked(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp("http://127.0.0.1:1", dir)
	a.im = newIMBridge(a, newIMSessionStore(dir))

	// 只给 feishu 的 appId，缺 appSecret 和 verificationToken。
	body := `{"feishu":{"appId":"only-id"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/security", strings.NewReader(body))
	a.handleSecurity(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败：%d", rec.Code)
	}

	a.im.mu.Lock()
	_, broken := a.im.broken["feishu"]
	a.im.mu.Unlock()
	if !broken {
		t.Fatal("配置不全的渠道应被记进 broken，供界面提示")
	}

	// 状态接口应体现这条错误。
	d := a.im.Describe()
	chans, _ := d["channels"].([]map[string]any)
	found := false
	for _, c := range chans {
		if c["channel"] == "feishu" {
			found = true
			if c["active"] != false {
				t.Fatalf("配置不全的渠道不该 active：%v", c)
			}
			if c["error"] == nil || c["error"] == "" {
				t.Fatalf("应带 error 说明：%v", c)
			}
		}
	}
	if !found {
		t.Fatalf("状态里没有 feishu：%v", chans)
	}
}

// TestIMEnabledPersists 验证启停状态落盘并能读回。
//
// 这是「重启后 IM 自动恢复」的基础。
func TestIMEnabledPersists(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp("http://127.0.0.1:1", dir)
	a.loadState()
	if a.imEnabled() {
		t.Fatal("初始应为关闭")
	}
	a.setIMEnabled(true)
	if !a.imEnabled() {
		t.Fatal("设置后应为开启")
	}

	// 重新加载 state 应保持。
	a2 := newTestApp("http://127.0.0.1:1", dir)
	a2.loadState()
	if !a2.imEnabled() {
		t.Fatal("重启后 IMEnabled 丢了")
	}
}

// TestIMHookRegisteredOutsideAuthGuard 验证回调入口不经过鉴权中间件。
//
// 【这条测试是为一个真实故障补的】上线后实测：签名算对了、secret 也对，
// 回调仍然返回 401。原因是路由写成了 g(a.handleIMHook)，被套进了 Bearer
// 鉴权——而 IM 平台推过来的请求不可能带我们的 token，所以入站全部被拒。
//
// 这个 bug 单看 handler 是看不出来的（handler 本身完全正确），必须在
// 路由表这一层断言，所以这里直接检查源码里的注册方式。
func TestIMHookRegisteredOutsideAuthGuard(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("读 main.go 失败：%v", err)
	}
	text := string(src)

	// 必须存在，且必须是裸注册（不能包 g(...)）。
	if !strings.Contains(text, `mux.HandleFunc("/api/im/hook/", a.handleIMHook)`) {
		if strings.Contains(text, `mux.HandleFunc("/api/im/hook/", g(a.handleIMHook))`) {
			t.Fatal("回调入口被套进了鉴权 g()：IM 平台的请求不带 Bearer token，会被全部 401")
		}
		t.Fatal("没找到回调入口的注册")
	}

	// 控制面（status/start/stop/reload）必须仍然受鉴权保护。
	for _, path := range []string{"/api/im/status", "/api/im/start", "/api/im/stop", "/api/im/reload"} {
		if !strings.Contains(text, `mux.HandleFunc("`+path+`", g(a.handleIM`) {
			t.Fatalf("控制面 %s 必须受鉴权保护", path)
		}
	}
}

// TestIMHookReachesChannelWithoutAuth 端到端验证未鉴权请求能到达渠道 handler。
func TestIMHookReachesChannelWithoutAuth(t *testing.T) {
	a := newAPITestApp(t)
	fake := &recordingChannel{name: "webhook", replies: make(chan string, 1)}
	a.im.mu.Lock()
	a.im.channels["webhook"] = fake
	a.im.mu.Unlock()

	// 不设 Authorization 头，直接走 handleIMHook（模拟免鉴权路由）。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/im/hook/webhook",
		strings.NewReader(`{"sender":"p","content":"hi"}`))
	a.handleIMHook(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatal("无 Bearer token 的请求不该被拒（回调不带我们的 token）")
	}
}
