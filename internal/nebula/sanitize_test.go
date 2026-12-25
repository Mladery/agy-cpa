package nebula

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func filtered(t *testing.T, body string) (map[string]any, []string) {
	t.Helper()
	out, notes := filterChatRequest([]byte(body))
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("filtered body is not JSON: %v (%s)", err, out)
	}
	return payload, notes
}

func noted(notes []string, want string) bool {
	for _, n := range notes {
		if n == want {
			return true
		}
	}
	return false
}

func num(t *testing.T, payload map[string]any, key string) float64 {
	t.Helper()
	v, ok := payload[key].(float64)
	if !ok {
		t.Fatalf("%s = %#v, want a number", key, payload[key])
	}
	return v
}

// The failure this filter exists for: max_tokens 8 is legal on the chat wire and
// a hard 400 on the responses wire. Every channel now gets the same value.
func TestFilterClampsTokenBudget(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	if got := num(t, payload, "max_tokens"); got != 16 {
		t.Fatalf("max_tokens = %v, want 16", got)
	}
	if !noted(notes, "max_tokens") {
		t.Fatalf("clamp not reported: %v", notes)
	}
	if _, ok := payload["max_completion_tokens"]; ok {
		t.Fatal("the unused spelling must not be added")
	}
}

// Sending both spellings is ambiguous and several gateways reject the pair.
func TestFilterKeepsOneBudgetSpelling(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":64,"max_completion_tokens":128}`)
	if _, ok := payload["max_tokens"]; ok {
		t.Fatal("max_tokens should be dropped when max_completion_tokens is present")
	}
	if got := num(t, payload, "max_completion_tokens"); got != 128 {
		t.Fatalf("max_completion_tokens = %v, want 128", got)
	}
	if !noted(notes, "max_tokens") {
		t.Fatalf("drop not reported: %v", notes)
	}
}

func TestFilterClampsSamplingValues(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"temperature":1.9,"top_p":5,"presence_penalty":9,"frequency_penalty":-7,"n":3}`)

	if got := num(t, payload, "temperature"); got != 1 {
		t.Fatalf("temperature = %v, want 1 (Claude ceiling)", got)
	}
	if got := num(t, payload, "top_p"); got != 1 {
		t.Fatalf("top_p = %v, want 1", got)
	}
	if got := num(t, payload, "presence_penalty"); got != 2 {
		t.Fatalf("presence_penalty = %v, want 2", got)
	}
	if got := num(t, payload, "frequency_penalty"); got != -2 {
		t.Fatalf("frequency_penalty = %v, want -2", got)
	}
	if got := num(t, payload, "n"); got != 1 {
		t.Fatalf("n = %v, want 1", got)
	}
	for _, key := range []string{"temperature", "top_p", "presence_penalty", "frequency_penalty", "n"} {
		if !noted(notes, key) {
			t.Fatalf("%s clamp not reported: %v", key, notes)
		}
	}
}

func TestFilterDropsUnknownAndNullFields(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"extra_body":{"x":1},"thinking":{"type":"enabled"},"cache_control":{"type":"ephemeral"},
		"stream_options":{"include_usage":true},"logprobs":false,"tools":null,"metadata":null,
		"response_format":null,"seed":"abc"}`)

	for _, key := range []string{"extra_body", "thinking", "cache_control", "stream_options", "logprobs", "tools", "metadata", "response_format", "seed"} {
		if _, ok := payload[key]; ok {
			t.Fatalf("%s should have been dropped: %v", key, payload)
		}
	}
	for _, key := range []string{"extra_body", "thinking", "cache_control", "seed"} {
		if !noted(notes, key) {
			t.Fatalf("%s drop not reported: %v", key, notes)
		}
	}
}

// stream_options only means something on a streaming request.
func TestFilterKeepsStreamOptionsOnlyWhenStreaming(t *testing.T) {
	payload, _ := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`)
	opts, ok := payload["stream_options"].(map[string]any)
	if !ok || opts["include_usage"] != true {
		t.Fatalf("stream_options = %#v", payload["stream_options"])
	}
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream_options":{"include_usage":true}}`)
	if _, ok := payload["stream_options"]; ok || !noted(notes, "stream_options") {
		t.Fatalf("stream_options should be dropped on a non-streaming request: %v %v", payload, notes)
	}
}

func TestFilterNormalisesMessages(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[
		{"role":"developer","content":"be brief"},
		{"role":"human","content":[{"type":"input_text","text":"hi"},{"type":"text","text":"there"},{"type":"audio","audio_url":"x"}]},
		{"role":"ai","content":"hel","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},
		{"role":"tool","content":"42"},
		{"role":"wizard","content":"?"}
	]}`)

	msgs, _ := payload["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("kept %d messages, want 3 (tool without id and unknown role are gone): %#v", len(msgs), msgs)
	}
	first := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("developer role = %v, want system", first["role"])
	}
	second := msgs[1].(map[string]any)
	if second["role"] != "user" {
		t.Fatalf("human role = %v, want user", second["role"])
	}
	parts, _ := second["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("kept %d parts, want 2 (audio part dropped): %#v", len(parts), parts)
	}
	for _, p := range parts {
		if p.(map[string]any)["type"] != "text" {
			t.Fatalf("part type = %v, want text", p.(map[string]any)["type"])
		}
	}
	third := msgs[2].(map[string]any)
	if third["role"] != "assistant" {
		t.Fatalf("ai role = %v, want assistant", third["role"])
	}
	if _, ok := third["tool_calls"]; !ok {
		t.Fatal("tool_calls were lost")
	}
	if !noted(notes, "messages[3]") || !noted(notes, "messages[4]") {
		t.Fatalf("dropped messages not reported: %v", notes)
	}
}

func TestFilterKeepsImageParts(t *testing.T) {
	// The caller asked for vision; a text-only channel must fail loudly rather
	// than silently answer about an image it never saw.
	payload, _ := filtered(t, `{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"what is this"},
		{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"high"}}
	]}]}`)
	msgs := payload["messages"].([]any)
	parts := msgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("kept %d parts, want 2", len(parts))
	}
	img := parts[1].(map[string]any)
	ref, _ := img["image_url"].(map[string]any)
	if ref["url"] != "https://example.com/a.png" || ref["detail"] != "high" {
		t.Fatalf("image part = %#v", img)
	}
}

func TestFilterToolsKeepOnlyFunctions(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"web_search"},{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"function","function":{"name":"g"}}}`)

	tools, _ := payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("kept %d tools, want 1: %#v", len(tools), tools)
	}
	def := tools[0].(map[string]any)["function"].(map[string]any)
	if def["name"] != "f" {
		t.Fatalf("tool name = %v", def["name"])
	}
	// tool_choice names a tool that does not exist after filtering: keeping it
	// would be the 400 the filter is here to prevent.
	if _, ok := payload["tool_choice"]; ok {
		t.Fatalf("tool_choice should be dropped: %#v", payload["tool_choice"])
	}
	if !noted(notes, "tool_choice") || !noted(notes, "tools[]") {
		t.Fatalf("drops not reported: %v", notes)
	}
}

func TestFilterKeepsValidToolChoice(t *testing.T) {
	payload, _ := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"f"}}],
		"tool_choice":{"type":"function","function":{"name":"f"}},"parallel_tool_calls":false}`)
	choice, ok := payload["tool_choice"].(map[string]any)
	if !ok || choice["type"] != "function" {
		t.Fatalf("tool_choice = %#v", payload["tool_choice"])
	}
	if payload["parallel_tool_calls"] != false {
		t.Fatalf("parallel_tool_calls = %#v", payload["parallel_tool_calls"])
	}
}

func TestFilterKeepsJSONSchemaFormat(t *testing.T) {
	payload, _ := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"},"strict":true}}}`)
	format, ok := payload["response_format"].(map[string]any)
	if !ok || format["type"] != "json_schema" || format["name"] != "out" {
		t.Fatalf("response_format = %#v", payload["response_format"])
	}
	// A schema type without a schema body is unusable.
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema"}}`)
	if _, ok := payload["response_format"]; ok || !noted(notes, "response_format") {
		t.Fatalf("empty json_schema should be dropped: %v", payload)
	}
}

func TestFilterLeavesUnparseableBodyAlone(t *testing.T) {
	body := []byte(`not json at all`)
	out, notes := filterChatRequest(body)
	if string(out) != string(body) || len(notes) != 0 {
		t.Fatalf("out = %s notes=%v", out, notes)
	}
}

// End to end: the caller's stray fields reach no upstream, and the response
// says which ones were removed instead of applying them silently.
func TestServeChatReportsFilteredFields(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	srv := upstream(t, 200, nil)
	defer srv.Close()
	addChannel(t, "ch", srv.URL, "m-one")

	rec := serve([]byte(`{"model":"nebula-m-one","messages":[{"role":"user","content":"hi"}],
		"extra_body":{"a":1},"temperature":1.8,"max_tokens":4}`))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	header := rec.Header().Get("x-nebula-filtered")
	for _, want := range []string{"extra_body", "temperature", "max_tokens"} {
		if !strings.Contains(header, want) {
			t.Fatalf("x-nebula-filtered = %q, missing %q", header, want)
		}
	}
}

func TestFilterReportsTruncation(t *testing.T) {
	payload, notes := filtered(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"stop":["1","2","3","4","5"]}`)
	if stop, _ := payload["stop"].([]any); len(stop) != 4 {
		t.Fatalf("stop kept %d sequences, want 4", len(stop))
	}
	if !noted(notes, "stop") {
		t.Fatalf("truncation not reported: %v", notes)
	}

	meta := make([]string, 0, 17)
	for i := 0; i < 17; i++ {
		meta = append(meta, fmt.Sprintf("k%02d", i))
	}
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi"}],"metadata":{%s}}`, joinMeta(meta))
	payload, notes = filtered(t, body)
	got, _ := payload["metadata"].(map[string]any)
	if len(got) != maxMetadataKeys {
		t.Fatalf("metadata kept %d keys, want %d", len(got), maxMetadataKeys)
	}
	if !noted(notes, "metadata") {
		t.Fatalf("metadata truncation not reported: %v", notes)
	}
}

func joinMeta(keys []string) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%q:%q", k, "v"))
	}
	return strings.Join(parts, ",")
}
