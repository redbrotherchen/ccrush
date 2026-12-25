// Package crushapi wraps the crush server /v1 HTTP API for the web shell
// handlers. It covers the REST surface only; the SSE event stream lives in
// internal/events (T04).
package crushapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// defaultTimeout is the client-level timeout for a single HTTP request.
const defaultTimeout = 15 * time.Second

// ErrUnavailable marks a connection-level failure: the crush server could not
// be reached at all (connection refused, timeout, DNS, etc.), as opposed to a
// server that answered with an error status. Callers that must distinguish
// "engine isn't up right now, retry later" from "engine rejected this request"
// can test errors.Is(err, ErrUnavailable).
var ErrUnavailable = errors.New("crush server unavailable")

// Client is a client for the crush server /v1 API.
type Client struct {
	baseURL string
	hc      *http.Client
}

// New returns a Client for the given crush server base URL (for example
// http://127.0.0.1:8787). Requests time out after 15 seconds; event
// streams are not handled by this client.
func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		hc:      &http.Client{Timeout: defaultTimeout},
	}
}

// BaseURL returns the base URL of the crush server, without a trailing
// slash.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// Health checks whether the crush server is reachable.
func (c *Client) Health(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/v1/health", nil, nil, http.StatusOK)
}

// ListWorkspaces returns all workspaces on the crush server.
func (c *Client) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	var workspaces []Workspace
	if err := c.do(ctx, http.MethodGet, "/v1/workspaces", nil, &workspaces, http.StatusOK); err != nil {
		return nil, err
	}
	return workspaces, nil
}

// CreateWorkspace claims a directory as a workspace on the crush server and
// returns it.
//
// The registry lives in the crush server process and is keyed by client_id:
// a claim is released when its client goes away, so after a server restart
// the list is empty until someone claims again. It is NOT persisted in the
// SQLite database (there is no workspaces table) -- do not assume a restart
// preserves it. Claiming is idempotent by path.
//
// clientID must be a real UUID — crush rejects short strings such as
// "ccrush-pkg" with `invalid client_id: invalid UUID length`. Claiming is
// idempotent by path, so calling it again for a directory that is already
// registered is safe.
func (c *Client) CreateWorkspace(ctx context.Context, path, clientID string) (Workspace, error) {
	var ws Workspace
	body := struct {
		Path     string `json:"path"`
		ClientID string `json:"client_id"`
	}{Path: path, ClientID: clientID}
	if err := c.do(ctx, http.MethodPost, "/v1/workspaces", body, &ws, http.StatusOK); err != nil {
		return Workspace{}, err
	}
	return ws, nil
}

// RemoveWorkspace releases this client's claim on the workspace.
// It does not touch the directory or the session transcript stored under
// <path>/.crush/crush.db.
//
// clientID is mandatory here: unlike CreateWorkspace it travels in the query
// string, and omitting it makes crush answer 400 `client_id is required`.
func (c *Client) RemoveWorkspace(ctx context.Context, wsID, clientID string) error {
	path := "/v1/workspaces/" + wsID + "?client_id=" + url.QueryEscape(clientID)
	return c.do(ctx, http.MethodDelete, path, nil, nil, http.StatusOK)
}

// CreateSession creates a new session with the given title in the
// workspace and returns it.
func (c *Client) CreateSession(ctx context.Context, wsID, title string) (Session, error) {
	var session Session
	path := "/v1/workspaces/" + wsID + "/sessions"
	body := struct {
		Title string `json:"title"`
	}{Title: title}
	if err := c.do(ctx, http.MethodPost, path, body, &session, http.StatusOK); err != nil {
		return Session{}, err
	}
	return session, nil
}

// ListSessions returns the sessions of the workspace, including their
// busy status and attached client count.
func (c *Client) ListSessions(ctx context.Context, wsID string) ([]Session, error) {
	var sessions []Session
	path := "/v1/workspaces/" + wsID + "/sessions"
	if err := c.do(ctx, http.MethodGet, path, nil, &sessions, http.StatusOK); err != nil {
		return nil, err
	}
	return sessions, nil
}

// GetSessionMessages returns the messages of a session.
func (c *Client) GetSessionMessages(ctx context.Context, wsID, sid string) ([]Message, error) {
	var messages []Message
	path := "/v1/workspaces/" + wsID + "/sessions/" + sid + "/messages"
	if err := c.do(ctx, http.MethodGet, path, nil, &messages, http.StatusOK); err != nil {
		return nil, err
	}
	return messages, nil
}

// SendMessage sends a prompt to the agent. The server acknowledges with
// 202 Accepted and runs the turn asynchronously; any other status is an
// error.
//
// crush v1.0.0 引入了 agent coordinator 的显式初始化：新 claim 的工作区
// GET /agent 会返回 is_ready=false，此时直接 POST /agent 会得到 400
// "agent coordinator not initialized"。TUI 首次进入工作区时会 init，但
// web 会话从没走过那条路径，所以这里在每次发消息前做一次廉价检查，
// 仅在 is_ready=false 时才 init。GET /agent 是幂等的，多一次往返换掉
// "首次发消息必失败" 是值得的。
func (c *Client) SendMessage(ctx context.Context, wsID string, msg AgentMessage) error {
	// 老版本 crush（<1.0.0）和测试 mock 可能没有 GET /agent 端点；检查
	// 失败不阻塞发送，继续按老方式 POST /agent 以保持向后兼容。
	info, err := c.GetAgentInfo(ctx, wsID)
	if err == nil && !info.IsReady {
		if err := c.InitAgent(ctx, wsID); err != nil {
			return fmt.Errorf("初始化 agent 失败: %w", err)
		}
	}
	return c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/agent", msg, nil, http.StatusAccepted)
}

// CancelSession cancels the currently running agent turn of a session.
func (c *Client) CancelSession(ctx context.Context, wsID, sid string) error {
	path := "/v1/workspaces/" + wsID + "/agent/sessions/" + sid + "/cancel"
	return c.do(ctx, http.MethodPost, path, nil, nil, http.StatusOK)
}

// SummarizeSession 手动压缩会话上下文（对应 crush 的 /summarize）。
func (c *Client) SummarizeSession(ctx context.Context, wsID, sid string) error {
	path := "/v1/workspaces/" + wsID + "/agent/sessions/" + sid + "/summarize"
	return c.do(ctx, http.MethodPost, path, nil, nil, http.StatusOK)
}

// GrantPermission resolves a pending permission request. The returned
// bool is the server's `resolved` flag: false means another client
// already resolved the request, which is not an error.
func (c *Client) GrantPermission(ctx context.Context, wsID string, req PermissionGrant) (bool, error) {
	var resp struct {
		Resolved bool `json:"resolved"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/permissions/grant", req, &resp, http.StatusOK); err != nil {
		return false, err
	}
	return resp.Resolved, nil
}

// AnswerQuestions submits answers for a pending question batch.
func (c *Client) AnswerQuestions(ctx context.Context, wsID string, req QuestionAnswer) error {
	return c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/questions/answer", req, nil, http.StatusOK)
}

// CancelQuestions cancels the pending question batch for the workspace.
func (c *Client) CancelQuestions(ctx context.Context, wsID, batchID string) error {
	body := struct {
		BatchRequestID string `json:"batch_request_id"`
	}{BatchRequestID: batchID}
	return c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/questions/cancel", body, nil, http.StatusOK)
}

// ListFileTrackerFiles returns the file paths the agent has touched in a
// session.
func (c *Client) ListFileTrackerFiles(ctx context.Context, wsID, sid string) ([]string, error) {
	var files []string
	path := "/v1/workspaces/" + wsID + "/sessions/" + sid + "/filetracker/files"
	if err := c.do(ctx, http.MethodGet, path, nil, &files, http.StatusOK); err != nil {
		return nil, err
	}
	return files, nil
}

// GetAgentInfo returns the workspace agent's busy/ready state and its
// current model configuration.
func (c *Client) GetAgentInfo(ctx context.Context, wsID string) (AgentInfo, error) {
	var info AgentInfo
	if err := c.do(ctx, http.MethodGet, "/v1/workspaces/"+wsID+"/agent", nil, &info, http.StatusOK); err != nil {
		return AgentInfo{}, err
	}
	return info, nil
}

// GetProviders returns the providers and their models known to the
// workspace.
func (c *Client) GetProviders(ctx context.Context, wsID string) ([]ProviderInfo, error) {
	var providers []ProviderInfo
	if err := c.do(ctx, http.MethodGet, "/v1/workspaces/"+wsID+"/providers", nil, &providers, http.StatusOK); err != nil {
		return nil, err
	}
	return providers, nil
}

// SetModel sets the workspace's large or small model. scope is the config
// scope on the wire as an int (config.Scope: 0=global, 1=workspace);
// modelType is "large" or "small". The server applies the new model to
// subsequent runs only.
func (c *Client) SetModel(ctx context.Context, wsID, modelType string, scope int, model SelectedModelInfo) error {
	body := struct {
		Scope     int               `json:"scope"`
		ModelType string            `json:"model_type"`
		Model     SelectedModelInfo `json:"model"`
	}{Scope: scope, ModelType: modelType, Model: model}
	return c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/config/model", body, nil, http.StatusOK)
}

// InitAgent 在工作区里创建 agent（`POST /v1/workspaces/{id}/agent/init`）。
//
// 这是「添加模型后保存」绕不开的一步：全新认领的工作区还没有 agent，
// 此时 UpdateAgent 会 500 `agent configuration is missing`——不是配置没存，
// 而是根本没有可重载的 agent。TUI 在首次进入工作区时做的就是 init。
// v1.0.0 起 /agent/init 要求 body 带 interactive 布尔；老版本忽略这个
// 字段，所以固定传 false 对两边都安全。
func (c *Client) InitAgent(ctx context.Context, wsID string) error {
	body := struct {
		Interactive bool `json:"interactive"`
	}{Interactive: false}
	return c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/agent/init", body, nil, http.StatusOK)
}

// UpdateAgent triggers an agent model reload on the server. The TUI calls
// this right after SetModel so the coordinator picks up the new config
// immediately; without it GET /agent keeps returning the previous model
// until the next run rebuilds models.
//
// 前置条件：agent 已经 init 过。没 init 就调会 500
// `agent configuration is missing`，所以调用方要先用 ensureAgent。
func (c *Client) UpdateAgent(ctx context.Context, wsID string) error {
	return c.do(ctx, http.MethodPost, "/v1/workspaces/"+wsID+"/agent/update", nil, nil, http.StatusOK)
}

// GetDefaultSmallModel returns the default small (task) model for the
// given provider.
func (c *Client) GetDefaultSmallModel(ctx context.Context, wsID, providerID string) (SelectedModelInfo, error) {
	var info SelectedModelInfo
	path := "/v1/workspaces/" + wsID + "/agent/default-small-model?" +
		url.Values{"provider_id": {providerID}}.Encode()
	if err := c.do(ctx, http.MethodGet, path, nil, &info, http.StatusOK); err != nil {
		return SelectedModelInfo{}, err
	}
	return info, nil
}

// GetSession returns a single session by id.
func (c *Client) GetSession(ctx context.Context, wsID, sid string) (Session, error) {
	var session Session
	path := "/v1/workspaces/" + wsID + "/sessions/" + sid
	if err := c.do(ctx, http.MethodGet, path, nil, &session, http.StatusOK); err != nil {
		return Session{}, err
	}
	return session, nil
}

// UpdateSession renames the session with the given body. crush v1.2.0 起
// PUT /v1/workspaces/{id}/sessions/{sid} 只接受 {"title": "..."}，发送完整
// Session 对象会被 400 拒绝(v1.1.0 及更早是「替换整个 Session」)。
func (c *Client) UpdateSession(ctx context.Context, wsID string, sess Session) (Session, error) {
	var updated Session
	path := "/v1/workspaces/" + wsID + "/sessions/" + sess.ID
	body := struct {
		Title string `json:"title"`
	}{Title: sess.Title}
	if err := c.do(ctx, http.MethodPut, path, body, &updated, http.StatusOK); err != nil {
		return Session{}, err
	}
	return updated, nil
}

// DeleteSession deletes the session with the given id.
func (c *Client) DeleteSession(ctx context.Context, wsID, sid string) error {
	return c.do(ctx, http.MethodDelete, "/v1/workspaces/"+wsID+"/sessions/"+sid, nil, nil, http.StatusOK)
}

// do performs a request with an optional JSON body and requires the
// response to have wantStatus. When out is non-nil the response body is
// decoded into it.
func (c *Client) do(ctx context.Context, method, path string, body, out any, wantStatus int) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request body: %w", err)
		}
		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return wrapConnError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != wantStatus {
		return statusError(resp, method, path, wantStatus)
	}

	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// statusError builds an error from an unexpected HTTP response, including
// the server-provided message when the body is a JSON error object and
// falling back to the status when it is not.
func statusError(resp *http.Response, method, path string, wantStatus int) error {
	msg := fmt.Sprintf("crush server: %s %s: unexpected status %s (want %d)", method, path, resp.Status, wantStatus)
	var e Error
	if err := json.NewDecoder(resp.Body).Decode(&e); err == nil && e.Message != "" {
		return fmt.Errorf("%s: %s", msg, e.Message)
	}
	return errors.New(msg)
}

// wrapConnError annotates connection-level failures with a hint that the
// crush server may not be running.
func wrapConnError(err error) error {
	var netErr net.Error
	if errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &netErr) {
		return fmt.Errorf("crush server 不可达,是否已运行 crush server?: %w: %w", ErrUnavailable, err)
	}
	return err
}
