package main

import (
	"encoding/json"
	"strings"
	"time"

	"ccrush/internal/crushapi"
)

// 本文件把 crush 的消息模型翻译成 ccweb 前端消费的「claude stream-json
// 同构行」。前端只认 type ∈ {user, assistant, system, result, stream_event}，
// 内容块只认 text / thinking / tool_use / tool_result。

// partData 解码单个 part 的 data（形状按 type 分派，见 crush proto）。
type textData struct{ Text string }
type thinkData struct {
	Thinking   string `json:"thinking"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
}
type toolCallData struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Input string `json:"input"`
	// StartedAtMs 是这次工具调用第一次出现的时刻（Unix 毫秒）。轮询泵要靠它算
	// 「已经跑了多久」，缺了它只能退到消息的 CreatedAt。
	StartedAtMs int64 `json:"started_at_ms"`
}
type toolResultData struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Content    string `json:"content"`
	IsError    bool   `json:"is_error"`
}

// messageBlocks 把消息的 parts 转成 claude content blocks。
// toolResults 为 true 时只产出 tool_result 块（用于 tool 角色的消息）。
func messageBlocks(m crushapi.Message, toolResults bool) []map[string]any {
	var out []map[string]any
	for _, p := range m.Parts {
		switch p.Type {
		case "text":
			if toolResults {
				continue
			}
			var d textData
			if json.Unmarshal(p.Data, &d) == nil && strings.TrimSpace(d.Text) != "" {
				out = append(out, map[string]any{"type": "text", "text": d.Text})
			}
		case "reasoning":
			if toolResults {
				continue
			}
			var d thinkData
			if json.Unmarshal(p.Data, &d) == nil && strings.TrimSpace(d.Thinking) != "" {
				out = append(out, map[string]any{"type": "thinking", "thinking": d.Thinking})
			}
		case "tool_call":
			if toolResults {
				continue
			}
			var d toolCallData
			if json.Unmarshal(p.Data, &d) == nil {
				name := d.Name
				if name == "" {
					name = "tool"
				}
				out = append(out, map[string]any{
					"type":  "tool_use",
					"id":    d.ID,
					"name":  name,
					"input": parseToolInput(d.Input),
				})
			}
		case "tool_result":
			var d toolResultData
			if json.Unmarshal(p.Data, &d) == nil {
				out = append(out, map[string]any{
					"type":        "tool_result",
					"tool_use_id": d.ToolCallID,
					"content":     d.Content,
					"is_error":    d.IsError,
				})
			}
		}
	}
	return out
}

// parseToolInput 把 tool_call 的字符串 input 还原成 JSON 对象；不是合法
// JSON 时退化成 {"raw": 原文}（前端的工具卡片会按 JSON 渲染 input）。
func parseToolInput(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return map[string]any{}
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	return map[string]any{"raw": s}
}

// msgTimestamp 把 crush 的 Unix 毫秒转成 RFC3339（前端 Date.parse 用）。
func msgTimestamp(v int64) string {
	if v <= 0 {
		return time.Now().UTC().Format(time.RFC3339Nano)
	}
	// crush 的 session.CreatedAt/UpdatedAt 是 Unix 秒，message.CreatedAt 是毫秒；
	// 用数量级嗅探统一处理（1e12 以下按秒）。
	if v < 1e12 {
		return time.Unix(v, 0).UTC().Format(time.RFC3339Nano)
	}
	return time.UnixMilli(v).UTC().Format(time.RFC3339Nano)
}

// claudeLine 把一条 crush 消息转成一条 claude 同构行；无内容时 ok=false。
func claudeLine(m crushapi.Message, sid, cwd string) (map[string]any, bool) {
	base := map[string]any{
		"uuid":      m.ID,
		"sessionId": sid,
		"cwd":       cwd,
		"timestamp": msgTimestamp(m.CreatedAt),
	}
	switch m.Role {
	case "user":
		blocks := messageBlocks(m, false)
		if len(blocks) == 0 {
			return nil, false
		}
		base["type"] = "user"
		base["message"] = map[string]any{"role": "user", "content": blocks}
		return base, true
	case "assistant":
		blocks := messageBlocks(m, false)
		if len(blocks) == 0 {
			return nil, false
		}
		base["type"] = "assistant"
		model := m.Model
		if model == "" {
			model = "crush"
		}
		base["message"] = map[string]any{
			"id":      m.ID,
			"role":    "assistant",
			"model":   model,
			"content": blocks,
		}
		return base, true
	default:
		// tool / system 等：只取 tool_result 块，用 user 行承载（claude 的真实
		// 形态就是「工具结果也是 user 消息」）。
		blocks := messageBlocks(m, true)
		if len(blocks) == 0 {
			return nil, false
		}
		base["type"] = "user"
		base["message"] = map[string]any{"role": "user", "content": blocks}
		return base, true
	}
}

// transcriptLines 生成整份转录（按时间升序）。
func transcriptLines(msgs []crushapi.Message, sid, cwd string) []map[string]any {
	sortMessages(msgs)
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if line, ok := claudeLine(m, sid, cwd); ok {
			out = append(out, line)
		}
	}
	return out
}

// sortMessages 按 CreatedAt 升序（稳定排序，同毫秒保持服务端顺序）。
func sortMessages(msgs []crushapi.Message) {
	for i := 1; i < len(msgs); i++ {
		for j := i; j > 0 && msgs[j].CreatedAt < msgs[j-1].CreatedAt; j-- {
			msgs[j], msgs[j-1] = msgs[j-1], msgs[j]
		}
	}
}

// messageText 返回消息里所有 text 块拼接后的正文（流式增量比对用）。
func messageText(m crushapi.Message) string {
	var sb strings.Builder
	for _, p := range m.Parts {
		if p.Type != "text" {
			continue
		}
		var d textData
		if json.Unmarshal(p.Data, &d) == nil {
			sb.WriteString(d.Text)
		}
	}
	return sb.String()
}

// messageThinking 返回所有 reasoning 块拼接（流式思考增量比对用）。
func messageThinking(m crushapi.Message) string {
	var sb strings.Builder
	for _, p := range m.Parts {
		if p.Type != "reasoning" {
			continue
		}
		var d thinkData
		if json.Unmarshal(p.Data, &d) == nil {
			sb.WriteString(d.Thinking)
		}
	}
	return sb.String()
}

// messageFinished 判断这条消息是否已经写完（有 finish part）。
func messageFinished(m crushapi.Message) bool {
	for _, p := range m.Parts {
		if p.Type == "finish" {
			return true
		}
	}
	return false
}

// openTool 是一次「已经发起、还没拿到结果」的工具调用。
type openTool struct {
	ID          string
	Name        string
	StartedAtMs int64
}

// openToolCalls 找出转录里还没返回结果的工具调用（按发起顺序）。
//
// crush 把工具结果写成**一条新的 tool 消息**（见 agent 的 OnToolResult），
// 不是在 tool_call 上打完成标记，所以「还有没有工具在跑」只能靠两份消息做差集：
// 收集所有 tool_call 的 id，再减掉所有 tool_result 的 tool_call_id。
//
// 这份差集是轮询泵唯一能用的活跃信号——一个跑满十分钟的 Bash 期间，正文与思考
// 都不再增长、也没有新消息，tick() 什么都发不出来，前端于是冻结在「上游 Ns
// 没有响应」。
func openToolCalls(msgs []crushapi.Message) []openTool {
	answered := map[string]bool{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Type != "tool_result" {
				continue
			}
			var d toolResultData
			if json.Unmarshal(p.Data, &d) == nil && d.ToolCallID != "" {
				answered[d.ToolCallID] = true
			}
		}
	}
	var out []openTool
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Type != "tool_call" {
				continue
			}
			var d toolCallData
			if json.Unmarshal(p.Data, &d) != nil || d.ID == "" || answered[d.ID] {
				continue
			}
			name := d.Name
			if name == "" {
				name = "tool"
			}
			started := d.StartedAtMs
			if started <= 0 {
				started = m.CreatedAt
			}
			out = append(out, openTool{ID: d.ID, Name: name, StartedAtMs: started})
		}
	}
	return out
}

// toolNames 返回消息里出现的工具名（用于前端预览/统计，可选）。
func toolNames(m crushapi.Message) []string {
	var names []string
	for _, p := range m.Parts {
		if p.Type != "tool_call" {
			continue
		}
		var d toolCallData
		if json.Unmarshal(p.Data, &d) == nil {
			names = append(names, d.Name)
		}
	}
	return names
}
