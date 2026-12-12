package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeWorkspaceServer 模拟 crush 的 workspace 注册表：
// DELETE 对 "w-own" 生效（本客户端持有），对 "w-other" 静默忽略（别的客户端
// 持有）——这正是 ccrush 删不掉别人工作区、需要退化为隐藏的那种情况。
type fakeWorkspaceServer struct {
	mu   sync.Mutex
	list []map[string]string // {id, path}
}

func newFakeWorkspaceServer() *fakeWorkspaceServer {
	return &fakeWorkspaceServer{list: []map[string]string{
		{"id": "w-own", "path": "/home/deepin/WorkBuddy/workspace"},
		{"id": "w-other", "path": "/home/deepin/WorkBuddy"},
	}}
}

func (f *fakeWorkspaceServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/v1/workspaces") && r.Method == http.MethodGet {
		b, _ := json.Marshal(f.list)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
		return
	}
	if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v1/workspaces/") {
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if id == "w-own" { // 只删得掉自己的
			kept := f.list[:0]
			for _, ws := range f.list {
				if ws["id"] != id {
					kept = append(kept, ws)
				}
			}
			f.list = kept
		}
		w.WriteHeader(http.StatusOK) // 别人的：200 但没删，正是要模拟的
		return
	}
	http.NotFound(w, r)
}

// TestWorkspaceStillPresent 断言删除后的复核能识别「别人持有的还赖着」。
func TestWorkspaceStillPresent(t *testing.T) {
	srv := httptest.NewServer(newFakeWorkspaceServer())
	defer srv.Close()
	a := newTestApp(srv.URL, t.TempDir())

	if !a.workspaceStillPresent(t.Context(), "w-other") {
		t.Fatal("w-other 应仍在（模拟非持有者删除无效）")
	}
	if !a.workspaceStillPresent(t.Context(), "w-own") {
		t.Fatal("访问列表前 w-own 也应在")
	}
}

// TestHideWorkspacePath_PrunesFromPayload 断言「隐藏」之后列表不再列出它：
// 删除别的客户端持有的工作区时，本进程无权注销，退化为隐藏，界面上必须消失。
func TestHideWorkspacePath_PrunesFromPayload(t *testing.T) {
	srv := httptest.NewServer(newFakeWorkspaceServer())
	defer srv.Close()
	a := newTestApp(srv.URL, t.TempDir())

	// 初始：两个都可见。
	p, err := a.workspacePayload(t.Context())
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	if got := len(p["workspaces"].([]map[string]any)); got != 2 {
		t.Fatalf("初始应有 2 个，got %d", got)
	}

	// 隐藏「别人的」那个。
	a.hideWorkspacePath("/home/deepin/WorkBuddy")
	// 幂等：再调一次不应重复加入。
	a.hideWorkspacePath("/home/deepin/WorkBuddy")

	a.mu.Lock()
	hiddenCount := 0
	for _, h := range a.state.HiddenWorkspaces {
		if h == "/home/deepin/WorkBuddy" {
			hiddenCount++
		}
	}
	a.mu.Unlock()
	if hiddenCount != 1 {
		t.Fatalf("隐藏名单应恰好含它一次，got %d", hiddenCount)
	}

	p, err = a.workspacePayload(t.Context())
	if err != nil {
		t.Fatalf("payload2: %v", err)
	}
	items := p["workspaces"].([]map[string]any)
	if len(items) != 1 || items[0]["path"] != "/home/deepin/WorkBuddy/workspace" {
		t.Fatalf("隐藏后只应剩自己的那个，got %+v", items)
	}
}
