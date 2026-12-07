package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// modelEntry 是一个可选模型（provider + model）。
type modelEntry struct {
	Provider     string
	ProviderName string
	ID           string
	Name         string
	ContextWidth int64
}

// workspace 返回 crush 侧当前挂载的 workspace（缓存 10s）。
//
// crush server 的 workspace 是「客户端连上来才挂载」的：如果 18730 上的
// server 里还没有任何 workspace，这里会返回错误，前端会看到空列表。
// 用法：在目标目录跑一次 `crush run -H tcp://127.0.0.1:18730 ...`。
func (a *app) workspace(ctx context.Context) (string, string, error) {
	a.mu.Lock()
	id, path, at := a.wsID, a.wsPath, a.wsAt
	a.mu.Unlock()
	if id != "" && time.Since(at) < 10*time.Second {
		return id, path, nil
	}

	list, err := a.crush.ListWorkspaces(ctx)
	if err != nil {
		return "", "", err
	}
	if len(list) == 0 {
		return "", "", fmt.Errorf("crush server 里还没有 workspace：请在有项目的目录里跑一次 crush TUI（会挂载工作区）")
	}
	ws := list[0]
	a.mu.Lock()
	a.wsID, a.wsPath, a.wsAt = ws.ID, ws.Path, time.Now()
	a.mu.Unlock()
	return ws.ID, ws.Path, nil
}

// models 拉取 provider 与模型目录（前端模型菜单的唯一数据源）。
func (a *app) models(ctx context.Context) ([]modelEntry, error) {
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		return nil, err
	}
	provs, err := a.crush.GetProviders(ctx, wsID)
	if err != nil {
		return nil, err
	}
	var out []modelEntry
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
