package auth

import (
	"context"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const identityScopeTestModel = "identity-scope-model"

func callerScopedPayload(question string) []byte {
	return []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"` + question + `"}]}`)
}

func identityScopeAuths() []*Auth {
	return []*Auth{{ID: "auth-a"}, {ID: "auth-b"}, {ID: "auth-c"}}
}

// callerScopedDeriveOptions are the derivation options an operator that enabled the caller
// scope produces. A request without a caller scope keeps the default options.
func callerScopedDeriveOptions(callerScope string) cliproxysession.DeriveOptions {
	if callerScope == "" {
		return cliproxysession.DeriveOptions{}
	}
	return cliproxysession.DeriveOptions{AffinityScope: internalconfig.SessionAffinityIdentityScopeCaller}
}

// identityScopeOptions builds the options SessionAffinitySelector sees in production: they are
// produced by the same enrichment the conductor runs, so the affinity key, the derived session
// identity and the caller scope are exactly what the selector reads.
func identityScopeOptions(t *testing.T, format sdktranslator.Format, callerScope string, payload []byte) cliproxyexecutor.Options {
	t.Helper()
	_, enriched := cliproxysession.EnrichWithOptions(
		cliproxyexecutor.Request{},
		cliproxyexecutor.Options{
			SourceFormat:    format,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
		},
		callerScopedDeriveOptions(callerScope),
	)
	return enriched
}

func newIdentityScopeSelector(t *testing.T, scope string) *SessionAffinitySelector {
	t.Helper()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:      &RoundRobinSelector{},
		TTL:           time.Hour,
		IdentityScope: func() string { return scope },
	})
	t.Cleanup(selector.Stop)
	return selector
}

// TestSessionAffinityCallerScopeBindsOneCallersConversationsTogether covers the acceptance
// criterion that scope "caller" puts two different conversations of one caller on one
// binding, while the same conversations under the default scope keep one binding each.
func TestSessionAffinityCallerScopeBindsOneCallersConversationsTogether(t *testing.T) {
	t.Parallel()

	callerScope := cliproxysession.CallerScope("caller-one")
	affinityKey := cliproxysession.CallerScopeAffinityKey(callerScope)
	if affinityKey == "" {
		t.Fatal("CallerScopeAffinityKey() returned an empty key")
	}

	firstPayload := callerScopedPayload("first question")
	secondPayload := callerScopedPayload("an entirely different question")
	if cliproxysession.DeriveID(sdktranslator.FormatOpenAI, firstPayload, callerScope) ==
		cliproxysession.DeriveID(sdktranslator.FormatOpenAI, secondPayload, callerScope) {
		t.Fatal("test payloads must derive different conversation identities")
	}

	selector := newIdentityScopeSelector(t, internalconfig.SessionAffinityIdentityScopeCaller)
	first, errFirst := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, firstPayload), identityScopeAuths())
	if errFirst != nil {
		t.Fatalf("first Pick() error = %v", errFirst)
	}
	second, errSecond := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, secondPayload), identityScopeAuths())
	if errSecond != nil {
		t.Fatalf("second Pick() error = %v", errSecond)
	}
	if second.ID != first.ID {
		t.Fatalf("second conversation picked auth %q, want %q: caller scope must share one binding", second.ID, first.ID)
	}

	binding, ok := selector.cache.Get(identityScopeCacheKey("mixed", affinityKey, identityScopeTestModel))
	if !ok {
		t.Fatalf("caller affinity key %q is not bound", affinityKey)
	}
	if binding != first.ID {
		t.Fatalf("caller binding = %q, want %q", binding, first.ID)
	}

	// Negative control: with the default scope the two conversations must not share one
	// binding, otherwise the assertion above could pass for the wrong reason.
	conversationSelector := newIdentityScopeSelector(t, internalconfig.SessionAffinityIdentityScopeConversation)
	conversationFirst, errConversationFirst := conversationSelector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, firstPayload), identityScopeAuths())
	if errConversationFirst != nil {
		t.Fatalf("conversation-scope first Pick() error = %v", errConversationFirst)
	}
	conversationSecond, errConversationSecond := conversationSelector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, secondPayload), identityScopeAuths())
	if errConversationSecond != nil {
		t.Fatalf("conversation-scope second Pick() error = %v", errConversationSecond)
	}
	if conversationSecond.ID == conversationFirst.ID {
		t.Fatalf("conversation scope bound two conversations to %q, want separate bindings", conversationFirst.ID)
	}
	if _, okCallerKey := conversationSelector.cache.Get(identityScopeCacheKey("mixed", affinityKey, identityScopeTestModel)); okCallerKey {
		t.Fatal("conversation scope bound the caller affinity key")
	}
}

// TestSessionAffinityCallerScopeKeepsOneCallerTogetherAcrossProtocols proves the caller
// affinity key is not split by the client protocol: the same caller on two entry points stays
// on one binding even though the derived identities differ.
func TestSessionAffinityCallerScopeKeepsOneCallerTogetherAcrossProtocols(t *testing.T) {
	t.Parallel()

	callerScope := cliproxysession.CallerScope("caller-one")
	openAIPayload := callerScopedPayload("first question")
	claudePayload := []byte(`{"system":"You are a helpful assistant.","messages":[{"role":"user","content":"first question"}]}`)
	if cliproxysession.DeriveID(sdktranslator.FormatOpenAI, openAIPayload, callerScope) ==
		cliproxysession.DeriveID(sdktranslator.FormatClaude, claudePayload, callerScope) {
		t.Fatal("the two protocol payloads must derive different identities")
	}

	selector := newIdentityScopeSelector(t, internalconfig.SessionAffinityIdentityScopeCaller)
	first, errFirst := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, openAIPayload), identityScopeAuths())
	if errFirst != nil {
		t.Fatalf("first Pick() error = %v", errFirst)
	}
	second, errSecond := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatClaude, callerScope, claudePayload), identityScopeAuths())
	if errSecond != nil {
		t.Fatalf("second Pick() error = %v", errSecond)
	}
	if second.ID != first.ID {
		t.Fatalf("protocol switch moved the caller from %q to %q; the caller key must be protocol independent", first.ID, second.ID)
	}
}

// TestSessionAffinityCallerScopeSeparatesCallerScopes covers the acceptance criterion that
// different caller scopes stay separated: each caller keeps exactly one binding of its own.
func TestSessionAffinityCallerScopeSeparatesCallerScopes(t *testing.T) {
	t.Parallel()

	firstCaller := cliproxysession.CallerScope("caller-one")
	secondCaller := cliproxysession.CallerScope("caller-two")
	payload := callerScopedPayload("first question")

	selector := newIdentityScopeSelector(t, internalconfig.SessionAffinityIdentityScopeCaller)
	first, errFirst := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, firstCaller, payload), identityScopeAuths())
	if errFirst != nil {
		t.Fatalf("first Pick() error = %v", errFirst)
	}
	second, errSecond := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, secondCaller, payload), identityScopeAuths())
	if errSecond != nil {
		t.Fatalf("second Pick() error = %v", errSecond)
	}

	firstKey := identityScopeCacheKey("mixed", cliproxysession.CallerScopeAffinityKey(firstCaller), identityScopeTestModel)
	secondKey := identityScopeCacheKey("mixed", cliproxysession.CallerScopeAffinityKey(secondCaller), identityScopeTestModel)
	if firstKey == secondKey {
		t.Fatal("two caller scopes produced one cache key")
	}
	if bound, ok := selector.cache.Get(firstKey); !ok || bound != first.ID {
		t.Fatalf("first caller binding = %q, %v; want %q, true", bound, ok, first.ID)
	}
	if bound, ok := selector.cache.Get(secondKey); !ok || bound != second.ID {
		t.Fatalf("second caller binding = %q, %v; want %q, true", bound, ok, second.ID)
	}
}

// TestSessionAffinityCallerScopeWithoutCallerFallsBackToDerivedIdentity covers the acceptance
// criterion that traffic without a downstream caller scope keeps today's behaviour even when
// the operator selected the caller scope.
func TestSessionAffinityCallerScopeWithoutCallerFallsBackToDerivedIdentity(t *testing.T) {
	t.Parallel()

	callerScope := cliproxysession.CallerScope("caller-one")
	payload := callerScopedPayload("first question")
	derivedID := cliproxysession.DeriveID(sdktranslator.FormatOpenAI, payload, "")

	selector := newIdentityScopeSelector(t, internalconfig.SessionAffinityIdentityScopeCaller)
	first, errFirst := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, "", payload), identityScopeAuths())
	if errFirst != nil {
		t.Fatalf("first Pick() error = %v", errFirst)
	}
	if _, okCaller := selector.cache.Get(identityScopeCacheKey("mixed", cliproxysession.CallerScopeAffinityKey(callerScope), identityScopeTestModel)); okCaller {
		t.Fatal("a request without a caller scope bound the caller affinity key")
	}
	binding, okDerived := selector.cache.Get(identityScopeCacheKey("mixed", "derived:"+derivedID, identityScopeTestModel))
	if !okDerived {
		t.Fatalf("derived identity %q is not bound; traffic without a caller scope must keep the derived identity", derivedID)
	}
	if binding != first.ID {
		t.Fatalf("derived binding = %q, want %q", binding, first.ID)
	}

	// The same request with a caller scope uses the caller-scoped key instead.
	selectorWithCaller := newIdentityScopeSelector(t, internalconfig.SessionAffinityIdentityScopeCaller)
	callerFirst, errCallerFirst := selectorWithCaller.Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, payload), identityScopeAuths())
	if errCallerFirst != nil {
		t.Fatalf("caller-scoped Pick() error = %v", errCallerFirst)
	}
	if _, okCallerKey := selectorWithCaller.cache.Get(identityScopeCacheKey("mixed", cliproxysession.CallerScopeAffinityKey(callerScope), identityScopeTestModel)); !okCallerKey {
		t.Fatal("a request with a caller scope did not bind the caller affinity key")
	}
	if _, okDerivedKey := selectorWithCaller.cache.Get(identityScopeCacheKey("mixed", "derived:"+derivedID, identityScopeTestModel)); okDerivedKey {
		t.Fatal("a caller-scoped request must not also bind its derived identity")
	}
	if callerFirst.ID != first.ID {
		t.Fatalf("caller-scoped Pick() = %q, want %q (one auth list, one round-robin cursor)", callerFirst.ID, first.ID)
	}
}

// TestSessionAffinityIdentityScopeDefaultsToConversation covers the acceptance criterion that
// scope "conversation" and an invalid value both behave exactly like today.
func TestSessionAffinityIdentityScopeDefaultsToConversation(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		scope string
	}{
		{name: "conversation", scope: internalconfig.SessionAffinityIdentityScopeConversation},
		{name: "invalid", scope: "tenant"},
		{name: "empty", scope: ""},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			callerScope := cliproxysession.CallerScope("caller-one")
			payload := callerScopedPayload("first question")
			derivedID := cliproxysession.DeriveID(sdktranslator.FormatOpenAI, payload, callerScope)

			selector := newIdentityScopeSelector(t, test.scope)
			first, errFirst := selector.Pick(context.Background(), "mixed", identityScopeTestModel,
				identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, payload), identityScopeAuths())
			if errFirst != nil {
				t.Fatalf("first Pick() error = %v", errFirst)
			}
			if _, okCaller := selector.cache.Get(identityScopeCacheKey("mixed", cliproxysession.CallerScopeAffinityKey(callerScope), identityScopeTestModel)); okCaller {
				t.Fatalf("scope %q bound the caller affinity key", test.scope)
			}
			binding, okDerived := selector.cache.Get(identityScopeCacheKey("mixed", "derived:"+derivedID, identityScopeTestModel))
			if !okDerived || binding != first.ID {
				t.Fatalf("scope %q derived binding = %q, %v; want %q, true", test.scope, binding, okDerived, first.ID)
			}
		})
	}
}

// TestSessionAffinityScopeReaderFollowsRuntimeConfig proves the selector reads the scope from
// the manager's runtime config snapshot per request, so a hot reload applies without a
// restart, and that a selector the manager installs is wired even when it was built empty.
func TestSessionAffinityScopeReaderFollowsRuntimeConfig(t *testing.T) {
	t.Parallel()

	callerScope := cliproxysession.CallerScope("caller-one")
	affinityKey := cliproxysession.CallerScopeAffinityKey(callerScope)
	payload := callerScopedPayload("first question")
	auths := identityScopeAuths()

	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{})

	if _, errPick := manager.Selector().Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, payload), auths); errPick != nil {
		t.Fatalf("default-scope Pick() error = %v", errPick)
	}
	if _, okCaller := selector.cache.Get(identityScopeCacheKey("mixed", affinityKey, identityScopeTestModel)); okCaller {
		t.Fatal("default runtime config bound the caller affinity key")
	}

	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinityIdentityScope: internalconfig.SessionAffinityIdentityScopeCaller},
	})
	if _, errPick := manager.Selector().Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, payload), auths); errPick != nil {
		t.Fatalf("caller-scope Pick() error = %v", errPick)
	}
	if _, okCaller := selector.cache.Get(identityScopeCacheKey("mixed", affinityKey, identityScopeTestModel)); !okCaller {
		t.Fatal("reloaded runtime config did not activate the caller affinity key")
	}

	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinityIdentityScope: "tenant"},
	})
	invalidSelector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(invalidSelector.Stop)
	manager.SetSelector(invalidSelector)
	if _, errPick := manager.Selector().Pick(context.Background(), "mixed", identityScopeTestModel,
		identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, payload), auths); errPick != nil {
		t.Fatalf("invalid-scope Pick() error = %v", errPick)
	}
	if _, okCaller := invalidSelector.cache.Get(identityScopeCacheKey("mixed", affinityKey, identityScopeTestModel)); okCaller {
		t.Fatal("an invalid scope value bound the caller affinity key")
	}
}

func identityScopeCacheKey(provider, primaryID, model string) string {
	return provider + "::" + primaryID + "::" + canonicalModelKey(model)
}
