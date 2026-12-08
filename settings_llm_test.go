package main

import (
	"encoding/json"
	"testing"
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
