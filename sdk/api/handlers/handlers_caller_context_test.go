package handlers

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/callerctx"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

// TestGetContextWithCancelPreservesCallerIdentity covers the regression that made
// every Gemini app model answer "auth_not_found: no auth available".
//
// The auth middleware attaches the caller's API key to the request context, but
// the endpoint handlers hand context.Background() to this helper. Credential
// selection reads callerctx to decide whose browser connection may serve the
// request, so the key has to survive here or owner-scoped credentials are
// filtered out before scoring.
func TestGetContextWithCancelPreservesCallerIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	ginCtx.Request = ginCtx.Request.WithContext(
		callerctx.WithCaller(ginCtx.Request.Context(), "sk-owner-key"),
	)

	handler := &BaseAPIHandler{Cfg: &sdkconfig.SDKConfig{}}
	ctx, cancel := handler.GetContextWithCancel(nil, ginCtx, context.Background())
	defer cancel()

	if got := callerctx.Caller(ctx); got != "sk-owner-key" {
		t.Fatalf("callerctx.Caller() = %q, want %q", got, "sk-owner-key")
	}
}

// TestGetContextWithCancelKeepsParentCallerWhenAlreadySet makes sure an explicit
// parent identity is not overwritten by the request context.
func TestGetContextWithCancelKeepsParentCallerWhenAlreadySet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	ginCtx.Request = ginCtx.Request.WithContext(
		callerctx.WithCaller(ginCtx.Request.Context(), "sk-request-key"),
	)

	parent := callerctx.WithCaller(context.Background(), "sk-parent-key")
	handler := &BaseAPIHandler{Cfg: &sdkconfig.SDKConfig{}}
	ctx, cancel := handler.GetContextWithCancel(nil, ginCtx, parent)
	defer cancel()

	if got := callerctx.Caller(ctx); got != "sk-parent-key" {
		t.Fatalf("callerctx.Caller() = %q, want the parent identity %q", got, "sk-parent-key")
	}
}
