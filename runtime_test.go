package main

import (
	"encoding/json"
	"testing"
)

// 白名单里写明的每个键都必须能通过 normalizeConfigValue 的校验，
// 否则界面上一按保存就是 400——这比「键写错」更难发现。
func TestWritableConfigKeysAreValid(t *testing.T) {
	for key, kind := range writableConfigKeys {
		var sample json.RawMessage
		switch kind.Kind {
		case "number":
			sample = json.RawMessage(`600`)
		case "bool":
			sample = json.RawMessage(`true`)
		case "string":
			sample = json.RawMessage(`"AGENTS.md"`)
			if len(kind.Choices) > 0 {
				sample, _ = json.Marshal(kind.Choices[0])
			}
		default:
			t.Fatalf("%s 的 kind 未知：%q", key, kind.Kind)
		}
		if _, err := normalizeConfigValue(kind, sample); err != nil {
			t.Errorf("%s 的合法取值 %s 被拒：%v", key, sample, err)
		}
	}
}

// 假成功的键一条都不能回到白名单里：写进去 200，读回来字段消失，
// 用户会以为已经生效（实测确认过）。
func TestFakeSuccessKeysRejected(t *testing.T) {
	for _, key := range []string{
		"options.tui.compact",
		"options.tui.diff",
		"options.attribution.generated_with",
		"options.auto_lsp",
		"options.debug",
		"options.context_paths",
	} {
		if _, ok := writableConfigKeys[key]; ok {
			t.Errorf("%s 实测写入无效，不该出现在白名单", key)
		}
	}
}

func TestNormalizeConfigValue(t *testing.T) {
	num := configKeyKind{Kind: "number"}
	boolean := configKeyKind{Kind: "bool"}
	choice := configKeyKind{Kind: "string", Choices: []string{"default", "always"}}
	text := configKeyKind{Kind: "string"}

	t.Run("number accepts integers as int64", func(t *testing.T) {
		got, err := normalizeConfigValue(num, json.RawMessage(`600`))
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if v, ok := got.(int64); !ok || v != 600 {
			t.Errorf("got %#v, want int64(600)", got)
		}
	})

	t.Run("number rejects strings", func(t *testing.T) {
		if _, err := normalizeConfigValue(num, json.RawMessage(`"600"`)); err == nil {
			t.Fatal("字符串应被拒绝：上游对类型错误静默丢弃，这里必须挡住")
		}
	})

	t.Run("bool rejects strings", func(t *testing.T) {
		if _, err := normalizeConfigValue(boolean, json.RawMessage(`"true"`)); err == nil {
			t.Fatal("字符串应被拒绝")
		}
	})

	t.Run("choice rejects unknown value", func(t *testing.T) {
		if _, err := normalizeConfigValue(choice, json.RawMessage(`"bogus"`)); err == nil {
			t.Fatal("非法枚举应被拒绝")
		}
	})

	t.Run("choice accepts listed value", func(t *testing.T) {
		if _, err := normalizeConfigValue(choice, json.RawMessage(`"always"`)); err != nil {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("plain string has no restriction", func(t *testing.T) {
		if _, err := normalizeConfigValue(text, json.RawMessage(`"AGENTS.md"`)); err != nil {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("missing value", func(t *testing.T) {
		if _, err := normalizeConfigValue(num, nil); err == nil {
			t.Fatal("空 value 应报错")
		}
	})
}

func TestLookupKey(t *testing.T) {
	root := map[string]any{
		"options": map[string]any{
			"tui":   map[string]any{"scrollbar": "always"},
			"count": float64(3),
		},
	}
	if got := lookupKey(root, "options.tui.scrollbar"); got != "always" {
		t.Errorf("got %#v", got)
	}
	if got := lookupKey(root, "options.count"); got != float64(3) {
		t.Errorf("got %#v", got)
	}
	for _, key := range []string{"options.tui.missing", "options.nope.x", "options.tui.scrollbar.deeper"} {
		if got := lookupKey(root, key); got != nil {
			t.Errorf("%s = %#v, want nil", key, got)
		}
	}
}

func TestParseScope(t *testing.T) {
	if s, err := parseScope(""); err != nil || s != 1 {
		t.Errorf("空串应落到工作区（1），got %d, %v", s, err)
	}
	if s, err := parseScope("0"); err != nil || s != 0 {
		t.Errorf("0 应为全局，got %d, %v", s, err)
	}
	if s, err := parseScope("1"); err != nil || s != 1 {
		t.Errorf("1 应为工作区，got %d, %v", s, err)
	}
	for _, bad := range []string{"2", "99", "global", "true"} {
		if _, err := parseScope(bad); err == nil {
			t.Errorf("scope=%q 应被拒绝", bad)
		}
	}
}

// 上游只有 normal/yolo/plan/sysadmin 四个值；界面那套 claude 语义要折叠。
//
// 折叠必须是**诚实**的：crush 没有「工作区内免审批」，所以 readOnly /
// workspaceEdit 只能落到 normal（每步都问），不能谎称已经免审批。
func TestPermissionModeRoundTrip(t *testing.T) {
	uiToCrush := map[string]string{
		"bypassPermissions": "yolo",
		"dontAsk":           "yolo",
		"plan":              "plan",
		"readOnly":          "normal",
		"workspaceEdit":     "normal",
		"default":           "normal",
		"":                  "normal",
	}
	for ui, want := range uiToCrush {
		if got := modeToCrush(ui); got != want {
			t.Errorf("modeToCrush(%q) = %q, want %q", ui, got, want)
		}
		if !crushPermissionModes[want] {
			t.Errorf("modeToCrush(%q) 产出 %q 不在上游白名单里", ui, want)
		}
	}
	crushToUI := map[string]string{
		"yolo":     "bypassPermissions",
		"plan":     "plan",
		"sysadmin": "bypassPermissions",
		"normal":   "default",
		"":         "default",
	}
	for mode, want := range crushToUI {
		if got := modeFromCrush(mode); got != want {
			t.Errorf("modeFromCrush(%q) = %q, want %q", mode, got, want)
		}
	}
	// 大小写与空白都要吃掉：界面传来的可能是 "BypassPermissions"。
	if got := modeToCrush("  BYPASSPERMISSIONS "); got != "yolo" {
		t.Errorf("大小写/空白没规范化：%q", got)
	}
}

func TestDecodeTheme(t *testing.T) {
	if got := decodeTheme(nil); got != nil {
		t.Errorf("nil raw = %#v, want nil", got)
	}
	if got := decodeTheme(json.RawMessage(`{}`)); got != nil {
		t.Errorf("空对象应归一为 nil，got %#v", got)
	}
	if got := decodeTheme(json.RawMessage(`null`)); got != nil {
		t.Errorf("null 应归一为 nil，got %#v", got)
	}
	got := decodeTheme(json.RawMessage(`{"base":"dark"}`))
	m, ok := got.(map[string]any)
	if !ok || m["base"] != "dark" {
		t.Errorf("got %#v", got)
	}
}
