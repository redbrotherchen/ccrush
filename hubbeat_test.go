package main

import (
	"encoding/json"
	"testing"

	"ccrush/internal/crushapi"
)

func part(t string, data any) crushapi.MessagePart {
	b, _ := json.Marshal(data)
	return crushapi.MessagePart{Type: t, Data: b}
}

func TestOpenToolCallsSubtractsResults(t *testing.T) {
	msgs := []crushapi.Message{
		{
			ID:        "a1",
			Role:      "assistant",
			CreatedAt: 1700000000000,
			Parts: []crushapi.MessagePart{
				part("tool_call", map[string]any{"id": "t1", "name": "Bash", "started_at_ms": 1700000000000}),
				part("tool_call", map[string]any{"id": "t2", "name": "view"}),
			},
		},
		{
			ID:        "r1",
			Role:      "tool",
			CreatedAt: 1700000001000,
			Parts: []crushapi.MessagePart{
				part("tool_result", map[string]any{"tool_call_id": "t1", "name": "Bash", "content": "done"}),
			},
		},
	}
	open := openToolCalls(msgs)
	if len(open) != 1 {
		t.Fatalf("want 1 open tool, got %d: %+v", len(open), open)
	}
	if open[0].ID != "t2" || open[0].Name != "view" {
		t.Fatalf("unexpected open tool: %+v", open[0])
	}
	// 没有 started_at_ms 的工具（老版本 / 回放写入的）要退到消息时间，不能是 0。
	if open[0].StartedAtMs != 1700000000000 {
		t.Fatalf("started fallback wrong: %d", open[0].StartedAtMs)
	}
}

func TestOpenToolCallsEmptyWhenAllAnswered(t *testing.T) {
	msgs := []crushapi.Message{
		{
			ID:    "a1",
			Role:  "assistant",
			Parts: []crushapi.MessagePart{part("tool_call", map[string]any{"id": "t1", "name": "Bash"})},
		},
		{
			ID:    "r1",
			Role:  "tool",
			Parts: []crushapi.MessagePart{part("tool_result", map[string]any{"tool_call_id": "t1"})},
		},
	}
	if open := openToolCalls(msgs); len(open) != 0 {
		t.Fatalf("want none open, got %+v", open)
	}
}

// 心跳按秒节流：同一秒内重复调用不重复发，秒数涨了才补一条。
func TestBeatFramesThrottles(t *testing.T) {
	beat := map[string]int{}
	open := []openTool{{ID: "t1", Name: "Bash", StartedAtMs: 1_000}}
	frames := func(now int64) int {
		var n int
		for _, f := range beatFrames(beat, open, now) {
			n++
			if f["tool_use_id"] != "t1" || f["tool_name"] != "Bash" {
				t.Fatalf("bad frame: %+v", f)
			}
		}
		return n
	}
	// 起点那一秒（0s）不该发。
	if n := frames(1_000); n != 0 {
		t.Fatalf("want no beat at 0s, got %d", n)
	}
	if n := frames(3_400); n != 1 {
		t.Fatalf("want 1 beat, got %d", n)
	}
	// 同一秒再来一次：节流掉。
	if n := frames(3_900); n != 0 {
		t.Fatalf("want throttled, got %d", n)
	}
	// 下一秒：补一条。
	if n := frames(4_100); n != 1 {
		t.Fatalf("want 1 beat next second, got %d", n)
	}
	// 工具返回之后节流记录要被清掉，否则同一个 id 复用时会被当成已发过。
	beatFrames(beat, nil, 5_000)
	if len(beat) != 0 {
		t.Fatalf("beat table not pruned: %+v", beat)
	}
}
