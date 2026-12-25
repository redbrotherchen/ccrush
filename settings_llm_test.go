package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ccrush/internal/crushapi"
)

func TestModelConfigFromSpecKeepsThinking(t *testing.T) {
	existing := map[string]any{"reasoning": map[string]any{"thinking": "toggleable"}}
	out := modelConfigFromSpec("m1", llmModelSpec{Name: "M1"}, existing)
	b, _ := json.Marshal(out)
	t.Logf("%s", b)
	if r, _ := out["reasoning"].(map[string]any); r["thinking"] != "toggleable" {
		t.Fatalf("thinking lost: %v", r)
	}
}

func TestParseLLMProvidersDedupesModels(t *testing.T) {
	cfg := map[string]any{
		"providers": map[string]any{
			"p1": map[string]any{
				"id":       "p1",
				"name":     "P1",
				"base_url": "http://x/v1",
				"type":     "completions",
				"api_key":  "sk-1234567890",
				"models": []any{
					map[string]any{"id": "m1", "reasoning": map[string]any{"thinking": "toggleable"}},
					map[string]any{"id": "m1", "reasoning": map[string]any{"thinking": "never"}},
					map[string]any{"id": "m2"},
				},
			},
		},
	}
	got := parseLLMProviders(cfg)
	if len(got) != 1 {
		t.Fatalf("want 1 provider, got %d", len(got))
	}
	p := got[0]
	if len(p.Models) != 2 {
		t.Fatalf("want 2 models, got %v", p.Models)
	}
	if p.Auth != "bearer" {
		t.Fatalf("want bearer for completions, got %s", p.Auth)
	}
	if p.APIKeyMask != "****7890" {
		t.Fatalf("bad mask %s", p.APIKeyMask)
	}
}

// crush v1.2.0 起 GET /config 把所有密钥替换为 "[redacted]"。回读必须把它
// 当「未回传真实密钥」，而不是把哨兵当密钥去发探测请求。
func TestParseLLMProvidersIgnoresRedactedKey(t *testing.T) {
	cfg := map[string]any{
		"providers": map[string]any{
			"p1": map[string]any{
				"id":       "p1",
				"base_url": "http://x/v1",
				"type":     "completions",
				"api_key":  redactedValue,
				"models":   []any{map[string]any{"id": "m1"}},
			},
		},
	}
	p := parseLLMProviders(cfg)[0]
	if p.APIKeySet || p.APIKeyMask != "" {
		t.Fatalf("redacted key must not be treated as a real key: set=%v mask=%q", p.APIKeySet, p.APIKeyMask)
	}
}

func TestResolveRefIgnoresRedactedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workspaces/ws1/config" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"providers":{"p1":{"base_url":"http://x/v1","type":"completions","api_key":"[redacted]"}}}`))
	}))
	defer srv.Close()

	a := &app{crush: crushapi.New(srv.URL)}
	got, err := a.resolveRef(context.Background(), "ws1", providerRef{ProviderID: "p1"})
	if err != nil {
		t.Fatalf("resolveRef: %v", err)
	}
	if got.apiKey != "" {
		t.Fatalf("apiKey = %q, want empty for redacted config", got.apiKey)
	}
}

// ensureAgentApplied 的核心契约：全新工作区（没有 agent）时 update 会 500
// `agent configuration is missing`，这时必须自动 init 再 update 一次，
// 而不是把「保存配置失败」甩给用户——配置其实早就落盘了。
func TestEnsureAgentAppliedInitializesMissingAgent(t *testing.T) {
	var order []string
	initialized := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/workspaces/ws1/agent/update":
			order = append(order, "update")
			if !initialized {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"agent configuration is missing"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/v1/workspaces/ws1/agent/init":
			order = append(order, "init")
			initialized = true
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := &app{crush: crushapi.New(srv.URL)}
	if err := a.ensureAgentApplied(context.Background(), "ws1", "重载模型"); err != nil {
		t.Fatalf("ensureAgentApplied() error = %v", err)
	}
	want := []string{"update", "init", "update"}
	if len(order) != len(want) {
		t.Fatalf("call order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("call order = %v, want %v", order, want)
		}
	}
}

// 其它错误不该被 init 掩盖：init 修不了鉴权错、磁盘错，硬试只会多一次无谓调用。
func TestEnsureAgentAppliedDoesNotInitOnOtherErrors(t *testing.T) {
	var initCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/workspaces/ws1/agent/init" {
			initCalled = true
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"boom"}`))
	}))
	defer srv.Close()

	a := &app{crush: crushapi.New(srv.URL)}
	err := a.ensureAgentApplied(context.Background(), "ws1", "重载模型")
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if initCalled {
		t.Fatal("init must not be called for unrelated errors")
	}
	if !strings.Contains(err.Error(), "重载模型失败") {
		t.Fatalf("error should carry the label, got %q", err)
	}
}
