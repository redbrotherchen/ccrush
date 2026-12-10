package crushapi

import "encoding/json"

// Workspace is a crush server workspace. The web shell uses the id, the
// path and the permission mode; the upstream proto.Workspace carries more
// fields.
//
// PermissionMode 取值 normal|yolo|plan|sysadmin。这是**唯一**的读法：
// GET /v1/workspaces/{id}/permissions/mode 实测 405（那个路径只允许 POST）。
type Workspace struct {
	ID             string `json:"id"`
	Path           string `json:"path"`
	PermissionMode string `json:"permission_mode,omitempty"`
}

// Session is a chat session. Field set mirrors proto.Session (see
// docs/tickets/00-index.md §B).
type Session struct {
	ID               string  `json:"id"`
	ParentSessionID  string  `json:"parent_session_id"`
	Title            string  `json:"title"`
	SummaryMessageID string  `json:"summary_message_id"`
	MessageCount     int64   `json:"message_count"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CreatedAt        int64   `json:"created_at"`
	UpdatedAt        int64   `json:"updated_at"`
	Cost             float64 `json:"cost"`
	IsBusy           bool    `json:"is_busy"`
	AttachedClients  int     `json:"attached_clients"`

	// Todos 是会话的 todo 列表(proto.Session.Todos)。crush-web 不消费其
	// 内容,但重命名流程要 GET 全量再 PUT 回传,必须原样透传:服务端
	// SaveSession 会整体覆盖该字段,丢掉就清空了 agent 的 todo 状态。
	Todos []json.RawMessage `json:"todos,omitempty"`
}

// Message is a chat message. Parts are discriminated envelopes on the
// wire ({"type","data"}); see [MessagePart]. Classification by Type and
// Data decoding happen in the caller (T08).
type Message struct {
	ID        string        `json:"id"`
	Role      string        `json:"role"`
	SessionID string        `json:"session_id"`
	Parts     []MessagePart `json:"parts"`
	Model     string        `json:"model"`
	Provider  string        `json:"provider"`
	CreatedAt int64         `json:"created_at"`
	UpdatedAt int64         `json:"updated_at"`
}

// MessagePart 是 parts 元素的线上信封:{"type": <partType>, "data": {...}}。
// 上游 proto.Message 有自定义 MarshalJSON(MarshalParts),parts 不是扁平
// 结构。partType ∈ reasoning|text|image_url|binary|tool_call|tool_result|
// finish|shell_command;data 的形状按 type 分派解析(见 web 包 T08)。
type MessagePart struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// AgentMessage is the request body for POST /v1/workspaces/{id}/agent.
type AgentMessage struct {
	SessionID   string       `json:"session_id"`
	RunID       string       `json:"run_id,omitempty"`
	Prompt      string       `json:"prompt"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is a file attachment sent with an agent message. Content is
// base64-encoded raw file bytes (mirrors proto.Attachment, whose
// MarshalJSON base64-encodes the []byte Content).
type Attachment struct {
	FilePath string `json:"file_path"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	Content  string `json:"content"`
}

// PermissionRequest is a pending permission request. Mirrors
// proto.PermissionRequest.
type PermissionRequest struct {
	ID          string `json:"id"`
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
	// Danger 非空表示服务端判定这条请求有危险（如 rm -rf），客户端不应
	// 自动放行，必须由人确认。
	Danger string `json:"danger,omitempty"`
	// GrantKey 是会话级授权的细分键（bash 用命令本身，避免一次批准
	// 把同目录的后续命令全放行）。自动放行/持久授权时原样回传即可。
	GrantKey string `json:"grant_key,omitempty"`
}

// PermissionGrant resolves a permission request. Action is one of
// "allow", "allow_session", "deny".
type PermissionGrant struct {
	Permission PermissionRequest `json:"permission"`
	Action     string            `json:"action"`
}

// QuestionRequest is a question batch sent from the server to clients over
// SSE (payload of the question_batch_request event).
type QuestionRequest struct {
	ID                 string         `json:"id"`
	SessionID          string         `json:"session_id"`
	ToolCallID         string         `json:"tool_call_id"`
	Questions          []QuestionItem `json:"questions"`
	ConfirmTitle       string         `json:"confirm_title,omitempty"`
	ConfirmDescription string         `json:"confirm_description,omitempty"`
}

// QuestionItem is a single question within a batch.
type QuestionItem struct {
	ID          string           `json:"id"`
	Type        string           `json:"type"`
	Label       string           `json:"label,omitempty"`
	Question    string           `json:"question"`
	Description string           `json:"description,omitempty"`
	Choices     []QuestionChoice `json:"choices,omitempty"`
}

// QuestionChoice is a selectable option.
type QuestionChoice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionAnswer is the request body for answering a question batch.
type QuestionAnswer struct {
	BatchRequestID string             `json:"batch_request_id"`
	Responses      []QuestionResponse `json:"responses"`
}

// QuestionResponse is a single answer within a batch response.
type QuestionResponse struct {
	QuestionID  string   `json:"request_id"`
	SelectedIDs []string `json:"selected_ids,omitempty"`
	FillInText  string   `json:"fill_in_text,omitempty"`
	Yes         *bool    `json:"yes,omitempty"`
}

// Error is the error body the server returns for non-2xx responses. The
// field name follows upstream proto.Error (`message`), which is what the
// real server writes via jsonError.
type Error struct {
	Message string `json:"message"`
}

// AgentInfo is the response of GET /v1/workspaces/{id}/agent:busy/ready
// 状态、当前大模型(catwalk.Model 子集)与当前模型配置(config.SelectedModel
// 子集)。
type AgentInfo struct {
	IsBusy   bool              `json:"is_busy"`
	IsReady  bool              `json:"is_ready"`
	Model    AgentModel        `json:"model"`
	ModelCfg SelectedModelInfo `json:"model_cfg"`
}

// AgentModel 是 catwalk.Model 的子集(web 壳只用到 id/name/context_window)。
type AgentModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextWindow int64  `json:"context_window"`
}

// ProviderInfo 是 catwalk.Provider 的子集(lenient 解码,忽略多余字段)。
type ProviderInfo struct {
	ID     string       `json:"id"`
	Name   string       `json:"name"`
	Models []AgentModel `json:"models"`
}

// SelectedModelInfo 是 config.SelectedModel 的子集:provider + model 名
// 两个字段构成模型选择的线上表示。
type SelectedModelInfo struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
}

// Config scope 取值(crush server config.Scope,线上是 int,不是字符串)。
// ScopeGlobal=0 指向全局配置,ScopeWorkspace=1 指向 .crush/crush.json。
//
// 设置页写 provider 一律用 ScopeGlobal:用户期望「改一次所有工作区都生效」,
// 而 ScopeWorkspace 落到项目内 .crush/crush.json,只有那一个目录看得到。
const (
	ScopeGlobal    = 0
	ScopeWorkspace = 1
)
