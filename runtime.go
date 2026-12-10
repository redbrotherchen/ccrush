// 「设置 → 运行时」与「设置 → CLI → 配置写入」的后端。
//
// 这一族接口是**逐项读写**，不是整体替换：每个开关一个请求，每个配置键一个
// 请求。与 /api/settings 的分工必须说清——
//
//   - /api/settings 是「表单提交」语义：前端把 providers 全量数组交回来，后端
//     整体替换。那种接口加一个字段就可能误清空别人的数据，不适合承载这些零散
//     开关。
//   - 这里每个端点只碰一个名字/一个键，失败只影响那一个；前端可以逐行显示
//     「这一行没保存成功」，而不是整页报错。
//
// 上游的知识全部落在 internal/crushapi/runtime.go 与 manage.go，这里只做三件
// 事：参数校验、白名单、把上游错误翻成人话。
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"ccrush/internal/crushapi"
)

// ---- 运行时：MCP / 技能 / LSP / 主题 ----

// runtimeMcp 是前端「MCP 服务器」表格的一行。
//
// Disabled 与 State 来自上游两个不同的端点（mcp/disabled 是最新关掉的名单，
// mcp/states 是进程里真实的连接状态），必须合并：只看 states 会把「用户关掉的」
// 显示成「未连接」，用户会以为它挂了。
type runtimeMcp struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	ToolCount int    `json:"tool_count"`
	Channel   bool   `json:"channel"`
	Disabled  bool   `json:"disabled"`
	Error     string `json:"error,omitempty"`
}

// runtimeSkill 是「技能」表格的一行。
//
// 与 /api/skills（skills.go，读文件系统）不同：这里只列 crush **已加载**的技能，
// 也就是模型真能看到的那批。Disable 也作用在这批上。
type runtimeSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
	Disabled    bool   `json:"disabled"`
	Invalid     string `json:"invalid,omitempty"`
}

// runtimePayload 是 GET /api/runtime 的响应。
//
// 三张表 + 主题一次返回：运行时页是「一眼看全」的页面，分四个请求只会让
// 首屏出现四段先后跳出的内容。
type runtimePayload struct {
	Mcp         []runtimeMcp   `json:"mcp"`
	Skills      []runtimeSkill `json:"skills"`
	Lsps        []string       `json:"lsps"`
	Theme       any            `json:"theme"`
	Workspace   string         `json:"workspace"`
	WorkspaceID string         `json:"workspace_id"`
	Permission  string         `json:"permission_mode"`
	// Error 非空表示这次没查全，前端必须显示，不能当成「一个都没有」。
	Error string `json:"error,omitempty"`
}

// handleRuntime 处理 GET /api/runtime：一次给出运行时全貌。
func (a *app) handleRuntime(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "仅支持 GET", http.StatusMethodNotAllowed)
		return
	}
	// 上游六次调用（mcp states / mcp disabled / skills / skills disabled /
	// lsps / theme）以前是串行的，每一个各有 15s 超时：上游一慢，最坏情况要
	// 一分半才回一次响应，浏览器那边看起来就是「后端失联」。现在并发发出，
	// 共用同一个 8s 的上限，慢的那一路只让它自己那一块空着，其余照常返回。
	ctx, cancel := context.WithTimeout(r.Context(), runtimeFetchTimeout)
	defer cancel()

	out := runtimePayload{Mcp: []runtimeMcp{}, Skills: []runtimeSkill{}, Lsps: []string{}}
	wsID, wsPath, err := a.workspace(ctx)
	if err != nil {
		out.Error = "读不到工作区：" + err.Error()
		writeJSON(w, out)
		return
	}
	out.WorkspaceID, out.Workspace = wsID, wsPath
	out.Permission = a.permissionMode(ctx)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	keepErr := func(err error) {
		mu.Lock()
		if err != nil && firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	wg.Add(4)
	go func() {
		defer wg.Done()
		var part runtimePayload
		keepErr(a.collectMcp(ctx, wsID, &part))
		mu.Lock()
		out.Mcp = part.Mcp
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		var part runtimePayload
		keepErr(a.collectSkills(ctx, wsID, &part))
		mu.Lock()
		out.Skills = part.Skills
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		lsps, err := a.crush.ListLsps(ctx, wsID)
		keepErr(err)
		if err != nil {
			return
		}
		names := make([]string, 0, len(lsps))
		for name := range lsps {
			names = append(names, name)
		}
		sort.Strings(names)
		mu.Lock()
		out.Lsps = names
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		raw, err := a.crush.GetTheme(ctx, wsID)
		keepErr(err)
		if err != nil {
			return
		}
		theme := decodeTheme(raw)
		mu.Lock()
		out.Theme = theme
		mu.Unlock()
	}()
	wg.Wait()

	mu.Lock()
	// 三个切片各自在自己的 goroutine 里写，空的那一份要显式给成空数组：
	// 前端按数组渲染，null 会让表格整块消失。
	if out.Mcp == nil {
		out.Mcp = []runtimeMcp{}
	}
	if out.Skills == nil {
		out.Skills = []runtimeSkill{}
	}
	if out.Lsps == nil {
		out.Lsps = []string{}
	}
	errNow := firstErr
	mu.Unlock()

	if errNow != nil {
		out.Error = "部分数据读取失败：" + errNow.Error()
	}
	writeJSON(w, out)
}

// runtimeFetchTimeout 是 GET /api/runtime 全部上游调用的总上限。
const runtimeFetchTimeout = 8 * time.Second

// decodeTheme 把上游的 theme 原样解出来给前端。
//
// 上游未设置时给 `null` 或 `{}`，两者都当作「没有主题」，统一成 nil，免得前端
// 要为两种空值各写一个判断。
func decodeTheme(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		return nil
	}
	return v
}

// collectMcp 合并 mcp/states 与 mcp/disabled。
func (a *app) collectMcp(ctx context.Context, wsID string, out *runtimePayload) error {
	states, err := a.crush.ListMcpStates(ctx, wsID)
	if err != nil {
		return err
	}
	disabled, err := a.crush.GetMcpDisabled(ctx, wsID)
	if err != nil {
		return err
	}
	off := make(map[string]bool, len(disabled))
	for _, n := range disabled {
		off[n] = true
	}
	names := make([]string, 0, len(states)+len(off))
	seen := map[string]bool{}
	for name := range states {
		names = append(names, name)
		seen[name] = true
	}
	for name := range off {
		if !seen[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		st := states[name]
		st.Name = name
		out.Mcp = append(out.Mcp, runtimeMcp{
			Name:      name,
			State:     st.State,
			ToolCount: st.ToolCount,
			Channel:   st.Channel,
			Disabled:  off[name],
			Error:     st.Error,
		})
	}
	return nil
}

// collectSkills 合并 skills 与 skills/disabled。
func (a *app) collectSkills(ctx context.Context, wsID string, out *runtimePayload) error {
	list, err := a.crush.ListWorkspaceSkills(ctx, wsID)
	if err != nil {
		return err
	}
	disabled, err := a.crush.GetSkillsDisabled(ctx, wsID)
	if err != nil {
		return err
	}
	off := make(map[string]bool, len(disabled))
	for _, n := range disabled {
		off[n] = true
	}
	for _, s := range list {
		out.Skills = append(out.Skills, runtimeSkill{
			Name:        s.Name,
			Description: s.Description,
			Source:      s.Source,
			Disabled:    off[s.Name],
		})
	}
	sort.Slice(out.Skills, func(i, j int) bool { return out.Skills[i].Name < out.Skills[j].Name })
	return nil
}

// handleRuntimeMcp 处理 POST /api/runtime/mcp {name,enabled}。
func (a *app) handleRuntimeMcp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name    string `json:"name"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, "缺少服务器名", http.StatusBadRequest)
		return
	}
	if body.Enabled == nil {
		writeErr(w, "缺少 enabled 字段", http.StatusBadRequest)
		return
	}
	wsID, _, err := a.workspace(r.Context())
	if err != nil {
		writeErr(w, "读不到工作区："+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err := a.crush.SetMcpDisabled(r.Context(), wsID, name, !*body.Enabled); err != nil {
		writeErr(w, "保存失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"name": name, "enabled": *body.Enabled})
}

// handleRuntimeSkill 处理 POST /api/runtime/skills {name,enabled}。
func (a *app) handleRuntimeSkill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name    string `json:"name"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, "缺少技能名", http.StatusBadRequest)
		return
	}
	if body.Enabled == nil {
		writeErr(w, "缺少 enabled 字段", http.StatusBadRequest)
		return
	}
	wsID, _, err := a.workspace(r.Context())
	if err != nil {
		writeErr(w, "读不到工作区："+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err := a.crush.SetSkillDisabled(r.Context(), wsID, name, !*body.Enabled); err != nil {
		writeErr(w, "保存失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"name": name, "enabled": *body.Enabled})
}

// handleRuntimeLsps 处理 LSP 的启动/停止。
//
// POST /api/runtime/lsps/start {path}  → 为 path 探测并启动匹配的 LSP
// POST /api/runtime/lsps/stop          → 停掉工作区全部 LSP
//
// 上游没有「按名字停单个」的端点，所以停止是全停——界面上的按钮文案必须与
// 这个事实一致，否则用户会以为只停了某一个。
func (a *app) handleRuntimeLsps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/runtime/lsps/")
	ctx := r.Context()
	wsID, wsPath, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, "读不到工作区："+err.Error(), http.StatusServiceUnavailable)
		return
	}
	switch action {
	case "start":
		var body struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, "请求体格式错误", http.StatusBadRequest)
			return
		}
		path := strings.TrimSpace(body.Path)
		if path == "" {
			path = wsPath
		}
		if err := a.crush.StartLsps(ctx, wsID, path); err != nil {
			writeErr(w, "启动失败："+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"action": "start", "path": path})
	case "stop":
		if err := a.crush.StopLsps(ctx, wsID); err != nil {
			writeErr(w, "停止失败："+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"action": "stop"})
	default:
		writeErr(w, "不支持的操作："+action, http.StatusNotFound)
	}
}

// handleRuntimeTheme 处理主题：GET 读、PUT/POST 写。
func (a *app) handleRuntimeTheme(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, "读不到工作区："+err.Error(), http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		raw, err := a.crush.GetTheme(ctx, wsID)
		if err != nil {
			writeErr(w, "读取失败："+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"theme": decodeTheme(raw)})
	case http.MethodPut, http.MethodPost:
		// theme 必须是对象或 null：上游对字符串回 400 `failed to decode request`。
		var body struct {
			Theme json.RawMessage `json:"theme"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, "请求体格式错误", http.StatusBadRequest)
			return
		}
		var theme any
		if len(body.Theme) > 0 {
			if err := json.Unmarshal(body.Theme, &theme); err != nil {
				writeErr(w, "theme 必须是对象或 null", http.StatusBadRequest)
				return
			}
		}
		if s, ok := theme.(string); ok {
			writeErr(w, "theme 必须是对象或 null，不能是字符串（收到 \""+s+"\"）", http.StatusBadRequest)
			return
		}
		if err := a.crush.SetTheme(ctx, wsID, theme); err != nil {
			writeErr(w, "保存失败："+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"theme": decodeTheme(mustJSON(theme))})
	default:
		writeErr(w, "仅支持 GET / PUT", http.StatusMethodNotAllowed)
	}
}

// mustJSON 把任意值编回字节，供 decodeTheme 归一化空对象。
func mustJSON(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}

// handleRuntimePermission 处理 POST /api/runtime/permission {mode}。
//
// 走独立端点而不是塞进 /api/settings：设置表单是整体提交，改权限不需要、
// 也不应该触发 provider 全量替换。
func (a *app) handleRuntimePermission(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	mode := strings.TrimSpace(body.Mode)
	if mode == "" {
		writeErr(w, "缺少 mode", http.StatusBadRequest)
		return
	}
	if err := a.setPermissionMode(r.Context(), mode); err != nil {
		writeErr(w, "保存失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"mode": a.permissionMode(r.Context())})
}

// ---- 配置写入（CCRUSH config/set 单键可写）----

// configKeyKind 是一个可写配置键的类型与候选项。
type configKeyKind struct {
	Kind    string   `json:"kind"`
	Choices []string `json:"choices,omitempty"`
}

// writableConfigKeys 是**实测可写**的 options 键白名单。
//
// 这份表不是照抄文档得出的，是逐个 POST 后 GET 回读验证过的。几个坑必须留在
// 这里，否则下次有人「按文档补全」会把假成功的键加回来：
//
//   - `tui.compact` / `tui.diff`：写入返回 200，但 GET 时字段直接消失。真正的
//     名字是 `tui.compact_mode` / `tui.diff_mode`。前者常被文档里的 CLI 命令名
//     （`option ui compact`）误导。
//   - `attribution.generated_with`：写 false 会被当成「未设置」丢掉（零值省略），
//     只有 true 能回读。所以它不放进白名单。
//   - `context_paths` / `notifications`：能写，但前者写进去会被默认清单立刻盖回、
//     后者只有枚举字符串（auto/native/osc/bell/disabled）才生效，布尔会被吞。
//     这里只保留 notifications，且限定枚举。
//   - `auto_lsp` / `disable_lsp` / `debug` / `auto_summarize`：写入 200 但 GET
//     不可见，说明当前版本不认这些字段名，全部不进白名单。
var writableConfigKeys = map[string]configKeyKind{
	"options.request_timeout":           {Kind: "number"},
	"options.max_background_jobs":       {Kind: "number"},
	"options.tui.completions.max_depth": {Kind: "number"},
	"options.tui.completions.max_items": {Kind: "number"},
	"options.disable_metrics":           {Kind: "bool"},
	"options.disable_default_providers": {Kind: "bool"},
	"options.tui.compact_mode":          {Kind: "bool"},
	"options.tui.transparent":           {Kind: "bool"},
	"options.tui.mouse":                 {Kind: "bool"},
	"options.tui.nerd_fonts":            {Kind: "bool"},
	"options.data_directory":            {Kind: "string"},
	"options.initialize_as":             {Kind: "string"},
	"options.tui.scrollbar":             {Kind: "string", Choices: []string{"default", "always", "never"}},
	"options.tui.exit_banner":           {Kind: "string", Choices: []string{"default", "compact", "none"}},
	"options.tui.diff_mode":             {Kind: "string", Choices: []string{"unified", "split"}},
	"options.attribution.trailer_style": {Kind: "string", Choices: []string{"none", "co-authored-by", "assisted-by"}},
	"options.notifications":             {Kind: "string", Choices: []string{"auto", "native", "osc", "bell", "disabled"}},
}

// configKeyPayload 描述一个键的可写信息，供前端渲染表单。
type configKeyPayload struct {
	Key     string   `json:"key"`
	Kind    string   `json:"kind"`
	Choices []string `json:"choices,omitempty"`
	// Value 是当前值（scope 0 从全局配置里取，scope 1 从工作区配置里取）。
	Value any `json:"value"`
}

// runtimeConfigPayload 是 GET /api/runtime/config 的响应。
type runtimeConfigPayload struct {
	Scope int                `json:"scope"`
	Keys  []configKeyPayload `json:"keys"`
	Error string             `json:"error,omitempty"`
}

// handleRuntimeConfig 处理配置键的读写。
//
//	GET    /api/runtime/config?scope=0|1         → 白名单键的当前值
//	PUT    /api/runtime/config {scope,key,value} → config/set
//	DELETE /api/runtime/config?scope=&key=       → config/remove
//
// 只允许白名单键。写成空串会留下 `key: ""`，下次读要额外判空；所以「清除」
// 一律走 config/remove，不用写空值代替删除。
func (a *app) handleRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, "读不到工作区："+err.Error(), http.StatusServiceUnavailable)
		return
	}
	scope, scopeErr := parseScope(r.URL.Query().Get("scope"))
	switch r.Method {
	case http.MethodGet:
		if scopeErr != nil {
			writeErr(w, scopeErr.Error(), http.StatusBadRequest)
			return
		}
		out := runtimeConfigPayload{Scope: scope, Keys: []configKeyPayload{}}
		cur, err := a.configValues(ctx, wsID, scope)
		if err != nil {
			out.Error = "读取配置失败：" + err.Error()
			writeJSON(w, out)
			return
		}
		keys := make([]string, 0, len(writableConfigKeys))
		for k := range writableConfigKeys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			kind := writableConfigKeys[k]
			out.Keys = append(out.Keys, configKeyPayload{
				Key: k, Kind: kind.Kind, Choices: kind.Choices,
				Value: lookupKey(cur, k),
			})
		}
		writeJSON(w, out)
	case http.MethodPut, http.MethodPost:
		var body struct {
			Scope *int            `json:"scope"`
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, "请求体格式错误", http.StatusBadRequest)
			return
		}
		if body.Scope != nil {
			scope = *body.Scope
		}
		key := strings.TrimSpace(body.Key)
		kind, ok := writableConfigKeys[key]
		if !ok {
			writeErr(w, "不支持写入的配置键："+key, http.StatusBadRequest)
			return
		}
		if scope != crushapi.ScopeGlobal && scope != crushapi.ScopeWorkspace {
			writeErr(w, "scope 只能是 0（全局）或 1（工作区）", http.StatusBadRequest)
			return
		}
		// data_directory 只认全局层：上游对工作区级的这个键**照收不误**（200，
		// 文件也真写进 .crush/crush.json），但启动时静默忽略。界面上于是表现成
		// 「保存成功、重启还是老目录」。与其让用户去猜，不如在这里直接拒绝。
		if key == "options.data_directory" && scope == crushapi.ScopeWorkspace {
			writeErr(w, "options.data_directory 只对全局配置生效：请切到「全局」再保存，"+
				"保存后还要在「服务」里重载引擎（或重启应用）才会用新目录。"+
				"工作区级写入会被 crush 静默忽略。", http.StatusBadRequest)
			return
		}
		value, err := normalizeConfigValue(kind, body.Value)
		if err != nil {
			writeErr(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := a.crush.SetConfigField(ctx, wsID, scope, key, value); err != nil {
			writeErr(w, "保存失败："+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"scope": scope, "key": key, "value": value})
	case http.MethodDelete:
		key := strings.TrimSpace(r.URL.Query().Get("key"))
		if _, ok := writableConfigKeys[key]; !ok {
			writeErr(w, "不支持删除的配置键："+key, http.StatusBadRequest)
			return
		}
		if scopeErr != nil {
			writeErr(w, scopeErr.Error(), http.StatusBadRequest)
			return
		}
		if err := a.crush.RemoveConfigField(ctx, wsID, scope, key); err != nil {
			writeErr(w, "删除失败："+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"scope": scope, "key": key, "removed": true})
	default:
		writeErr(w, "仅支持 GET / PUT / DELETE", http.StatusMethodNotAllowed)
	}
}

// parseScope 解析 scope 查询参数，缺省为工作区（1）。
//
// 缺省取 1 而不是 0：改全局配置会影响这台机器上所有项目，属于更「重」的动作，
// 不该是默认那一档。
func parseScope(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return crushapi.ScopeWorkspace, nil
	}
	switch raw {
	case "0":
		return crushapi.ScopeGlobal, nil
	case "1":
		return crushapi.ScopeWorkspace, nil
	}
	return 0, errInvalidScope
}

type scopeErr string

func (e scopeErr) Error() string { return string(e) }

const errInvalidScope scopeErr = "scope 只能是 0（全局）或 1（工作区）"

// configValues 读取某个 scope 下的配置树。
//
// scope 0（全局）没有独立的工作区级读法：上游 GET /v1/config 恒返回 {}，
// 所以全局值只能从工作区视角读回来的合并配置里取——它本身就包含全局层
// （crush 把全局配置合并进工作区配置）。这也是为什么界面上「全局」与
// 「工作区」两档读到的值在没被覆盖时是同一个。
//
// 【这个端点返回的是「生效值」，不是「写入值」】工作区级写入的键会被直接
// 合并生效，所以回读等于写入；但有几类键 crush 只认全局层（options.data_directory
// 就是），写进 .crush/crush.json 后启动时被静默忽略，回读于是永远显示老值。
// 界面上就表现成「保存成功但没变」。这类键在 PUT 处直接拦下（见 handleRuntimeConfig），
// 别再指望这里回读出来。
func (a *app) configValues(ctx context.Context, wsID string, scope int) (map[string]any, error) {
	cfg, err := a.crush.GetWorkspaceRawConfig(ctx, wsID)
	if err != nil {
		return nil, err
	}
	_ = scope
	return cfg, nil
}

// lookupKey 按 "options.a.b" 这种点分路径取值。取不到返回 nil。
func lookupKey(root map[string]any, key string) any {
	var cur any = root
	for _, part := range strings.Split(key, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[part]
		if !ok {
			return nil
		}
	}
	return cur
}

// normalizeConfigValue 校验并规范化用户输入。
//
// 必须在后端做：上游对类型错误与非法枚举**一律 200 并静默丢弃**，前端如果只
// 看状态码会把「没生效」显示成「已保存」。
func normalizeConfigValue(kind configKeyKind, raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, errValueMissing
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errValueMissing
	}
	switch kind.Kind {
	case "number":
		f, ok := toFloat(v)
		if !ok {
			return nil, errValueNotNumber
		}
		if f == float64(int64(f)) {
			return int64(f), nil
		}
		return f, nil
	case "bool":
		b, ok := v.(bool)
		if !ok {
			return nil, errValueNotBool
		}
		return b, nil
	default:
		s, ok := v.(string)
		if !ok {
			return nil, errValueNotString
		}
		if len(kind.Choices) > 0 {
			ok := false
			for _, c := range kind.Choices {
				if c == s {
					ok = true
					break
				}
			}
			if !ok {
				return nil, errValueNotChoice
			}
		}
		return s, nil
	}
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

type valueErr string

func (e valueErr) Error() string { return string(e) }

const (
	errValueMissing   valueErr = "缺少 value"
	errValueNotNumber valueErr = "这个键需要数字"
	errValueNotBool   valueErr = "这个键需要 true / false"
	errValueNotString valueErr = "这个键需要字符串"
	errValueNotChoice valueErr = "取值不在允许范围内"
)
