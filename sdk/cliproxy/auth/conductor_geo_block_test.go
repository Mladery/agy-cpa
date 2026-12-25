package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// geoBlockStatusError mirrors the executor's geo-blocked status error. The real
// one lives in internal/runtime/executor, which imports this package, so the
// test speaks to the same interface the conductor checks: StatusCode plus
// GeoBlocked.
type geoBlockStatusError struct {
	code       int
	msg        string
	geoBlocked bool
}

func (e *geoBlockStatusError) Error() string   { return e.msg }
func (e *geoBlockStatusError) StatusCode() int { return e.code }
func (e *geoBlockStatusError) GeoBlocked() bool {
	return e.geoBlocked
}

func TestIsGeoBlockedError(t *testing.T) {
	if !isGeoBlockedError(&geoBlockStatusError{code: http.StatusBadRequest, geoBlocked: true}) {
		t.Fatal("a flagged 400 must read as geo-blocked")
	}
	if isGeoBlockedError(&geoBlockStatusError{code: http.StatusBadRequest, geoBlocked: false}) {
		t.Fatal("an unflagged 400 must not read as geo-blocked")
	}
	if isGeoBlockedError(errors.New("plain")) {
		t.Fatal("an error without the interface must not read as geo-blocked")
	}
	if isGeoBlockedError(nil) {
		t.Fatal("nil must not read as geo-blocked")
	}
}

// TestGeoBlocked400RotatesCredentialsWhilePlain400DoesNot pins the contract for
// "User location is not supported": the wire status is a 400, which the retry
// gate treats as a final answer for genuine request errors, but the executor
// has already kicked the node behind it, so the request must keep spending
// credential rounds instead of failing in the caller's face.
//
// Both credentials answer 400 in the first round (the whole node pool is
// blocked), so no failover can save the request.
// A geo-blocked error opens round two on a fresh node; a plain 400 ends there,
// because no credential could ever answer it differently.
func TestGeoBlocked400RotatesCredentialsWhilePlain400DoesNot(t *testing.T) {
	newErr := func(geo bool) error {
		return &geoBlockStatusError{
			code:       http.StatusBadRequest,
			msg:        "User location is not supported for the API use.",
			geoBlocked: geo,
		}
	}
	cases := []struct {
		name       string
		geo        bool
		wantCalls  int32
		wantFailed bool
	}{
		{name: "geo-blocked 400 opens a second round after the first is exhausted", geo: true, wantCalls: 3},
		{name: "plain 400 ends immediately as a request fault", geo: false, wantCalls: 1, wantFailed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executor := &claudeCancellationTestExecutor{}
			var calls atomic.Int32
			executor.executeFn = func(ctx context.Context, auth *Auth) (cliproxyexecutor.Response, error) {
				n := calls.Add(1)
				t.Logf("upstream call %d on auth ...%s", n, auth.ID[len(auth.ID)-6:])
				if n <= 2 {
					return cliproxyexecutor.Response{}, newErr(tc.geo)
				}
				return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
			}
			model := "geo-block-model-" + uuid.NewString()
			manager := NewManager(nil, nil, NoopHook{})
			manager.SetRetryConfig(2, 0, 2)
			manager.RegisterExecutor(executor)
			for _, id := range []string{"geo-auth-a-", "geo-auth-b-"} {
				auth := &Auth{
					ID:         id + uuid.NewString(),
					Provider:   "claude",
					Attributes: map[string]string{"auth_kind": "oauth"},
					Metadata: map[string]any{
						"access_token":  "access-token",
						"refresh_token": "refresh-token",
					},
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("Register() error = %v", errRegister)
				}
			}
			_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			seq := fmt.Sprint(calls.Load())
			if tc.wantFailed {
				if errExecute == nil {
					t.Fatalf("a plain 400 must reach the caller (calls=%s)", seq)
				}
			} else if errExecute != nil {

				t.Fatalf("a geo-blocked 400 must retry to success, got %v (calls=%s)", errExecute, seq)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("upstream calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}
