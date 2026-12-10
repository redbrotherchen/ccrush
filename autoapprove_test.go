package main

import (
	"encoding/json"
	"testing"

	"ccrush/internal/crushapi"
)

func TestPathFromParams(t *testing.T) {
	cases := []struct {
		name   string
		params any
		want   string
	}{
		{"path", map[string]any{"path": "src/a.go"}, "src/a.go"},
		{"file_path", map[string]any{"file_path": "/tmp/x"}, "/tmp/x"},
		{"filename", map[string]any{"filename": "a.md"}, "a.md"},
		{"empty", map[string]any{"other": "x"}, ""},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pathFromParams(c.params); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestAutoApproveWhitelist(t *testing.T) {
	for _, name := range []string{"write", "EDIT", "MultiEdit", "apply_patch", "patch", "create", "write_file", "notebook_edit"} {
		if !autoApproveTools[name] && !autoApproveTools[lower(name)] {
			t.Fatalf("%s 应在白名单", name)
		}
	}
	// 命令执行类不该自动放行
	for _, name := range []string{"bash", "shell", "execute"} {
		if autoApproveTools[lower(name)] {
			t.Fatalf("%s 不该在白名单", name)
		}
	}
}

func lower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func TestInsideDir(t *testing.T) {
	dir := "/vol3/@appshare/ccrush/workspace"
	for _, p := range []string{"src/a.go", dir + "/src/a.go", dir} {
		if !insideDir(dir, p) {
			t.Fatalf("%q 应在工作区内", p)
		}
	}
	for _, p := range []string{"/tmp/x", "../other/a.go", ""} {
		if insideDir(dir, p) {
			t.Fatalf("%q 不该在工作区内", p)
		}
	}
}

// 确保 PermissionRequest 的 Danger/GrantKey 字段能被正常解析（不被多余字段破坏）。
func TestPermissionRequestJSONShape(t *testing.T) {
	var req crushapi.PermissionRequest
	raw := `{"id":"p1","session_id":"s","tool_call_id":"t","tool_name":"write","path":"src/a.go","params":{"path":"src/a.go"},"danger":"","grant_key":""}`
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if req.Path != "src/a.go" || req.ToolName != "write" {
		t.Fatalf("解析错误: %+v", req)
	}
}

func TestReadOnlyWorkspaceCommand(t *testing.T) {
	ws := "/vol3/@appshare/ccrush/workspace"
	allow := []string{
		"cat src/main.go",
		"cat " + ws + "/src/a.go",
		"ls -la",
		"pwd",
		"head -n 20 README.md",
		"wc -l src/a.go",
	}
	for _, cmd := range allow {
		if !isReadOnlyWorkspaceCommand(cmd, ws) {
			t.Fatalf("应放行只读命令: %q", cmd)
		}
	}
	deny := []string{
		"cat /etc/passwd",
		"cat ../outside/secret",
		"cat a.go > /tmp/x",
		"cat a.go | grep x",
		"rm -rf .",
		"echo hi > a.go",
		"cat $(whoami)",
		"cat `pwd`",
		"bash -c 'echo x'",
	}
	for _, cmd := range deny {
		if isReadOnlyWorkspaceCommand(cmd, ws) {
			t.Fatalf("不该放行: %q", cmd)
		}
	}
}

func TestCommandFromParams(t *testing.T) {
	if got := commandFromParams(map[string]any{"command": "cat a.go", "description": "x"}); got != "cat a.go" {
		t.Fatalf("got %q", got)
	}
	if got := commandFromParams(map[string]any{"cmd": "ls -la"}); got != "ls -la" {
		t.Fatalf("got %q", got)
	}
}
