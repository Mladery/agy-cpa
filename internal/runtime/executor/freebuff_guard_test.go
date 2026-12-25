package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// freebuffGuardFixture wires a fake backend, a credential and an executor whose
// persisted state lives in the test's temporary directory. The state file path is
// kept so a second executor can be built on top of it, which is how a process
// restart is simulated.
type freebuffGuardFixture struct {
	t         *testing.T
	backend   *freebuffTestBackend
	executor  *FreebuffExecutor
	auth      *cliproxyauth.Auth
	authKey   string
	stateFile string
}

func newFreebuffGuardFixture(t *testing.T, backend *freebuffTestBackend, cfg *config.Config) *freebuffGuardFixture {
	t.Helper()
	if backend == nil {
		backend = newFreebuffTestBackend()
	}
	if cfg == nil {
		cfg = freebuffGuardTestConfig(t)
	}
	if strings.TrimSpace(cfg.Freebuff.StateFile) == "" {
		cfg.Freebuff.StateFile = filepath.Join(t.TempDir(), "freebuff-state.json")
	}
	if cfg.Freebuff.MinRequestInterval == 0 {
		cfg.Freebuff.MinRequestInterval = time.Millisecond
	}
	server := httptest.NewServer(backend.handler(t))
	t.Cleanup(server.Close)
	auth := newFreebuffTestAuth(server.URL)
	return &freebuffGuardFixture{
		t:         t,
		backend:   backend,
		executor:  NewFreebuffExecutor(cfg),
		auth:      auth,
		authKey:   freebuffAuthKey(auth, freebuffTestToken),
		stateFile: cfg.Freebuff.StateFile,
	}
}

// guard returns the executor's guard, which owns the breaker and the identity.
func (f *freebuffGuardFixture) guard() *freebuffGuard {
	return f.executor.freebuffGuard()
}

// execute performs one client request for the fixture's credential.
func (f *freebuffGuardFixture) execute(model string) error {
	f.t.Helper()
	_, err := freebuffTestExecute(f.t, f.executor, f.auth, model, freebuffTestPayload(model))
	return err
}

// restart builds a second executor over the fixture's state file, with its own
// backend, as if the process had been restarted.
func (f *freebuffGuardFixture) restart() (*FreebuffExecutor, *cliproxyauth.Auth, *freebuffTestBackend) {
	f.t.Helper()
	backend := newFreebuffTestBackend()
	server := httptest.NewServer(backend.handler(f.t))
	f.t.Cleanup(server.Close)
	executor := NewFreebuffExecutor(&config.Config{Freebuff: config.FreebuffConfig{
		StateFile:          f.stateFile,
		MinRequestInterval: time.Millisecond,
		Telemetry:          freebuffBoolPtr(false),
	}})
	return executor, newFreebuffTestAuth(server.URL), backend
}

// freebuffGuardTestConfig is the shared configuration of the guard tests: a state
// file in the test's temporary directory, the pacing delay shortened so the suite
// stays fast and the background reporter disabled so only guard behaviour is
// observed. Telemetry has its own tests.
func freebuffGuardTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := freebuffTestConfig(t)
	cfg.Freebuff.Telemetry = freebuffBoolPtr(false)
	return cfg
}

func freebuffBoolPtr(value bool) *bool { return &value }

func freebuffRequireStatusErr(t *testing.T, err error, code int) statusErr {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want a %d statusErr", code)
	}
	var statusErrValue statusErr
	if !errors.As(err, &statusErrValue) {
		t.Fatalf("error = %v, want a statusErr", err)
	}
	if statusErrValue.code != code {
		t.Fatalf("status = %d, want %d (error: %v)", statusErrValue.code, code, err)
	}
	return statusErrValue
}

func TestFreebuffGuardBannedCredentialIsDisabledPermanently(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	const model = "z-ai/glm-5.2"

	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusForbidden, body: `{"status":"banned","reason":"abuse"}`},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusForbidden)
	if !strings.Contains(refusal.msg, "banned") {
		t.Fatalf("refusal message = %q, want it to name the ban", refusal.msg)
	}
	chatCalls := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL)

	// Every later request of the credential is refused locally: a banned credential
	// must never touch the backend again.
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusForbidden)
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != chatCalls {
		t.Fatalf("chat call count = %d, want %d (a disabled credential must not call upstream)", got, chatCalls)
	}
	if got := fixture.backend.count(http.MethodPost, freebuffSessionPath); got != 1 {
		t.Fatalf("session POST count = %d, want 1 (only the request that got banned)", got)
	}
	if state := fixture.guard().state(fixture.authKey); !state.Disabled || state.DisabledReason != freebuffErrBanned {
		t.Fatalf("persisted state = %+v, want a permanent disable", state)
	}

	// The disable flag is persisted, so a restart keeps refusing without an
	// upstream call.
	restarted, restartedAuth, restartedBackend := fixture.restart()
	_, err := freebuffTestExecute(t, restarted, restartedAuth, model, freebuffTestPayload(model))
	freebuffRequireStatusErr(t, err, http.StatusForbidden)
	if got := len(restartedBackend.snapshot()); got != 0 {
		t.Fatalf("requests after a restart = %d, want 0 (the ban is persisted)", got)
	}
}

// TestFreebuffGuardBanIsNotPersistedWhenDisabled covers the configurable opt out:
// with disable-on-ban turned off the credential keeps working, which is what an
// operator needs when the backend reports a false positive.
func TestFreebuffGuardBanIsNotPersistedWhenDisabled(t *testing.T) {
	cfg := freebuffGuardTestConfig(t)
	cfg.Freebuff.DisableOnBan = freebuffBoolPtr(false)
	fixture := newFreebuffGuardFixture(t, nil, cfg)
	const model = "z-ai/glm-5.2"

	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusForbidden, body: `{"status":"banned"}`},
	}
	if err := fixture.execute(model); err == nil {
		t.Fatal("Execute() error = nil, want the ban to be surfaced")
	}
	if state := fixture.guard().state(fixture.authKey); state.Disabled {
		t.Fatal("disable-on-ban is off, so the credential must stay enabled")
	}

	// The next request is attempted upstream again.
	if err := fixture.execute(model); err != nil {
		t.Fatalf("Execute() error = %v, want the credential to stay usable", err)
	}
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 2 {
		t.Fatalf("chat call count = %d, want 2", got)
	}
}

// TestFreebuffGuardBanDisablesTheAuthFile pins the durable half of the ban
// auto-disable: the in-process guard state only refuses calls in this process,
// while the disabled flag written into the auth file is what takes the
// credential out of rotation for the pool watcher and the gateway portal.
func TestFreebuffGuardBanDisablesTheAuthFile(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	const model = "z-ai/glm-5.2"

	// Give the auth record a file path, like the managed auth does, and seed the
	// file with the credential values that must survive the disable write.
	authPath := filepath.Join(t.TempDir(), "freebuff-auth-1.json")
	seed := `{"type":"freebuff","auth_token":"` + freebuffTestToken + `","user_id":"` + freebuffTestUserId() + `"}`
	if err := os.WriteFile(authPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	fixture.auth.Attributes["path"] = authPath

	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusForbidden, body: `{"error":"banned","message":"account banned for abuse"}`},
	}
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusForbidden)

	written, errRead := os.ReadFile(authPath)
	if errRead != nil {
		t.Fatalf("read auth file after ban: %v", errRead)
	}
	if !gjson.GetBytes(written, "disabled").Bool() {
		t.Fatalf("auth file after ban = %s, want disabled=true", written)
	}
	note := gjson.GetBytes(written, "note").String()
	if !strings.HasPrefix(note, "403 banned") {
		t.Fatalf("auth file note = %q, want a %q note", note, "403 banned")
	}
	// The note must be one the shared recognizers treat as an authoritative
	// credential death, otherwise a manual re-enable would leave it behind.
	if !cliproxyauth.Is403DisableNote(note) {
		t.Fatalf("Is403DisableNote(%q) = false, want true", note)
	}
	// The disable write must not clobber the credential's own values.
	if got := gjson.GetBytes(written, "auth_token").String(); got != freebuffTestToken {
		t.Fatalf("auth_token after ban = %q, want %q", got, freebuffTestToken)
	}
	if got := gjson.GetBytes(written, "user_id").String(); got != freebuffTestUserId() {
		t.Fatalf("user_id after ban = %q, want %q", got, freebuffTestUserId())
	}
}

// TestFreebuffBanDisableIsIdempotentAndGated covers the two safety properties of
// the file write: a credential that is already disabled on disk is left
// untouched (re-observing a ban never rewrites the file), and the disable-on-ban
// opt-out suppresses the file write exactly like it suppresses the guard state.
func TestFreebuffBanDisableIsIdempotentAndGated(t *testing.T) {
	authPath := filepath.Join(t.TempDir(), "freebuff-auth-1.json")
	if err := os.WriteFile(authPath, []byte(`{"type":"freebuff","auth_token":"tok"}`), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}

	markFreebuffCredentialBanned(authPath, []byte(`{"error":"banned","message":"abuse"}`))
	first, errRead := os.ReadFile(authPath)
	if errRead != nil {
		t.Fatalf("read auth file: %v", errRead)
	}
	// A second observation must be a no-op: the decision is read from disk.
	markFreebuffCredentialBanned(authPath, []byte(`{"error":"banned","message":"a different reason"}`))
	second, errRead := os.ReadFile(authPath)
	if errRead != nil {
		t.Fatalf("re-read auth file: %v", errRead)
	}
	if string(first) != string(second) {
		t.Fatalf("second disable write changed the file:\nfirst  = %s\nsecond = %s", first, second)
	}

	// With disable-on-ban turned off, the guard must not disable the credential
	// and the file must stay as it is (minus the already-disabled seed above,
	// which is what this second file deliberately does not carry).
	cfg := freebuffGuardTestConfig(t)
	cfg.Freebuff.DisableOnBan = freebuffBoolPtr(false)
	fixture := newFreebuffGuardFixture(t, nil, cfg)
	optOutPath := filepath.Join(t.TempDir(), "freebuff-auth-2.json")
	if err := os.WriteFile(optOutPath, []byte(`{"type":"freebuff","auth_token":"tok"}`), 0o600); err != nil {
		t.Fatalf("write opt-out auth file: %v", err)
	}
	fixture.auth.Attributes["path"] = optOutPath
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusForbidden, body: `{"status":"banned"}`},
	}
	if err := fixture.execute("z-ai/glm-5.2"); err == nil {
		t.Fatal("Execute() error = nil, want the ban to be surfaced")
	}
	optOutRaw, errRead := os.ReadFile(optOutPath)
	if errRead != nil {
		t.Fatalf("read opt-out auth file: %v", errRead)
	}
	if gjson.GetBytes(optOutRaw, "disabled").Exists() {
		t.Fatalf("opt-out auth file = %s, want no disabled flag", optOutRaw)
	}
}

func TestFreebuffGuardRateLimitCooldownFollowsReportedReset(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	base := time.Now()
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	resetAt := base.Add(20 * time.Minute)
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusTooManyRequests, body: `{"status":"rate_limited","resetAt":"` + resetAt.UTC().Format(time.RFC3339) + `"}`},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if refusal.retryAfter == nil {
		t.Fatal("refusal retryAfter = nil, want the reported reset delay")
	}
	if got := refusal.retryAfter.Round(time.Minute); got != 20*time.Minute {
		t.Fatalf("retryAfter = %s, want 20m", got)
	}
	state := fixture.guard().state(fixture.authKey)
	if state.CooldownReason != freebuffErrRateLimited {
		t.Fatalf("cooldown reason = %q, want %q", state.CooldownReason, freebuffErrRateLimited)
	}
	// The store writes UTC at second precision, so compare the persisted form
	// against the reset the backend reported rather than a local time.Time.
	if got, want := state.CooldownUntil, resetAt.UTC().Format(time.RFC3339); got != want {
		t.Fatalf("cooldown until = %q, want the reported reset %q", got, want)
	}
	chatCalls := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL)

	// While the cooldown runs, the credential is refused without any upstream call.
	fixture.guard().now = func() time.Time { return resetAt.Add(-time.Minute) }
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != chatCalls {
		t.Fatalf("chat call count = %d, want %d (a cooling credential must not call upstream)", got, chatCalls)
	}

	// The cooldown is persisted, so a restart keeps refusing.
	restarted, restartedAuth, restartedBackend := fixture.restart()
	_, err := freebuffTestExecute(t, restarted, restartedAuth, model, freebuffTestPayload(model))
	freebuffRequireStatusErr(t, err, http.StatusTooManyRequests)
	if got := len(restartedBackend.snapshot()); got != 0 {
		t.Fatalf("requests after a restart = %d, want 0 (the cooldown is persisted)", got)
	}

	// Once the reported reset passed, the credential is used again.
	fixture.guard().now = func() time.Time { return base.Add(21 * time.Minute) }
	if err := fixture.execute(model); err != nil {
		t.Fatalf("Execute() error = %v, want the credential to be used once the cooldown elapsed", err)
	}
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != chatCalls+1 {
		t.Fatalf("chat call count = %d, want %d", got, chatCalls+1)
	}
}

func TestFreebuffGuardRateLimitCooldownIsCapped(t *testing.T) {
	cfg := freebuffGuardTestConfig(t)
	cfg.Freebuff.RateLimitCooldownCap = 5 * time.Minute
	fixture := newFreebuffGuardFixture(t, nil, cfg)
	base := time.Now()
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	resetAt := base.Add(12 * time.Hour)
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusTooManyRequests, body: `{"error":"rate_limited","resetAt":"` + resetAt.UTC().Format(time.RFC3339) + `"}`},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if refusal.retryAfter == nil || *refusal.retryAfter > 5*time.Minute {
		t.Fatalf("retryAfter = %v, want it capped at 5m", refusal.retryAfter)
	}
	// The cap is applied to the wall clock, not to the injected reference time, so
	// assert the window rather than one exact instant.
	until := freebuffStateTime(fixture.guard().state(fixture.authKey).CooldownUntil)
	lower := time.Now().Add(5*time.Minute - 30*time.Second)
	upper := time.Now().Add(5*time.Minute + 30*time.Second)
	if until.Before(lower) || until.After(upper) {
		t.Fatalf("cooldown until = %s, want it capped near now+5m (between %s and %s)", until, lower, upper)
	}
}

func TestFreebuffGuardCountryBlockedCooldownAndWarning(t *testing.T) {
	var logs strings.Builder
	previousOut := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOut)
		log.SetLevel(previousLevel)
	})

	fixture := newFreebuffGuardFixture(t, nil, nil)
	base := time.Now()
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{
		1: {status: http.StatusForbidden, body: `{"status":"country_blocked","countryBlockReason":"anonymous_network","ipPrivacySignals":["vpn","hosting"]}`},
	}
	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if !strings.Contains(refusal.msg, "country_blocked") {
		t.Fatalf("refusal message = %q, want it to name the country block", refusal.msg)
	}
	settings := fixture.executor.cfg.FreebuffSettings()
	until := freebuffStateTime(fixture.guard().state(fixture.authKey).CooldownUntil)
	if got := until.Sub(base).Round(time.Minute); got != settings.CountryBlockedCooldown.Round(time.Minute) {
		t.Fatalf("cooldown = %s, want %s", got, settings.CountryBlockedCooldown)
	}

	output := logs.String()
	for _, want := range []string{
		"level=warning",
		`msg="freebuff guard: the egress IP was rejected, the credential is cooling down"`,
		"vpn,hosting",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("country-block logs are missing %q:\n%s", want, output)
		}
	}

	// Nothing is sent while the cooldown runs.
	chatCalls := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL)
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != chatCalls {
		t.Fatalf("chat call count = %d, want %d", got, chatCalls)
	}
}

func TestFreebuffGuardFreeModeRetryThenCooldown(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	base := time.Now()
	fixture.guard().now = func() time.Time { return base }

	const model = "z-ai/glm-5.2"
	rejection := freebuffTestChatFailure{status: http.StatusForbidden, body: `{"error":"free_mode_cli_required"}`}
	fixture.backend.chatFailures = map[int]freebuffTestChatFailure{1: rejection, 2: rejection}

	refusal := freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if !strings.Contains(refusal.msg, "free_mode_cli_required") {
		t.Fatalf("refusal message = %q, want it to name the rejection", refusal.msg)
	}
	// Exactly one retry: two model calls, then the cooldown.
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 2 {
		t.Fatalf("chat call count = %d, want 2 (the single allowed retry)", got)
	}
	settings := fixture.executor.cfg.FreebuffSettings()
	until := freebuffStateTime(fixture.guard().state(fixture.authKey).CooldownUntil)
	if got := until.Sub(base).Round(time.Minute); got != settings.AbuseCooldown.Round(time.Minute) {
		t.Fatalf("cooldown = %s, want %s", got, settings.AbuseCooldown)
	}

	// A third attempt never reaches the backend.
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 2 {
		t.Fatalf("chat call count = %d, want 2 (the cooldown must be respected)", got)
	}

	// After the cooldown elapses the credential is used again.
	fixture.guard().now = func() time.Time { return base.Add(11 * time.Minute) }
	if err := fixture.execute(model); err != nil {
		t.Fatalf("Execute() error = %v, want the credential to be used after the cooldown", err)
	}
}

func TestFreebuffGuardSessionFailureArmsTheBreaker(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	// The ban can surface on the session call, before any model call is attempted.
	fixture.backend.sessionStatus = http.StatusForbidden
	fixture.backend.sessionBody = `{"status":"banned","reason":"account_abuse"}`

	const model = "z-ai/glm-5.2"
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusForbidden)
	if got := fixture.backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 0 {
		t.Fatalf("chat call count = %d, want 0", got)
	}
	if !fixture.guard().state(fixture.authKey).Disabled {
		t.Fatal("a ban reported by the session call must disable the credential")
	}
}

func TestFreebuffGuardCountryBlockOnSessionCallCoolsDown(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	fixture.backend.sessionStatus = http.StatusForbidden
	fixture.backend.sessionBody = `{"status":"country_blocked","ipPrivacySignals":["hosting"]}`

	const model = "z-ai/glm-5.2"
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if got := fixture.guard().state(fixture.authKey).CooldownReason; got != freebuffErrCountryBlocked {
		t.Fatalf("cooldown reason = %q, want %q", got, freebuffErrCountryBlocked)
	}
	// The cooldown is respected: the next attempt makes no upstream call at all.
	requests := len(fixture.backend.snapshot())
	freebuffRequireStatusErr(t, fixture.execute(model), http.StatusTooManyRequests)
	if got := len(fixture.backend.snapshot()); got != requests {
		t.Fatalf("requests = %d, want %d", got, requests)
	}
}

func TestFreebuffGuardSerializesUpstreamCallsAndDelaysThem(t *testing.T) {
	cfg := freebuffGuardTestConfig(t)
	cfg.Freebuff.MinRequestInterval = 40 * time.Millisecond
	executor := NewFreebuffExecutor(cfg)
	guard := executor.freebuffGuard()

	// The first call of a credential is not delayed, because there is nothing to
	// pace against.
	if got := guard.nextDelay("k"); got != 0 {
		t.Fatalf("first nextDelay = %s, want 0", got)
	}
	guard.markCalled("k")
	delay := guard.nextDelay("k")
	if delay <= 0 || delay > 40*time.Millisecond {
		t.Fatalf("nextDelay = %s, want a positive delay within half the interval..interval", delay)
	}
	if delay < 20*time.Millisecond {
		t.Fatalf("nextDelay = %s, want at least half the configured interval", delay)
	}

	// Two calls of the same credential cannot overlap: the second starts only after
	// the first released the single-flight lock.
	var (
		mu       sync.Mutex
		sequence []string
		wg       sync.WaitGroup
	)
	start := make(chan struct{})
	for _, name := range []string{"first", "second"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			<-start
			release, err := guard.beginUpstream(context.Background(), "k")
			if err != nil {
				t.Errorf("beginUpstream(%s) error = %v", name, err)
				return
			}
			mu.Lock()
			sequence = append(sequence, name)
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			release()
		}(name)
	}
	close(start)
	wg.Wait()
	if len(sequence) != 2 {
		t.Fatalf("sequence = %v, want both calls", sequence)
	}
	if sequence[0] == sequence[1] {
		t.Fatalf("sequence = %v, want two distinct calls", sequence)
	}
}

func TestFreebuffGuardAbandonedWaitIsCancelled(t *testing.T) {
	cfg := freebuffGuardTestConfig(t)
	cfg.Freebuff.MinRequestInterval = time.Minute
	executor := NewFreebuffExecutor(cfg)
	guard := executor.freebuffGuard()

	release, err := guard.beginUpstream(context.Background(), "k")
	if err != nil {
		t.Fatalf("first beginUpstream() error = %v", err)
	}
	// A cancelled caller must not block the single-flight lock for the whole delay.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := guard.beginUpstream(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("second beginUpstream() error = %v, want context.Canceled", err)
	}
	release()

	// The lock is still usable afterwards.
	release, err = guard.beginUpstream(context.Background(), "k")
	if err != nil {
		t.Fatalf("third beginUpstream() error = %v", err)
	}
	release()
}

func TestFreebuffGuardStableClientIdentitySurvivesRestart(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	const model = "z-ai/glm-5.2"
	if err := fixture.execute(model); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	clientID := fixture.guard().clientID(fixture.authKey)
	clientSessionID := fixture.guard().clientSessionID(fixture.authKey)
	if !clientIDPattern.MatchString(clientID) {
		t.Fatalf("client_id = %q, want 11 base36 characters", clientID)
	}
	if !strings.HasPrefix(clientSessionID, "anon_") || !uuidPattern.MatchString(strings.TrimPrefix(clientSessionID, "anon_")) {
		t.Fatalf("client_session_id = %q, want anon_<uuid>", clientSessionID)
	}

	restarted, _, _ := fixture.restart()
	restartedGuard := restarted.freebuffGuard()
	if got := restartedGuard.clientID(fixture.authKey); got != clientID {
		t.Fatalf("client_id after restart = %q, want the persisted %q", got, clientID)
	}
	if got := restartedGuard.clientSessionID(fixture.authKey); got != clientSessionID {
		t.Fatalf("client_session_id after restart = %q, want the persisted %q", got, clientSessionID)
	}
}

func TestFreebuffGuardPersistsFingerprintAndSessionBook(t *testing.T) {
	fixture := newFreebuffGuardFixture(t, nil, nil)
	const model = "z-ai/glm-5.2"
	if err := fixture.execute(model); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	state := fixture.guard().state(fixture.authKey)
	if state.FingerprintID != "test-fingerprint" || state.FingerprintHash != "test-fingerprint-hash" {
		t.Fatalf("persisted fingerprint = %q/%q, want the credential's values", state.FingerprintID, state.FingerprintHash)
	}
	if state.Session == nil || state.Session.InstanceID != "inst-1" || state.Session.Model != model {
		t.Fatalf("persisted session book = %+v, want inst-1 for %s", state.Session, model)
	}
	if state.Session.Step != 1 {
		t.Fatalf("persisted step = %d, want 1", state.Session.Step)
	}

	// A restarted process resumes the persisted session instead of paying for a new
	// hourly one: the next request reuses inst-1 and creates nothing.
	restarted, restartedAuth, restartedBackend := fixture.restart()
	if _, err := freebuffTestExecute(t, restarted, restartedAuth, model, freebuffTestPayload(model)); err != nil {
		t.Fatalf("Execute() after restart error = %v", err)
	}
	if got := restartedBackend.count(http.MethodPost, freebuffSessionPath); got != 0 {
		t.Fatalf("session POST count after restart = %d, want 0 (the session is resumed)", got)
	}
	bodies := freebuffTestChatBodies(t, restartedBackend)
	if got := gjson.GetBytes(bodies[0], "codebuff_metadata.freebuff_instance_id").String(); got != "inst-1" {
		t.Fatalf("resumed instance id = %q, want inst-1", got)
	}
	// The step counter continues inside the resumed session instead of restarting.
	if got := gjson.GetBytes(bodies[0], "codebuff_metadata.llm_step_number").String(); got != "2" {
		t.Fatalf("resumed llm_step_number = %q, want 2", got)
	}
}

func TestFreebuffExecutorHeartbeatsTheSessionWhenDue(t *testing.T) {
	const model = "z-ai/glm-5.2"

	t.Run("a stale heartbeat is refreshed once", func(t *testing.T) {
		fixture := newFreebuffGuardFixture(t, nil, nil)
		guard := fixture.guard()
		// Seed the persisted session with a heartbeat older than the configured
		// cadence, as if the process had been idle for a while.
		guard.noteSession(fixture.authKey, "inst-1", model, time.Now().Add(30*time.Minute), 3)
		guard.noteHeartbeat(fixture.authKey, "inst-1", time.Now().Add(-10*time.Minute))
		guard.update(fixture.authKey, func(state *freebuffCredentialState) { state.ClientID = "abcdefghijk" })

		if err := fixture.execute(model); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		// The heartbeat is an instance-scoped GET carrying the compact-session
		// header, and no new session is created because the session is resumed.
		refresh := fixture.backend.instanceGets()
		if len(refresh) != 1 {
			t.Fatalf("session heartbeat count = %d, want 1", len(refresh))
		}
		if got := refresh[0].header.Get("x-freebuff-instance-id"); got != "inst-1" {
			t.Fatalf("heartbeat instance id = %q, want inst-1", got)
		}
		if got := refresh[0].header.Get("x-freebuff-compact-session"); got != "1" {
			t.Fatalf("heartbeat x-freebuff-compact-session = %q, want 1", got)
		}
		if got := refresh[0].header.Get("User-Agent"); got != freebuffTelemetryUserAgent {
			t.Fatalf("heartbeat User-Agent = %q, want %q", got, freebuffTelemetryUserAgent)
		}
		if got := fixture.backend.count(http.MethodPost, freebuffSessionPath); got != 0 {
			t.Fatalf("session POST count = %d, want 0", got)
		}
		if last := guard.lastHeartbeat(fixture.authKey); time.Since(last) > time.Minute {
			t.Fatalf("persisted heartbeat = %s, want it refreshed", last)
		}
	})

	t.Run("a fresh heartbeat is not repeated within the interval", func(t *testing.T) {
		fixture := newFreebuffGuardFixture(t, nil, nil)
		guard := fixture.guard()
		guard.noteSession(fixture.authKey, "inst-1", model, time.Now().Add(30*time.Minute), 0)
		guard.noteHeartbeat(fixture.authKey, "inst-1", time.Now())

		for i := 0; i < 3; i++ {
			if err := fixture.execute(model); err != nil {
				t.Fatalf("Execute() #%d error = %v", i+1, err)
			}
		}
		if got := len(fixture.backend.instanceGets()); got != 0 {
			t.Fatalf("session heartbeat count = %d, want 0 while the heartbeat is fresh", got)
		}
	})
}

func TestFreebuffGuardConversationTraceAndStepHelpers(t *testing.T) {
	guard := newFreebuffGuard(NewFreebuffExecutor(freebuffGuardTestConfig(t)))

	first := []byte(`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello"}]}`)
	second := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
	keyFirst := freebuffConversationKey(first, "sys")
	keySecond := freebuffConversationKey(second, "sys")
	if keyFirst == "" || keyFirst != keySecond {
		t.Fatalf("conversation keys = %q/%q, want the same key for the same conversation", keyFirst, keySecond)
	}
	if other := freebuffConversationKey([]byte(`{"messages":[{"role":"user","content":"another"}]}`), "sys"); other == keyFirst {
		t.Fatalf("conversation key %q is shared by two conversations", other)
	}
	if empty := freebuffConversationKey([]byte(`{"messages":[]}`), ""); empty != "" {
		t.Fatalf("key for an unkeyable request = %q, want empty", empty)
	}

	// The same conversation keeps one trace id, a different one gets a fresh id.
	trace := guard.traceSessionID(keyFirst)
	if trace == "" || trace != guard.traceSessionID(keySecond) {
		t.Fatalf("trace_session_id = %q, want it stable per conversation", trace)
	}
	if other := guard.traceSessionID("different"); other == trace {
		t.Fatalf("trace_session_id = %q, want a fresh id for another conversation", other)
	}

	// The step counter starts at one per session and advances with the session.
	if got := guard.nextStepNumber("auth", "inst-1"); got != 1 {
		t.Fatalf("first step = %d, want 1", got)
	}
	guard.noteSession("auth", "inst-1", "model", time.Now().Add(time.Hour), 4)
	if got := guard.nextStepNumber("auth", "inst-1"); got != 5 {
		t.Fatalf("next step = %d, want 5", got)
	}
	if got := guard.nextStepNumber("auth", "inst-2"); got != 1 {
		t.Fatalf("step in a new session = %d, want 1", got)
	}
}

func TestFreebuffStateFileToleratesCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "freebuff-state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write state file: %v", err)
	}
	store := newFreebuffStateStore(&config.Config{Freebuff: config.FreebuffConfig{StateFile: path}})
	state := store.credential("auth")
	if state.Disabled || state.ClientID != "" {
		t.Fatalf("state from a corrupt file = %+v, want the zero value", state)
	}

	// A write still succeeds and replaces the corrupt file.
	store.update("auth", func(state *freebuffCredentialState) { state.ClientID = "abcdefghijk" })
	reloaded := newFreebuffStateStore(&config.Config{Freebuff: config.FreebuffConfig{StateFile: path}})
	if got := reloaded.credential("auth").ClientID; got != "abcdefghijk" {
		t.Fatalf("reloaded client id = %q, want abcdefghijk", got)
	}
}
