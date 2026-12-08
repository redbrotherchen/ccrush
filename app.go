package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ccrush/internal/crushapi"
)

// modelEntry 是一个可选模型（provider + model）。
type modelEntry struct {
	Provider     string
	ProviderName string
	ID           string
	Name         string
	ContextWidth int64
}

// workspace 返回 crush 侧当前挂载的 workspace。
//
// crush server 的 workspace 是「客户端连上来才挂载」的：如果 18730 上的
// server 里还没有任何 workspace，这里会返回错误，前端会看到空列表。
//
// 关键坑：**crush server 每次重启都会按 path 重新生成 workspace id**（同一个
// 目录，id 全变）。任何「记住 id」的缓存都会在重启后失效，表现为
// `404 workspace not found`——而工作区数据（会话、消息）其实都还在。
// 所以这里以 **path 为锚点**：把上次用的 path 持久化到 state.json，每次需要
// 时在 server 的列表里按 path 找回最新 id；path 找不到才回落列表第一个。
// 每次调用都拉一次列表（本机 HTTP，毫秒级），换取 id 永远最新。
func (a *app) workspace(ctx context.Context) (string, string, error) {
	list, err := a.crush.ListWorkspaces(ctx)
	if err != nil {
		return "", "", err
	}
	if len(list) == 0 {
		return "", "", fmt.Errorf("crush server 里还没有 workspace：请在有项目的目录里跑一次 crush TUI（会挂载工作区）")
	}

	a.mu.Lock()
	cands := []string{a.preferPath, a.state.WorkspacePath, a.wsPath}
	a.mu.Unlock()

	ws, ok := pickWorkspace(list, cands)
	if !ok {
		ws = firstRealWorkspace(list)
	}

	a.mu.Lock()
	a.wsID, a.wsPath, a.wsAt = ws.ID, ws.Path, time.Now()
	changed := a.state.WorkspacePath != ws.Path
	if changed {
		a.state.WorkspacePath = ws.Path
	}
	a.mu.Unlock()

	if changed {
		a.saveState()
	}
	return ws.ID, ws.Path, nil
}

// pickWorkspace 按优先级在列表里找 path 完全相等的工作区。
// 候选依次是：-workspace 启动参数 → 上次记录的 path → 进程内缓存。
func pickWorkspace(list []crushapi.Workspace, cands []string) (crushapi.Workspace, bool) {
	for _, want := range cands {
		if want == "" {
			continue
		}
		for _, w := range list {
			if w.Path == want {
				return w, true
			}
		}
	}
	return crushapi.Workspace{}, false
}

// firstRealWorkspace 跳过 /tmp、/var/tmp 这类临时目录，避免绑到测试用的
// 工作区（之前默认取列表第一个，经常是 /tmp/xxx，导致页面看的是空目录）。
func firstRealWorkspace(list []crushapi.Workspace) crushapi.Workspace {
	for _, w := range list {
		if strings.HasPrefix(w.Path, "/tmp") || strings.HasPrefix(w.Path, "/var/tmp") {
			continue
		}
		return w
	}
	return list[0]
}

// models 拉取 provider 与模型目录（前端模型菜单的唯一数据源）。
func (a *app) models(ctx context.Context) ([]modelEntry, error) {
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		return nil, err
	}
	var out []modelEntry
	// 正常路径：crush server 的 provider 目录。
	if provs, err := a.crush.GetProviders(ctx, wsID); err == nil {
		for _, p := range provs {
			for _, m := range p.Models {
				out = append(out, modelEntry{
					Provider:     p.ID,
					ProviderName: p.Name,
					ID:           m.ID,
					Name:         m.Name,
					ContextWidth: m.ContextWindow,
				})
			}
		}
	}
	// 兜底：v0.104.0 在「default-providers=false + 只有一个自定义 provider」
	// 时 /providers 会返回 null（实测），此时菜单会空。退化成只报出 agent
	// 正在使用的模型——和 crush-web 的模型选择器口径一致，保证至少一项可选。
	if len(out) == 0 {
		if info, err := a.crush.GetAgentInfo(ctx, wsID); err == nil && info.ModelCfg.Model != "" {
			name := info.Model.Name
			if name == "" {
				name = info.ModelCfg.Model
			}
			prov := info.ModelCfg.Provider
			out = append(out, modelEntry{
				Provider:     prov,
				ProviderName: prov,
				ID:           info.ModelCfg.Model,
				Name:         name,
				ContextWidth: info.Model.ContextWindow,
			})
		}
	}
	return out, nil
}

// selectedModel 返回当前选择（crush 事实优先，其次本地记录）。
func (a *app) selectedModel(ctx context.Context) (prov, model string) {
	wsID, _, err := a.workspace(ctx)
	if err == nil {
		if info, err := a.crush.GetAgentInfo(ctx, wsID); err == nil {
			if info.ModelCfg.Model != "" {
				return info.ModelCfg.Provider, info.ModelCfg.Model
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.SelectedProv, a.state.SelectedModel
}

// providerOf 反查模型所属 provider（WS model 命令只带模型名）。
func (a *app) providerOf(ctx context.Context, model string) string {
	if ms, err := a.models(ctx); err == nil {
		for _, m := range ms {
			if m.ID == model {
				return m.Provider
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.SelectedProv != "" {
		return a.state.SelectedProv
	}
	return ""
}

// modelLabel 生成展示名。
func modelLabel(m modelEntry) string {
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

// permissionMode 返回前端可见的权限档位（claude 语义 ↔ crush skip 布尔）。
func (a *app) permissionMode(ctx context.Context) string {
	wsID, _, err := a.workspace(ctx)
	if err == nil {
		if skip, err := a.crush.GetPermissionsSkip(ctx, wsID); err == nil {
			if skip {
				return "bypassPermissions"
			}
			return "default"
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.PermissionMode == "" {
		return "default"
	}
	return a.state.PermissionMode
}

// setPermissionMode 把前端的档位映射到 crush：只有 bypassPermissions 等价
// 于 skip=true，其余一律退回询问模式（crush 没有 acceptEdits/plan 中间档）。
func (a *app) setPermissionMode(ctx context.Context, mode string) error {
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		return err
	}
	skip := strings.EqualFold(mode, "bypassPermissions")
	if err := a.crush.SetPermissionsSkip(ctx, wsID, skip); err != nil {
		return err
	}
	a.mu.Lock()
	if skip {
		a.state.PermissionMode = "bypassPermissions"
	} else {
		a.state.PermissionMode = "default"
	}
	a.mu.Unlock()
	a.saveState()
	return nil
}
