package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ccrush/internal/crushapi"
)

// newClaimTestApp 造一个只关心「授权清单 + re-claim」的最小 app。
func newClaimTestApp(t *testing.T, crushURL string) *app {
	t.Helper()
	dir := t.TempDir()
	return &app{
		crush: crushapi.New(crushURL),
		data:  dir,
		state: stateFile{},
	}
}

// TestRememberAuthorizedDirIsIdempotent 确认清单去重且落盘。
func TestRememberAuthorizedDirIsIdempotent(t *testing.T) {
	a := newClaimTestApp(t, "http://127.0.0.1:1")
	a.rememberAuthorizedDir("/vol2/1000/deepseek")
	a.rememberAuthorizedDir("/vol2/1000/deepseek")
	a.rememberAuthorizedDir("/vol2/1000/deepseek/") // 尾斜杠归一化后仍是同一个

	if got := a.authorizedDirs(); len(got) != 1 || got[0] != "/vol2/1000/deepseek" {
		t.Fatalf("清单应为单一目录，实际 %v", got)
	}

	// 落盘必须真的写上，否则重启就丢——这正是本次修复要解决的问题。
	b, err := os.ReadFile(filepath.Join(a.data, "state.json"))
	if err != nil {
		t.Fatalf("读 state.json 失败：%v", err)
	}
	var saved stateFile
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatalf("解析 state.json 失败：%v", err)
	}
	if len(saved.AuthorizedDirs) != 1 || saved.AuthorizedDirs[0] != "/vol2/1000/deepseek" {
		t.Fatalf("state.json 未持久化授权清单：%v", saved.AuthorizedDirs)
	}
}

// TestAuthorizedDirsPutsPreferPathFirst 确认 -workspace 默认目录一定在清单里。
func TestAuthorizedDirsPutsPreferPathFirst(t *testing.T) {
	a := newClaimTestApp(t, "http://127.0.0.1:1")
	a.preferPath = "/vol2/@appshare/ccrush/workspace"
	a.rememberAuthorizedDir("/vol2/1000/deepseek")
	a.rememberAuthorizedDir("/vol2/1000/movies")

	got := a.authorizedDirs()
	if len(got) != 3 {
		t.Fatalf("期望 3 个目录，实际 %v", got)
	}
	if got[0] != "/vol2/@appshare/ccrush/workspace" {
		t.Fatalf("默认目录应排在最前，实际 %v", got)
	}
	// -workspace 重复出现在清单里时不能重复 claim。
	a.rememberAuthorizedDir("/vol2/@appshare/ccrush/workspace")
	if got := a.authorizedDirs(); len(got) != 3 {
		t.Fatalf("不应重复，实际 %v", got)
	}
}

// TestForgetAuthorizedDir 确认撤销后清单里没有它。
func TestForgetAuthorizedDir(t *testing.T) {
	a := newClaimTestApp(t, "http://127.0.0.1:1")
	a.rememberAuthorizedDir("/vol2/1000/a")
	a.rememberAuthorizedDir("/vol2/1000/b")

	if !a.forgetAuthorizedDir("/vol2/1000/a") {
		t.Fatal("撤销已存在的目录应返回 true")
	}
	if a.forgetAuthorizedDir("/vol2/1000/a") {
		t.Fatal("重复撤销应返回 false")
	}
	got := a.authorizedDirs()
	if len(got) != 1 || got[0] != "/vol2/1000/b" {
		t.Fatalf("清单应只剩 b，实际 %v", got)
	}
}

// TestReclaimClaimsEveryAuthorizedDir 是本次修复的核心断言：
// crush 重启后，**每一个**授权目录都要被重新 claim，而不只是一个默认目录。
func TestReclaimClaimsEveryAuthorizedDir(t *testing.T) {
	var mu sync.Mutex
	var claimed []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workspaces" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Path     string `json:"path"`
			ClientID string `json:"client_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		claimed = append(claimed, body.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ws-` + filepath.Base(body.Path) + `","path":"` + body.Path + `"}`))
	}))
	defer srv.Close()

	a := newClaimTestApp(t, srv.URL)

	// 三个真实存在的目录 + 一个不存在的（模拟外接盘没插）。
	root := t.TempDir()
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	defaultDir := filepath.Join(root, "workspace")
	for _, d := range []string{dirA, dirB, defaultDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a.preferPath = defaultDir
	a.rememberAuthorizedDir(dirA)
	a.rememberAuthorizedDir(dirB)
	a.rememberAuthorizedDir(filepath.Join(root, "missing-hdd"))

	a.reclaimWorkspaces(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(claimed) != 3 {
		t.Fatalf("应 claim 3 个存在的目录（跳过不存在的），实际 %v", claimed)
	}
	seen := map[string]bool{}
	for _, p := range claimed {
		seen[p] = true
	}
	for _, want := range []string{dirA, dirB, defaultDir} {
		if !seen[want] {
			t.Fatalf("目录未被重新 claim：%s（实际 %v）", want, claimed)
		}
	}
}

// TestReclaimSurvivesCrushFailure 确认 crush 不可用时 re-claim 不 panic、
// 也不会把清单清空（下次还有机会）。
func TestReclaimSurvivesCrushFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	a := newClaimTestApp(t, srv.URL)
	dir := t.TempDir()
	a.rememberAuthorizedDir(dir)

	a.reclaimWorkspaces(context.Background())

	if got := a.authorizedDirs(); len(got) != 1 || got[0] != dir {
		t.Fatalf("claim 失败不应改动清单，实际 %v", got)
	}
}

// TestWorkspaceReadDoesNotReclaim 确认日常读工作区列表不会触发整表 re-claim。
// 曾经 workspacePayload 在列表为空时补 claim 一次；前端/客户端周期性刷新时
// 这会变成每分钟一条 `re-claim 完成` 的后台写，实测把日志刷满。
func TestWorkspaceReadDoesNotReclaim(t *testing.T) {
	var mu sync.Mutex
	claims := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/workspaces" && r.Method == http.MethodPost {
			mu.Lock()
			claims++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ws-1","path":"/tmp"}`))
			return
		}
		if r.URL.Path == "/v1/workspaces" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	a := newClaimTestApp(t, srv.URL)
	a.rememberAuthorizedDir(t.TempDir())

	for i := 0; i < 3; i++ {
		if _, err := a.workspacePayload(context.Background()); err != nil {
			t.Fatalf("读取工作区失败：%v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if claims != 0 {
		t.Fatalf("读工作区列表不应触发 re-claim，实际发了 %d 次 POST", claims)
	}
}

// TestDirsRemoveReturnsList 是「撤销授权」的回归测试。
//
// 曾经的 bug：handleDirsRemove 结尾回头调 handleDirs，而撤销是 POST，于是
// 被当成「添加」分支重新解码请求体——体已读空，回 400
// `请求体解析失败：EOF`。撤销其实成功了，用户却看到失败。
func TestDirsRemoveReturnsList(t *testing.T) {
	var mu sync.Mutex
	removed := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/workspaces" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"ws-1","path":"/vol2/1000/deepseek"}]`))
		case strings.HasPrefix(r.URL.Path, "/v1/workspaces/") && r.Method == http.MethodDelete:
			mu.Lock()
			removed = r.URL.Query().Get("client_id")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newClaimTestApp(t, srv.URL)
	a.rememberAuthorizedDir("/vol2/1000/deepseek")

	body := strings.NewReader(`{"path":"/vol2/1000/deepseek"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/dirs/remove", body)
	rec := httptest.NewRecorder()
	a.handleDirsRemove(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("撤销应返回 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 响应体必须是「授权目录清单」，不是 400 或空。
	var got dirsPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是 dirsPayload：%v（body=%s）", err, rec.Body.String())
	}
	if got.Error != "" {
		t.Fatalf("撤销后不应带回错误：%s", got.Error)
	}
	// 撤销必须同时从持久清单里删掉。
	if list := a.authorizedDirs(); len(list) != 0 {
		t.Fatalf("授权清单应已清空，实际 %v", list)
	}
	mu.Lock()
	defer mu.Unlock()
	if removed != claimClientID {
		t.Fatalf("DELETE 应带 client_id=%s，实际 %q", claimClientID, removed)
	}
}
