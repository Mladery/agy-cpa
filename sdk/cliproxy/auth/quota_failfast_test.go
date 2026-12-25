package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// stubAntigravityQuotaHooks replaces the four package-level quota hooks and the
// fail-fast switch with in-memory fakes, restoring the previous values when the
// test ends. The hooks stay function-typed exactly as the API layer registers
// them, so the tests exercise the real dispatch in quota_weight.go and
// quota_failfast.go instead of a re-implementation.
func stubAntigravityQuotaHooks(t *testing.T) {
	t.Helper()
	prevBreakerForAuth := AntigravityBreakerStateForAuth
	prevBreakerForProject := AntigravityBreakerStateForProject
	prevFractionForAuth := AntigravityQuotaFractionForAuth
	prevFractionForProject := AntigravityQuotaFractionForProject
	prevBanForAuth := AntigravityQuotaBanStateForAuth
	prevFailFastDisabled := AntigravityPoolQuotaFailFastDisabled()
	AntigravityBreakerStateForAuth = nil
	AntigravityBreakerStateForProject = nil
	AntigravityQuotaFractionForAuth = nil
	AntigravityQuotaFractionForProject = nil
	AntigravityQuotaBanStateForAuth = nil
	SetAntigravityPoolQuotaFailFastDisabled(false)
	t.Cleanup(func() {
		AntigravityBreakerStateForAuth = prevBreakerForAuth
		AntigravityBreakerStateForProject = prevBreakerForProject
		AntigravityQuotaFractionForAuth = prevFractionForAuth
		AntigravityQuotaFractionForProject = prevFractionForProject
		AntigravityQuotaBanStateForAuth = prevBanForAuth
		SetAntigravityPoolQuotaFailFastDisabled(prevFailFastDisabled)
	})
}

// antigravityTestAuth builds an Antigravity credential whose project id is
// shared with its siblings, mirroring the station's aicode-consumers pool.
func antigravityTestAuth(authID, projectID string) *Auth {
	return &Auth{
		ID:       authID,
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": projectID},
	}
}

// A credential whose own cached Claude quota is drained must be excluded even
// though a sibling of the same project still has plenty of quota: the project
// aggregate (which keeps the best remaining fraction) must not mask it.
func TestQuotaBreakerCredentialRowOutranksProjectAggregate(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	const projectID = "aicode-consumers"
	drainedUntil := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	// The per-credential hook reports the drained credential; the project
	// aggregate sees only the healthy sibling and never trips.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		if authID == "antigravity-drained@gmail.com.json" && family == "claude" {
			return true, drainedUntil
		}
		return false, time.Time{}
	}
	AntigravityBreakerStateForProject = func(projectID, family string) (bool, time.Time) {
		return false, time.Time{}
	}

	drained := antigravityTestAuth("antigravity-drained@gmail.com.json", projectID)
	healthy := antigravityTestAuth("antigravity-healthy@gmail.com.json", projectID)

	blocked, reason, until := isAuthBlockedForModel(drained, "claude-opus-4-6-thinking", time.Now())
	if !blocked || reason != blockReasonCooldown {
		t.Fatalf("drained credential blocked=%v reason=%v, want true/cooldown", blocked, reason)
	}
	if !until.Equal(drainedUntil) {
		t.Fatalf("drained credential until = %v, want the recorded reset %v", until, drainedUntil)
	}

	blocked, reason, _ = isAuthBlockedForModel(healthy, "claude-opus-4-6-thinking", time.Now())
	if blocked {
		t.Fatalf("healthy sibling blocked=%v reason=%v, want available", blocked, reason)
	}

	// Without per-credential knowledge the project aggregate still answers, so a
	// deployment that only has project rows keeps working.
	AntigravityBreakerStateForAuth = nil
	blocked, _, _ = isAuthBlockedForModel(drained, "claude-opus-4-6-thinking", time.Now())
	if blocked {
		t.Fatalf("credential blocked without per-credential data, want the project fallback to keep it available")
	}
	AntigravityBreakerStateForProject = func(projectID, family string) (bool, time.Time) {
		return projectID == "aicode-consumers" && family == "claude", drainedUntil
	}
	blocked, reason, until = isAuthBlockedForModel(drained, "claude-opus-4-6-thinking", time.Now())
	if !blocked || reason != blockReasonCooldown || !until.Equal(drainedUntil) {
		t.Fatalf("project fallback blocked=%v reason=%v until=%v, want true/cooldown/%v", blocked, reason, until, drainedUntil)
	}
}

// Gemini and Claude quota are independent: one family's exhaustion must never
// exclude a credential from the other family.
func TestQuotaBreakerFamiliesAreIndependent(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		if family == "claude" {
			return true, time.Now().Add(time.Hour)
		}
		return false, time.Time{}
	}
	auth := antigravityTestAuth("antigravity-1@gmail.com.json", "shared-project")

	if blocked, _, _ := isAuthBlockedForModel(auth, "claude-opus-4-6-thinking", time.Now()); !blocked {
		t.Fatalf("claude model on a claude-drained credential, want blocked")
	}
	if blocked, reason, _ := isAuthBlockedForModel(auth, "gemini-3-pro-preview", time.Now()); blocked {
		t.Fatalf("gemini model on a claude-drained credential blocked=%v reason=%v, want available", blocked, reason)
	}

	// And the reverse: a gemini-only drain leaves Claude untouched.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		if family == "gemini" {
			return true, time.Now().Add(time.Hour)
		}
		return false, time.Time{}
	}
	if blocked, _, _ := isAuthBlockedForModel(auth, "gemini-3-pro-preview", time.Now()); !blocked {
		t.Fatalf("gemini model on a gemini-drained credential, want blocked")
	}
	if blocked, _, _ := isAuthBlockedForModel(auth, "claude-opus-4-6-thinking", time.Now()); blocked {
		t.Fatalf("claude model on a gemini-drained credential, want available")
	}
}

// A credential the cache does not know must stay exactly as available as before:
// no hard block from the per-credential hook, and no borrow from the aggregate
// of whatever project it happens to share.
func TestQuotaBreakerFailsOpenForUnknownCredential(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return false, time.Time{}
	}
	AntigravityBreakerStateForProject = func(projectID, family string) (bool, time.Time) {
		return true, time.Now().Add(time.Hour)
	}

	unknown := antigravityTestAuth("antigravity-unknown@gmail.com.json", "shared-project")
	if blocked, reason, _ := isAuthBlockedForModel(unknown, "claude-opus-4-6-thinking", time.Now()); blocked {
		t.Fatalf("unknown credential blocked=%v reason=%v, want fail-open", blocked, reason)
	}
}

// The reactive 429 ban is keyed by credential and must keep excluding a
// credential the breaker config does not classify.
func TestQuotaBanStateForAuthExcludesCredential(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	banUntil := time.Now().Add(90 * time.Minute).Truncate(time.Second)
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return false, time.Time{}
	}
	AntigravityQuotaBanStateForAuth = func(authID, family string) (bool, time.Time) {
		if authID == "antigravity-banned@gmail.com.json" && family == "claude" {
			return true, banUntil
		}
		return false, time.Time{}
	}

	banned := antigravityTestAuth("antigravity-banned@gmail.com.json", "shared-project")
	blocked, reason, until := isAuthBlockedForModel(banned, "claude-opus-4-6-thinking", time.Now())
	if !blocked || reason != blockReasonCooldown || !until.Equal(banUntil) {
		t.Fatalf("banned credential blocked=%v reason=%v until=%v, want true/cooldown/%v", blocked, reason, until, banUntil)
	}
}

// The weighted scheduler must weigh the credential's own fraction, not the
// best-case fraction of its project, and must fall back to the aggregate (then
// to the static weight) when the credential is unknown.
func TestScheduledWeightPrefersCredentialFraction(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	AntigravityQuotaFractionForAuth = func(authID, family string) float64 {
		switch authID {
		case "drained-credential":
			return 0
		case "healthy-credential":
			return 0.9
		default:
			return antigravityQuotaUnknownFraction
		}
	}
	AntigravityQuotaFractionForProject = func(projectID, family string) float64 {
		return 0.9
	}

	newEntry := func(authID string) *scheduledAuth {
		return &scheduledAuth{meta: &scheduledAuthMeta{
			authID:      authID,
			providerKey: "antigravity",
			projectID:   "aicode-consumers",
			weight:      1,
		}}
	}

	drainedWeight := effectiveScheduledWeight(newEntry("drained-credential"), "claude")
	healthyWeight := effectiveScheduledWeight(newEntry("healthy-credential"), "claude")
	if drainedWeight >= healthyWeight {
		t.Fatalf("drained weight %d >= healthy weight %d, want the credential's own fraction to win", drainedWeight, healthyWeight)
	}
	if healthyWeight != 90 {
		t.Fatalf("healthy weight = %d, want 90 (0.9 x 100)", healthyWeight)
	}
	if drainedWeight != 1 {
		t.Fatalf("drained weight = %d, want 1 (heavily deprioritized but still eligible)", drainedWeight)
	}

	// Unknown credential -> project aggregate (0.9), not the 0.01 floor.
	unknownWeight := effectiveScheduledWeight(newEntry("credential-absent-from-cache"), "claude")
	if unknownWeight != 90 {
		t.Fatalf("unknown credential weight = %d, want the project fallback 90", unknownWeight)
	}

	// Nothing known at all -> the static weight is used unchanged.
	AntigravityQuotaFractionForAuth = nil
	AntigravityQuotaFractionForProject = nil
	if got := effectiveScheduledWeight(newEntry("drained-credential"), "claude"); got != 100 {
		t.Fatalf("weight without quota data = %d, want the static 100", got)
	}
}

// Fail fast: every candidate is quota-blocked, so the request must be rejected
// immediately with an explicit client error naming the model, the family and the
// earliest reset.
func TestNoServiceableAuthForFamilyErrorFiresOnFullExhaustion(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	earliest := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		if authID == "antigravity-b@gmail.com.json" {
			return true, earliest
		}
		return true, earliest.Add(24 * time.Hour)
	}

	auths := []*Auth{
		antigravityTestAuth("antigravity-a@gmail.com.json", "shared-project"),
		antigravityTestAuth("antigravity-b@gmail.com.json", "shared-project"),
	}
	err := noServiceableAuthForFamilyError(auths, "antigravity", "claude-opus-4-6-thinking")
	if err == nil {
		t.Fatalf("noServiceableAuthForFamilyError() = nil, want the fail-fast error")
	}
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		t.Fatalf("error = %T, want *Error", err)
	}
	if authErr.Code != ErrorCodeModelQuotaUnavailable {
		t.Fatalf("code = %q, want %q", authErr.Code, ErrorCodeModelQuotaUnavailable)
	}
	if authErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("http status = %d, want %d (never 429: clients must not retry)", authErr.HTTPStatus, http.StatusBadRequest)
	}
	want := "model claude-opus-4-6-thinking is unavailable: every credential with Claude quota is exhausted until 2026-09-15T00:00:00Z"
	if authErr.Message != want {
		t.Fatalf("message = %q, want %q", authErr.Message, want)
	}
}

// Fail fast must never fire without positive knowledge: missing quota data, one
// healthy credential among the blocked ones, a transient cooldown, or an
// unsupported family all keep the previous behaviour.
func TestNoServiceableAuthForFamilyErrorStaysQuietWithoutProof(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	auths := []*Auth{
		antigravityTestAuth("antigravity-a@gmail.com.json", "shared-project"),
		antigravityTestAuth("antigravity-b@gmail.com.json", "shared-project"),
	}

	// No hook registered at all: quota data is missing.
	if err := noServiceableAuthForFamilyError(auths, "antigravity", "claude-opus-4-6-thinking"); err != nil {
		t.Fatalf("no quota data: error = %v, want nil", err)
	}

	// A hook that knows nothing.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return false, time.Time{}
	}
	if err := noServiceableAuthForFamilyError(auths, "antigravity", "claude-opus-4-6-thinking"); err != nil {
		t.Fatalf("unknown credentials: error = %v, want nil", err)
	}

	// Only one credential is quota-blocked: the other one can still serve.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return authID == "antigravity-a@gmail.com.json", time.Now().Add(time.Hour)
	}
	if err := noServiceableAuthForFamilyError(auths, "antigravity", "claude-opus-4-6-thinking"); err != nil {
		t.Fatalf("single cooling credential: error = %v, want nil", err)
	}

	// Claude exhaustion must not fail fast a Gemini request.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return family == "claude", time.Now().Add(time.Hour)
	}
	if err := noServiceableAuthForFamilyError(auths, "antigravity", "gemini-3-pro-preview"); err != nil {
		t.Fatalf("gemini request during claude exhaustion: error = %v, want nil", err)
	}

	// A credential blocked for a family the cache has no bucket for is not proof
	// of exhaustion either.
	AntigravityBreakerStateForAuth = nil
	AntigravityBreakerStateForProject = nil
	if err := noServiceableAuthForFamilyError(auths, "antigravity", "claude-opus-4-6-thinking"); err != nil {
		t.Fatalf("hooks unregistered mid-flight: error = %v, want nil", err)
	}

	// Other providers are out of scope for this Antigravity-specific rejection.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return true, time.Now().Add(time.Hour)
	}
	if err := noServiceableAuthForFamilyError(auths, "claude", "claude-sonnet-4-6"); err != nil {
		t.Fatalf("non-antigravity provider: error = %v, want nil", err)
	}

	// An operator can turn the whole rejection off.
	SetAntigravityPoolQuotaFailFastDisabled(true)
	if err := noServiceableAuthForFamilyError(auths, "antigravity", "claude-opus-4-6-thinking"); err != nil {
		t.Fatalf("disabled fail-fast: error = %v, want nil", err)
	}
	SetAntigravityPoolQuotaFailFastDisabled(false)
}

// Disabled and foreign-provider credentials are not part of the pool and must
// not make the request look serviceable.
func TestNoServiceableAuthForFamilyErrorIgnoresDisabledAndForeignCredentials(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return true, time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)
	}

	disabled := antigravityTestAuth("antigravity-disabled@gmail.com.json", "shared-project")
	disabled.Disabled = true
	foreign := &Auth{ID: "claude-key", Provider: "claude"}
	exhausted := antigravityTestAuth("antigravity-a@gmail.com.json", "shared-project")

	err := noServiceableAuthForFamilyError([]*Auth{disabled, foreign, exhausted}, "antigravity", "claude-opus-4-6-thinking")
	if err == nil {
		t.Fatalf("error = nil, want the fail-fast error (the only live credential is exhausted)")
	}
	if !strings.Contains(err.Error(), "until 2026-09-20T00:00:00Z") {
		t.Fatalf("error = %v, want the disabled credential's reset excluded", err)
	}

	// A live, unblocked credential keeps the request on the normal path.
	healthy := antigravityTestAuth("antigravity-healthy@gmail.com.json", "shared-project")
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return authID != "antigravity-healthy@gmail.com.json", time.Now().Add(time.Hour)
	}
	if err := noServiceableAuthForFamilyError([]*Auth{disabled, foreign, exhausted, healthy}, "antigravity", "claude-opus-4-6-thinking"); err != nil {
		t.Fatalf("error = %v, want nil while a healthy credential exists", err)
	}
}

// The scheduler fast path (used by built-in selectors) must surface the same
// fail-fast error instead of its generic cooldown response.
func TestSchedulerFailFastOnExhaustedPool(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	const model = "claude-opus-4-6-thinking"
	authA := antigravityTestAuth("antigravity-a@gmail.com.json", "shared-project")
	authB := antigravityTestAuth("antigravity-b@gmail.com.json", "shared-project")
	registerSchedulerModels(t, "antigravity", model, authA.ID, authB.ID)
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return true, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	}

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, authA, authB)
	_, err := scheduler.pickSingle(context.Background(), "antigravity", model, cliproxyexecutor.Options{}, nil)
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil || authErr.Code != ErrorCodeModelQuotaUnavailable {
		t.Fatalf("scheduler pickSingle() error = %v, want %s", err, ErrorCodeModelQuotaUnavailable)
	}
	if authErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("scheduler fail-fast status = %d, want %d", authErr.HTTPStatus, http.StatusBadRequest)
	}

	// One credential recovering is enough to put the request back on the normal
	// rotation path. Re-upserting re-evaluates the shard entry, which mirrors a
	// credential update observed by the running scheduler.
	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return authID == authA.ID, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	}
	scheduler.upsertAuth(authB)
	picked, err := scheduler.pickSingle(context.Background(), "antigravity", model, cliproxyexecutor.Options{}, nil)
	if err != nil {
		t.Fatalf("scheduler pickSingle() with a healthy credential error = %v, want nil", err)
	}
	if picked == nil || picked.ID != authB.ID {
		t.Fatalf("scheduler pickSingle() auth = %#v, want %s", picked, authB.ID)
	}
}

// The unavailable transition itself is wired: with the whole pool exhausted the
// selector returns the fail-fast error instead of a generic "no auth available".
func TestSelectorFailFastOnExhaustedPool(t *testing.T) {
	stubAntigravityQuotaHooks(t)

	AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		return true, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	}

	auths := []*Auth{
		antigravityTestAuth("antigravity-a@gmail.com.json", "shared-project"),
		antigravityTestAuth("antigravity-b@gmail.com.json", "shared-project"),
	}
	_, err := (&RoundRobinSelector{}).Pick(context.Background(), "antigravity", "claude-opus-4-6-thinking", cliproxyexecutor.Options{}, auths)
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil || authErr.Code != ErrorCodeModelQuotaUnavailable {
		t.Fatalf("Pick() error = %v, want %s", err, ErrorCodeModelQuotaUnavailable)
	}

	// A transient cooldown keeps the legacy 429 model-cooldown response: the pool
	// is expected to recover on its own.
	AntigravityBreakerStateForAuth = nil
	cooldown := []*Auth{{
		ID:       "antigravity-a@gmail.com.json",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "shared-project"},
		Quota:    QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Minute)},
	}}
	_, err = (&RoundRobinSelector{}).Pick(context.Background(), "antigravity", "claude-opus-4-6-thinking", cliproxyexecutor.Options{}, cooldown)
	var cooldownErr *modelCooldownError
	if !errors.As(err, &cooldownErr) {
		t.Fatalf("transient cooldown error = %v, want *modelCooldownError", err)
	}
}
