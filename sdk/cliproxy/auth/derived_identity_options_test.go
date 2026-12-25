package auth

import (
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// TestDerivedIdentityOptionsFollowRuntimeConfig proves the stateless-prefix switch is read from
// the manager's runtime config snapshot (so a hot reload applies) rather than from package state.
func TestDerivedIdentityOptionsFollowRuntimeConfig(t *testing.T) {
	t.Parallel()

	manager := NewManager(nil, nil, nil)
	if got := manager.derivedIdentityOptions(); got.StatelessPrefix {
		t.Fatal("default runtime config enabled the stateless prefix")
	}

	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinityStatelessPrefix: true},
	})
	if got := manager.derivedIdentityOptions(); !got.StatelessPrefix {
		t.Fatal("runtime config did not enable the stateless prefix")
	}

	manager.SetConfig(&internalconfig.Config{})
	if got := manager.derivedIdentityOptions(); got.StatelessPrefix {
		t.Fatal("runtime config did not disable the stateless prefix again")
	}
}

// TestDeriveSessionIdentityUsesConfiguredStatelessPrefix pins the enrichment helper that
// Execute, ExecuteCount and ExecuteStream call: the runtime flag decides which identity is
// written into request and option metadata.
func TestDeriveSessionIdentityUsesConfiguredStatelessPrefix(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"first question"}]}`)
	request := cliproxyexecutor.Request{Model: "gpt-test", Payload: payload}
	options := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: payload,
	}
	wantEnabled := cliproxysession.DeriveIDWithOptions(sdktranslator.FormatOpenAI, payload, "", cliproxysession.DeriveOptions{StatelessPrefix: true})
	wantDisabled := cliproxysession.DeriveID(sdktranslator.FormatOpenAI, payload, "")

	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinityStatelessPrefix: true},
	})
	if _, opts := manager.deriveSessionIdentity(request, options); cliproxysession.DerivedID(opts.Metadata) != wantEnabled {
		t.Fatalf("configured derivation = %q, want %q", cliproxysession.DerivedID(opts.Metadata), wantEnabled)
	}

	manager.SetConfig(&internalconfig.Config{})
	_, opts := manager.deriveSessionIdentity(request, options)
	if got := cliproxysession.DerivedID(opts.Metadata); got != wantDisabled {
		t.Fatalf("default derivation = %q, want the legacy identity %q", got, wantDisabled)
	}
	if cliproxysession.DerivedID(opts.Metadata) == wantEnabled {
		t.Fatal("default derivation produced the stateless prefix identity")
	}
}
