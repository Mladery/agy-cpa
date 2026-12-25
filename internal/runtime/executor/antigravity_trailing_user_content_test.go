package executor

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
)

func TestEnsureAntigravityGeminiTrailingUserContent(t *testing.T) {
	trailingModelPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"answer"}]}]}}`)

	out := ensureAntigravityGeminiTrailingUserContent("gemini-3.8-flash-high", trailingModelPayload)
	contents := gjson.GetBytes(out, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("contents length = %d, want 3; output=%s", len(contents), out)
	}
	last := contents[len(contents)-1]
	if last.Get("role").String() != "user" || !last.Get("parts.0.text").Exists() {
		t.Fatalf("synthetic trailing user turn missing; output=%s", out)
	}

	claudeOut := ensureAntigravityGeminiTrailingUserContent("claude-sonnet-4-6", trailingModelPayload)
	if !bytes.Equal(claudeOut, trailingModelPayload) {
		t.Fatalf("claude payload changed: %s", claudeOut)
	}
}
