package crushapi

import (
	"context"
	"net/http"
	"net/url"
)

// CustomCommand is a prompt template from a Markdown file in the user's or
// the project's commands folder (crush v1.2.0+ /v1/workspaces/{id}/commands).
// In Content, $NAME stands for the value of the argument with ID NAME.
type CustomCommand struct {
	ID        string              `json:"id"`
	Content   string              `json:"content"`
	Arguments []MCPPromptArgument `json:"arguments,omitempty"`
}

type MCPPromptArgument struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// ListCustomCommands returns the workspace's custom commands from crush.
func (c *Client) ListCustomCommands(ctx context.Context, wsID string) ([]CustomCommand, error) {
	var commands []CustomCommand
	path := "/v1/workspaces/" + url.PathEscape(wsID) + "/commands"
	if err := c.do(ctx, http.MethodGet, path, nil, &commands, http.StatusOK); err != nil {
		return nil, err
	}
	return commands, nil
}

// GetWorkspaceRawConfig 返回 workspace 的完整配置（解码为通用 map）。
//
// 用 map 而非强类型结构：providers 是一张以 provider id 为键的表，且 crush
// 随版本增删字段，强类型结构会在字段变化时静默丢数据。设置页只读 providers
// 子表，写入走 SetConfigField 的 JSONPath，不依赖结构。
func (c *Client) GetWorkspaceRawConfig(ctx context.Context, wsID string) (map[string]any, error) {
	var cfg map[string]any
	path := "/v1/workspaces/" + url.PathEscape(wsID) + "/config"
	if err := c.do(ctx, http.MethodGet, path, nil, &cfg, http.StatusOK); err != nil {
		return nil, err
	}
	return cfg, nil
}

// SetConfigField 按 JSONPath 写一个配置字段。scope 为 ScopeGlobal(0) 时写全局
// 数据配置，ScopeWorkspace(1) 时写项目内 .crush/crush.json。
//
// server 端写盘后会自动 reload，但 agent 持有的模型实例不会因此重建，改
// provider/model 后需要再调 UpdateAgent。
func (c *Client) SetConfigField(ctx context.Context, wsID string, scope int, key string, value any) error {
	body := struct {
		Scope int    `json:"scope"`
		Key   string `json:"key"`
		Value any    `json:"value"`
	}{Scope: scope, Key: key, Value: value}
	path := "/v1/workspaces/" + url.PathEscape(wsID) + "/config/set"
	return c.do(ctx, http.MethodPost, path, body, nil, http.StatusOK)
}

// RemoveConfigField 删掉一个配置字段（JSONPath）。删除 provider 时用它，
// 否则只改 disable 会留下一条永远出不了现在的僵尸记录。
func (c *Client) RemoveConfigField(ctx context.Context, wsID string, scope int, key string) error {
	body := struct {
		Scope int    `json:"scope"`
		Key   string `json:"key"`
	}{Scope: scope, Key: key}
	path := "/v1/workspaces/" + url.PathEscape(wsID) + "/config/remove"
	return c.do(ctx, http.MethodPost, path, body, nil, http.StatusOK)
}

// SetProviderKey 设置某个 provider 的 API key。走专用端点而不是 config/set，
// 因为 server 端对 key 有额外的规范化处理（支持 oauth 凭证与 $ENV 模板）。
// kind 目前只用 "string"。
func (c *Client) SetProviderKey(ctx context.Context, wsID string, scope int, providerID, apiKey string) error {
	body := struct {
		Scope      int    `json:"scope"`
		ProviderID string `json:"provider_id"`
		Kind       string `json:"kind"`
		APIKey     string `json:"api_key"`
	}{Scope: scope, ProviderID: providerID, Kind: "string", APIKey: apiKey}
	path := "/v1/workspaces/" + url.PathEscape(wsID) + "/config/provider-key"
	return c.do(ctx, http.MethodPost, path, body, nil, http.StatusOK)
}

// RemoveProviderField 删除某个 provider 的单个凭据字段（api_key / oauth /
// chatgpt_models / grok_models）。crush v1.2.0 起 config/remove 只允许这几个
// 字段，删整个 providers.<id> 会 403。
func (c *Client) RemoveProviderField(ctx context.Context, wsID string, scope int, providerID, field string) error {
	body := struct {
		Scope int    `json:"scope"`
		Key   string `json:"key"`
	}{Scope: scope, Key: "providers." + providerID + "." + field}
	path := "/v1/workspaces/" + url.PathEscape(wsID) + "/config/remove"
	return c.do(ctx, http.MethodPost, path, body, nil, http.StatusOK)
}
