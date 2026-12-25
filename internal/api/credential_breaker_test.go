package api

import (
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func seedQuotaCache(projectID string, geminiFiveH, geminiWeekly, claudeFiveH, claudeWeekly float64) {
	entry := antigravityQuotaEntry{
		ProjectID: projectID,
		Status:    "ok",
		Groups: []quotaGroup{
			{
				DisplayName: "Gemini API",
				Buckets: []quotaBucket{
					{Window: "5h", Fraction: geminiFiveH, ResetTime: time.Now().Add(2 * time.Hour).Format(time.RFC3339)},
					{Window: "weekly", Fraction: geminiWeekly, ResetTime: time.Now().Add(3 * 24 * time.Hour).Format(time.RFC3339)},
				},
			},
			{
				DisplayName: "Vertex AI",
				Buckets: []quotaBucket{
					{Window: "5h", Fraction: claudeFiveH, ResetTime: time.Now().Add(1 * time.Hour).Format(time.RFC3339)},
				},
			},
		},
	}
	antigravityQuotaCache.Store(projectID, quotaCacheItem{entry: entry, ts: time.Now()})
}

func TestCredentialBreakerTrippedForProjectFamily(t *testing.T) {
	antigravityQuotaCache = sync.Map{}
	defer func() { antigravityQuotaCache = sync.Map{} }()

	seedQuotaCache("proj-1", 0.05, 0.9, 0.9, 0)

	server := &Server{cfg: &config.Config{
		SDKConfig: config.SDKConfig{
			CredentialBreaker: config.CredentialBreakerConfig{
				Enabled:         true,
				FiveHourPercent: 10,
				WeeklyPercent:   10,
			},
		},
	}}

	// 5h remaining 5% <= 10% -> tripped
	tripped, until, have := server.credentialBreakerTrippedForProjectFamily("proj-1", "gemini")
	if !have || !tripped {
		t.Fatalf("gemini 5h at 5%%: tripped=%v have=%v, want true/true", tripped, have)
	}
	if !until.After(time.Now()) {
		t.Fatalf("gemini 5h trip until = %v, want future", until)
	}

	// claude 5h at 90% -> not tripped
	tripped, _, have = server.credentialBreakerTrippedForProjectFamily("proj-1", "claude")
	if !have || tripped {
		t.Fatalf("claude 5h at 90%%: tripped=%v have=%v, want false/true", tripped, have)
	}
}

func TestCredentialBreakerWeeklyDominates(t *testing.T) {
	antigravityQuotaCache = sync.Map{}
	defer func() { antigravityQuotaCache = sync.Map{} }()

	// 5h at 90% (healthy), weekly at 5% (drained) -> weekly trips until weekly reset
	seedQuotaCache("proj-2", 0.9, 0.05, 0.9, 0.9)

	server := &Server{cfg: &config.Config{
		SDKConfig: config.SDKConfig{
			CredentialBreaker: config.CredentialBreakerConfig{
				Enabled:         true,
				FiveHourPercent: 10,
				WeeklyPercent:   10,
			},
		},
	}}

	tripped, until, have := server.credentialBreakerTrippedForProjectFamily("proj-2", "gemini")
	if !have || !tripped {
		t.Fatalf("weekly at 5%%: tripped=%v have=%v, want true/true", tripped, have)
	}
	// weekly reset ~3d out, not the 5h reset (~2h)
	if until.Sub(time.Now()) < 24*time.Hour {
		t.Fatalf("weekly trip until = %v, want ~3 days out (weekly dominates)", until)
	}
}

func TestCredentialBreakerDisabledByDefault(t *testing.T) {
	antigravityQuotaCache = sync.Map{}
	defer func() { antigravityQuotaCache = sync.Map{} }()

	seedQuotaCache("proj-3", 0.01, 0.01, 0.01, 0.01)

	// cfg without CredentialBreaker -> disabled
	server := &Server{cfg: &config.Config{}}
	tripped, _, have := server.credentialBreakerTrippedForProjectFamily("proj-3", "gemini")
	if tripped || have {
		t.Fatalf("disabled breaker: tripped=%v have=%v, want false/false", tripped, have)
	}
}
