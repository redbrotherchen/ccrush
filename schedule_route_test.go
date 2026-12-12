package main

import (
	"os"
	"strings"
	"testing"
)

// TestScheduleRoutesRegisteredWithAuthGuard 钉住三条自动化任务路由的注册方式。
//
// 这些路由必须包在 g() 里：裸注册会让未登录请求直接打到 handler；而更不能
// 出现的是漏注册——那样请求会掉到末尾的 handleStatic，返回 index.html + 200，
// 前端 normalizeSchedules 兜成空数组，表现为「一个任务都没有」，最难查。
func TestScheduleRoutesRegisteredWithAuthGuard(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("读 main.go 失败：%v", err)
	}
	text := string(src)
	for _, path := range []string{"/api/schedules", "/api/schedules/action", "/api/schedules/deliveries"} {
		want := `mux.HandleFunc("` + path + `", g(a.handleSched`
		if !strings.Contains(text, want) {
			t.Fatalf("路由 %s 必须注册且包 g()：找不到 %q", path, want)
		}
	}
}
