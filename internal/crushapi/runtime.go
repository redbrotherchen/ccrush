package crushapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// 工作区运行时（runtime）相关的上游调用：MCP 开关、技能开关、LSP、主题、
// 权限模式。这些路径全部挂在 /v1/workspaces/{id}/ 下，逐个方法对应一个端点。
//
// 为什么单独一个文件：manage.go 管的是「配置写入」（config/set 那一族），
// 这里管的是「进程内状态与开关」。两者读写的数据源不同——config 落盘到
// crush.json，这里的开关落进 crush server 内存（重启后由配置重新推导）。

// WorkspaceSkill 是 GET /v1/workspaces/{id}/skills 的元素。
//
// 与 skills.go 里扫目录得到的 skillEntry 不是一个东西：那边读文件系统，
// 这里读 crush **已经加载**的技能清单（只有加载成功的才会出现）。
type WorkspaceSkill struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Label         string `json:"label"`
	Source        string `json:"source"`
	UserInvocable bool   `json:"user_invocable"`
}

// McpState 是 GET /v1/workspaces/{id}/mcp/states 的元素（按 name 建表）。
//
// State 取值实测有 connected / error / starting / disabled；Error 只在 error
// 时有内容，界面必须原样显示——「MCP 没反应」的唯一线索就在这一行。
type McpState struct {
	Name           string `json:"name"`
	State          string `json:"state"`
	ToolCount      int    `json:"tool_count"`
	Channel        bool   `json:"channel"`
	Error          string `json:"error,omitempty"`
	ConnectedAt    string `json:"connected_at,omitempty"`
	ChannelCapable bool   `json:"channel_capable,omitempty"`
	ChannelOptIn   bool   `json:"channel_opt_in,omitempty"`
}

// wsPath 拼工作区子路径，id 做路径转义。
func wsPath(wsID, suffix string) string {
	return "/v1/workspaces/" + url.PathEscape(wsID) + suffix
}

// GetWorkspace 读取工作区详情（含 permission_mode）。
//
// 单独要它是因为 permission_mode 只在详情与列表里，没有独立的 GET 端点：
// GET /v1/workspaces/{id}/permissions/mode 实测 405（只允许 POST）。
func (c *Client) GetWorkspace(ctx context.Context, wsID string) (Workspace, error) {
	var ws Workspace
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, ""), nil, &ws, http.StatusOK); err != nil {
		return Workspace{}, err
	}
	return ws, nil
}

// GetPermissionMode 返回工作区当前的权限模式（normal|yolo|plan|sysadmin）。
func (c *Client) GetPermissionMode(ctx context.Context, wsID string) (string, error) {
	ws, err := c.GetWorkspace(ctx, wsID)
	if err != nil {
		return "", err
	}
	return ws.PermissionMode, nil
}

// SetPermissionMode 切换权限模式。
//
// 注意：上游对**非法值也回 200 并静默不改**（实测 mode="bogus" → 200，读回仍是
// normal）。所以调用方必须自己白名单校验，不能靠状态码判断成功。
func (c *Client) SetPermissionMode(ctx context.Context, wsID, mode string) error {
	body := struct {
		Mode string `json:"mode"`
	}{Mode: mode}
	return c.do(ctx, http.MethodPost, wsPath(wsID, "/permissions/mode"), body, nil, http.StatusOK)
}

// ListMcpStates 返回 MCP 服务器的运行态表（键为服务器名）。
func (c *Client) ListMcpStates(ctx context.Context, wsID string) (map[string]McpState, error) {
	var out map[string]McpState
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, "/mcp/states"), nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	return out, nil
}

// GetMcpDisabled 返回被用户关掉的 MCP 服务器名。
func (c *Client) GetMcpDisabled(ctx context.Context, wsID string) ([]string, error) {
	var out []string
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, "/mcp/disabled"), nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	return out, nil
}

// SetMcpDisabled 开关一个 MCP 服务器。
func (c *Client) SetMcpDisabled(ctx context.Context, wsID, name string, disabled bool) error {
	body := struct {
		Name     string `json:"name"`
		Disabled bool   `json:"disabled"`
	}{Name: name, Disabled: disabled}
	return c.do(ctx, http.MethodPost, wsPath(wsID, "/mcp/disabled"), body, nil, http.StatusOK)
}

// ListWorkspaceSkills 返回 crush 已加载的技能清单。
func (c *Client) ListWorkspaceSkills(ctx context.Context, wsID string) ([]WorkspaceSkill, error) {
	var out []WorkspaceSkill
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, "/skills"), nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	return out, nil
}

// GetSkillsDisabled 返回被用户关掉的技能名。
func (c *Client) GetSkillsDisabled(ctx context.Context, wsID string) ([]string, error) {
	var out []string
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, "/skills/disabled"), nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	return out, nil
}

// SetSkillDisabled 开关一个技能。
func (c *Client) SetSkillDisabled(ctx context.Context, wsID, name string, disabled bool) error {
	body := struct {
		Name     string `json:"name"`
		Disabled bool   `json:"disabled"`
	}{Name: name, Disabled: disabled}
	return c.do(ctx, http.MethodPost, wsPath(wsID, "/skills/disabled"), body, nil, http.StatusOK)
}

// ListLsps 返回工作区已启动的 LSP（键为 lsp 名）。
//
// 上游返回的是 map[string]... 的详情，但字段随版本变化且目前恒为空表；
// 这里按通用 map 收，界面只做展示。
func (c *Client) ListLsps(ctx context.Context, wsID string) (map[string]any, error) {
	var out map[string]any
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, "/lsps"), nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// StartLsps 为某个路径探测并启动匹配的 LSP。没有匹配项时上游回 200 但无效果。
func (c *Client) StartLsps(ctx context.Context, wsID, path string) error {
	body := struct {
		Path string `json:"path"`
	}{Path: path}
	return c.do(ctx, http.MethodPost, wsPath(wsID, "/lsps/start"), body, nil, http.StatusOK)
}

// StopLsps 停掉工作区的全部 LSP（上游没有「按名字停单个」的端点）。
func (c *Client) StopLsps(ctx context.Context, wsID string) error {
	return c.do(ctx, http.MethodPost, wsPath(wsID, "/lsps/stop"), nil, nil, http.StatusOK)
}

// GetTheme 读取宿主设置的主题。未设置时上游回 {"theme":null} 或 {"theme":{}}。
func (c *Client) GetTheme(ctx context.Context, wsID string) (json.RawMessage, error) {
	var resp struct {
		Theme json.RawMessage `json:"theme"`
	}
	if err := c.do(ctx, http.MethodGet, wsPath(wsID, "/theme"), nil, &resp, http.StatusOK); err != nil {
		return nil, err
	}
	return resp.Theme, nil
}

// SetTheme 设置宿主主题。传 null 表示清除。
//
// body 必须是 {"theme": <object|null>}：传字符串（"dark"）上游回 400
// `failed to decode request`；且只有 base/name/palette/source 等少数已知字段
// 会被保留，其余字段被静默过滤。
func (c *Client) SetTheme(ctx context.Context, wsID string, theme any) error {
	body := struct {
		Theme any `json:"theme"`
	}{Theme: theme}
	return c.do(ctx, http.MethodPost, wsPath(wsID, "/theme"), body, nil, http.StatusOK)
}
