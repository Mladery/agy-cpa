package api

import (
	"encoding/json"
	"testing"
)

// TestFilterGemAppModels covers the three catalogue shapes that flow through
// /models: the OpenAI list, the Gemini list, and the Codex client catalogue
// (keyed by "slug", which must survive untouched).
func TestFilterGemAppModels(t *testing.T) {
	openaiBody := []byte(`{"object":"list","data":[{"id":"gemini-3.8-flash"},{"id":"robin-gemini-pro"}]}`)
	out, ok := filterGemAppModels(openaiBody, nil)
	if !ok {
		t.Fatal("openai-shaped body must be recognised")
	}
	var got struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Data) != 1 || got.Data[0]["id"] != "gemini-3.8-flash" {
		t.Fatalf("robin- entry must be dropped, got %v", got.Data)
	}

	geminiBody := []byte(`{"models":[{"name":"models/gemini-3.8-flash"},{"name":"models/robin-gemini-flash"}]}`)
	out, ok = filterGemAppModels(geminiBody, nil)
	if !ok {
		t.Fatal("gemini-shaped body must be recognised")
	}
	var gem struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(out, &gem); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(gem.Models) != 1 || gem.Models[0]["name"] != "models/gemini-3.8-flash" {
		t.Fatalf("gemini robin- entry must be dropped, got %v", gem.Models)
	}

	// The codex catalogue has no id/name fields at all; every entry must stay.
	codexBody := []byte(`{"models":[{"slug":"gpt-5.5"},{"slug":"custom-codex-model-test"}]}`)
	out, ok = filterGemAppModels(codexBody, nil)
	if !ok {
		t.Fatal("codex-shaped body must be recognised")
	}
	var codex struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(out, &codex); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(codex.Models) != 2 {
		t.Fatalf("entries without id/name must be kept, got %v", codex.Models)
	}
}

// TestFilterGemAppModelsKeepsOnlyOwnedRobinEntries is the disclosure control.
//
// The catalogue aggregates every client in the global registry, so a caller who
// owns one browser sees the robin-* entries of every other connection as well.
// Those entries are visible but impossible to call (selection refuses another
// account's browser), which is exactly the "listed but always fails" shape the
// channel was reported with. Only the caller's own models may survive.
func TestFilterGemAppModelsKeepsOnlyOwnedRobinEntries(t *testing.T) {
	body := []byte(`{"object":"list","data":[
		{"id":"gemini-3.8-flash"},
		{"id":"robin-gemini-auto"},
		{"id":"robin-gemini-everyday-help"}
	]}`)
	allowed := map[string]struct{}{"robin-gemini-auto": {}}
	out, ok := filterGemAppModels(body, allowed)
	if !ok {
		t.Fatal("openai-shaped body must be recognised")
	}
	var got struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ids := make([]string, 0, len(got.Data))
	for _, item := range got.Data {
		ids = append(ids, item["id"].(string))
	}
	if len(ids) != 2 || ids[0] != "gemini-3.8-flash" || ids[1] != "robin-gemini-auto" {
		t.Fatalf("expected the caller's model plus non-robin entries, got %v", ids)
	}
}

// TestFilterGemAppModelsMatchesCaseInsensitively keeps a differently-cased
// registry identifier from hiding a model the caller actually owns.
func TestFilterGemAppModelsMatchesCaseInsensitively(t *testing.T) {
	body := []byte(`{"data":[{"id":"Robin-Gemini-Auto"}]}`)
	allowed := map[string]struct{}{"robin-gemini-auto": {}}
	out, ok := filterGemAppModels(body, allowed)
	if !ok {
		t.Fatal("body must be recognised")
	}
	var got struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Data) != 1 {
		t.Fatalf("owned model was hidden by casing, got %v", got.Data)
	}
}
