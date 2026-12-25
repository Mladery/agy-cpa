package executor

import (
	"encoding/json"
	"testing"

	"github.com/tidwall/gjson"
)

func nonStreamParts(t *testing.T, out []byte) []map[string]interface{} {
	t.Helper()
	if !gjson.ValidBytes(out) {
		t.Fatalf("aggregated output is not valid JSON: %s", out)
	}
	arr := gjson.GetBytes(out, "response.candidates.0.content.parts").Array()
	parts := make([]map[string]interface{}, 0, len(arr))
	for _, item := range arr {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(item.Raw), &m); err != nil {
			t.Fatalf("part %s is not an object: %v", item.Raw, err)
		}
		parts = append(parts, m)
	}
	return parts
}

// A thought part that also carries executableCode is a single upstream unit.
// While only functionCall and inlineData were recognised as "other", such a part
// fell into the thought branch, was rewritten to an empty thought, and the code
// it carried was dropped — which is exactly how a thinking chain lost its body
// on the responses path.
func TestConvertStreamToNonStreamPreservesThoughtExecutableCode(t *testing.T) {
	stream := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"executableCode":{"language":"PYTHON","code":"print(1)"}}]}}]}}
{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"executableCode":{"language":"PYTHON","code":"print(2)"},"thoughtSignature":"SIG_EXEC_2"}]},"finishReason":"STOP"}]}}`)

	parts := nonStreamParts(t, (&AntigravityExecutor{}).convertStreamToNonStream(stream))
	if len(parts) != 2 {
		t.Fatalf("parts len = %d, want 2; parts=%v", len(parts), parts)
	}
	for i, wantCode := range []string{"print(1)", "print(2)"} {
		code, ok := parts[i]["executableCode"].(map[string]interface{})
		if !ok {
			t.Fatalf("part %d lost executableCode: %v", i, parts[i])
		}
		if code["code"] != wantCode {
			t.Fatalf("part %d executableCode.code = %v, want %q", i, code["code"], wantCode)
		}
		if thought, _ := parts[i]["thought"].(bool); !thought {
			t.Fatalf("part %d lost its thought marker: %v", i, parts[i])
		}
	}
	if parts[1]["thoughtSignature"] != "SIG_EXEC_2" {
		t.Fatalf("signature not preserved on the signed part: %v", parts[1])
	}
}

// Reasoning arrives as one delta per frame, so the same kind of text split
// across frames is one block. Splitting it per frame would fragment a single
// thinking chain into hundreds of parts.
func TestConvertStreamToNonStreamJoinsThoughtAcrossFrames(t *testing.T) {
	stream := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"first "}]}}]}}
{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"second"}]}}]}}`)

	parts := nonStreamParts(t, (&AntigravityExecutor{}).convertStreamToNonStream(stream))
	if len(parts) != 1 {
		t.Fatalf("parts len = %d, want 1 (one run across frames); parts=%v", len(parts), parts)
	}
	if parts[0]["text"] != "first second" {
		t.Fatalf("thought text = %v, want %q", parts[0]["text"], "first second")
	}
}

// Two parts of the same kind inside one frame are separate units, not a split
// word: the frame boundary is what marks a continuation. Merging them would
// move the first part's signature onto the second part's text.
func TestConvertStreamToNonStreamSplitsSameKindWithinOneFrame(t *testing.T) {
	stream := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hel"},{"text":"lo"}]}}]}}`)

	parts := nonStreamParts(t, (&AntigravityExecutor{}).convertStreamToNonStream(stream))
	if len(parts) != 2 {
		t.Fatalf("parts len = %d, want 2; parts=%v", len(parts), parts)
	}
	if parts[0]["text"] != "hel" || parts[1]["text"] != "lo" {
		t.Fatalf("frame-local parts merged: %v", parts)
	}
}

// An empty-text signature carrier is a part of its own. Folding it into the
// surrounding text silently moves a signature onto content it never signed.
func TestConvertStreamToNonStreamKeepsStandaloneSignatureCarrier(t *testing.T) {
	stream := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"body"},{"text":"","thoughtSignature":"SIG_STANDALONE"},{"text":"tail"}]}}]}}`)

	parts := nonStreamParts(t, (&AntigravityExecutor{}).convertStreamToNonStream(stream))
	if len(parts) != 3 {
		t.Fatalf("parts len = %d, want 3; parts=%v", len(parts), parts)
	}
	if parts[1]["text"] != "" || parts[1]["thoughtSignature"] != "SIG_STANDALONE" {
		t.Fatalf("carrier part rewritten: %v", parts[1])
	}
	if parts[2]["text"] != "tail" {
		t.Fatalf("trailing text = %v, want %q", parts[2]["text"], "tail")
	}
}

// Tool calls are a unit of their own and stay verbatim, including the snake_case
// spelling some upstream builds emit.
func TestConvertStreamToNonStreamPassesToolCallsThrough(t *testing.T) {
	stream := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"shell","args":{"cmd":"ls"}}}]}}]}}
{"response":{"candidates":[{"content":{"role":"model","parts":[{"function_call":{"name":"snake","args":{"cmd":"ls"}}}]}}]}}`)

	parts := nonStreamParts(t, (&AntigravityExecutor{}).convertStreamToNonStream(stream))
	if len(parts) != 2 {
		t.Fatalf("parts len = %d, want 2; parts=%v", len(parts), parts)
	}
	if _, ok := parts[0]["functionCall"]; !ok {
		t.Fatalf("camelCase functionCall lost: %v", parts[0])
	}
	if _, ok := parts[1]["function_call"]; !ok {
		t.Fatalf("snake_case function_call lost: %v", parts[1])
	}
}

// An empty thought with nothing attached carries no information; keeping it
// would render as an empty reasoning block downstream.
func TestConvertStreamToNonStreamDropsEmptyThought(t *testing.T) {
	stream := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true},{"text":"answer"}]}}]}}`)

	parts := nonStreamParts(t, (&AntigravityExecutor{}).convertStreamToNonStream(stream))
	if len(parts) != 1 {
		t.Fatalf("parts len = %d, want 1; parts=%v", len(parts), parts)
	}
	if parts[0]["text"] != "answer" {
		t.Fatalf("text = %v, want %q", parts[0]["text"], "answer")
	}
}
