package main

import (
	"context"
	"encoding/json"
	"io"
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
		"version":            "crush-webui 0.1",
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
	return map[string]any{
		"providers":                    providers,
		"selected":                     sel,
		"permission_mode":              a.permissionMode(ctx),
		"sandbox_enabled":              false,
		"auto_compact_window":          "",
		"disable_unknown_model_window": true,
		"locale":                       "zh",
		"font_size":                    14,
		"idle_minutes":                 10,
		"max_sessions":                 8,
		"title_cadence":                "first-prompt",
		"path":                         a.statePath(),
	}
}

func (a *app) getSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	writeJSON(w, a.settingsPayload(ctx, a.readModelsView(ctx)))
}

func (a *app) putSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Providers      *[]providerPatch `json:"providers"`
		Selected       *struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Effort   string `json:"effort"`
		} `json:"selected"`
		PermissionMode *string `json:"permission_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	ctx := r.Context()

	// 提供商表是整体替换语义：前端会把「编辑后的全量数组」交上来。
	// 只有显式带上这个字段才动配置，只改 permission_mode 的请求不会误清空。
	if body.Providers != nil {
		wsID, _, err := a.workspace(ctx)
		if err != nil {
			writeErr(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		if err := a.applyProviders(ctx, wsID, *body.Providers); err != nil {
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
			if err := a.crush.UpdateAgent(ctx, wsID); err != nil {
				writeErr(w, "模型已保存，但重载模型失败："+err.Error(), http.StatusBadGateway)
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
	if r.Method == http.MethodDelete {
		a.handleWorkspaceDelete(w, r)
		return
	}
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

// handleWorkspaceDelete 从列表里隐藏一个工作区（不删磁盘目录、不动会话历史）。
func (a *app) handleWorkspaceDelete(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		writeErr(w, "缺少 path", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	found := false
	for _, h := range a.state.HiddenWorkspaces {
		if h == p {
			found = true
			break
		}
	}
	if !found {
		a.state.HiddenWorkspaces = append(a.state.HiddenWorkspaces, p)
	}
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

// handleWorkspaceRename 只改前端显示名，真实目录保持不变。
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

func toSessionInfo(s crushapi.Session, cwd, prov, mdl, mode string) map[string]any {
	state := "ready"
	if s.IsBusy {
		state = "busy"
	}
	return map[string]any{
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
		title := s.Title
		if strings.TrimSpace(title) == "" {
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
		ID             string `json:"id"`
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
		sess, err := a.crush.GetSession(ctx, wsID, body.ID)
		if err == nil {
			sess.Title = *body.Title
			if _, err := a.crush.UpdateSession(ctx, wsID, sess); err != nil {
				writeErr(w, "改名失败："+err.Error(), http.StatusInternalServerError)
				return
			}
			a.hub.broadcastSys("conversation.title", map[string]string{"id": body.ID, "title": *body.Title})
		}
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
