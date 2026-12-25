package nebula

import (
	"encoding/json"
	"testing"
)

// A max_tokens of 8 is legal on the chat wire and rejected by the responses
// wire; the translation must not hand the upstream a value it refuses.
func TestChatToResponsesClampsSmallTokenBudget(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":1}`,
	} {
		out, err := chatToResponses([]byte(body), "upstream", true)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		var payload map[string]any
		if err := json.Unmarshal(out, &payload); err != nil {
			t.Fatal(err)
		}
		if got := payload["max_output_tokens"]; got != float64(16) {
			t.Fatalf("max_output_tokens = %v, want 16", got)
		}
	}
	// A budget above the floor must survive untouched.
	out, err := chatToResponses([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":128}`), "upstream", true)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatal(err)
	}
	if got := payload["max_output_tokens"]; got != float64(128) {
		t.Fatalf("max_output_tokens = %v, want 128", got)
	}
}
