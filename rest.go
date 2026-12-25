package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ccrush/internal/crushapi"
)

var startedAt = time.Now()

// ccrushVersion is the release tag injected at build time via -ldflags
// "-X main.ccrushVersion=v0.1.33". Fallback matches our tag scheme so a plain
// `go build` still reports a meaningful version in the About page.
var ccrushVersion = "v0.1.33"

func versionString() string {
	return strings.TrimSpace(ccrushVersion)
}

// ---- 基础 ----

func (a *app) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true})
}

func (a *app) handleInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, wsPath, wsErr := a.workspace(ctx)
	root := wsPath
	if root == "" {
		home, _ := os.UserHomeDir()
		root = home
	}
	info := map[string]any{
		"version":            "crush-webui " + versionString(),
		"base_url":           "",
		"claude_bin":         "crush",
		"claude_version":     "crush",
		"projects_root":      filepath.Dir(root),
		"data_dir":           a.data,
		"claude_home":        a.data,
		"settings_file":      a.statePath(),
		"workspaces_file":    "",
		"conversations_file": "",
		"current_workspace":  root,
		"auth_required":      !a.auth.disabled && !a.auth.check(r),
		"auth_mode":          authMode(a),
		"channel":            "tcp",
		"tcp_listening":      true,
		"frontend":           true,
		"max_sessions":       8,
		"started_at":         startedAt.UTC().Format(time.RFC3339),
		"claude_installed":   true,
		"runtime":            "crush",
	}
	if wsErr != nil {
		info["crush_error"] = wsErr.Error()
	}
	writeJSON(w, info)
}

func authMode(a *app) string {
	if a.auth.disabled {
		return "none"
	}
	return "password"
}

func (a *app) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	if a.auth.disabled {
		writeJSON(w, map[string]any{"token": a.auth.grant()})
		return
	}
	if body.Password != a.state.Password {
		writeErr(w, "密码不正确", http.StatusUnauthorized)
		return
	}
	tok := a.auth.grant()
	writeJSON(w, map[string]any{"token": tok, "expires_at": time.Now().Add(tokenTTL).UTC().Format(time.RFC3339)})
}

func (a *app) handleLogout(w http.ResponseWriter, r *http.Request) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		a.auth.revoke(strings.TrimPrefix(h, "Bearer "))
	}
	writeJSON(w, map[string]any{"ok": true})
}

// ---- 设置 ----

func (a *app) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.getSettings(w, r)
	case http.MethodPut, http.MethodPost:
		a.putSettings(w, r)
	default:
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *app) settingsPayload(ctx context.Context, mean *modelsView) map[string]any {
	// 配置读不到时（crush server 没起来 / 工作区还没挂载）也要给出一份结构
	// 完整的空壳：前端只在 providers 为空时降级成「还没添加模型」，字段缺失
	// 会让 normalizeSettings 走的兜底分支散在十几处。
	providers := []llmProvider{}
	if mean != nil {
		providers = mean.providers
	}
	sel := map[string]string{"provider": "", "model": "", "effort": ""}
	if mean != nil {
		sel["provider"] = mean.selectedProvider
		sel["model"] = mean.selectedModel
	}
	// 这三项是 ccrush 自己的界面偏好（crush 没有对应配置），存在 state.json。
	// 早先这里返回常量，PUT 上来的值被静默丢掉、回读又变回默认——用户看到的
	// 就是「语言/字号/标题节奏保存不上」。
	a.mu.Lock()
	locale, fontSize, cadence := a.state.Locale, a.state.FontSize, a.state.TitleCadence
	a.mu.Unlock()
	if locale == "" {
		locale = "zh"
	}
	if fontSize <= 0 {
		fontSize = 15
	}
	if cadence == "" {
		cadence = "first-prompt"
	}
	return map[string]any{
		"providers":                    providers,
		"selected":                     sel,
		"permission_mode":              a.permissionMode(ctx),
		"sandbox_enabled":              false,
		"auto_compact_window":          "",
		"disable_unknown_model_window": true,
		"locale":                       locale,
		"font_size":                    fontSize,
		"idle_minutes":                 10,
		"max_sessions":                 8,
		"title_cadence":                cadence,
		"path":                         a.statePath(),
	}
}

func (a *app) getSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	writeJSON(w, a.settingsPayload(ctx, a.readModelsView(ctx)))
}

func (a *app) putSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Providers *[]providerPatch `json:"providers"`
		Selected  *struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Effort   string `json:"effort"`
		} `json:"selected"`
		PermissionMode *string `json:"permission_mode"`
		// 界面偏好三项（通用页）：crush 没有对应配置，落 ccrush 自己的 state.json。
		Locale       *string `json:"locale"`
		FontSize     *int    `json:"font_size"`
		TitleCadence *string `json:"title_cadence"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	ctx := r.Context()

	// 界面偏好先落盘：它们与 crush 无关，不能因为后面 provider/model 那一段
	// 报错就整条请求一起丢掉（那会让「改语言」莫名其妙失败）。
	prefsChanged := false
	a.mu.Lock()
	if body.Locale != nil {
		if v := strings.TrimSpace(*body.Locale); v == "zh" || v == "en" {
			a.state.Locale = v
			prefsChanged = true
		}
	}
	if body.FontSize != nil {
		// 与前端 clampFont 同口径：12–20。越界的值一律折进区间，而不是拒绝。
		size := *body.FontSize
		if size < 12 {
			size = 12
		}
		if size > 20 {
			size = 20
		}
		a.state.FontSize = size
		prefsChanged = true
	}
	if body.TitleCadence != nil {
		if v := strings.TrimSpace(*body.TitleCadence); v == "first-prompt" || v == "every-prompt" {
			a.state.TitleCadence = v
			prefsChanged = true
		}
	}
	a.mu.Unlock()
	if prefsChanged {
		a.saveState()
	}

	// 提供商表是整体替换语义：前端会把「编辑后的全量数组」交上来。
	// 只有显式带上这个字段才动配置，只改 permission_mode 的请求不会误清空。
	if body.Providers != nil {
		wsID, _, err := a.workspace(ctx)
		if err != nil {
			writeErr(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		if err := a.redoApplyProviders(ctx, wsID, *body.Providers); err != nil {
			writeErr(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if body.Selected != nil && body.Selected.Model != "" {
		wsID, _, err := a.workspace(ctx)
		if err == nil {
			prov := body.Selected.Provider
			if prov == "" {
				prov = a.providerOf(ctx, body.Selected.Model)
			}
			_ = a.crush.SetModel(ctx, wsID, "large", crushapi.ScopeWorkspace,
				crushapi.SelectedModelInfo{Provider: prov, Model: body.Selected.Model})
			// 必须紧跟一次 agent 重载：config/model 只改配置，coordinator 手里的
			// 模型实例建好就不再重建。少了这一步 GET /agent 会一直报旧模型，
			// 直到下一轮 run 或 server 重启——输入框切了模型、发出去还是老模型。
			// 全新工作区还没有 agent，ensureAgentApplied 会先 init 再重载。
			if err := a.ensureAgentApplied(ctx, wsID, "重载模型"); err != nil {
				writeErr(w, "模型已保存，但"+err.Error(), http.StatusBadGateway)
				return
			}
			a.mu.Lock()
			a.state.SelectedProv, a.state.SelectedModel = prov, body.Selected.Model
			a.mu.Unlock()
			a.saveState()
		}
	}
	if body.PermissionMode != nil {
		_ = a.setPermissionMode(ctx, *body.PermissionMode)
	}
	// 保存后回全量设置：前端 saveSettings 拿它直接顶掉 store.settings，
	// 不回全量的话新加的 provider 要等下一次刷新才出现。
	writeJSON(w, a.settingsPayload(ctx, a.readModelsView(ctx)))
}

// ---- 工作区 ----

// workspacePayload 返回前端 WorkspacesPayload 需要的三件事：可见工作区、当前
// 工作区、根目录。crush 没有「工作区重命名/移除」的概念，显示名与隐藏表存在
// ccrush 自己的 state.json 里（纯视图层，不动真实目录、不影响会话历史）。
func (a *app) workspacePayload(ctx context.Context) (map[string]any, error) {
	list, err := a.crush.ListWorkspaces(ctx)
	if err != nil {
		return nil, err
	}

	// 只读列表：不在读路径上补 re-claim。整表认领只在启动、服务面板
	// start/reload、添加新工作区三个时刻做，避免前端/客户端周期性刷新时
	// 把一次性的启动动作变成永久后台写（实测每分钟一条 re-claim 完成）。

	a.mu.Lock()
	hidden := make(map[string]bool, len(a.state.HiddenWorkspaces))
	for _, p := range a.state.HiddenWorkspaces {
		hidden[p] = true
	}
	want := a.state.WorkspacePath
	names := a.state.WorkspaceNames
	a.mu.Unlock()

	visible := make([]crushapi.Workspace, 0, len(list))
	for _, ws := range list {
		if !hidden[ws.Path] {
			visible = append(visible, ws)
		}
	}
	items := make([]map[string]any, 0, len(visible))
	for _, ws := range visible {
		name := filepath.Base(ws.Path)
		if custom := names[ws.Path]; custom != "" {
			name = custom
		}
		items = append(items, map[string]any{
			"path":      ws.Path,
			"name":      name,
			"last_used": time.Now().UTC().Format(time.RFC3339),
			"exists":    true,
		})
	}

	cur := ""
	for _, ws := range visible {
		if ws.Path == want {
			cur = want
			break
		}
	}
	if cur == "" && len(visible) > 0 {
		cur = firstRealWorkspace(visible).Path
	}
	root := cur
	if root == "" {
		home, _ := os.UserHomeDir()
		root = home
	}
	return map[string]any{"workspaces": items, "current": cur, "root": root}, nil
}

func (a *app) handleWorkspaces(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		a.handleWorkspaceDelete(w, r)
		return
	case http.MethodPost:
		a.handleWorkspaceAdd(w, r)
		return
	}
	p, err := a.workspacePayload(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, p)
}

// handleWorkspaceAdd 登记一个新工作区（前端「添加授权目录」的提交动作）。
//
// crush 的工作区注册项是「客户端持有」的：`--cwd` 不会自动认领，crush 重启后
// 注册表就空了，必须由某个客户端显式 `POST /v1/workspaces` 重新 claim。所以
// 「添加一个目录」唯一的做法就是当场 claim 下来，并把它记进 state.json 的
// AuthorizedDirs--重启后由 ccrush 拿这份清单逐条重登（见 workspace_claim.go）。
//
// claim 按 path 幂等：重复添加同一个目录拿到的是同一个 workspace id，安全。
func (a *app) handleWorkspaceAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		// KeepCurrent 让「登记」与「切过去」分开：侧栏的「添加授权目录」是加完就进
		// 那个目录（切换是对的），而设置页授权的语义只是「把这个目录授权给应用」，
		// 不该把用户正在看的对话换掉。
		KeepCurrent bool `json:"keep_current"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, "请求体解析失败："+err.Error(), http.StatusBadRequest)
		return
	}
	path := filepath.Clean(strings.TrimSpace(body.Path))
	if !filepath.IsAbs(path) {
		writeErr(w, "path 必须是绝对路径", http.StatusBadRequest)
		return
	}
	// 目录必须真实存在且是目录：claim 一个不存在的路径会让 crush 建出空工作区，
	// 后续所有会话都在一个不存在的 cwd 里跑。
	st, err := os.Stat(path)
	if err != nil {
		writeErr(w, "目录不存在或不可访问："+err.Error(), http.StatusBadRequest)
		return
	}
	if !st.IsDir() {
		writeErr(w, "不是目录："+path, http.StatusBadRequest)
		return
	}
	if _, err := a.crush.CreateWorkspace(r.Context(), path, claimClientID); err != nil {
		// 最常见的失败是权限：crush 会在目标目录下建自己的 `.crush` 数据目录，
		// 应用用户写不进这个目录时系统直接拒掉，原样透传就是一串英文 mkdir 报错
		// （用户只看到「添加授权目录失败」）。这种情况给出可操作的话。
		if checkWritable(path) != nil {
			writeErr(w, "这个目录应用用户不可写，不能作为工作区：请先由飞牛授权该目录（或选一个应用可写的子目录，例如 deepseek 下的目录）", http.StatusBadRequest)
			return
		}
		writeErr(w, "添加工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	// claim 成功才记进授权清单：这份清单是「crush 重启后要重新 claim 谁」的
	// 唯一依据，多记一个不存在的目录只会让重启时多一条失败日志。
	a.rememberAuthorizedDir(path)

	a.mu.Lock()
	// 之前被「移除」隐藏过的话要解除：用户是明确要它回来的。
	if len(a.state.HiddenWorkspaces) > 0 {
		kept := a.state.HiddenWorkspaces[:0]
		for _, h := range a.state.HiddenWorkspaces {
			if filepath.Clean(h) != path {
				kept = append(kept, h)
			}
		}
		a.state.HiddenWorkspaces = kept
	}
	// 添加即切到它：与前端「加完就进这个目录」的交互一致。设置页授权用
	// keep_current 明确表示不要切（用户在那里授权，不是在那里开对话）。
	if !body.KeepCurrent {
		a.state.WorkspacePath = path
		a.wsAt = time.Time{}
	}
	a.mu.Unlock()
	a.saveState()

	p, err := a.workspacePayload(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, p)
}

// handleWorkspaceCurrent 前端切工作区：把目标 path 记为当前工作区。
// workspace() 每次按 path 重新解析 id，所以这里只要改 state、清掉进程内缓存即可。
func (a *app) handleWorkspaceCurrent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.Path == "" {
		writeErr(w, "缺少 path", http.StatusBadRequest)
		return
	}
	list, err := a.crush.ListWorkspaces(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	found := false
	for _, ws := range list {
		if ws.Path == body.Path {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, "工作区不存在："+body.Path, http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	a.state.WorkspacePath = body.Path
	a.wsAt = time.Time{}
	a.mu.Unlock()
	a.saveState()

	p, err := a.workspacePayload(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, p)
}

// handleWorkspaceDelete 撤销一个工作区：从 crush 注册表里取消认领。
//
// 早先只把它塞进 HiddenWorkspaces「隐藏」，但隐藏挡的只是这个界面——
// 对 crush 来说那个工作区照样是被认领的，agent 仍然能读写它。也就是说
// 界面上写着「已移除」，实际授权还在。所以这里真的取消认领，与
// 「设置 → 目录」的撤销走同一条路（`/api/dirs/remove`）。
//
// 反过来是安全的：撤销只动内存注册表，不删磁盘目录、不删会话转录
// （`<path>/.crush/crush.db`），重新「添加」即恢复。
func (a *app) handleWorkspaceDelete(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		writeErr(w, "缺少 path", http.StatusBadRequest)
		return
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		writeErr(w, "path 必须是绝对路径", http.StatusBadRequest)
		return
	}
	// 应用自己的目录不能撤销：撤了等于让运行中的进程读不到自己的二进制。
	if guard, blocked := a.protectedConflict(p); blocked {
		writeErr(w, "这是应用自己的目录（"+guard+"），不能撤销授权", http.StatusBadRequest)
		return
	}

	list, err := a.crush.ListWorkspaces(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	target := ""
	for _, ws := range list {
		if filepath.Clean(ws.Path) == p {
			target = ws.ID
			break
		}
	}
	if target != "" {
		if err := a.crush.RemoveWorkspace(r.Context(), target, claimClientID); err != nil {
			writeErr(w, "撤销授权失败："+err.Error(), http.StatusBadGateway)
			return
		}
		// 复核：crush 的工作区是**按客户端持有**的，别的客户端（crush TUI、
		// 别的 Web UI、harness 后台）认领的工作区，本进程用固定 client_id 删除
		// 会被静默忽略——返回 200，实际还在。不复核的话界面表现为「点了删除没反应」。
		// 复核后仍在的，退化为隐藏：本进程确实无权注销它，但至少让它从本界面消失。
		if a.workspaceStillPresent(r.Context(), target) {
			a.hideWorkspacePath(p)
			log.Printf("工作区 %s 由其他客户端持有，删除无效，已改为从本界面隐藏", p)
		}
	} else {
		// 注册表里本来就没有它：仍然记一笔隐藏，免得旧版本留下的隐藏项又冒出来。
		a.hideWorkspacePath(p)
	}
	// 无论它在不在 crush 注册表里，都要从授权清单里去掉：清单决定「重启后
	// 重新 claim 谁」，留着它就等于让「移除」在下次重启时被撤销。
	a.forgetAuthorizedDir(p)

	a.mu.Lock()
	if a.state.WorkspacePath == p {
		a.state.WorkspacePath = ""
	}
	a.wsAt = time.Time{}
	a.mu.Unlock()
	a.saveState()

	payload, err := a.workspacePayload(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, payload)
}

// workspaceStillPresent 报告某个 workspace id 是否仍在引擎的注册表里。
// 用于删除后复核：crush 对「非持有者」的 DELETE 会静默忽略（200 但没删），
// 只有再查一次才知道到底删掉没有。
func (a *app) workspaceStillPresent(ctx context.Context, wsID string) bool {
	list, err := a.crush.ListWorkspaces(ctx)
	if err != nil {
		return false // 取不到就当作已删除，不额外折腾用户
	}
	for _, ws := range list {
		if ws.ID == wsID {
			return true
		}
	}
	return false
}

// hideWorkspacePath 把一个 path 记进隐藏名单（幂等）。
// 用在「本进程无权真正注销它，但要让界面不再显示」的场合。
func (a *app) hideWorkspacePath(p string) {
	p = filepath.Clean(p)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, h := range a.state.HiddenWorkspaces {
		if filepath.Clean(h) == p {
			return
		}
	}
	a.state.HiddenWorkspaces = append(a.state.HiddenWorkspaces, p)
}
func (a *app) handleWorkspaceRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.Path == "" {
		writeErr(w, "缺少 path", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	if a.state.WorkspaceNames == nil {
		a.state.WorkspaceNames = map[string]string{}
	}
	if strings.TrimSpace(body.Name) == "" {
		delete(a.state.WorkspaceNames, body.Path)
	} else {
		a.state.WorkspaceNames[body.Path] = strings.TrimSpace(body.Name)
	}
	a.mu.Unlock()
	a.saveState()

	payload, err := a.workspacePayload(r.Context())
	if err != nil {
		writeErr(w, "读取工作区失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, payload)
}

// ---- 会话 ----

// placeholderTitles 是 crush 新建会话时写进数据库的占位标题。crush 的自动
// 命名（内部 titleagent）不一定会跑成功，失败时就永远留着这串占位符，所以
// 它必须当成「没有标题」处理，否则 deriveTitle 永远轮不到，侧栏整片都显示
// Untitled Session。比对前会折叠空白并转小写，容忍大小写/空格差异。
var placeholderTitles = []string{"untitled session", "untitled", "未命名会话", "未命名"}

// hasUsableTitle 判断 crush 给的标题是否是真的标题。
func hasUsableTitle(title string) bool {
	t := strings.ToLower(strings.Join(strings.Fields(title), " "))
	if t == "" {
		return false
	}
	for _, p := range placeholderTitles {
		if t == p {
			return false
		}
	}
	return true
}

func toSessionInfo(s crushapi.Session, cwd, prov, mdl, mode string) map[string]any {
	state := "ready"
	if s.IsBusy {
		state = "busy"
	}
	// title 只在真有内容时给，占位标题直接省略：前端 conversationTitle 会
	// 退回首条用户消息，比把占位符摆到侧栏更有用。
	out := map[string]any{
		"id":              s.ID,
		"cwd":             cwd,
		"state":           state,
		"provider":        prov,
		"model":           mdl,
		"mode":            "standard",
		"permission_mode": mode,
		"created_at":      msgTimestamp(s.CreatedAt),
		"last_active":     msgTimestamp(s.UpdatedAt),
	}
	if hasUsableTitle(s.Title) {
		out["title"] = s.Title
	}
	return out
}

func (a *app) handleSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, wsPath, err := a.workspace(ctx)
	if err != nil {
		writeJSON(w, map[string]any{"sessions": []any{}})
		return
	}
	list, err := a.crush.ListSessions(ctx, wsID)
	if err != nil {
		writeJSON(w, map[string]any{"sessions": []any{}})
		return
	}
	prov, mdl := a.selectedModel(ctx)
	mode := a.permissionMode(ctx)
	out := make([]map[string]any, 0, len(list))
	for _, s := range list {
		out = append(out, toSessionInfo(s, wsPath, prov, mdl, mode))
	}
	writeJSON(w, map[string]any{"sessions": out})
}

func (a *app) handleSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, wsPath, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	switch r.Method {
	case http.MethodPost:
		var body struct {
			Cwd      string `json:"cwd"`
			Resume   string `json:"resume"`
			Mode     string `json:"mode"`
			Provider string `json:"provider"`
			Model    string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Resume != "" {
			sess, err := a.crush.GetSession(ctx, wsID, body.Resume)
			if err != nil {
				writeErr(w, "恢复会话失败："+err.Error(), http.StatusConflict)
				return
			}
			prov, mdl := a.selectedModel(ctx)
			writeJSON(w, toSessionInfo(sess, wsPath, prov, mdl, a.permissionMode(ctx)))
			return
		}
		sess, err := a.crush.CreateSession(ctx, wsID, "")
		if err != nil {
			writeErr(w, "新建会话失败："+err.Error(), http.StatusConflict)
			return
		}
		prov, mdl := a.selectedModel(ctx)
		a.hub.broadcastSys("conversations.changed", nil)
		writeJSON(w, toSessionInfo(sess, wsPath, prov, mdl, a.permissionMode(ctx)))
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			writeErr(w, "缺少 id", http.StatusBadRequest)
			return
		}
		// 这是「结束进程」而不是「删除会话」：只取消正在跑的一轮，转录必须保留。
		// 前端的「删除对话」走的是 DELETE /api/conversations?id=，两条路径不能混。
		if err := a.crush.CancelSession(ctx, wsID, id); err != nil {
			writeErr(w, "结束进程失败："+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id})
	default:
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ---- 对话（= crush session） ----

func (a *app) handleConversations(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.listConversations(w, r)
	case http.MethodPatch, http.MethodPost:
		a.patchConversation(w, r)
	case http.MethodDelete:
		a.deleteConversation(w, r)
	default:
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *app) listConversations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, wsPath, err := a.workspace(ctx)
	if err != nil {
		writeJSON(w, map[string]any{"conversations": []any{}})
		return
	}
	list, err := a.crush.ListSessions(ctx, wsID)
	if err != nil {
		writeJSON(w, map[string]any{"conversations": []any{}})
		return
	}
	prov, mdl := a.selectedModel(ctx)
	mode := a.permissionMode(ctx)
	a.mu.Lock()
	pinned := a.state.PinnedSessions
	archived := a.state.ArchivedSessions
	a.mu.Unlock()
	out := make([]map[string]any, 0, len(list))
	for _, s := range list {
		// crush 的自动命名失败时会留下 "Untitled Session" 占位符，不能只判
		// 空串：那样 deriveTitle 永远轮不到，侧栏就整片 Untitled Session。
		title := s.Title
		if !hasUsableTitle(title) {
			title = a.deriveTitle(ctx, wsID, s.ID)
		}
		state := "ready"
		if s.IsBusy {
			state = "busy"
		}
		arch := archived[s.ID]
		out = append(out, map[string]any{
			"id":              s.ID,
			"cwd":             wsPath,
			"title":           title,
			"created_at":      msgTimestamp(s.CreatedAt),
			"last_active":     msgTimestamp(s.UpdatedAt),
			"last_message_at": msgTimestamp(s.UpdatedAt),
			"messages":        s.MessageCount,
			"archived":        arch,
			"pinned":          pinned[s.ID],
			"live":            !arch,
			"state":           state,
			"provider":        prov,
			"model":           mdl,
			"mode":            "standard",
			"permission_mode": mode,
			"cost":            s.Cost,
		})
	}
	// 按 last_message_at 降序（crush 的 UpdatedAt 已是「最近活动」）
	sort.SliceStable(out, func(i, j int) bool {
		return out[i]["last_message_at"].(string) > out[j]["last_message_at"].(string)
	})
	writeJSON(w, map[string]any{"conversations": out})
}

// deriveTitle 用第一条用户消息的前几十个字补标题（crush 会话常为空标题）。
func (a *app) deriveTitle(ctx context.Context, wsID, sid string) string {
	msgs, err := a.crush.GetSessionMessages(ctx, wsID, sid)
	if err != nil {
		return ""
	}
	sortMessages(msgs)
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		t := strings.TrimSpace(messageText(m))
		if t == "" {
			continue
		}
		r := []rune(strings.ReplaceAll(t, "\n", " "))
		if len(r) > 32 {
			return string(r[:32]) + "…"
		}
		return string(r)
	}
	return ""
}

func (a *app) patchConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID             string  `json:"id"`
		Title          *string `json:"title,omitempty"`
		Archived       *bool   `json:"archived,omitempty"`
		Pinned         *bool   `json:"pinned,omitempty"`
		Touch          bool    `json:"touch,omitempty"`
		Provider       *string `json:"provider,omitempty"`
		Model          *string `json:"model,omitempty"`
		PermissionMode *string `json:"permission_mode,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	if body.Title != nil {
		if _, err := a.crush.UpdateSession(ctx, wsID, crushapi.Session{
			ID:    body.ID,
			Title: *body.Title,
		}); err != nil {
			writeErr(w, "改名失败："+err.Error(), http.StatusInternalServerError)
			return
		}
		a.hub.broadcastSys("conversation.title", map[string]string{"id": body.ID, "title": *body.Title})
	}
	if body.Pinned != nil || body.Archived != nil {
		a.mu.Lock()
		if body.Pinned != nil {
			if a.state.PinnedSessions == nil {
				a.state.PinnedSessions = map[string]bool{}
			}
			if *body.Pinned {
				a.state.PinnedSessions[body.ID] = true
			} else {
				delete(a.state.PinnedSessions, body.ID)
			}
		}
		if body.Archived != nil {
			if a.state.ArchivedSessions == nil {
				a.state.ArchivedSessions = map[string]bool{}
			}
			if *body.Archived {
				a.state.ArchivedSessions[body.ID] = true
			} else {
				delete(a.state.ArchivedSessions, body.ID)
			}
		}
		a.mu.Unlock()
		a.saveState()
		a.hub.broadcastSys("conversations.changed", nil)
	}
	if body.Model != nil && *body.Model != "" {
		prov := ""
		if body.Provider != nil {
			prov = *body.Provider
		}
		if prov == "" {
			prov = a.providerOf(ctx, *body.Model)
		}
		_ = a.crush.SetModel(ctx, wsID, "large", crushapi.ScopeWorkspace,
			crushapi.SelectedModelInfo{Provider: prov, Model: *body.Model})
	}
	if body.PermissionMode != nil {
		_ = a.setPermissionMode(ctx, *body.PermissionMode)
		a.hub.broadcastSys("conversation.mode", map[string]string{"id": body.ID, "permission_mode": *body.PermissionMode})
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (a *app) deleteConversation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, "缺少 id", http.StatusBadRequest)
		return
	}
	if err := a.crush.DeleteSession(ctx, wsID, id); err != nil {
		writeErr(w, "删除失败："+err.Error(), http.StatusInternalServerError)
		return
	}
	a.hub.broadcastSys("conversations.changed", nil)
	writeJSON(w, map[string]any{"ok": true})
}

// ---- 转录 ----

func (a *app) handleTranscript(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, "缺少 id", http.StatusBadRequest)
		return
	}
	wsID, wsPath, err := a.workspace(ctx)
	if err != nil {
		writeJSON(w, map[string]any{"id": id, "lines": []any{}})
		return
	}
	msgs, err := a.crush.GetSessionMessages(ctx, wsID, id)
	if err != nil {
		writeJSON(w, map[string]any{"id": id, "lines": []any{}})
		return
	}
	sortMessages(msgs)
	lines := make([]any, 0, len(msgs))
	for i, m := range msgs {
		if line, ok := claudeLine(m, id, wsPath); ok {
			lines = append(lines, line)
		}
		_ = i
	}
	writeJSON(w, map[string]any{"id": id, "cwd": wsPath, "lines": lines})
}

// ---- 文件系统（右栏文件树） ----

func (a *app) workspaceRoot(w http.ResponseWriter, r *http.Request) (string, bool) {
	_, root, err := a.workspace(r.Context())
	if err != nil || root == "" {
		writeErr(w, nzStr(err), http.StatusServiceUnavailable)
		return "", false
	}
	return root, true
}

func nzStr(err error) string {
	if err == nil {
		return "workspace 未就绪"
	}
	return err.Error()
}

// safeJoin 把相对路径限制在 root 之下（拒绝 ../ 逃逸）。
func safeJoin(root, rel string) (string, bool) {
	rel = strings.TrimPrefix(rel, "/")
	full := filepath.Join(root, filepath.FromSlash(rel))
	cleanRoot := filepath.Clean(root)
	if full != cleanRoot && !strings.HasPrefix(full, cleanRoot+string(filepath.Separator)) {
		return "", false
	}
	return full, true
}

func (a *app) handleFsTree(w http.ResponseWriter, r *http.Request) {
	root, ok := a.workspaceRoot(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	full, ok := safeJoin(root, rel)
	if !ok {
		writeErr(w, "路径越界", http.StatusForbidden)
		return
	}
	ents, err := os.ReadDir(full)
	if err != nil {
		writeErr(w, "读取目录失败："+err.Error(), http.StatusNotFound)
		return
	}
	hidden := r.URL.Query().Get("hidden") == "1" || r.URL.Query().Get("hidden") == "true"
	type entry struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Type string `json:"type"`
		Size int64  `json:"size,omitempty"`
	}
	out := make([]entry, 0, len(ents))
	for _, e := range ents {
		name := e.Name()
		if !hidden && strings.HasPrefix(name, ".") {
			continue
		}
		kind := "other"
		var size int64
		if e.IsDir() {
			kind = "dir"
		} else if info, err := e.Info(); err == nil {
			kind = "file"
			size = info.Size()
		}
		p := path.Join(rel, name)
		out = append(out, entry{Name: name, Path: p, Type: kind, Size: size})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Type == "dir") != (out[j].Type == "dir") {
			return out[i].Type == "dir"
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, map[string]any{"root": root, "path": rel, "entries": out, "truncated": false})
}

func (a *app) handleFsFile(w http.ResponseWriter, r *http.Request) {
	root, ok := a.workspaceRoot(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	full, ok := safeJoin(root, rel)
	if !ok {
		writeErr(w, "路径越界", http.StatusForbidden)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, "打开文件失败："+err.Error(), http.StatusNotFound)
		return
	}
	defer f.Close()
	const maxPreview = 1 << 20
	buf := make([]byte, maxPreview)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		writeErr(w, "读取文件失败："+err.Error(), http.StatusInternalServerError)
		return
	}
	buf = buf[:n]
	binary := false
	for _, b := range buf {
		if b == 0 {
			binary = true
			break
		}
	}
	info, _ := f.Stat()
	var size int64
	if info != nil {
		size = info.Size()
	}
	content := ""
	if !binary {
		content = string(buf)
	}
	writeJSON(w, map[string]any{
		"path":      rel,
		"size":      size,
		"binary":    binary,
		"truncated": size > maxPreview,
		"content":   content,
	})
}

func (a *app) handleFsStat(w http.ResponseWriter, r *http.Request) {
	root, ok := a.workspaceRoot(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeErr(w, "缺少 path", http.StatusBadRequest)
		return
	}
	full, ok := safeJoin(root, rel)
	if !ok {
		writeErr(w, "路径越界", http.StatusForbidden)
		return
	}
	st, err := os.Stat(full)
	if err != nil {
		writeErr(w, "文件不存在", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{
		"path":  rel,
		"dir":   st.IsDir(),
		"size":  st.Size(),
		"mtime": st.ModTime().Unix(),
	})
}
