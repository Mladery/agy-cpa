package api

import (
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// seedPerCredentialQuota stores one credential's own quota row exactly as the
// collector writes it (key credential:<auth file name>), which is the row the
// credential-keyed routing hooks must read.
func seedPerCredentialQuota(t *testing.T, authID string, geminiFiveH, geminiWeekly, claudeFiveH, claudeWeekly float64, claudeReset time.Time) {
	t.Helper()
	entry := antigravityQuotaEntry{
		ProjectID: "aicode-consumers",
		Status:    "ok",
		Groups: []quotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []quotaBucket{
					{BucketID: "gemini-5h", Window: "5h", Fraction: geminiFiveH, ResetTime: time.Now().Add(2 * time.Hour).Format(time.RFC3339)},
					{BucketID: "gemini-weekly", Window: "weekly", Fraction: geminiWeekly, ResetTime: time.Now().Add(72 * time.Hour).Format(time.RFC3339)},
				},
			},
			{
				DisplayName: "Claude and GPT models",
				Buckets: []quotaBucket{
					{BucketID: "3p-5h", Window: "5h", Fraction: claudeFiveH, ResetTime: claudeReset.Format(time.RFC3339)},
					{BucketID: "3p-weekly", Window: "weekly", Fraction: claudeWeekly, ResetTime: claudeReset.Format(time.RFC3339)},
				},
			},
		},
	}
	antigravityQuotaCache.Store(antigravityQuotaCredentialCacheKey(authID, ""), quotaCacheItem{entry: entry, ts: time.Now()})
}

// enabledBreakerServer returns a server whose per-credential breaker uses the
// same thresholds the station configures for the project-keyed breaker.
func enabledBreakerServer() *Server {
	return &Server{cfg: &config.Config{
		SDKConfig: config.SDKConfig{
			CredentialBreaker: config.CredentialBreakerConfig{
				Enabled:         true,
				FiveHourPercent: 10,
				WeeklyPercent:   10,
			},
		},
	}}
}

// A credential whose own Claude quota is drained must trip even while its
// project aggregate still looks healthy: 309 credentials share one project id on
// the station, so a project-keyed state can never exclude the drained one.
func TestCredentialBreakerTrippedForFamilyOutranksProjectAggregate(t *testing.T) {
	clearQuotaCache(t)

	// Relative, not a hard-coded date: tripForQuotaWindows replaces a reset time that is
	// already in the past with now+window, so a fixed date silently rots into a failure.
	drainedReset := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	// Per-credential rows: one drained credential, one healthy sibling.
	seedPerCredentialQuota(t, "antigravity-drained@gmail.com.json", 0.9, 0.9, 0, 0.9, drainedReset)
	seedPerCredentialQuota(t, "antigravity-healthy@gmail.com.json", 0.9, 0.9, 0.9, 0.9, time.Now().Add(time.Hour))
	// The project aggregate uses the MAX remaining fraction across members, so it
	// reports the healthy sibling and never trips.
	seedQuotaCache("aicode-consumers", 0.9, 0.9, 0.9, 0.9)

	server := enabledBreakerServer()

	drained, until, have := server.credentialBreakerTrippedForFamily("antigravity-drained@gmail.com.json", "claude")
	if !have || !drained {
		t.Fatalf("drained credential tripped=%v have=%v, want true/true", drained, have)
	}
	if !until.Equal(drainedReset) {
		t.Fatalf("drained credential until = %v, want the recorded reset %v", until, drainedReset)
	}

	healthy, _, haveHealthy := server.credentialBreakerTrippedForFamily("antigravity-healthy@gmail.com.json", "claude")
	if !haveHealthy || healthy {
		t.Fatalf("healthy sibling tripped=%v have=%v, want false/true", healthy, haveHealthy)
	}

	// The project-keyed hook alone (the old behaviour) cannot see the drained
	// credential at all: this is the aggregate defect the credential key fixes.
	tripped, _, have := server.credentialBreakerTrippedForProjectFamily("aicode-consumers", "claude")
	if !have || tripped {
		t.Fatalf("project aggregate tripped=%v have=%v, want false/true (healthy sibling masks the drained one)", tripped, have)
	}
}

// Gemini and Claude quota are tracked independently per credential: exhausting
// one family must not trip the other.
func TestCredentialBreakerTrippedForFamilyIsPerFamily(t *testing.T) {
	clearQuotaCache(t)

	seedPerCredentialQuota(t, "antigravity-claude-drained@gmail.com.json", 0.9, 0.9, 0, 0.9, time.Now().Add(time.Hour))

	server := enabledBreakerServer()
	if tripped, _, have := server.credentialBreakerTrippedForFamily("antigravity-claude-drained@gmail.com.json", "claude"); !have || !tripped {
		t.Fatalf("claude family tripped=%v have=%v, want true/true", tripped, have)
	}
	if tripped, _, have := server.credentialBreakerTrippedForFamily("antigravity-claude-drained@gmail.com.json", "gemini"); !have || tripped {
		t.Fatalf("gemini family on a claude-drained credential tripped=%v have=%v, want false/true", tripped, have)
	}

	// The reverse direction: a gemini-only drain leaves Claude serving.
	seedPerCredentialQuota(t, "antigravity-gemini-drained@gmail.com.json", 0, 0.9, 0.9, 0.9, time.Now().Add(time.Hour))
	if tripped, _, have := server.credentialBreakerTrippedForFamily("antigravity-gemini-drained@gmail.com.json", "gemini"); !have || !tripped {
		t.Fatalf("gemini family tripped=%v have=%v, want true/true", tripped, have)
	}
	if tripped, _, have := server.credentialBreakerTrippedForFamily("antigravity-gemini-drained@gmail.com.json", "claude"); !have || tripped {
		t.Fatalf("claude family on a gemini-drained credential tripped=%v have=%v, want false/true", tripped, have)
	}
}

// Unknown credentials, disabled breakers and missing quota data must all fail
// open: no block, no fabricated exhaustion.
func TestCredentialBreakerTrippedForFamilyFailsOpenOnUnknownData(t *testing.T) {
	clearQuotaCache(t)

	server := enabledBreakerServer()
	if tripped, _, have := server.credentialBreakerTrippedForFamily("antigravity-unknown@gmail.com.json", "claude"); tripped || have {
		t.Fatalf("unknown credential tripped=%v have=%v, want false/false", tripped, have)
	}

	// A row without a Claude bucket cannot prove Claude quota, so the credential
	// is held out for that family instead of being reported as unconstrained: a
	// Gemini-only credential would otherwise be picked for Claude requests and
	// burn an upstream 429 on every attempt.
	antigravityQuotaCache.Store(antigravityQuotaCredentialCacheKey("antigravity-gemini-only@gmail.com.json", ""), quotaCacheItem{
		entry: antigravityQuotaEntry{
			ProjectID: "aicode-consumers",
			Status:    "ok",
			Groups: []quotaGroup{{
				DisplayName: "Gemini Models",
				Buckets:     []quotaBucket{{BucketID: "gemini-5h", Window: "5h", Fraction: 0.9}},
			}},
		},
		ts: time.Now(),
	})
	tripped, until, have := server.credentialBreakerTrippedForFamily("antigravity-gemini-only@gmail.com.json", "claude")
	if !tripped || !have {
		t.Fatalf("credential without a claude bucket tripped=%v have=%v, want true/true", tripped, have)
	}
	if !until.After(time.Now()) {
		t.Fatalf("hold until = %v, want a future reset", until)
	}
	// The same credential still serves the family it can prove.
	if tripped, _, _ := server.credentialBreakerTrippedForFamily("antigravity-gemini-only@gmail.com.json", "gemini"); tripped {
		t.Fatalf("credential with a healthy gemini bucket was held out of gemini")
	}

	// A probe that failed carries no buckets at all: the credential cannot be
	// cleared for any family, which is the state half of a drained pool sits in.
	antigravityQuotaCache.Store(antigravityQuotaCredentialCacheKey("antigravity-probe403@gmail.com.json", ""), quotaCacheItem{
		entry: antigravityQuotaEntry{ProjectID: "aicode-consumers", Status: "error", HTTPCode: 403, Message: "unexpected status 403"},
		ts:    time.Now(),
	})
	for _, family := range []string{"claude", "gemini"} {
		tripped, until, have := server.credentialBreakerTrippedForFamily("antigravity-probe403@gmail.com.json", family)
		if !tripped || !have {
			t.Fatalf("probe-403 credential family=%s tripped=%v have=%v, want true/true", family, tripped, have)
		}
		if !until.After(time.Now()) || until.After(time.Now().Add(6*time.Hour)) {
			t.Fatalf("probe-403 hold until = %v, want one 5h window", until)
		}
	}

	// Breaker disabled: enforcement off, exactly as the project-keyed variant.
	disabled := &Server{cfg: &config.Config{}}
	if tripped, _, have := disabled.credentialBreakerTrippedForFamily("antigravity-gemini-only@gmail.com.json", "gemini"); tripped || have {
		t.Fatalf("disabled breaker tripped=%v have=%v, want false/false", tripped, have)
	}
}

// The credential-keyed fraction feeds the soft weight: it must report the
// credential's own 5h fraction and an explicit unknown for credentials the cache
// does not know, so the scheduler can fall back to the project aggregate.
func TestCredentialQuotaFractionForFamily(t *testing.T) {
	clearQuotaCache(t)

	seedPerCredentialQuota(t, "antigravity-low@gmail.com.json", 0.9, 0.9, 0.44, 0.9, time.Now().Add(time.Hour))

	if frac := credentialQuotaFractionForFamily("antigravity-low@gmail.com.json", "claude"); frac != 0.44 {
		t.Fatalf("credentialQuotaFractionForFamily = %v, want 0.44", frac)
	}
	if frac := credentialQuotaFractionForFamily("antigravity-low@gmail.com.json", "gemini"); frac != 0.9 {
		t.Fatalf("gemini fraction = %v, want 0.9", frac)
	}
	if frac := credentialQuotaFractionForFamily("antigravity-absent@gmail.com.json", "claude"); frac != antigravityQuotaUnknownFraction {
		t.Fatalf("unknown credential fraction = %v, want %v (unknown, never a fake 0)", frac, antigravityQuotaUnknownFraction)
	}

	// A credential the cache cannot clear for the family must weigh 0, not borrow
	// the project aggregate: otherwise a drained credential keeps its full share
	// of the rotation and the storm continues.
	antigravityQuotaCache.Store(antigravityQuotaCredentialCacheKey("antigravity-probe403@gmail.com.json", ""), quotaCacheItem{
		entry: antigravityQuotaEntry{ProjectID: "aicode-consumers", Status: "error", HTTPCode: 403},
		ts:    time.Now(),
	})
	if frac := credentialQuotaFractionForFamily("antigravity-probe403@gmail.com.json", "claude"); frac != 0 {
		t.Fatalf("probe-403 fraction = %v, want 0", frac)
	}
	antigravityQuotaCache.Store(antigravityQuotaCredentialCacheKey("antigravity-gemini-only2@gmail.com.json", ""), quotaCacheItem{
		entry: antigravityQuotaEntry{ProjectID: "aicode-consumers", Status: "ok", Groups: []quotaGroup{{
			DisplayName: "Gemini Models",
			Buckets:     []quotaBucket{{BucketID: "gemini-5h", Window: "5h", Fraction: 0.9}},
		}}},
		ts: time.Now(),
	})
	if frac := credentialQuotaFractionForFamily("antigravity-gemini-only2@gmail.com.json", "claude"); frac != 0 {
		t.Fatalf("gemini-only claude fraction = %v, want 0", frac)
	}
}

// The registered scheduler hooks must be the credential-keyed ones and must
// answer from the per-credential cache rows, not from the project aggregate.
func TestQuotaRoutingHooksRegisteredForCredential(t *testing.T) {
	clearQuotaCache(t)

	drainedReset := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	seedPerCredentialQuota(t, "antigravity-drained@gmail.com.json", 0.9, 0.9, 0, 0.9, drainedReset)
	seedQuotaCache("aicode-consumers", 0.9, 0.9, 0.9, 0.9)

	prevBreakerForAuth := cliproxyauth.AntigravityBreakerStateForAuth
	prevFractionForAuth := cliproxyauth.AntigravityQuotaFractionForAuth
	t.Cleanup(func() {
		cliproxyauth.AntigravityBreakerStateForAuth = prevBreakerForAuth
		cliproxyauth.AntigravityQuotaFractionForAuth = prevFractionForAuth
	})

	gin.SetMode(gin.TestMode)
	server := enabledBreakerServer()
	server.engine = gin.New()
	server.registerQuotaPublicRoutes()

	if cliproxyauth.AntigravityBreakerStateForAuth == nil {
		t.Fatalf("credential-keyed breaker hook was not registered")
	}
	if cliproxyauth.AntigravityQuotaFractionForAuth == nil {
		t.Fatalf("credential-keyed fraction hook was not registered")
	}

	tripped, until := cliproxyauth.AntigravityBreakerStateForAuth("antigravity-drained@gmail.com.json", "claude")
	if !tripped {
		t.Fatalf("registered breaker hook did not trip the drained credential")
	}
	if !until.Equal(drainedReset) {
		t.Fatalf("registered breaker hook until = %v, want the recorded reset %v", until, drainedReset)
	}
	if tripped, _ := cliproxyauth.AntigravityBreakerStateForAuth("antigravity-healthy@gmail.com.json", "claude"); tripped {
		t.Fatalf("registered breaker hook tripped a credential with no cache row")
	}
	if frac := cliproxyauth.AntigravityQuotaFractionForAuth("antigravity-drained@gmail.com.json", "gemini"); frac != 0.9 {
		t.Fatalf("registered fraction hook = %v, want 0.9", frac)
	}
	if frac := cliproxyauth.AntigravityQuotaFractionForAuth("antigravity-absent@gmail.com.json", "gemini"); frac >= 0 {
		t.Fatalf("registered fraction hook = %v for an unknown credential, want a negative unknown marker", frac)
	}
}
