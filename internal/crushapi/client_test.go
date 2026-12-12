package crushapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// decodeBody decodes a request body into a generic map so tests can assert
// on the exact JSON field names on the wire.
func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode request body %q: %v", data, err)
	}
	return m
}

// requireJSONError is a helper for handlers that return an error body.
func requireJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Error{Message: message})
}

// closedPortBaseURL returns an http base URL pointing at a port that
// nothing is listening on (bound and closed again).
func closedPortBaseURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return "http://" + addr
}

// methodCall bundles a client call so tables can run the same call against
// different servers.
type methodCall struct {
	name string
	call func(c *Client) error
}

// allMethodCalls returns one call closure per client method.
func allMethodCalls() []methodCall {
	ctx := context.Background()
	return []methodCall{
		{"Health", func(c *Client) error { return c.Health(ctx) }},
		{"ListWorkspaces", func(c *Client) error { _, err := c.ListWorkspaces(ctx); return err }},
		{"CreateSession", func(c *Client) error { _, err := c.CreateSession(ctx, "ws1", "t"); return err }},
		{"ListSessions", func(c *Client) error { _, err := c.ListSessions(ctx, "ws1"); return err }},
		{"GetSessionMessages", func(c *Client) error { _, err := c.GetSessionMessages(ctx, "ws1", "s1"); return err }},
		{"SendMessage", func(c *Client) error {
			return c.SendMessage(ctx, "ws1", AgentMessage{SessionID: "s1", Prompt: "hi"})
		}},
		{"CancelSession", func(c *Client) error { return c.CancelSession(ctx, "ws1", "s1") }},
		{"GrantPermission", func(c *Client) error { _, err := c.GrantPermission(ctx, "ws1", PermissionGrant{}); return err }},
		{"AnswerQuestions", func(c *Client) error { return c.AnswerQuestions(ctx, "ws1", QuestionAnswer{}) }},
		{"CancelQuestions", func(c *Client) error { return c.CancelQuestions(ctx, "ws1", "b1") }},
		{"ListFileTrackerFiles", func(c *Client) error { _, err := c.ListFileTrackerFiles(ctx, "ws1", "s1"); return err }},
		{"GetPermissionMode", func(c *Client) error { _, err := c.GetPermissionMode(ctx, "ws1"); return err }},
		{"SetPermissionMode", func(c *Client) error { return c.SetPermissionMode(ctx, "ws1", "yolo") }},
		{"GetWorkspace", func(c *Client) error { _, err := c.GetWorkspace(ctx, "ws1"); return err }},
		{"ListMcpStates", func(c *Client) error { _, err := c.ListMcpStates(ctx, "ws1"); return err }},
		{"GetMcpDisabled", func(c *Client) error { _, err := c.GetMcpDisabled(ctx, "ws1"); return err }},
		{"SetMcpDisabled", func(c *Client) error { return c.SetMcpDisabled(ctx, "ws1", "m1", true) }},
		{"ListWorkspaceSkills", func(c *Client) error { _, err := c.ListWorkspaceSkills(ctx, "ws1"); return err }},
		{"GetSkillsDisabled", func(c *Client) error { _, err := c.GetSkillsDisabled(ctx, "ws1"); return err }},
		{"SetSkillDisabled", func(c *Client) error { return c.SetSkillDisabled(ctx, "ws1", "s1", true) }},
		{"ListLsps", func(c *Client) error { _, err := c.ListLsps(ctx, "ws1"); return err }},
		{"StartLsps", func(c *Client) error { return c.StartLsps(ctx, "ws1", "/tmp") }},
		{"StopLsps", func(c *Client) error { return c.StopLsps(ctx, "ws1") }},
		{"GetTheme", func(c *Client) error { _, err := c.GetTheme(ctx, "ws1"); return err }},
		{"SetTheme", func(c *Client) error { return c.SetTheme(ctx, "ws1", nil) }},
		{"GetAgentInfo", func(c *Client) error { _, err := c.GetAgentInfo(ctx, "ws1"); return err }},
		{"GetProviders", func(c *Client) error { _, err := c.GetProviders(ctx, "ws1"); return err }},
		{"SetModel", func(c *Client) error {
			return c.SetModel(ctx, "ws1", "large", ScopeWorkspace, SelectedModelInfo{Model: "m1", Provider: "p1"})
		}},
		{"UpdateAgent", func(c *Client) error { return c.UpdateAgent(ctx, "ws1") }},
		{"GetDefaultSmallModel", func(c *Client) error { _, err := c.GetDefaultSmallModel(ctx, "ws1", "p1"); return err }},
		{"GetSession", func(c *Client) error { _, err := c.GetSession(ctx, "ws1", "s1"); return err }},
		{"UpdateSession", func(c *Client) error { _, err := c.UpdateSession(ctx, "ws1", Session{ID: "s1"}); return err }},
		{"DeleteSession", func(c *Client) error { return c.DeleteSession(ctx, "ws1", "s1") }},
	}
}

func TestNew(t *testing.T) {
	c := New("http://127.0.0.1:8787/")
	if got := c.BaseURL(); got != "http://127.0.0.1:8787" {
		t.Errorf("BaseURL() = %q, want trailing slash trimmed", got)
	}
	if c.hc.Timeout != 15*time.Second {
		t.Errorf("hc.Timeout = %v, want 15s default", c.hc.Timeout)
	}
}

func TestHealth(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/health" {
				t.Errorf("got %s %s, want GET /v1/health", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		if err := New(srv.URL).Health(context.Background()); err != nil {
			t.Fatalf("Health() error = %v", err)
		}
	})

	t.Run("500 with json body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requireJSONError(w, http.StatusInternalServerError, "boom")
		}))
		defer srv.Close()
		err := New(srv.URL).Health(context.Background())
		if err == nil {
			t.Fatal("Health() error = nil, want error")
		}
		if !strings.Contains(err.Error(), "boom") {
			t.Errorf("error %q does not contain server message", err)
		}
		if !strings.Contains(err.Error(), "500") {
			t.Errorf("error %q does not contain status code", err)
		}
	})

	t.Run("500 with non-json body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("oops"))
		}))
		defer srv.Close()
		err := New(srv.URL).Health(context.Background())
		if err == nil || !strings.Contains(err.Error(), "500 Internal Server Error") {
			t.Errorf("Health() error = %v, want status fallback", err)
		}
	})
}

func TestListWorkspaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/workspaces" {
			t.Errorf("got %s %s, want GET /v1/workspaces", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"w1","path":"/work/proj"},{"id":"w2","path":"/work/other"}]`))
	}))
	defer srv.Close()

	ws, err := New(srv.URL).ListWorkspaces(context.Background())
	if err != nil {
		t.Fatalf("ListWorkspaces() error = %v", err)
	}
	if len(ws) != 2 {
		t.Fatalf("len(workspaces) = %d, want 2", len(ws))
	}
	if ws[0].ID != "w1" || ws[0].Path != "/work/proj" {
		t.Errorf("ws[0] = %+v, want {w1 /work/proj}", ws[0])
	}
	if ws[1].ID != "w2" || ws[1].Path != "/work/other" {
		t.Errorf("ws[1] = %+v, want {w2 /work/other}", ws[1])
	}
}

func TestCreateSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/workspaces/ws1/sessions" {
			t.Errorf("got %s %s, want POST /v1/workspaces/ws1/sessions", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if len(body) != 1 || body["title"] != "hello" {
			t.Errorf("request body = %v, want exactly {\"title\":\"hello\"}", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"s1","title":"hello","is_busy":false,"attached_clients":0,"created_at":100,"updated_at":100}`))
	}))
	defer srv.Close()

	s, err := New(srv.URL).CreateSession(context.Background(), "ws1", "hello")
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}
	if s.ID != "s1" || s.Title != "hello" || s.CreatedAt != 100 {
		t.Errorf("session = %+v, want id s1 title hello created_at 100", s)
	}
}

func TestListSessions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/workspaces/ws1/sessions" {
			t.Errorf("got %s %s, want GET /v1/workspaces/ws1/sessions", r.Method, r.URL.Path)
		}
		// Full session JSON: is_busy, attached_clients and updated_at must
		// decode into the right fields (snake_case guard).
		_, _ = w.Write([]byte(`[
			{"id":"s1","parent_session_id":"p0","title":"t1","summary_message_id":"sm1",
			 "message_count":3,"prompt_tokens":10,"completion_tokens":20,
			 "created_at":1000,"updated_at":2000,"cost":0.5,"is_busy":true,"attached_clients":2},
			{"id":"s2","title":"t2","created_at":1,"updated_at":2,"is_busy":false,"attached_clients":0}
		]`))
	}))
	defer srv.Close()

	ss, err := New(srv.URL).ListSessions(context.Background(), "ws1")
	if err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	if len(ss) != 2 {
		t.Fatalf("len(sessions) = %d, want 2", len(ss))
	}
	s := ss[0]
	if s.ID != "s1" || s.ParentSessionID != "p0" || s.SummaryMessageID != "sm1" {
		t.Errorf("session identity fields wrong: %+v", s)
	}
	if s.MessageCount != 3 || s.PromptTokens != 10 || s.CompletionTokens != 20 {
		t.Errorf("token/count fields wrong: %+v", s)
	}
	if s.CreatedAt != 1000 || s.UpdatedAt != 2000 || s.Cost != 0.5 {
		t.Errorf("timestamp/cost fields wrong: %+v", s)
	}
	if !s.IsBusy || s.AttachedClients != 2 {
		t.Errorf("is_busy/attached_clients wrong: %+v", s)
	}
	if ss[1].IsBusy || ss[1].AttachedClients != 0 {
		t.Errorf("second session busy fields wrong: %+v", ss[1])
	}
}

func TestGetSessionMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/sessions/s1/messages"
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("got %s %s, want GET %s", r.Method, r.URL.Path, want)
		}
		_, _ = w.Write([]byte(`[
			{
				"id": "m1", "role": "user", "session_id": "s1",
				"model": "kimi", "provider": "moonshot",
				"created_at": 1, "updated_at": 2,
				"parts": [
					{"type": "text", "data": {"text": "hello world"}},
					{"type": "tool_call", "data": {"id": "tc1", "name": "bash", "input": "{\"cmd\":\"ls\"}", "finished": true}},
					{"type": "tool_result", "data": {"tool_call_id": "tc1", "name": "bash", "content": "file1\nfile2",
					 "data": "raw", "mime_type": "text/plain", "metadata": "meta", "is_error": false}},
					{"type": "shell_command", "data": {"command": "ls -la", "output": "total 0", "exit_code": 1}},
					{"type": "finish", "data": {"reason": "end_turn", "message": "done"}},
					{"type": "image_url", "data": {"url": "https://example.com/x.png"}}
				]
			}
		]`))
	}))
	defer srv.Close()

	msgs, err := New(srv.URL).GetSessionMessages(context.Background(), "ws1", "s1")
	if err != nil {
		t.Fatalf("GetSessionMessages() error = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(msgs))
	}
	m := msgs[0]
	if m.ID != "m1" || m.Role != "user" || m.SessionID != "s1" {
		t.Errorf("message identity wrong: %+v", m)
	}
	if m.Model != "kimi" || m.Provider != "moonshot" || m.CreatedAt != 1 || m.UpdatedAt != 2 {
		t.Errorf("message metadata wrong: %+v", m)
	}
	wantTypes := []string{"text", "tool_call", "tool_result", "shell_command", "finish", "image_url"}
	if len(m.Parts) != len(wantTypes) {
		t.Fatalf("len(parts) = %d, want %d", len(m.Parts), len(wantTypes))
	}
	for i, wt := range wantTypes {
		if m.Parts[i].Type != wt {
			t.Errorf("parts[%d].Type = %q, want %q", i, m.Parts[i].Type, wt)
		}
		if !json.Valid(m.Parts[i].Data) {
			t.Errorf("parts[%d].Data is not valid JSON: %s", i, m.Parts[i].Data)
		}
	}
	var textData struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Parts[0].Data, &textData); err != nil || textData.Text != "hello world" {
		t.Errorf("text part data = %s, want text hello world", m.Parts[0].Data)
	}
}

func TestSendMessage(t *testing.T) {
	t.Run("accepted 202 when agent already ready", func(t *testing.T) {
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws1/agent":
				// is_ready=true：不该触发 init
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"is_busy":false,"is_ready":true}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws1/agent":
				body := decodeBody(t, r)
				if len(body) != 2 || body["session_id"] != "s1" || body["prompt"] != "hi" {
					t.Errorf("request body = %v, want exactly {session_id, prompt}", body)
				}
				w.WriteHeader(http.StatusAccepted)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		msg := AgentMessage{SessionID: "s1", Prompt: "hi"}
		if err := New(srv.URL).SendMessage(context.Background(), "ws1", msg); err != nil {
			t.Fatalf("SendMessage() error = %v", err)
		}
		want := []string{
			"GET /v1/workspaces/ws1/agent",
			"POST /v1/workspaces/ws1/agent",
		}
		if !reflect.DeepEqual(paths, want) {
			t.Fatalf("requests = %v, want %v", paths, want)
		}
	})

	t.Run("inits agent when not ready", func(t *testing.T) {
		var inited bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws1/agent":
				if inited {
					w.Write([]byte(`{"is_ready":true}`))
				} else {
					w.Write([]byte(`{"is_ready":false}`))
				}
			case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws1/agent/init":
				body := decodeBody(t, r)
				if v, ok := body["interactive"]; !ok || v != false {
					t.Errorf("init body = %v, want interactive=false", body)
				}
				inited = true
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces/ws1/agent":
				w.WriteHeader(http.StatusAccepted)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
		}))
		defer srv.Close()

		if err := New(srv.URL).SendMessage(context.Background(), "ws1", AgentMessage{}); err != nil {
			t.Fatalf("SendMessage() error = %v", err)
		}
		if !inited {
			t.Fatal("SendMessage() should have called /agent/init when is_ready=false")
		}
	})

	t.Run("200 is not accepted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/workspaces/ws1/agent" {
				w.Write([]byte(`{"is_ready":true}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		err := New(srv.URL).SendMessage(context.Background(), "ws1", AgentMessage{})
		if err == nil || !strings.Contains(err.Error(), "202") {
			t.Errorf("SendMessage() error = %v, want 202 expectation failure", err)
		}
	})
}

func TestCancelSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/agent/sessions/s1/cancel"
		if r.Method != http.MethodPost || r.URL.Path != want {
			t.Errorf("got %s %s, want POST %s", r.Method, r.URL.Path, want)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := New(srv.URL).CancelSession(context.Background(), "ws1", "s1"); err != nil {
		t.Fatalf("CancelSession() error = %v", err)
	}
}

func TestGrantPermission(t *testing.T) {
	t.Run("resolved", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/workspaces/ws1/permissions/grant" {
				t.Errorf("got %s %s, want POST /v1/workspaces/ws1/permissions/grant", r.Method, r.URL.Path)
			}
			body := decodeBody(t, r)
			if body["action"] != "allow" {
				t.Errorf("action = %v, want allow", body["action"])
			}
			perm, ok := body["permission"].(map[string]any)
			if !ok {
				t.Fatalf("permission key missing or not an object: %v", body)
			}
			if perm["session_id"] != "s1" || perm["tool_call_id"] != "tc1" || perm["tool_name"] != "bash" {
				t.Errorf("permission fields wrong: %v", perm)
			}
			if _, ok := perm["params"]; !ok {
				t.Errorf("permission.params missing: %v", perm)
			}
			_, _ = w.Write([]byte(`{"resolved":true}`))
		}))
		defer srv.Close()

		req := PermissionGrant{
			Permission: PermissionRequest{
				ID:         "p1",
				SessionID:  "s1",
				ToolCallID: "tc1",
				ToolName:   "bash",
				Action:     "run",
				Params:     map[string]any{"cmd": "ls"},
				Path:       "/tmp",
			},
			Action: "allow",
		}
		resolved, err := New(srv.URL).GrantPermission(context.Background(), "ws1", req)
		if err != nil {
			t.Fatalf("GrantPermission() error = %v", err)
		}
		if !resolved {
			t.Error("resolved = false, want true")
		}
	})

	t.Run("already resolved is not an error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"resolved":false}`))
		}))
		defer srv.Close()
		resolved, err := New(srv.URL).GrantPermission(context.Background(), "ws1", PermissionGrant{})
		if err != nil {
			t.Fatalf("GrantPermission() error = %v, want nil for resolved=false", err)
		}
		if resolved {
			t.Error("resolved = true, want false")
		}
	})
}

func TestAnswerQuestions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/workspaces/ws1/questions/answer" {
			t.Errorf("got %s %s, want POST /v1/workspaces/ws1/questions/answer", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["batch_request_id"] != "b1" {
			t.Errorf("batch_request_id = %v, want b1", body["batch_request_id"])
		}
		responses, ok := body["responses"].([]any)
		if !ok || len(responses) != 2 {
			t.Fatalf("responses = %v, want 2 entries", body["responses"])
		}
		r1, ok := responses[0].(map[string]any)
		if !ok || r1["request_id"] != "q1" {
			t.Errorf("responses[0] = %v, want request_id q1", responses[0])
		}
		selected, ok := r1["selected_ids"].([]any)
		if !ok || len(selected) != 1 || selected[0] != "c1" {
			t.Errorf("responses[0].selected_ids = %v, want [c1]", r1["selected_ids"])
		}
		r2, ok := responses[1].(map[string]any)
		if !ok || r2["yes"] != true {
			t.Errorf("responses[1] = %v, want yes true", responses[1])
		}
		_, _ = w.Write([]byte(`{"resolved":true}`))
	}))
	defer srv.Close()

	yes := true
	req := QuestionAnswer{
		BatchRequestID: "b1",
		Responses: []QuestionResponse{
			{QuestionID: "q1", SelectedIDs: []string{"c1"}},
			{QuestionID: "q2", Yes: &yes},
		},
	}
	if err := New(srv.URL).AnswerQuestions(context.Background(), "ws1", req); err != nil {
		t.Fatalf("AnswerQuestions() error = %v", err)
	}
}

func TestCancelQuestions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/workspaces/ws1/questions/cancel" {
			t.Errorf("got %s %s, want POST /v1/workspaces/ws1/questions/cancel", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if len(body) != 1 || body["batch_request_id"] != "b2" {
			t.Errorf("request body = %v, want exactly {\"batch_request_id\":\"b2\"}", body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := New(srv.URL).CancelQuestions(context.Background(), "ws1", "b2"); err != nil {
		t.Fatalf("CancelQuestions() error = %v", err)
	}
}

func TestListFileTrackerFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/sessions/s1/filetracker/files"
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("got %s %s, want GET %s", r.Method, r.URL.Path, want)
		}
		// The server returns a plain array of path strings.
		_, _ = w.Write([]byte(`["a.go","b/c.go","d e.txt"]`))
	}))
	defer srv.Close()

	files, err := New(srv.URL).ListFileTrackerFiles(context.Background(), "ws1", "s1")
	if err != nil {
		t.Fatalf("ListFileTrackerFiles() error = %v", err)
	}
	want := []string{"a.go", "b/c.go", "d e.txt"}
	if len(files) != len(want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	for i := range want {
		if files[i] != want[i] {
			t.Errorf("files[%d] = %q, want %q", i, files[i], want[i])
		}
	}
}

func TestGetPermissionMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 权限模式没有独立 GET：只能读工作区详情。
		// GET /permissions/mode 实测 405，走那条路会永远失败。
		if r.Method != http.MethodGet || r.URL.Path != "/v1/workspaces/ws1" {
			t.Errorf("got %s %s, want GET /v1/workspaces/ws1", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"id":"ws1","path":"/work","permission_mode":"yolo"}`))
	}))
	defer srv.Close()

	mode, err := New(srv.URL).GetPermissionMode(context.Background(), "ws1")
	if err != nil {
		t.Fatalf("GetPermissionMode() error = %v", err)
	}
	if mode != "yolo" {
		t.Errorf("mode = %q, want yolo", mode)
	}
}

func TestSetPermissionMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/permissions/mode"
		if r.Method != http.MethodPost || r.URL.Path != want {
			t.Errorf("got %s %s, want POST %s", r.Method, r.URL.Path, want)
		}
		body := decodeBody(t, r)
		if len(body) != 1 || body["mode"] != "yolo" {
			t.Errorf("request body = %v, want exactly {\"mode\":\"yolo\"}", body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := New(srv.URL).SetPermissionMode(context.Background(), "ws1", "yolo"); err != nil {
		t.Fatalf("SetPermissionMode() error = %v", err)
	}
}

func TestRuntimeEndpoints(t *testing.T) {
	t.Run("mcp disabled toggle", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want := "/v1/workspaces/ws1/mcp/disabled"
			if r.URL.Path != want {
				t.Errorf("path = %s, want %s", r.URL.Path, want)
			}
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`["alpha"]`))
				return
			}
			body := decodeBody(t, r)
			if body["name"] != "beta" || body["disabled"] != true {
				t.Errorf("body = %v, want name=beta disabled=true", body)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		c := New(srv.URL)
		off, err := c.GetMcpDisabled(context.Background(), "ws1")
		if err != nil || len(off) != 1 || off[0] != "alpha" {
			t.Fatalf("GetMcpDisabled() = %v, %v", off, err)
		}
		if err := c.SetMcpDisabled(context.Background(), "ws1", "beta", true); err != nil {
			t.Fatalf("SetMcpDisabled() error = %v", err)
		}
	})

	t.Run("lsp stop has no body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want := "/v1/workspaces/ws1/lsps/stop"
			if r.Method != http.MethodPost || r.URL.Path != want {
				t.Errorf("got %s %s, want POST %s", r.Method, r.URL.Path, want)
			}
			if r.ContentLength > 0 {
				t.Errorf("ContentLength = %d, want 0", r.ContentLength)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		if err := New(srv.URL).StopLsps(context.Background(), "ws1"); err != nil {
			t.Fatalf("StopLsps() error = %v", err)
		}
	})

	t.Run("lsp start sends path", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/workspaces/ws1/lsps/start" {
				t.Errorf("path = %s", r.URL.Path)
			}
			if body := decodeBody(t, r); body["path"] != "/work" {
				t.Errorf("body = %v, want path=/work", body)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		if err := New(srv.URL).StartLsps(context.Background(), "ws1", "/work"); err != nil {
			t.Fatalf("StartLsps() error = %v", err)
		}
	})

	t.Run("theme wraps value", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"theme":{"base":"dark"}}`))
				return
			}
			body := decodeBody(t, r)
			inner, ok := body["theme"].(map[string]any)
			if !ok || inner["base"] != "light" {
				t.Errorf("body = %v, want theme.base=light", body)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		c := New(srv.URL)
		raw, err := c.GetTheme(context.Background(), "ws1")
		if err != nil || !strings.Contains(string(raw), "dark") {
			t.Fatalf("GetTheme() = %s, %v", raw, err)
		}
		if err := c.SetTheme(context.Background(), "ws1", map[string]any{"base": "light"}); err != nil {
			t.Fatalf("SetTheme() error = %v", err)
		}
	})
}

func TestGetAgentInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/agent"
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("got %s %s, want GET %s", r.Method, r.URL.Path, want)
		}
		_, _ = w.Write([]byte(`{
			"is_busy": true, "is_ready": false,
			"model": {"id": "kimi-k2", "name": "Kimi K2", "context_window": 262144, "extra": "ignored"},
			"model_cfg": {"model": "kimi-k2", "provider": "moonshot", "extra": "ignored"}
		}`))
	}))
	defer srv.Close()

	info, err := New(srv.URL).GetAgentInfo(context.Background(), "ws1")
	if err != nil {
		t.Fatalf("GetAgentInfo() error = %v", err)
	}
	if !info.IsBusy || info.IsReady {
		t.Errorf("busy/ready = %v/%v, want true/false", info.IsBusy, info.IsReady)
	}
	if info.Model.ID != "kimi-k2" || info.Model.ContextWindow != 262144 {
		t.Errorf("model = %+v, want id kimi-k2 context_window 262144", info.Model)
	}
	if info.ModelCfg.Model != "kimi-k2" || info.ModelCfg.Provider != "moonshot" {
		t.Errorf("model_cfg = %+v, want {kimi-k2 moonshot}", info.ModelCfg)
	}
}

func TestGetProviders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/providers"
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("got %s %s, want GET %s", r.Method, r.URL.Path, want)
		}
		_, _ = w.Write([]byte(`[
			{"id": "moonshot", "name": "Moonshot", "extra": "ignored", "models": [
				{"id": "kimi-k2", "name": "Kimi K2", "context_window": 262144},
				{"id": "k3", "name": "Kimi K3", "context_window": 65536, "extra": "ignored"}
			]},
			{"id": "anthropic", "name": "Anthropic", "models": [
				{"id": "opus", "name": "Claude Opus", "context_window": 200000}
			]}
		]`))
	}))
	defer srv.Close()

	providers, err := New(srv.URL).GetProviders(context.Background(), "ws1")
	if err != nil {
		t.Fatalf("GetProviders() error = %v", err)
	}
	if len(providers) != 2 {
		t.Fatalf("len(providers) = %d, want 2", len(providers))
	}
	if providers[0].ID != "moonshot" || providers[0].Name != "Moonshot" {
		t.Errorf("providers[0] = %+v, want {moonshot Moonshot}", providers[0])
	}
	if len(providers[0].Models) != 2 {
		t.Fatalf("providers[0].Models = %+v, want 2 entries", providers[0].Models)
	}
	if providers[0].Models[1].ID != "k3" || providers[0].Models[1].ContextWindow != 65536 {
		t.Errorf("providers[0].Models[1] = %+v, want id k3 context_window 65536", providers[0].Models[1])
	}
	if providers[1].Models[0].Name != "Claude Opus" {
		t.Errorf("providers[1].Models[0] = %+v, want name Claude Opus", providers[1].Models[0])
	}
}

func TestSetModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/config/model"
		if r.Method != http.MethodPost || r.URL.Path != want {
			t.Errorf("got %s %s, want POST %s", r.Method, r.URL.Path, want)
		}
		body := decodeBody(t, r)
		if body["scope"] != float64(ScopeWorkspace) || body["model_type"] != "small" {
			t.Errorf("scope/model_type = %v/%v, want %d/small", body["scope"], body["model_type"], ScopeWorkspace)
		}
		model, ok := body["model"].(map[string]any)
		if !ok {
			t.Fatalf("model key missing or not an object: %v", body)
		}
		if model["model"] != "k3" || model["provider"] != "moonshot" {
			t.Errorf("model = %v, want {model:k3 provider:moonshot}", model)
		}
		if len(body) != 3 {
			t.Errorf("request body has %d keys, want exactly 3: %v", len(body), body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	model := SelectedModelInfo{Model: "k3", Provider: "moonshot"}
	if err := New(srv.URL).SetModel(context.Background(), "ws1", "small", ScopeWorkspace, model); err != nil {
		t.Fatalf("SetModel() error = %v", err)
	}
}

func TestInitAgent(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		body := decodeBody(t, r)
		if v, ok := body["interactive"]; !ok || v != false {
			t.Errorf("init body = %v, want interactive=false", body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := New(srv.URL).InitAgent(context.Background(), "ws1"); err != nil {
		t.Fatalf("InitAgent() error = %v", err)
	}
	// 路径写错会变成 update，那在全新工作区上是 500，测试必须钉死它。
	if want := "/v1/workspaces/ws1/agent/init"; gotPath != want {
		t.Fatalf("path = %q, want %q", gotPath, want)
	}
}

func TestUpdateAgent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/agent/update"
		if r.Method != http.MethodPost || r.URL.Path != want {
			t.Errorf("got %s %s, want POST %s", r.Method, r.URL.Path, want)
		}
		if r.Body == nil {
			t.Error("request body should be nil")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := New(srv.URL).UpdateAgent(context.Background(), "ws1"); err != nil {
		t.Fatalf("UpdateAgent() error = %v", err)
	}
}

func TestGetDefaultSmallModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workspaces/ws1/agent/default-small-model" {
			t.Errorf("path = %q, want /v1/workspaces/ws1/agent/default-small-model", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		// provider_id 含空格:query 转义后服务器端解析回来必须原值。
		if got := r.URL.Query().Get("provider_id"); got != "moon shot" {
			t.Errorf("provider_id = %q, want %q (raw query %q)", got, "moon shot", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"model":"k3","provider":"moon shot","extra":"ignored"}`))
	}))
	defer srv.Close()

	info, err := New(srv.URL).GetDefaultSmallModel(context.Background(), "ws1", "moon shot")
	if err != nil {
		t.Fatalf("GetDefaultSmallModel() error = %v", err)
	}
	if info.Model != "k3" || info.Provider != "moon shot" {
		t.Errorf("info = %+v, want {k3 moon shot}", info)
	}
}

func TestGetSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/sessions/s1"
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("got %s %s, want GET %s", r.Method, r.URL.Path, want)
		}
		_, _ = w.Write([]byte(`{"id":"s1","title":"hello","is_busy":true,"created_at":100,"updated_at":200}`))
	}))
	defer srv.Close()

	s, err := New(srv.URL).GetSession(context.Background(), "ws1", "s1")
	if err != nil {
		t.Fatalf("GetSession() error = %v", err)
	}
	if s.ID != "s1" || s.Title != "hello" || !s.IsBusy {
		t.Errorf("session = %+v, want id s1 title hello busy true", s)
	}
}

func TestUpdateSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/sessions/s1"
		if r.Method != http.MethodPut || r.URL.Path != want {
			t.Errorf("got %s %s, want PUT %s", r.Method, r.URL.Path, want)
		}
		// PUT body = 完整 Session 对象(重命名前先 GET 全量再改 title 回传)。
		body := decodeBody(t, r)
		if body["id"] != "s1" || body["title"] != "renamed" {
			t.Errorf("request body = %v, want id s1 title renamed", body)
		}
		if body["prompt_tokens"] != float64(10) || body["completion_tokens"] != float64(20) {
			t.Errorf("token fields wrong: %v", body)
		}
		todos, ok := body["todos"].([]any)
		if !ok || len(todos) != 1 {
			t.Errorf("todos = %v, want one todo preserved on PUT", body["todos"])
		}
		_, _ = w.Write([]byte(`{"id":"s1","title":"renamed","prompt_tokens":10,"completion_tokens":20}`))
	}))
	defer srv.Close()

	sess := Session{
		ID: "s1", Title: "renamed", PromptTokens: 10, CompletionTokens: 20,
		Todos: []json.RawMessage{json.RawMessage(`{"content":"x","status":"pending","active_form":""}`)},
	}
	got, err := New(srv.URL).UpdateSession(context.Background(), "ws1", sess)
	if err != nil {
		t.Fatalf("UpdateSession() error = %v", err)
	}
	if got.Title != "renamed" || got.PromptTokens != 10 {
		t.Errorf("updated = %+v, want title renamed prompt_tokens 10", got)
	}
}

func TestDeleteSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v1/workspaces/ws1/sessions/s1"
		if r.Method != http.MethodDelete || r.URL.Path != want {
			t.Errorf("got %s %s, want DELETE %s", r.Method, r.URL.Path, want)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := New(srv.URL).DeleteSession(context.Background(), "ws1", "s1"); err != nil {
		t.Fatalf("DeleteSession() error = %v", err)
	}
}

func TestMessagePartUnmarshal(t *testing.T) {
	cases := []struct {
		name     string
		json     string
		wantType string
		wantData map[string]any
	}{
		{
			name:     "text",
			json:     `{"type":"text","data":{"text":"hello world"}}`,
			wantType: "text",
			wantData: map[string]any{"text": "hello world"},
		},
		{
			name:     "reasoning",
			json:     `{"type":"reasoning","data":{"thinking":"hmm","signature":"sig1"}}`,
			wantType: "reasoning",
			wantData: map[string]any{"thinking": "hmm", "signature": "sig1"},
		},
		{
			name:     "tool_call",
			json:     `{"type":"tool_call","data":{"id":"tc1","name":"bash","input":"{\"cmd\":\"ls\"}","finished":true}}`,
			wantType: "tool_call",
			wantData: map[string]any{"id": "tc1", "name": "bash", "input": `{"cmd":"ls"}`, "finished": true},
		},
		{
			name: "tool_result",
			json: `{"type":"tool_result","data":{"tool_call_id":"tc1","name":"bash","content":"out","data":"d",
					"mime_type":"text/plain","metadata":"m","is_error":true}}`,
			wantType: "tool_result",
			wantData: map[string]any{
				"tool_call_id": "tc1", "name": "bash", "content": "out", "data": "d",
				"mime_type": "text/plain", "metadata": "m", "is_error": true,
			},
		},
		{
			name:     "shell_command",
			json:     `{"type":"shell_command","data":{"command":"ls","output":"o","exit_code":1}}`,
			wantType: "shell_command",
			wantData: map[string]any{"command": "ls", "output": "o", "exit_code": float64(1)},
		},
		{
			name:     "finish",
			json:     `{"type":"finish","data":{"reason":"end_turn","message":"done"}}`,
			wantType: "finish",
			wantData: map[string]any{"reason": "end_turn", "message": "done"},
		},
		{
			name:     "image_url",
			json:     `{"type":"image_url","data":{"url":"https://example.com/x.png"}}`,
			wantType: "image_url",
			wantData: map[string]any{"url": "https://example.com/x.png"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p MessagePart
			if err := json.Unmarshal([]byte(tc.json), &p); err != nil {
				t.Fatalf("Unmarshal(%s) error = %v", tc.json, err)
			}
			if p.Type != tc.wantType {
				t.Errorf("Type = %q, want %q", p.Type, tc.wantType)
			}
			var data map[string]any
			if err := json.Unmarshal(p.Data, &data); err != nil {
				t.Fatalf("Data unmarshal error = %v", err)
			}
			if !reflect.DeepEqual(data, tc.wantData) {
				t.Errorf("Data = %v, want %v", data, tc.wantData)
			}
		})
	}
}

func TestClientErrorStatuses(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requireJSONError(w, status, "boom")
			}))
			defer srv.Close()
			c := New(srv.URL)
			for _, mc := range allMethodCalls() {
				t.Run(mc.name, func(t *testing.T) {
					err := mc.call(c)
					if err == nil {
						t.Fatal("error = nil, want error")
					}
					if !strings.Contains(err.Error(), "boom") {
						t.Errorf("error %q does not contain server message", err)
					}
					if !strings.Contains(err.Error(), http.StatusText(status)) {
						t.Errorf("error %q does not contain status %d", err, status)
					}
				})
			}
		})
	}
}

func TestClientConnectionRefused(t *testing.T) {
	c := New(closedPortBaseURL(t))
	for _, mc := range allMethodCalls() {
		t.Run(mc.name, func(t *testing.T) {
			err := mc.call(c)
			if err == nil {
				t.Fatal("error = nil, want connection error")
			}
			if !strings.Contains(err.Error(), "crush server 不可达") {
				t.Errorf("error %q does not contain unreachable hint", err)
			}
		})
	}
}
