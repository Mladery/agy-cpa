package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/callerctx"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// ownerScopedTestExecutor stands in for the Gemini app channel: it records the
// auth it was handed and answers a fixed payload.
type ownerScopedTestExecutor struct {
	provider string

	selected string
}

func (e *ownerScopedTestExecutor) Identifier() string { return e.provider }

func (e *ownerScopedTestExecutor) Execute(_ context.Context, auth *Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	if auth != nil {
		e.selected = auth.ID
	}
	return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *ownerScopedTestExecutor) ExecuteStream(_ context.Context, auth *Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	if auth != nil {
		e.selected = auth.ID
	}
	chunks := make(chan coreexecutor.StreamChunk)
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *ownerScopedTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *ownerScopedTestExecutor) CountTokens(_ context.Context, _ *Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"totalTokens":0}`)}, nil
}

func (e *ownerScopedTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, &Error{Code: "not_implemented", Message: "HttpRequest not implemented", HTTPStatus: http.StatusNotImplemented}
}

// TestGemAppAuthIsSelectableOnlyForItsOwner is the end-to-end control for the
// "auth_not_found: no auth available (providers=gemapp …)" report.
//
// A browser connection belongs to the key that opened it, so credential
// selection must hand it to that key and to nobody else. The first case is the
// one that regressed: the caller key was dropped between the HTTP layer and
// selection, which made the owner's own models fail as if no credential existed.
func TestGemAppAuthIsSelectableOnlyForItsOwner(t *testing.T) {
	const (
		authID  = "gemapp-owner-test"
		owner   = "sk-owner-key"
		modelID = "robin-gemini-auto"
	)

	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(authID) })

	executor := &ownerScopedTestExecutor{provider: "gemapp"}
	mgr := NewManager(nil, nil, nil)
	mgr.RegisterExecutor(executor)

	if _, errRegister := mgr.Register(context.Background(), &Auth{
		ID:         authID,
		Provider:   "gemapp",
		Status:     StatusActive,
		Attributes: map[string]string{AttrOwnerKey: owner},
	}); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	reg.RegisterClient(authID, "gemapp", []*registry.ModelInfo{{
		ID:      modelID,
		Name:    modelID,
		Type:    "gemini",
		Created: time.Now().Unix(),
	}})
	mgr.RefreshSchedulerEntry(authID)

	req := coreexecutor.Request{Model: modelID, Payload: []byte(`{}`)}
	opts := coreexecutor.Options{Stream: false}

	ownedCtx := callerctx.WithCaller(context.Background(), owner)
	if _, errExecute := mgr.Execute(ownedCtx, []string{"gemapp"}, req, opts); errExecute != nil {
		t.Fatalf("owner request must be served, got %v", errExecute)
	}
	if executor.selected != authID {
		t.Fatalf("owner request selected %q, want %q", executor.selected, authID)
	}

	executor.selected = ""
	_, errStranger := mgr.Execute(context.Background(), []string{"gemapp"}, req, opts)
	if errStranger == nil {
		t.Fatal("an unauthenticated request must not borrow the owner's browser connection")
	}
	var authErr *Error
	if !errors.As(errStranger, &authErr) || authErr.Code != "auth_not_found" {
		t.Fatalf("unauthenticated request error = %v, want auth_not_found", errStranger)
	}
	if executor.selected != "" {
		t.Fatalf("unauthenticated request executed on %q", executor.selected)
	}

	executor.selected = ""
	otherCtx := callerctx.WithCaller(context.Background(), "sk-someone-else")
	_, errOther := mgr.Execute(otherCtx, []string{"gemapp"}, req, opts)
	if errOther == nil {
		t.Fatal("another key must not borrow the owner's browser connection")
	}
	if executor.selected != "" {
		t.Fatalf("another key executed on %q", executor.selected)
	}
}
