package executor

import (
	"context"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
)

// quotaWindow builds one cached window for the stubs below.
func quotaWindow(exhausted bool, remaining float64, reset time.Time) helps.AntigravityQuotaWindow {
	return helps.AntigravityQuotaWindow{Exists: true, Exhausted: exhausted, Remaining: remaining, ResetTime: reset}
}

// stubQuotaHooks swaps both confirmation hooks for the duration of one test.
func stubQuotaHooks(t *testing.T,
	credential func(authID, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool),
	project func(credKey, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool),
) {
	t.Helper()
	prevCredential := helps.QuotaStateForCredentialFamily
	prevProject := helps.QuotaStateForFamily
	helps.QuotaStateForCredentialFamily = credential
	helps.QuotaStateForFamily = project
	t.Cleanup(func() {
		helps.QuotaStateForCredentialFamily = prevCredential
		helps.QuotaStateForFamily = prevProject
	})
}

// A 429 must be confirmed against the credential that served the request. The
// project row is an aggregate over every credential sharing that upstream
// project, so a healthy sibling there hides the drained credential this request
// actually used - the reason a confirmation keyed on the project leaves the 429
// unconfirmed, applies no ban, and lets the same credential be re-picked after
// the short cooldown.
func TestQuotaConfirmationPrefersCredentialRowOverProjectAggregate(t *testing.T) {
	reset := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	projectConsulted := false
	stubQuotaHooks(t,
		func(authID, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			if authID != "antigravity-drained@gmail.com.json" || family != "claude" {
				t.Errorf("credential hook called with (%q, %q)", authID, family)
			}
			return quotaWindow(false, 0.9, time.Time{}), quotaWindow(true, 0, reset), true
		},
		func(credKey, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			projectConsulted = true
			return quotaWindow(false, 0.9, time.Time{}), quotaWindow(false, 0.8, time.Time{}), true
		})

	auth := &cliproxyauth.Auth{ID: "antigravity-drained@gmail.com.json"}
	until, ok := antigravityQuotaExhaustionUntil(context.Background(), auth, "claude", time.Now())
	if !ok {
		t.Fatalf("429 was left unconfirmed although the credential's own weekly window is drained")
	}
	if !until.Equal(reset) {
		t.Fatalf("ban until %v, want the credential's weekly reset %v", until, reset)
	}
	if projectConsulted {
		t.Fatalf("project aggregate consulted although the credential row answered")
	}
}

// A credential whose own row carries no window for the family falls back to the
// project aggregate, exactly as before the credential-keyed hook existed.
func TestQuotaConfirmationFallsBackToProjectAggregate(t *testing.T) {
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	stubQuotaHooks(t,
		func(authID, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			return helps.AntigravityQuotaWindow{}, helps.AntigravityQuotaWindow{}, false
		},
		func(credKey, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			return quotaWindow(true, 0, reset), quotaWindow(false, 0.5, time.Time{}), true
		})

	auth := &cliproxyauth.Auth{ID: "antigravity-unknown-row@gmail.com.json", Metadata: map[string]any{"project_id": "aicode-consumers"}}
	until, ok := antigravityQuotaExhaustionUntil(context.Background(), auth, "claude", time.Now())
	if !ok {
		t.Fatalf("project fallback did not confirm the 429")
	}
	if !until.Equal(reset) {
		t.Fatalf("ban until %v, want the aggregate 5h reset %v", until, reset)
	}
}

// A 429 our data cannot confirm is still not hard-banned: the executor must keep
// trusting the quota rows it has rather than benching a credential on a single
// unexplained upstream rejection.
func TestQuotaConfirmationStaysUnconfirmedWhenBothWindowsHealthy(t *testing.T) {
	stubQuotaHooks(t,
		func(authID, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			return quotaWindow(false, 0.9, time.Time{}), quotaWindow(false, 0.44, time.Time{}), true
		},
		func(credKey, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			return quotaWindow(false, 0.9, time.Time{}), quotaWindow(false, 0.44, time.Time{}), true
		})

	auth := &cliproxyauth.Auth{ID: "antigravity-healthy@gmail.com.json"}
	if until, ok := antigravityQuotaExhaustionUntil(context.Background(), auth, "claude", time.Now()); ok {
		t.Fatalf("healthy credential was banned until %v", until)
	}
}

// With no hooks registered at all the executor keeps its fixed fallback window
// so a genuinely exhausted credential is never left spinning.
func TestQuotaConfirmationUsesFallbackWithoutHooks(t *testing.T) {
	stubQuotaHooks(t, nil, nil)

	auth := &cliproxyauth.Auth{ID: "antigravity-nohooks@gmail.com.json"}
	family := "claude"
	now := time.Now()
	until, ok := antigravityQuotaExhaustionUntil(context.Background(), auth, family, now)
	if !ok {
		t.Fatalf("missing hooks must fall back to a fixed ban")
	}
	if until.Before(now.Add(antigravityQuotaBanDuration - time.Minute)) {
		t.Fatalf("fallback ban until %v, want about %s", until, antigravityQuotaBanDuration)
	}
}

// A credential with no own row and no project id to fall back on must not be
// banned on a guess.
func TestQuotaConfirmationWithoutAnyKeyStaysFallback(t *testing.T) {
	stubQuotaHooks(t,
		func(authID, family string) (helps.AntigravityQuotaWindow, helps.AntigravityQuotaWindow, bool) {
			return helps.AntigravityQuotaWindow{}, helps.AntigravityQuotaWindow{}, false
		},
		nil)

	auth := &cliproxyauth.Auth{}
	now := time.Now()
	until, ok := antigravityQuotaExhaustionUntil(context.Background(), auth, "claude", now)
	if !ok || until.Before(now) {
		t.Fatalf("expected the fixed fallback ban, got ok=%v until=%v", ok, until)
	}
}
