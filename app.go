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

// workspaceForSession 找到一条会话真正所在的工作区，返回 (wsID, wsPath)。
//
// 为什么需要它：`workspace()` 返回的是「当前 preferred 工作区」，但一条会话
// 可能属于别的工作区（用户切过工作区、或引擎重启后 preferred 变了）。用
// preferred 的 wsID 去 GetSession(sid) 会 404，忙闲被兜成 ready，界面表现为
// 「重开页面显示已完成、后台还在跑」。
//
// 先试 preferred——绝大多数情况一次命中，与原来开销相同；失败再遍历所有工作区
// 找含这条会话的那个。都找不到时回落到 preferred（会话真不存在，保持原行为）。
func (a *app) workspaceForSession(ctx context.Context, sid string) (string, string, error) {
	if sid == "" {
		return a.workspace(ctx)
	}
	prefID, prefPath, perr := a.workspace(ctx)
	if perr == nil {
		if _, err := a.crush.GetSession(ctx, prefID, sid); err == nil {
			return prefID, prefPath, nil
		}
	}
	list, err := a.crush.ListWorkspaces(ctx)
	if err != nil {
		return prefID, prefPath, perr
	}
	for _, ws := range list {
		if ws.ID == prefID || ws.ID == "" {
			continue
		}
		if _, e := a.crush.GetSession(ctx, ws.ID, sid); e == nil {
			return ws.ID, ws.Path, nil
		}
	}
	return prefID, prefPath, perr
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

// crushPermissionModes 是上游认的四个权限模式。
//
// 上游对**非法值也回 200 并静默不改**（实测 mode=bogus → 200，读回仍是
// normal），所以这里必须先白名单过滤，不能靠状态码判断成败。
var crushPermissionModes = map[string]bool{
	"normal":   true,
	"yolo":     true,
	"plan":     true,
	"sysadmin": true,
}

// modeToCrush 把前端的 claude 语义档位折成 crush 的权限模式。
//
// 折叠规则与 crush 自身的能力对齐：
//   - bypassPermissions / dontAsk → yolo（跳过全部审批）
//   - plan → plan（只给方案不动手）
//   - readOnly / workspaceEdit / acceptEdits / default → normal
//
// 后一组统一折到 normal 是**如实**的：crush 没有「工作区内免审批」这一档，
// 界面上那两档在 crush 后端下的真实表现就是「每步都问」。宁可让行为保守，
// 也不能把 normal 说成 workspaceEdit。
func modeToCrush(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "bypasspermissions", "dontask", "yolo":
		return "yolo"
	case "plan":
		return "plan"
	case "sysadmin":
		return "sysadmin"
	default:
		return "normal"
	}
}

// modeFromCrush 是 modeToCrush 的反向折叠，供界面显示。
func modeFromCrush(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "yolo":
		return "bypassPermissions"
	case "plan":
		return "plan"
	case "sysadmin":
		return "bypassPermissions"
	default:
		return "default"
	}
}

// permissionMode 返回前端可见的权限档位。
//
// 真相在 crush 那边：读工作区详情里的 permission_mode。读不到才退回本地
// state.json 记住的值——上游连不上时界面至少还能显示出「上次是什么」。
//
// 早先这里打的是 /permissions/skip，那个端点**根本不存在**（实测 GET/POST 都是
// 404，新版本改成了 permissions/mode），所以权限开关一直是坏的：界面上切换
// 成功、进程里什么都没变。
func (a *app) permissionMode(ctx context.Context) string {
	wsID, _, err := a.workspace(ctx)
	if err == nil {
		if mode, err := a.crush.GetPermissionMode(ctx, wsID); err == nil && mode != "" {
			return modeFromCrush(mode)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.PermissionMode == "" {
		return "default"
	}
	return a.state.PermissionMode
}

// setPermissionMode 把前端的档位写进 crush。
//
// 写成功后顺手记一份到 state.json：crush server 重启会把工作区权限重置回
// normal，本地这份是界面在连不上上游时能显示的最后已知值。
func (a *app) setPermissionMode(ctx context.Context, mode string) error {
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		return err
	}
	want := modeToCrush(mode)
	if !crushPermissionModes[want] {
		return fmt.Errorf("不支持的权限模式：%s", mode)
	}
	if err := a.crush.SetPermissionMode(ctx, wsID, want); err != nil {
		return err
	}
	a.mu.Lock()
	a.state.PermissionMode = modeFromCrush(want)
	a.mu.Unlock()
	a.saveState()
	return nil
}
