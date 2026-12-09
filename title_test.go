package main

import (
	"testing"

	"ccrush/internal/crushapi"
)

// crush 新建会话时写入的占位标题必须被判成「没有标题」。
// 背景：crush 内部的自动命名（titleagent）不保证成功，失败时数据库里就
// 一直留着 "Untitled Session"。早先只判空串，占位符非空所以 deriveTitle
// 永远轮不到，侧栏整片显示 Untitled Session。
func TestHasUsableTitleRejectsPlaceholders(t *testing.T) {
	for _, in := range []string{
		"Untitled Session",
		"untitled session",
		"  UNTITLED   SESSION  ",
		"Untitled",
		"未命名会话",
		"未命名",
		"",
		"   ",
		"\n\t ",
	} {
		if hasUsableTitle(in) {
			t.Fatalf("hasUsableTitle(%q) = true，占位标题应当被拒绝", in)
		}
	}
}

// 真标题必须原样放行，不能误伤。
func TestHasUsableTitleAcceptsRealTitles(t *testing.T) {
	for _, in := range []string{
		"Untitled Session 的边界情况",
		"修复登录问题",
		"refactor the title pipeline",
		"untitled-session",
		"Untitled Sessions",
	} {
		if !hasUsableTitle(in) {
			t.Fatalf("hasUsableTitle(%q) = false，真标题被误判成占位符", in)
		}
	}
}

// toSessionInfo 对占位标题必须省略 title 字段，让前端回退到首条用户消息。
func TestSessionInfoOmitsPlaceholderTitle(t *testing.T) {
	s := crushapi.Session{ID: "s1", Title: "Untitled Session"}
	out := toSessionInfo(s, "/ws", "p", "m", "standard")
	if _, ok := out["title"]; ok {
		t.Fatalf("占位标题不应出现在 payload 里：%v", out["title"])
	}
	if out["id"] != "s1" || out["cwd"] != "/ws" {
		t.Fatalf("其它字段被破坏：%v", out)
	}
}

// 真标题要透出去，别把用户改的名字吞掉。
func TestSessionInfoKeepsRealTitle(t *testing.T) {
	s := crushapi.Session{ID: "s1", Title: "修复登录问题"}
	out := toSessionInfo(s, "/ws", "p", "m", "standard")
	if got, _ := out["title"].(string); got != "修复登录问题" {
		t.Fatalf("title = %q，期望 修复登录问题", got)
	}
}
