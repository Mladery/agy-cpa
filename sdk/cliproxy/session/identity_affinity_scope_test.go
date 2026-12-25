package session

import (
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func callerScoped(options ...DeriveOptions) DeriveOptions {
	opts := DeriveOptions{}
	if len(options) > 0 {
		opts = options[0]
	}
	opts.AffinityScope = "caller"
	return opts
}

// TestEnrichWithOptionsCallerScopePublishesCallerAffinityKey pins the caller-scoped key:
// with scope "caller" and a caller scope present, Enrich publishes a hashed caller affinity
// key derived from the caller scope alone, so the client protocol cannot split the binding.
func TestEnrichWithOptionsCallerScopePublishesCallerAffinityKey(t *testing.T) {
	t.Parallel()

	callerScope := CallerScope("caller-one")
	if callerScope == "" {
		t.Fatal("CallerScope() returned an empty namespace")
	}
	want := CallerScopeAffinityKey(callerScope)

	openAIPayload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	claudePayload := []byte(`{"system":"You are a helpful assistant.","messages":[{"role":"user","content":"first question"}]}`)

	for _, test := range []struct {
		name    string
		format  sdktranslator.Format
		payload []byte
	}{
		{name: "openai", format: sdktranslator.FormatOpenAI, payload: openAIPayload},
		{name: "claude", format: sdktranslator.FormatClaude, payload: claudePayload},
	} {
		request := cliproxyexecutor.Request{
			Model:   "gpt-test",
			Payload: test.payload,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: callerScope,
			},
		}
		options := cliproxyexecutor.Options{SourceFormat: test.format, OriginalRequest: test.payload}

		enrichedReq, enrichedOpts := EnrichWithOptions(request, options, callerScoped())
		if got := CallerAffinityKey(enrichedOpts.Metadata); got != want {
			t.Fatalf("%s: option affinity key = %q, want %q", test.name, got, want)
		}
		if got := CallerAffinityKey(enrichedReq.Metadata); got != want {
			t.Fatalf("%s: request affinity key = %q, want %q", test.name, got, want)
		}
		if want == "" || CallerScopeAffinityKey(CallerScope("caller-two")) == want {
			t.Fatal("caller affinity key does not separate two caller scopes")
		}
	}

	// The key deliberately excludes the source format: the same caller must hash to one key
	// across the OpenAI and Claude entry points above. Two calls are compared directly so a
	// future format-sensitive change fails here.
	_, firstOpts := EnrichWithOptions(
		cliproxyexecutor.Request{Model: "m", Payload: openAIPayload, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope}},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: openAIPayload},
		callerScoped(),
	)
	_, secondOpts := EnrichWithOptions(
		cliproxyexecutor.Request{Model: "m", Payload: claudePayload, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope}},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: claudePayload},
		callerScoped(),
	)
	if CallerAffinityKey(firstOpts.Metadata) != CallerAffinityKey(secondOpts.Metadata) {
		t.Fatalf("caller affinity key depends on the source format: %q vs %q",
			CallerAffinityKey(firstOpts.Metadata), CallerAffinityKey(secondOpts.Metadata))
	}
}

// TestEnrichWithOptionsDefaultAndUnknownScopePublishNoAffinityKey proves the acceptance
// criterion that the default configuration changes nothing: the empty scope, the
// "conversation" scope and an unrecognized value all publish no affinity key, which makes
// SessionAffinitySelector fall back to the derived session identity.
func TestEnrichWithOptionsDefaultAndUnknownScopePublishNoAffinityKey(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	for _, test := range []struct {
		name  string
		scope string
	}{
		{name: "unset", scope: ""},
		{name: "conversation", scope: "conversation"},
		{name: "invalid", scope: "tenant"},
	} {
		request := cliproxyexecutor.Request{
			Model:   "gpt-test",
			Payload: payload,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: CallerScope("caller-one"),
			},
		}
		options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload}

		enrichedReq, enrichedOpts := EnrichWithOptions(request, options, DeriveOptions{AffinityScope: test.scope})
		if got := CallerAffinityKey(enrichedOpts.Metadata); got != "" {
			t.Fatalf("%s: option affinity key = %q, want empty", test.name, got)
		}
		if got := CallerAffinityKey(enrichedReq.Metadata); got != "" {
			t.Fatalf("%s: request affinity key = %q, want empty", test.name, got)
		}
		// The derived identity is the identity these scopes keep using, and it must be the
		// legacy value: options without an affinity scope reproduce it byte for byte.
		want := DeriveID(sdktranslator.FormatOpenAI, payload, CallerScope("caller-one"))
		if got := DerivedID(enrichedOpts.Metadata); got != want {
			t.Fatalf("%s: derived identity = %q, want %q", test.name, got, want)
		}
		if got := DerivedID(enrichedReq.Metadata); got != want {
			t.Fatalf("%s: request derived identity = %q, want %q", test.name, got, want)
		}
	}
}

// TestEnrichWithOptionsCallerScopeWithoutCallerKeepsDerivedIdentity covers the acceptance
// criterion that traffic without a downstream credential keeps today's behaviour: no caller
// scope means no affinity key, and the derived identity stays the routing identity.
func TestEnrichWithOptionsCallerScopeWithoutCallerKeepsDerivedIdentity(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	request := cliproxyexecutor.Request{Model: "gpt-test", Payload: payload}
	options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload}

	enrichedReq, enrichedOpts := EnrichWithOptions(request, options, callerScoped())
	if got := CallerAffinityKey(enrichedOpts.Metadata); got != "" {
		t.Fatalf("option affinity key = %q, want empty without a caller scope", got)
	}
	if got := CallerAffinityKey(enrichedReq.Metadata); got != "" {
		t.Fatalf("request affinity key = %q, want empty without a caller scope", got)
	}
	want := DeriveID(sdktranslator.FormatOpenAI, payload, "")
	if got := DerivedID(enrichedOpts.Metadata); got != want {
		t.Fatalf("derived identity = %q, want %q", got, want)
	}
}

// TestEnrichWithOptionsCallerScopeKeepsDerivedIdentityAndReasoningReplayMetadata asserts that
// scope "caller" changes nothing the executor consumes: the metadata key read by Antigravity
// reasoning replay (internal/runtime/executor/antigravity_reasoning_replay.go), the Codex and
// OpenAI-compatible prompt_cache_key source and the Antigravity session id source all read the
// derived session identity, which must stay per-conversation and identical to the legacy value.
// The affinity key travels in a separate metadata key.
func TestEnrichWithOptionsCallerScopeKeepsDerivedIdentityAndReasoningReplayMetadata(t *testing.T) {
	t.Parallel()

	callerScope := CallerScope("caller-one")
	firstConversation := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	secondConversation := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"an entirely different question"}]}`)

	derive := func(payload []byte) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
		request := cliproxyexecutor.Request{
			Model:    "gpt-test",
			Payload:  payload,
			Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
		}
		options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload}
		return EnrichWithOptions(request, options, callerScoped())
	}

	reqFirst, optsFirst := derive(firstConversation)
	reqSecond, optsSecond := derive(secondConversation)

	legacyFirst := DeriveID(sdktranslator.FormatOpenAI, firstConversation, callerScope)
	legacySecond := DeriveID(sdktranslator.FormatOpenAI, secondConversation, callerScope)
	if legacyFirst == legacySecond {
		t.Fatal("test payloads must derive different conversation identities")
	}

	for _, test := range []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{name: "first conversation options", metadata: optsFirst.Metadata, want: legacyFirst},
		{name: "first conversation request", metadata: reqFirst.Metadata, want: legacyFirst},
		{name: "second conversation options", metadata: optsSecond.Metadata, want: legacySecond},
		{name: "second conversation request", metadata: reqSecond.Metadata, want: legacySecond},
	} {
		if got := DerivedID(test.metadata); got != test.want {
			t.Fatalf("%s: derived identity = %q, want the legacy per-conversation value %q", test.name, got, test.want)
		}
	}

	// Distinct conversations share the caller affinity key while keeping distinct derived
	// identities: this is exactly the split the executor-facing metadata must preserve.
	if CallerAffinityKey(optsFirst.Metadata) != CallerAffinityKey(optsSecond.Metadata) {
		t.Fatalf("same caller produced different affinity keys: %q vs %q",
			CallerAffinityKey(optsFirst.Metadata), CallerAffinityKey(optsSecond.Metadata))
	}
	if DerivedID(optsFirst.Metadata) == DerivedID(optsSecond.Metadata) {
		t.Fatal("caller scope collapsed two conversations onto one derived identity")
	}
}

// TestEnrichWithOptionsCallerScopeRespectsExplicitSession proves an explicit client session
// stays authoritative: the executor keeps using the explicit session, so no affinity key is
// published for it.
func TestEnrichWithOptionsCallerScopeRespectsExplicitSession(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	request := cliproxyexecutor.Request{
		Model:    "gpt-test",
		Payload:  payload,
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: CallerScope("caller-one")},
	}
	options := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: payload,
		Headers:         map[string][]string{"X-Session-Affinity": {"explicit-session"}},
	}

	enrichedReq, enrichedOpts := EnrichWithOptions(request, options, callerScoped())
	if got := CallerAffinityKey(enrichedOpts.Metadata); got != "" {
		t.Fatalf("option affinity key = %q, want empty for an explicit session", got)
	}
	if got := CallerAffinityKey(enrichedReq.Metadata); got != "" {
		t.Fatalf("request affinity key = %q, want empty for an explicit session", got)
	}
	if got := DerivedID(enrichedOpts.Metadata); got != "" {
		t.Fatalf("derived identity = %q, want empty for an explicit session", got)
	}
}

// TestEnrichWithOptionsCallerScopeSecondPassKeepsKeyStable covers the production shape where
// enrichment runs twice: an earlier pass already moved the caller scope into option metadata
// together with a derived identity, and the conductor's pass must publish the same affinity key
// and keep the same derived identity.
func TestEnrichWithOptionsCallerScopeSecondPassKeepsKeyStable(t *testing.T) {
	t.Parallel()

	callerScope := CallerScope("caller-one")
	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	options := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: payload,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
	}

	_, firstPass := EnrichWithOptions(cliproxyexecutor.Request{}, options, callerScoped())
	wantKey := CallerAffinityKey(firstPass.Metadata)
	wantDerived := DerivedID(firstPass.Metadata)
	if wantKey == "" || wantDerived == "" {
		t.Fatalf("first pass did not publish both identities: key=%q derived=%q", wantKey, wantDerived)
	}

	secondReq, secondOpts := EnrichWithOptions(cliproxyexecutor.Request{}, firstPass, callerScoped())
	if got := CallerAffinityKey(secondOpts.Metadata); got != wantKey {
		t.Fatalf("second pass affinity key = %q, want %q", got, wantKey)
	}
	if got := CallerAffinityKey(secondReq.Metadata); got != wantKey {
		t.Fatalf("second pass request affinity key = %q, want %q", got, wantKey)
	}
	if got := DerivedID(secondOpts.Metadata); got != wantDerived {
		t.Fatalf("second pass derived identity = %q, want %q", got, wantDerived)
	}
	if got := DerivedID(secondReq.Metadata); got != wantDerived {
		t.Fatalf("second pass request derived identity = %q, want %q", got, wantDerived)
	}
}

// TestCallerScopeAffinityKeyIsStableAndScoped pins the shape of the caller affinity key.
func TestCallerScopeAffinityKeyIsStableAndScoped(t *testing.T) {
	t.Parallel()

	if got := CallerScopeAffinityKey(""); got != "" {
		t.Fatalf("CallerScopeAffinityKey(\"\") = %q, want empty", got)
	}
	first := CallerScopeAffinityKey(CallerScope("caller-one"))
	if first == "" {
		t.Fatal("CallerScopeAffinityKey() returned an empty key")
	}
	if first != CallerScopeAffinityKey(CallerScope("caller-one")) {
		t.Fatal("CallerScopeAffinityKey() is not stable for one caller scope")
	}
	if first == CallerScopeAffinityKey(CallerScope("caller-two")) {
		t.Fatal("CallerScopeAffinityKey() collides for two caller scopes")
	}
}
