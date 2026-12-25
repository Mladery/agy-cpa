// Package callerctx carries the authenticated API key from the HTTP layer down
// to the code that selects credentials and builds model catalogues.
//
// It exists because a Gemini App (gemapp) credential is created by a browser
// connection, but the credential is then pooled globally: without the caller
// key the scheduler cannot tell whose browser it is allowed to use, and the
// model list cannot tell whose robin-* models it may advertise. The key is the
// only identity the gateway has for both sides, so it travels on the request
// context instead of being threaded through every signature.
package callerctx

import "context"

type callerKey struct{}

// WithCaller stores the authenticated API key on ctx. An empty key leaves the
// context untouched: "no identity" must stay distinguishable from "identity
// present" for callers that require one.
func WithCaller(ctx context.Context, key string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, callerKey{}, key)
}

// Caller returns the authenticated API key carried by ctx, or "" when the
// request was not authenticated (or the key was not propagated).
func Caller(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	key, _ := ctx.Value(callerKey{}).(string)
	return key
}
