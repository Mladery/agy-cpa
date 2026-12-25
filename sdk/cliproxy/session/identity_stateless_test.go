package session

import (
	"encoding/json"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func statelessPrefixOptions() DeriveOptions {
	return DeriveOptions{StatelessPrefix: true}
}

// TestDeriveIDWithOptionsStatelessPrefixIgnoresUserText covers the core rule: a single-turn
// payload with instructions binds on the instruction prefix, so two payloads that differ only
// in the user text share one identity. Two turns keep the legacy per-request identity.
func TestDeriveIDWithOptionsStatelessPrefixIgnoresUserText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		format      sdktranslator.Format
		firstUser   string
		secondUser  string
		twoTurn     string
		instruction string
	}{
		{
			name:        "openai messages",
			format:      sdktranslator.FormatOpenAI,
			firstUser:   `{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`,
			secondUser:  `{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"an entirely different question"}]}`,
			twoTurn:     `{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"},{"role":"assistant","content":"answer"},{"role":"user","content":"follow up"}]}`,
			instruction: "You are a helpful assistant.",
		},
		{
			name:        "claude messages",
			format:      sdktranslator.FormatClaude,
			firstUser:   `{"system":"You are a helpful assistant.","messages":[{"role":"user","content":"first question"}]}`,
			secondUser:  `{"system":"You are a helpful assistant.","messages":[{"role":"user","content":"an entirely different question"}]}`,
			twoTurn:     `{"system":"You are a helpful assistant.","messages":[{"role":"user","content":"first question"},{"role":"assistant","content":"answer"},{"role":"user","content":"follow up"}]}`,
			instruction: "You are a helpful assistant.",
		},
		{
			name:        "gemini contents",
			format:      sdktranslator.FormatGemini,
			firstUser:   `{"systemInstruction":{"parts":[{"text":"You are a helpful assistant."}]},"contents":[{"role":"user","parts":[{"text":"first question"}]}]}`,
			secondUser:  `{"systemInstruction":{"parts":[{"text":"You are a helpful assistant."}]},"contents":[{"role":"user","parts":[{"text":"an entirely different question"}]}]}`,
			twoTurn:     `{"systemInstruction":{"parts":[{"text":"You are a helpful assistant."}]},"contents":[{"role":"user","parts":[{"text":"first question"}]},{"role":"model","parts":[{"text":"answer"}]},{"role":"user","parts":[{"text":"follow up"}]}]}`,
			instruction: "You are a helpful assistant.",
		},
		{
			name:        "responses input",
			format:      sdktranslator.FormatOpenAIResponse,
			firstUser:   `{"instructions":"You are a helpful assistant.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"first question"}]}]}`,
			secondUser:  `{"instructions":"You are a helpful assistant.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"an entirely different question"}]}]}`,
			twoTurn:     `{"instructions":"You are a helpful assistant.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"first question"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"follow up"}]}]}`,
			instruction: "You are a helpful assistant.",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			firstID := DeriveIDWithOptions(test.format, []byte(test.firstUser), "caller-a", statelessPrefixOptions())
			secondID := DeriveIDWithOptions(test.format, []byte(test.secondUser), "caller-a", statelessPrefixOptions())
			if firstID == "" {
				t.Fatal("stateless identity is empty")
			}
			if firstID != secondID {
				t.Fatalf("stateless user text changed identity: first=%q second=%q", firstID, secondID)
			}

			// The prefix identity is neither of the legacy per-request identities, and it is
			// exactly the identity the same payload keeps when it grows into a conversation.
			legacyFirst := DeriveID(test.format, []byte(test.firstUser), "caller-a")
			if legacyFirst == "" {
				t.Fatal("legacy identity is empty")
			}
			if legacyFirst == firstID {
				t.Fatalf("stateless prefix identity %q equals the legacy per-request identity", firstID)
			}

			twoTurnWithFlag := DeriveIDWithOptions(test.format, []byte(test.twoTurn), "caller-a", statelessPrefixOptions())
			if want := DeriveID(test.format, []byte(test.twoTurn), "caller-a"); twoTurnWithFlag != want {
				t.Fatalf("two-turn payload changed under the flag: got=%q want=%q", twoTurnWithFlag, want)
			}
			if twoTurnWithFlag == firstID {
				t.Fatalf("two-turn payload collapsed onto the stateless prefix identity %q", firstID)
			}
		})
	}
}

// TestDeriveIDWithOptionsStatelessWithoutInstructionsKeepsUserText pins the deliberate exception:
// a single-turn payload without instructions keeps today's identity, otherwise every
// no-instruction request of one caller would collapse onto a single credential.
func TestDeriveIDWithOptionsStatelessWithoutInstructionsKeepsUserText(t *testing.T) {
	t.Parallel()

	first := []byte(`{"messages":[{"role":"user","content":"first question"}]}`)
	second := []byte(`{"messages":[{"role":"user","content":"second question"}]}`)

	firstID := DeriveIDWithOptions(sdktranslator.FormatOpenAI, first, "caller-a", statelessPrefixOptions())
	secondID := DeriveIDWithOptions(sdktranslator.FormatOpenAI, second, "caller-a", statelessPrefixOptions())
	if firstID == "" || secondID == "" {
		t.Fatalf("identity is empty: first=%q second=%q", firstID, secondID)
	}
	if firstID == secondID {
		t.Fatal("no-instruction stateless requests collapsed onto one identity")
	}
	if firstID != DeriveID(sdktranslator.FormatOpenAI, first, "caller-a") {
		t.Fatal("no-instruction stateless identity diverged from the legacy identity")
	}
}

// TestDeriveIDWithOptionsDisabledMatchesLegacyHash proves the flag-off path is byte-identical
// to DeriveID for every supported source format.
func TestDeriveIDWithOptionsDisabledMatchesLegacyHash(t *testing.T) {
	t.Parallel()

	payloads := []struct {
		name   string
		format sdktranslator.Format
		body   string
	}{
		{
			name:   "openai stateless",
			format: sdktranslator.FormatOpenAI,
			body:   `{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`,
		},
		{
			name:   "openai two turn",
			format: sdktranslator.FormatOpenAI,
			body:   `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"again"}]}`,
		},
		{
			name:   "claude stateless",
			format: sdktranslator.FormatClaude,
			body:   `{"system":"sys","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:   "gemini stateless",
			format: sdktranslator.FormatGemini,
			body:   `{"systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name:   "gemini cached content",
			format: sdktranslator.FormatGemini,
			body:   `{"cachedContent":"cachedContents/abc","systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name:   "responses stateless",
			format: sdktranslator.FormatOpenAIResponse,
			body:   `{"instructions":"sys","input":"hi"}`,
		},
		{
			name:   "codex stateless",
			format: sdktranslator.FormatCodex,
			body:   `{"instructions":"sys","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
		},
		{
			name:   "interactions stateless",
			format: sdktranslator.FormatInteractions,
			body:   `{"system_instruction":"sys","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`,
		},
	}

	for _, payload := range payloads {
		payload := payload
		t.Run(payload.name, func(t *testing.T) {
			t.Parallel()
			legacy := DeriveID(payload.format, []byte(payload.body), "caller-a")
			disabled := DeriveIDWithOptions(payload.format, []byte(payload.body), "caller-a", DeriveOptions{})
			if legacy == "" {
				t.Fatal("legacy identity is empty for a payload with a first user turn")
			}
			if legacy != disabled {
				t.Fatalf("flag-off identity diverged: legacy=%q disabled=%q", legacy, disabled)
			}
			if got := DeriveIDWithOptions(payload.format, []byte(payload.body), "caller-a"); len(got) > 0 && got != legacy {
				t.Fatalf("no-options identity diverged: got=%q legacy=%q", got, legacy)
			}
		})
	}
}

// TestDeriveIDWithOptionsStatelessPrefixKeepsCallerScope proves caller isolation survives the
// prefix rule: two downstream keys never share one binding.
func TestDeriveIDWithOptionsStatelessPrefixKeepsCallerScope(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	callerA := DeriveIDWithOptions(sdktranslator.FormatOpenAI, payload, CallerScope("api-key-a"), statelessPrefixOptions())
	callerB := DeriveIDWithOptions(sdktranslator.FormatOpenAI, payload, CallerScope("api-key-b"), statelessPrefixOptions())
	if callerA == "" || callerB == "" {
		t.Fatalf("identity is empty: callerA=%q callerB=%q", callerA, callerB)
	}
	if callerA == callerB {
		t.Fatal("stateless prefix identity ignored caller scope")
	}
}

// TestDeriveIDWithOptionsStatelessPrefixExcludesUserTextFromHash recomputes the expected
// canonical hash so the excluded-field claim is checked against the serialized root itself.
func TestDeriveIDWithOptionsStatelessPrefixExcludesUserTextFromHash(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"developer","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	got := DeriveIDWithOptions(sdktranslator.FormatOpenAI, payload, "caller-a", statelessPrefixOptions())

	root := canonicalRoot{
		Version:      identityVersion,
		Format:       sdktranslator.FormatOpenAI.String(),
		CallerScope:  "caller-a",
		Instructions: []string{"You are a helpful assistant."},
	}
	encoded, errMarshal := json.Marshal(root)
	if errMarshal != nil {
		t.Fatalf("marshal canonical root: %v", errMarshal)
	}
	if want := hashRoot(root); got != want {
		t.Fatalf("stateless identity = %q, want %q (canonical root bytes: %s)", got, want, encoded)
	}
}

// TestDeriveIDWithOptionsStatelessPrefixClaudeToolResultsAreHistory covers the Claude-specific
// continuation shape: a user message that only carries tool results belongs to an earlier
// assistant tool call, so it must not be treated as a fresh stateless prompt.
func TestDeriveIDWithOptionsStatelessPrefixClaudeToolResultsAreHistory(t *testing.T) {
	t.Parallel()

	toolResultOnly := []byte(`{"system":"sys","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"42"}]}]}`)
	legacy := DeriveID(sdktranslator.FormatClaude, toolResultOnly, "caller-a")
	if legacy == "" {
		t.Fatal("legacy identity is empty")
	}
	if got := DeriveIDWithOptions(sdktranslator.FormatClaude, toolResultOnly, "caller-a", statelessPrefixOptions()); got != legacy {
		t.Fatalf("tool-result-only conversation changed identity: got=%q legacy=%q", got, legacy)
	}

	toolResultFollowedByUser := []byte(`{"system":"sys","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"42"}]},{"role":"user","content":"continue"}]}`)
	if got := DeriveIDWithOptions(sdktranslator.FormatClaude, toolResultFollowedByUser, "caller-a", statelessPrefixOptions()); got != DeriveID(sdktranslator.FormatClaude, toolResultFollowedByUser, "caller-a") {
		t.Fatalf("tool result continuation changed identity: got=%q", got)
	}
}

// TestDeriveIDWithOptionsStatelessPrefixRebindsOnceHistoryAppears pins the boundary of the new
// rule: the prefix identity covers the first, stateless turn only. As soon as the client sends
// history, the payload is no longer stateless and the identity returns to the legacy first-user
// root, which is stable for every later turn of that conversation (TestDeriveIDStableAcrossConversationGrowth).
func TestDeriveIDWithOptionsStatelessPrefixRebindsOnceHistoryAppears(t *testing.T) {
	t.Parallel()

	stateless := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	grown := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"},{"role":"assistant","content":"answer"},{"role":"user","content":"follow up"}]}`)
	grownAgain := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"},{"role":"assistant","content":"answer"},{"role":"user","content":"follow up"},{"role":"assistant","content":"second answer"},{"role":"user","content":"one more"}]}`)

	statelessID := DeriveIDWithOptions(sdktranslator.FormatOpenAI, stateless, "caller-a", statelessPrefixOptions())
	grownID := DeriveIDWithOptions(sdktranslator.FormatOpenAI, grown, "caller-a", statelessPrefixOptions())
	grownAgainID := DeriveIDWithOptions(sdktranslator.FormatOpenAI, grownAgain, "caller-a", statelessPrefixOptions())
	if statelessID == "" || grownID == "" || grownAgainID == "" {
		t.Fatalf("identity is empty: stateless=%q grown=%q grownAgain=%q", statelessID, grownID, grownAgainID)
	}
	if grownID != grownAgainID {
		t.Fatalf("history identity is not stable across growth: grown=%q grownAgain=%q", grownID, grownAgainID)
	}
	if grownID != DeriveID(sdktranslator.FormatOpenAI, grown, "caller-a") {
		t.Fatalf("history identity diverged from the legacy hash: %q", grownID)
	}
	if statelessID == grownID {
		t.Fatal("stateless prefix identity unexpectedly equals the history identity")
	}
}

// TestDeriveIDWithOptionsStatelessPrefixNeedsLeadingInstructions checks the deliberate
// empty-instruction exception in every source format: without a stable prefix there is nothing
// to bind on, so the user text still separates the identities.
func TestDeriveIDWithOptionsStatelessPrefixNeedsLeadingInstructions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		format sdktranslator.Format
		first  string
		second string
	}{
		{
			name:   "openai messages",
			format: sdktranslator.FormatOpenAI,
			first:  `{"messages":[{"role":"user","content":"first question"}]}`,
			second: `{"messages":[{"role":"user","content":"second question"}]}`,
		},
		{
			name:   "claude messages",
			format: sdktranslator.FormatClaude,
			first:  `{"messages":[{"role":"user","content":"first question"}]}`,
			second: `{"messages":[{"role":"user","content":"second question"}]}`,
		},
		{
			name:   "gemini contents",
			format: sdktranslator.FormatGemini,
			first:  `{"contents":[{"role":"user","parts":[{"text":"first question"}]}]}`,
			second: `{"contents":[{"role":"user","parts":[{"text":"second question"}]}]}`,
		},
		{
			name:   "responses input",
			format: sdktranslator.FormatOpenAIResponse,
			first:  `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"first question"}]}]}`,
			second: `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"second question"}]}]}`,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			firstID := DeriveIDWithOptions(test.format, []byte(test.first), "caller-a", statelessPrefixOptions())
			secondID := DeriveIDWithOptions(test.format, []byte(test.second), "caller-a", statelessPrefixOptions())
			if firstID == "" || secondID == "" {
				t.Fatalf("identity is empty: first=%q second=%q", firstID, secondID)
			}
			if firstID == secondID {
				t.Fatal("no-instruction stateless requests collapsed onto one identity")
			}
		})
	}
}

// TestDeriveIDWithOptionsStatelessPrefixRequiresExactlyOneUserTurn covers history shapes that
// carry no assistant/model turn at all: they are still history and keep the legacy identity.
func TestDeriveIDWithOptionsStatelessPrefixRequiresExactlyOneUserTurn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		format sdktranslator.Format
		body   string
	}{
		{
			name:   "two user turns without an assistant turn",
			format: sdktranslator.FormatOpenAI,
			body:   `{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"first"},{"role":"user","content":"second"}]}`,
		},
		{
			name:   "tool turn after the user turn",
			format: sdktranslator.FormatOpenAI,
			body:   `{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"first"},{"role":"tool","content":"result"},{"role":"user","content":"second"}]}`,
		},
		{
			name:   "two user turns in gemini contents",
			format: sdktranslator.FormatGemini,
			body:   `{"systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"user","parts":[{"text":"second"}]}]}`,
		},
		{
			name:   "function call in responses input",
			format: sdktranslator.FormatOpenAIResponse,
			body:   `{"instructions":"sys","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"first"}]},{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"}]}`,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			legacy := DeriveID(test.format, []byte(test.body), "caller-a")
			if legacy == "" {
				t.Fatal("legacy identity is empty")
			}
			if got := DeriveIDWithOptions(test.format, []byte(test.body), "caller-a", statelessPrefixOptions()); got != legacy {
				t.Fatalf("payload with history changed identity: got=%q legacy=%q", got, legacy)
			}
		})
	}
}

// TestDeriveIDWithOptionsStatelessPrefixKeepsExplicitCachedContent checks the Gemini exception:
// an explicit cached-content resource is a prefix shared by unrelated prompts, so the request
// keeps the legacy per-request identity.
func TestDeriveIDWithOptionsStatelessPrefixKeepsExplicitCachedContent(t *testing.T) {
	t.Parallel()

	first := []byte(`{"cachedContent":"cachedContents/abc","systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"first"}]}]}`)
	second := []byte(`{"cachedContent":"cachedContents/abc","systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"second"}]}]}`)

	firstID := DeriveIDWithOptions(sdktranslator.FormatGemini, first, "caller-a", statelessPrefixOptions())
	secondID := DeriveIDWithOptions(sdktranslator.FormatGemini, second, "caller-a", statelessPrefixOptions())
	if firstID == "" || secondID == "" {
		t.Fatalf("identity is empty: first=%q second=%q", firstID, secondID)
	}
	if firstID == secondID {
		t.Fatal("explicit cached content collapsed unrelated prompts onto one identity")
	}
	if firstID != DeriveID(sdktranslator.FormatGemini, first, "caller-a") {
		t.Fatal("explicit cached content changed the legacy identity")
	}
}

// TestEnrichWithOptionsPlumbsStatelessPrefix pins the api-layer entry point: options reach the
// derived identity that Enrich writes into request and option metadata.
func TestEnrichWithOptionsPlumbsStatelessPrefix(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	request := cliproxyexecutor.Request{Model: "gpt-test", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: payload,
	}

	_, enriched := EnrichWithOptions(request, opts, DeriveOptions{StatelessPrefix: true})
	want := DeriveIDWithOptions(sdktranslator.FormatOpenAI, payload, "", statelessPrefixOptions())
	if got := DerivedID(enriched.Metadata); got != want {
		t.Fatalf("DerivedID() = %q, want %q", got, want)
	}

	_, legacy := Enrich(request, opts)
	if got := DerivedID(legacy.Metadata); got != DeriveID(sdktranslator.FormatOpenAI, payload, "") {
		t.Fatalf("Enrich() = %q, want the legacy identity", got)
	}
	if DerivedID(legacy.Metadata) == want {
		t.Fatal("Enrich() without options produced the stateless prefix identity")
	}
}
