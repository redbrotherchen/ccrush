package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRuntimeConfigRejectsWorkspaceDataDirectory 验证工作区级写 data_directory 被直接拒绝。
//
// 上游对这个组合是「200 + 真写盘 + 启动时静默忽略」，界面上于是表现成
// 「保存成功、重启还是老目录」。与其让用户去猜，后端在入口就拦下来。
func TestRuntimeConfigRejectsWorkspaceDataDirectory(t *testing.T) {
	fc := newFakeCrush()
	srv := httptest.NewServer(fc)
	defer srv.Close()

	a := newTestApp(srv.URL, t.TempDir())
	body, _ := json.Marshal(map[string]any{
		"scope": 1,
		"key":   "options.data_directory",
		"value": "/tmp/whatever",
	})
	rec := httptest.NewRecorder()
	a.handleRuntimeConfig(rec, httptest.NewRequest(http.MethodPut, "/api/runtime/config", bytes.NewReader(body)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d，期望 400；body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "全局") {
		t.Fatalf("错误提示应指向全局 scope，实际 %q", msg)
	}
	if fc.configWrites() != 0 {
		t.Fatalf("被拒绝的写入不该落到上游，实际发了 %d 次", fc.configWrites())
	}
}

// TestDescribePrefersConnErr 验证连接错误显示出来、且发送错误不会压过它。
func TestDescribePrefersConnErr(t *testing.T) {
	dir := t.TempDir()
	b := newIMBridge(newTestApp("http://127.0.0.1:1", dir), newIMSessionStore(dir))
	b.mu.Lock()
	b.channels["qqbot"] = &recordingChannel{name: "qqbot", replies: make(chan string, 1)}
	b.mu.Unlock()

	b.recordErr("qqbot", "发送失败：旧的发送错误")
	b.recordConnErr("qqbot", "连接失败：invalid appid or secret")

	item := channelItem(t, b.Describe(), "qqbot")
	if item["last_error"] != "连接失败：invalid appid or secret" {
		t.Fatalf("应优先显示连接错误，实际 %v", item["last_error"])
	}

	// 重连开始清掉连接错误：这时只剩发送错误，说明它没被连带抹掉。
	b.clearConnErr("qqbot")
	item = channelItem(t, b.Describe(), "qqbot")
	if item["last_error"] != "发送失败：旧的发送错误" {
		t.Fatalf("清连接错误后应回落到发送错误，实际 %v", item["last_error"])
	}
}

// TestReloadClearsAllErrors 验证凭据改动重建渠道后，旧错误不再显示。
func TestReloadClearsAllErrors(t *testing.T) {
	dir := t.TempDir()
	b := newIMBridge(newTestApp("http://127.0.0.1:1", dir), newIMSessionStore(dir))
	b.recordErr("qqbot", "发送失败：旧错误")
	b.recordConnErr("qqbot", "连接失败：invalid appid or secret")

	b.Reload()

	if len(b.lastErr) != 0 || len(b.lastConnErr) != 0 {
		t.Fatalf("重建渠道后旧错误应作废：lastErr=%v lastConnErr=%v", b.lastErr, b.lastConnErr)
	}
}

// channelItem 从 Describe 的输出里取某个渠道那一项。
func channelItem(t *testing.T, d map[string]any, name string) map[string]any {
	t.Helper()
	chans, ok := d["channels"].([]map[string]any)
	if !ok {
		t.Fatalf("channels 类型不对：%T", d["channels"])
	}
	for _, c := range chans {
		if c["channel"] == name {
			return c
		}
	}
	t.Fatalf("状态里没有 %s：%v", name, chans)
	return nil
}
