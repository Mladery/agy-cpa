package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// capturedExecution records one request handed to a provider executor, so a test can assert
// on the metadata executors actually consume.
type capturedExecution struct {
	provider string
	request  cliproxyexecutor.Request
	options  cliproxyexecutor.Options
}

type executionCapture struct {
	mu         sync.Mutex
	executions []capturedExecution
}

func (c *executionCapture) record(provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.executions = append(c.executions, capturedExecution{provider: provider, request: req, options: opts})
}

// last returns the newest captured execution. A test captures exactly one execution per
// request, so the result never depends on the map iteration order of the executor set.
func (c *executionCapture) last(t *testing.T) capturedExecution {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.executions) == 0 {
		t.Fatal("no executor received a request")
	}
	return c.executions[len(c.executions)-1]
}

func (c *executionCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.executions)
}

// capturingExecutor serves every request successfully and records what it received.
type capturingExecutor struct {
	provider string
	capture  *executionCapture
}

func (e *capturingExecutor) Identifier() string { return e.provider }

func (e *capturingExecutor) Execute(_ context.Context, _ *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.capture.record(e.provider, req, opts)
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *capturingExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &Error{HTTPStatus: http.StatusInternalServerError, Message: "streaming not supported in this test"}
}

func (e *capturingExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (e *capturingExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *capturingExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

// callerScopeFromMetadata returns the first caller scope present in the given metadata maps.
func callerScopeFromMetadata(metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if raw, okRaw := metadata[cliproxyexecutor.CallerScopeMetadataKey].(string); okRaw && raw != "" {
			return raw
		}
	}
	return ""
}

// newCapturingManager builds a manager with one capturing executor per provider so every
// provider of the mixed pool can serve a request, plus a session-affinity selector that reads
// its scope from the runtime config snapshot.
func newCapturingManager(t *testing.T, name string, providers []string, scope string) (*Manager, *executionCapture) {
	t.Helper()

	capture := &executionCapture{}
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinityIdentityScope: scope},
	})

	for index, provider := range providers {
		manager.RegisterExecutor(&capturingExecutor{provider: provider, capture: capture})

		auth := &Auth{
			ID:       fmt.Sprintf("capture-%s-%s-%d", name, provider, index),
			Provider: provider,
			Status:   StatusActive,
			Metadata: map[string]any{"disable_cooling": true},
		}
		if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
			t.Fatalf("Register(%s): %v", auth.ID, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: identityScopeTestModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	return manager, capture
}

// TestExecutionCallerScopeKeepsDerivedIdentityForExecutors is the end-to-end acceptance check
// for the executor-facing metadata: under scope "caller" the metadata that Antigravity
// reasoning replay, the Codex/OpenAI-compatible prompt_cache_key and the Antigravity session
// id read must still carry the legacy per-conversation derived identity, while the
// caller-scoped affinity key appears only in its own metadata key.
func TestExecutionCallerScopeKeepsDerivedIdentityForExecutors(t *testing.T) {
	callerScope := cliproxysession.CallerScope("caller-one")
	providers := []string{"capture-a", "capture-b"}
	manager, capture := newCapturingManager(t, "caller", providers, internalconfig.SessionAffinityIdentityScopeCaller)

	affinityKey := cliproxysession.CallerScopeAffinityKey(callerScope)
	payloads := []struct {
		name    string
		payload []byte
	}{
		{name: "first conversation", payload: callerScopedPayload("first question")},
		{name: "second conversation", payload: callerScopedPayload("an entirely different question")},
	}

	derivedIdentities := make([]string, 0, len(payloads))
	for index, test := range payloads {
		opts := identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, test.payload)
		if _, errExecute := manager.Execute(context.Background(), providers,
			cliproxyexecutor.Request{Model: identityScopeTestModel, Payload: test.payload}, opts); errExecute != nil {
			t.Fatalf("%s: Execute() error = %v", test.name, errExecute)
		}
		captured := capture.last(t)
		if got := capture.count(); got != index+1 {
			t.Fatalf("%s: captured %d executions, want %d", test.name, got, index+1)
		}

		wantDerived := cliproxysession.DeriveID(sdktranslator.FormatOpenAI, test.payload, callerScope)
		// Enrichment publishes the derived identity and the affinity key into both metadata
		// maps; the caller scope itself may live in either one, depending on which entry
		// point created it, so it is looked up across both as executors do.
		for _, metadata := range []map[string]any{captured.request.Metadata, captured.options.Metadata} {
			if metadata == nil {
				t.Fatalf("%s: executor metadata is nil", test.name)
			}
			if got := cliproxysession.DerivedID(metadata); got != wantDerived {
				t.Fatalf("%s: executor-visible derived identity = %q, want the legacy per-conversation value %q", test.name, got, wantDerived)
			}
			if got := cliproxysession.CallerAffinityKey(metadata); got != affinityKey {
				t.Fatalf("%s: executor-visible caller affinity key = %q, want %q", test.name, got, affinityKey)
			}
		}
		if got := callerScopeFromMetadata(captured.request.Metadata, captured.options.Metadata); got != callerScope {
			t.Fatalf("%s: executor-visible caller scope = %q, want %q", test.name, got, callerScope)
		}
		derivedIdentities = append(derivedIdentities, cliproxysession.DerivedID(captured.options.Metadata))
	}

	if derivedIdentities[0] == derivedIdentities[1] {
		t.Fatal("two conversations reached the executor with one derived identity; consumers of the derived identity would lose per-conversation granularity")
	}
}

// TestExecutionDefaultScopePublishesNoAffinityKey is the end-to-end acceptance check for the
// default configuration: scope "conversation" (and an unrecognized value) leaves the
// executor-visible metadata exactly as before, with the derived identity and no affinity key.
func TestExecutionDefaultScopePublishesNoAffinityKey(t *testing.T) {
	callerScope := cliproxysession.CallerScope("caller-one")
	payload := callerScopedPayload("first question")
	providers := []string{"capture-a", "capture-b"}

	for _, scope := range []string{internalconfig.SessionAffinityIdentityScopeConversation, "tenant"} {
		scope := scope
		t.Run(scope, func(t *testing.T) {
			manager, capture := newCapturingManager(t, "default", providers, scope)
			opts := identityScopeOptions(t, sdktranslator.FormatOpenAI, callerScope, payload)
			if _, errExecute := manager.Execute(context.Background(), providers,
				cliproxyexecutor.Request{Model: identityScopeTestModel, Payload: payload}, opts); errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			captured := capture.last(t)
			wantDerived := cliproxysession.DeriveID(sdktranslator.FormatOpenAI, payload, callerScope)
			for _, metadata := range []map[string]any{captured.request.Metadata, captured.options.Metadata} {
				if got := cliproxysession.DerivedID(metadata); got != wantDerived {
					t.Fatalf("scope %q: derived identity = %q, want %q", scope, got, wantDerived)
				}
				if got := cliproxysession.CallerAffinityKey(metadata); got != "" {
					t.Fatalf("scope %q: affinity key = %q, want empty", scope, got)
				}
			}
		})
	}
}
