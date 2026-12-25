package executor

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// ip_capped is a property of the egress, not of the credential: one hit must hold
// back every upstream call of the provider, and the pause must expire on its own.
func TestFreebuffGuardIPCapPausesEveryUpstreamCall(t *testing.T) {
	base := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	fixture := newFreebuffGuardFixture(t, nil, nil)
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {
			status: http.StatusTooManyRequests,
			body:   `{"status":"ip_capped","accessTier":"limited","activeUsersForIp":13,"limit":12,"retryAfterMs":300000,"pickerCountryCode":"US"}`,
		},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if !strings.Contains(refusal.msg, freebuffErrIPCap) {
		t.Fatalf("refusal message = %q, want it to name %q", refusal.msg, freebuffErrIPCap)
	}
	if remaining, reason := fixture.guard().egressPause(); remaining != 5*time.Minute || reason != freebuffErrIPCap {
		t.Fatalf("egressPause() = (%s, %q), want (5m0s, %q)", remaining, reason, freebuffErrIPCap)
	}

	// The whole point of the pause: the next request must not reach the backend at
	// all. A per-credential cooldown would let it hammer the same wall again.
	before := fixture.backend.count(http.MethodPost, freebuffSessionPath) +
		fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL)
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	after := fixture.backend.count(http.MethodPost, freebuffSessionPath) +
		fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL)
	if after != before {
		t.Fatalf("upstream calls during the egress pause = %d, want %d (a paused provider must stay off the wire)", after, before)
	}

	// Reverse control: once the pause elapses the provider is used again, so the
	// assertion above proves a pause and not a stuck provider.
	fixture.guard().now = func() time.Time { return base.Add(5*time.Minute + time.Second) }
	if err := fixture.execute(model); err != nil {
		t.Fatalf("Execute() error = %v, want the provider to be used once the pause elapsed", err)
	}
}

// A shorter pause must never cut a longer one short, and an elapsed pause must be
// cleared rather than holding the provider back for ever.
func TestFreebuffGuardEgressPauseOnlyEverExtends(t *testing.T) {
	base := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	guard := newFreebuffGuard(NewFreebuffExecutor(freebuffGuardTestConfig(t)))
	guard.now = func() time.Time { return base }

	guard.noteEgressPause(base.Add(5*time.Minute), freebuffErrIPCap)
	guard.noteEgressPause(base.Add(time.Minute), freebuffErrIPCap)
	if remaining, _ := guard.egressPause(); remaining != 5*time.Minute {
		t.Fatalf("egressPause() = %s, want 5m0s (a shorter pause must not cut a longer one short)", remaining)
	}
	if remaining, _ := guard.egressPause(); remaining != 5*time.Minute {
		t.Fatal("reading the pause must not consume it")
	}

	guard.now = func() time.Time { return base.Add(6 * time.Minute) }
	if remaining, reason := guard.egressPause(); remaining != 0 || reason != "" {
		t.Fatalf("egressPause() after expiry = (%s, %q), want (0s, \"\")", remaining, reason)
	}

	// A pause that is already in the past must not be armed at all.
	guard.noteEgressPause(base.Add(time.Minute), freebuffErrIPCap)
	if remaining, _ := guard.egressPause(); remaining != 0 {
		t.Fatalf("egressPause() = %s, want 0s (an elapsed instant must not arm a pause)", remaining)
	}
}

// freebuffSameModel folds the version variants the backend serves as one model and
// must still tell genuinely different models apart.
func TestFreebuffSameModelFoldsOnlyTheVersionVariant(t *testing.T) {
	cases := []struct {
		discovered string
		requested  string
		want       bool
	}{
		{"deepseek/deepseek-v4-flash", "deepseek/deepseek-v4.1-flash", true},
		{"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4-flash", true},
		{"DEEPSEEK/DeepSeek-V4-Flash", " deepseek/deepseek-v4.1-flash ", true},
		{"deepseek/deepseek-v4-flash", "deepseek/deepseek-v4-flash", true},
		// Reverse controls: the fold must not collapse unrelated models, and an
		// empty discovery must never be treated as a match.
		{"deepseek/deepseek-v4-pro", "deepseek/deepseek-v4.1-flash", false},
		{"z-ai/glm-5.2", "deepseek/deepseek-v4.1-flash", false},
		{"", "deepseek/deepseek-v4.1-flash", false},
		{"deepseek/deepseek-v4.1-flash", "", false},
	}
	for _, tc := range cases {
		if got := freebuffSameModel(tc.discovered, tc.requested); got != tc.want {
			t.Errorf("freebuffSameModel(%q, %q) = %v, want %v", tc.discovered, tc.requested, got, tc.want)
		}
	}
}

// A 410 "update required" is not a dead credential: the backend returns it to the
// newest released client too, so the credential cools down instead of being
// disabled, and the account is never written off for it.
func TestFreebuffGuardUpdateRequiredCoolsDownWithoutDisabling(t *testing.T) {
	base := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	fixture := newFreebuffGuardFixture(t, nil, nil)
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {
			status: http.StatusGone,
			body:   `{"error":"freebuff_update_required","message":"This version of Freebuff is out of date."}`,
		},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if !strings.Contains(refusal.msg, freebuffErrUpdateRequired) {
		t.Fatalf("refusal message = %q, want it to name %q", refusal.msg, freebuffErrUpdateRequired)
	}
	state := fixture.guard().state(fixture.authKey)
	if state.Disabled {
		t.Fatal("a 410 update_required must not disable the credential")
	}
	if until := freebuffStateTime(state.CooldownUntil); until.IsZero() || !until.After(base) {
		t.Fatalf("cooldown until = %q, want a cooldown in the future", state.CooldownUntil)
	}

	// Reverse control: an unrecognised 410 must not be swallowed as this code.
	if code := freebuffErrorCode([]byte(`{"error":"something_else"}`)); code == freebuffErrUpdateRequired {
		t.Fatal("freebuffErrorCode must not fold an unrelated error into update_required")
	}
}

// A session bound to another model is refused locally with the model-switch
// message, and the credential stays usable for the session it does hold.
func TestFreebuffGuardSessionModelMismatchRefusesWithoutDisabling(t *testing.T) {
	base := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	fixture := newFreebuffGuardFixture(t, nil, nil)
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {
			status: http.StatusConflict,
			body:   `{"error":"session_model_mismatch","message":"This session is bound to deepseek/deepseek-v4-flash; restart freebuff to switch models."}`,
		},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if !strings.Contains(refusal.msg, "model switch refused") {
		t.Fatalf("refusal message = %q, want the model switch refusal", refusal.msg)
	}
	if state := fixture.guard().state(fixture.authKey); state.Disabled {
		t.Fatal("a model mismatch must not disable the credential")
	}
}

// The free tier's request gate fingerprints the CLI on the SSE gzip recovery
// opt-in. A chat call without it is answered with the misleading HTTP 410
// freebuff_update_required ("This version of Freebuff is out of date") even when
// the session was admitted a moment earlier, so the header is part of the wire
// protocol rather than a nicety.
//
// Measured against a live account on 2026-10-16, one header at a time on top of
// an otherwise byte identical production shaped call: nothing added -> 410 x3,
// x-freebuff-env -> 410 x3, x-freebuff-model -> 410 x3, this header -> HTTP 200
// with a live SSE stream x3.
func TestFreebuffChatCallCarriesTheCLISSEGzipRecoveryOptIn(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	if err := fixture.execute("z-ai/glm-5.2"); err != nil {
		t.Fatalf("execute() error = %v", err)
	}

	chats := fixture.backend.requestsForMethod(http.MethodPost, freebuffChatCompletionsURL)
	if len(chats) == 0 {
		t.Fatal("no chat completion request reached the backend")
	}
	chat := chats[len(chats)-1]
	if got := chat.header.Get(freebuffSSEGzipRecoveryHeader); got != freebuffSSEGzipRecoveryValue {
		t.Fatalf("chat %s = %q, want %q; without it the backend refuses the call as out of date",
			freebuffSSEGzipRecoveryHeader, got, freebuffSSEGzipRecoveryValue)
	}

	// Reverse control: the identity headers the call already relied on must still
	// be present, so rewriting the header set fails loudly here instead of
	// silently dropping one of them.
	for name, want := range map[string]string{
		"Accept":       "text/event-stream",
		"Content-Type": "application/json",
		"User-Agent":   freebuffChatUserAgent,
	} {
		if got := chat.header.Get(name); got != want {
			t.Fatalf("chat %s = %q, want %q", name, got, want)
		}
	}

	// Second reverse control: the opt-in is chat only. If a future change starts
	// spraying it over every Freebuff call, this test says so, and the assertion
	// above can no longer be passed by accident.
	for _, req := range fixture.backend.requestsForMethod(http.MethodPost, freebuffSessionPath) {
		if got := req.header.Get(freebuffSSEGzipRecoveryHeader); got != "" {
			t.Fatalf("session create carries %s = %q; the opt-in belongs to the chat call only",
				freebuffSSEGzipRecoveryHeader, got)
		}
	}
}
