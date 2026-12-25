package cliproxy

import (
	"testing"
)

// The reply below is copied from a live fetchAvailableModels answer (credential
// AGY凭证_sageice80@gmail.com.json, 2026-11-20). That account is labelled pro but
// only sees gemini-4-argon-disabled, so the parser must report the family as
// barred and strip the marker so the scheduler matches every thinking level.
func TestParseAntigravityHintsReadsDisabledEntries(t *testing.T) {
	body := []byte(`{
	  "models": {
	    "gemini-4-argon-disabled": {
	      "displayName": "Gemini 4 Argon",
	      "disabled": true,
	      "tagTitle": "Unavailable",
	      "tagDescription": "Gemini 4 Argon is currently available to Ultra and paid Pro plan subscribers.",
	      "thinkingLevel": 2
	    },
	    "gemini-3.8-flash-high": {"displayName": "Gemini 3.8 Flash (High)", "thinkingLevel": 3},
	    "claude-opus-4-6-thinking": {"displayName": "Claude Opus 4.6 (Thinking)"}
	  }
	}`)

	hints := parseAntigravityModelCapabilityHints(body)
	if !hints.read {
		t.Fatal("an answer that listed models was not marked as read")
	}
	if len(hints.DisabledModelIDs) != 1 || hints.DisabledModelIDs[0] != "gemini-4-argon" {
		t.Fatalf("disabled ids = %v, want [gemini-4-argon]", hints.DisabledModelIDs)
	}
}

// The suffix and the flag are two spellings of the same verdict; either alone
// must be enough, because the catalog has used both across builds.
func TestParseAntigravityHintsAcceptsEitherMarker(t *testing.T) {
	for name, body := range map[string]string{
		"suffix only": `{"models":{"gemini-4-argon-disabled":{"displayName":"Gemini 4 Argon"}}}`,
		"flag only":   `{"models":{"gemini-4-argon":{"disabled":true}}}`,
		"both":        `{"models":{"gemini-4-argon-disabled":{"disabled":true}}}`,
	} {
		hints := parseAntigravityModelCapabilityHints([]byte(body))
		if len(hints.DisabledModelIDs) != 1 || hints.DisabledModelIDs[0] != "gemini-4-argon" {
			t.Errorf("%s: disabled ids = %v, want [gemini-4-argon]", name, hints.DisabledModelIDs)
		}
	}
}

// An account that has the model is served the real ids; none of them may be
// recorded as barred, or the scheduler would drop the only credentials that can
// serve the family.
func TestParseAntigravityHintsLeavesEntitledAccountAlone(t *testing.T) {
	body := []byte(`{"models":{
	  "gemini-4-argon-low":{"displayName":"Gemini 4 Argon (Low)","tagTitle":"New"},
	  "gemini-4-argon-medium":{"displayName":"Gemini 4 Argon (Medium)","tagTitle":"New"},
	  "gemini-4-argon-high":{"displayName":"Gemini 4 Argon (High)","tagTitle":"New"}
	}}`)
	hints := parseAntigravityModelCapabilityHints(body)
	if !hints.read {
		t.Fatal("catalog not marked as read")
	}
	if len(hints.DisabledModelIDs) != 0 {
		t.Fatalf("entitled account recorded %v as barred", hints.DisabledModelIDs)
	}
}

// A reply without the models field measured nothing. It must not be read as
// "nothing is barred", or the caller would clear a real record on a partial
// reply.
func TestParseAntigravityHintsWithoutModelsIsNotAnAnswer(t *testing.T) {
	hints := parseAntigravityModelCapabilityHints([]byte(`{"webSearchModelIds":["gemini-3-flash"]}`))
	if hints.read {
		t.Fatal("a reply without a models field was treated as a catalog answer")
	}
	if hints.DisabledModelIDs != nil {
		t.Fatalf("disabled ids = %v, want nil", hints.DisabledModelIDs)
	}
	if _, ok := hints.WebSearchModelIDs["gemini-3-flash"]; !ok {
		t.Fatal("web-search hints were dropped")
	}
}

// An empty catalog is a real answer: the account was told about models and none
// were barred. Recording it clears an older verdict.
func TestParseAntigravityHintsEmptyCatalogIsAnAnswer(t *testing.T) {
	hints := parseAntigravityModelCapabilityHints([]byte(`{"models":{}}`))
	if !hints.read {
		t.Fatal("an empty models object was not treated as an answer")
	}
	if hints.DisabledModelIDs == nil {
		t.Fatal("disabled ids must be an empty slice, not nil, so the caller records the answer")
	}
	if len(hints.DisabledModelIDs) != 0 {
		t.Fatalf("disabled ids = %v, want empty", hints.DisabledModelIDs)
	}
}
