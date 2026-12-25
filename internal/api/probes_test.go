package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// probeTestNow is a fixed instant inside a Beijing day, so day bucketing is
// deterministic regardless of when the suite runs.
var probeTestNow = time.Date(2026, 9, 11, 12, 0, 0, 0, beijingLocation)

func newTestProbesStore(t *testing.T) *probesStore {
	t.Helper()
	t.Setenv(probesFileEnv, filepath.Join(t.TempDir(), "probes.json"))
	return &probesStore{now: func() time.Time { return probeTestNow }}
}

func TestProbesObserveAggregatesRequestsTokensAndUnits(t *testing.T) {
	store := newTestProbesStore(t)
	store.observe(coreusage.Record{
		Model:           "gemini-3.7-flash-high",
		Provider:        "antigravity",
		APIKey:          "sk-abcdefghijklmnop",
		RequestedAt:     probeTestNow,
		Latency:         900 * time.Millisecond,
		TTFT:            200 * time.Millisecond,
		ReasoningEffort: "high",
		Detail: coreusage.Detail{
			InputTokens:     100,
			OutputTokens:    40,
			TotalTokens:     140,
			CacheReadTokens: 300,
			CachedTokens:    300,
		},
	})
	store.observe(coreusage.Record{
		Model:       "claude-opus-4-6-thinking",
		Provider:    "claude",
		RequestedAt: probeTestNow,
		Latency:     2500 * time.Millisecond,
		Detail:      coreusage.Detail{InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500},
	})
	store.observe(coreusage.Record{
		Model:       "gemini-3.7-flash-high",
		Provider:    "antigravity",
		RequestedAt: probeTestNow,
		Failed:      true,
		Fail:        coreusage.Failure{StatusCode: http.StatusTooManyRequests},
	})

	days := store.snapshotDays(1)
	if len(days) != 1 {
		t.Fatalf("snapshotDays returned %d days, want 1", len(days))
	}
	day := days[0]
	if day.Date != "2026-09-11" {
		t.Fatalf("day date = %q, want 2026-09-11", day.Date)
	}
	if day.Total.Requests != 3 || day.Total.Success != 2 || day.Total.Failed != 1 {
		t.Fatalf("day totals = %+v, want 3 requests / 2 success / 1 failed", day.Total)
	}
	// Opus costs 5 units, everything else 1; the failed attempt costs nothing.
	if day.Total.Units != 6 {
		t.Fatalf("day units = %v, want 6", day.Total.Units)
	}
	wantTokens := probeTokens{Input: 1100, Output: 540, CacheRead: 300, Cached: 300, Total: 1640}
	if day.Total.Tokens != wantTokens {
		t.Fatalf("day tokens = %+v, want %+v", day.Total.Tokens, wantTokens)
	}
	if day.Status["2xx"] != 2 || day.Status["429"] != 1 {
		t.Fatalf("status histogram = %+v, want 2xx=2 and 429=1", day.Status)
	}
	if bucket := day.Models["gemini-3.7-flash-high"]; bucket == nil || bucket.Requests != 2 || bucket.Units != 1 {
		t.Fatalf("gemini bucket = %+v, want 2 requests / 1 unit", bucket)
	}
	if bucket := day.Models["claude-opus-4-6-thinking"]; bucket == nil || bucket.Units != 5 {
		t.Fatalf("opus bucket = %+v, want 5 units", bucket)
	}
	if day.Families["gemini"] == nil || day.Families["claude"] == nil {
		t.Fatalf("family buckets = %+v, want gemini and claude", day.Families)
	}
	if tier := day.Tiers["unknown"]; tier == nil || tier.Requests != 3 {
		t.Fatalf("tier bucket = %+v, want all three requests under unknown", tier)
	}
	// Only the first record carried an API key, so its masked bucket holds it.
	if key := day.Keys["sk-abc***mnop"]; key == nil || key.Requests != 1 {
		t.Fatalf("key buckets = %+v, want the masked key with 1 request", day.Keys)
	}
	// Latency only measures successful attempts.
	if day.Latency.Count != 2 || day.Latency.MaxMs != 2500 {
		t.Fatalf("latency = %+v, want 2 samples and 2500ms max", day.Latency)
	}
	if day.Efforts["high"] != 1 || day.Efforts["default"] != 2 {
		t.Fatalf("effort histogram = %+v", day.Efforts)
	}

	view := probeAggregateOf(days)
	if view.Cache.ReadTokens != 300 || view.Cache.InputTokens != 1100 {
		t.Fatalf("cache view = %+v", view.Cache)
	}
	wantHitRate := 300.0 / 1400.0 * 100
	if diff := view.Cache.HitRatePct - wantHitRate; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("cache hit rate = %v, want %v", view.Cache.HitRatePct, wantHitRate)
	}
	if view.TokensPerRequest != 820 {
		t.Fatalf("tokens per request = %v, want 820", view.TokensPerRequest)
	}
	if diff := view.SuccessRatePct - 200.0/3.0; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("success rate = %v", view.SuccessRatePct)
	}
	if view.Latency.P50Ms == 0 || view.Latency.P95Ms == 0 {
		t.Fatalf("latency view = %+v, want non-zero quantiles", view.Latency)
	}
}

func TestProbeLatencyQuantiles(t *testing.T) {
	latency := newProbeLatency()
	for _, ms := range []int64{50, 120, 300, 900, 3000} {
		latency.observe(time.Duration(ms)*time.Millisecond, 0)
	}
	if got := latency.quantileMs(0.50); got != 500 {
		t.Fatalf("p50 = %d, want 500", got)
	}
	if got := latency.quantileMs(0.95); got != 4000 {
		t.Fatalf("p95 = %d, want 4000", got)
	}
	// Quantiles are bucket upper bounds, so p99 lands on the 4000ms bucket that
	// holds the slowest sample.
	if got := latency.quantileMs(0.99); got != 4000 {
		t.Fatalf("p99 = %d, want the 4000ms bucket", got)
	}
	if got := newProbeLatency().quantileMs(0.5); got != 0 {
		t.Fatalf("empty histogram quantile = %d, want 0", got)
	}
}

func TestProbesStorePersistsAndReloadsLedger(t *testing.T) {
	store := newTestProbesStore(t)
	path := probesFilePath()
	store.observe(coreusage.Record{
		Model:       "gemini-3-flash",
		Provider:    "antigravity",
		RequestedAt: probeTestNow,
		Detail:      coreusage.Detail{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	})
	store.flushNow()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ledger not written: %v", err)
	}
	var ledger probeLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		t.Fatalf("ledger is not valid JSON: %v", err)
	}
	if ledger.Version != probesSchemaVer || ledger.Days["2026-09-11"] == nil {
		t.Fatalf("ledger = %+v, want version %d with today's bucket", ledger, probesSchemaVer)
	}

	reloaded := &probesStore{now: func() time.Time { return probeTestNow }}
	days := reloaded.snapshotDays(2)
	if len(days) != 2 {
		t.Fatalf("snapshotDays returned %d days, want 2", len(days))
	}
	if days[0].Total.Requests != 0 {
		t.Fatalf("yesterday should be empty, got %+v", days[0].Total)
	}
	if days[1].Total.Requests != 1 || days[1].Total.Tokens.Input != 10 {
		t.Fatalf("reloaded today = %+v, want the persisted request", days[1].Total)
	}
}

func TestProbesPruneDropsExpiredDays(t *testing.T) {
	store := newTestProbesStore(t)
	store.observe(coreusage.Record{
		Model:       "gemini-3-flash",
		RequestedAt: probeTestNow.AddDate(0, 0, -probesRetentionDays-2),
	})
	store.observe(coreusage.Record{Model: "gemini-3-flash", RequestedAt: probeTestNow})

	store.mu.Lock()
	store.pruneLocked()
	remaining := len(store.days)
	store.mu.Unlock()

	if remaining != 1 {
		t.Fatalf("kept %d days after prune, want 1", remaining)
	}
}

func TestProbesResetClearsLedger(t *testing.T) {
	store := newTestProbesStore(t)
	store.observe(coreusage.Record{Model: "gemini-3-flash", RequestedAt: probeTestNow})
	store.reset()
	days := store.snapshotDays(1)
	if days[0].Total.Requests != 0 {
		t.Fatalf("ledger not cleared: %+v", days[0].Total)
	}
}

func TestProbeTierForAuthUsesOwnershipRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "user-creds.json")
	body := `{"antigravity_pro.json":{"owner_id":"u1","account_type":"pro"},` +
		`"antigravity_free.json":{"owner_id":"u2","account_type":"free"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	logging.ConfigureUserCredsFile(path)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	cases := map[string]string{
		"antigravity_pro.json":          "pro",
		"antigravity_free.json":         "free",
		"Auths/antigravity_pro.json":    "pro",
		"antigravity_unknown.json":      "unknown",
		"":                              "unknown",
		"logs/account-daily-quota.json": "unknown",
	}
	for input, want := range cases {
		if got := probeTierForAuth(input); got != want {
			t.Errorf("probeTierForAuth(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestProbesWindowDaysParsing(t *testing.T) {
	cases := map[string]int{
		"":     probesDefaultWindowDays,
		"7":    7,
		"1":    1,
		"0":    probesDefaultWindowDays,
		"-3":   probesDefaultWindowDays,
		"abc":  probesDefaultWindowDays,
		"31":   probesRetentionDays,
		"999":  probesRetentionDays,
		" 14 ": 14,
	}
	for input, want := range cases {
		if got := probesWindowDays(input); got != want {
			t.Errorf("probesWindowDays(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestHandleProbesReturnsSnapshotForRequestedWindow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// The handler reads the process-wide ledger, so seed that one and restore it.
	t.Setenv(probesFileEnv, filepath.Join(t.TempDir(), "probes.json"))
	stationProbes.reset()
	t.Cleanup(stationProbes.reset)
	stationProbes.observe(coreusage.Record{
		Model:       "gemini-3.7-flash-high",
		Provider:    "antigravity",
		RequestedAt: time.Now(),
		Detail:      coreusage.Detail{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
	})

	engine := gin.New()
	server := &Server{}
	engine.GET("/v0/management/probes", server.handleProbes)
	engine.POST("/v0/management/probes/reset", server.handleProbesReset)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v0/management/probes?days=7", nil)
	engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var snapshot probeSnapshot
	if err := json.Unmarshal(recorder.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snapshot.WindowDays != 7 || len(snapshot.Days) != 7 {
		t.Fatalf("window = %d days / %d entries, want 7", snapshot.WindowDays, len(snapshot.Days))
	}
	if snapshot.Station.Weights.OpusUnits != 5 || snapshot.Station.Weights.DefaultUnits != 1 {
		t.Fatalf("weights = %+v, want opus 5 / default 1", snapshot.Station.Weights)
	}
	// Every enforced family is reported, including Deepseek: its flat budget (no
	// credential bonus) is exactly what the panel needs to explain to a user why
	// contributed credentials do not raise that family's allowance.
	if len(snapshot.Station.Quota.Families) != len(config.QuotaFamilies) {
		t.Fatalf("quota families = %+v, want %v", snapshot.Station.Quota.Families, config.QuotaFamilies)
	}
	families := make([]string, 0, len(snapshot.Station.Quota.Families))
	for _, row := range snapshot.Station.Quota.Families {
		families = append(families, row.Family)
	}
	for _, want := range config.QuotaFamilies {
		found := false
		for _, got := range families {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("quota families = %v, missing %q", families, want)
		}
	}
	for _, row := range snapshot.Station.Quota.Families {
		if row.Family == config.QuotaFamilyDeepseek && (row.FreeBonus != 0 || row.ProBonus != 0) {
			t.Fatalf("deepseek must stay a flat budget, got free=%d pro=%d", row.FreeBonus, row.ProBonus)
		}
	}
	if snapshot.Days[0].Requests != 0 || snapshot.Days[len(snapshot.Days)-1].Requests == 0 {
		t.Fatalf("window should be zero-filled then end with today's traffic: %+v", snapshot.Days)
	}
	if snapshot.GeneratedAt == "" || snapshot.DayKey == "" {
		t.Fatalf("snapshot metadata missing: %+v", snapshot)
	}
	// The per-user profile rides along with the same request: it respects the
	// requested window, never reports the in-flight day, and still shows the
	// traffic that just happened in its trailing block.
	profile := snapshot.UserProfile
	if profile.GeneratedAt == "" || len(profile.Segments) != 3 {
		t.Fatalf("user profile missing from the payload: %+v", profile)
	}
	if len(profile.Days) > 7 {
		t.Fatalf("user profile window = %v, want at most the requested 7 days", profile.Days)
	}
	today := time.Now().UTC().Format("2006-01-02")
	for _, day := range profile.Days {
		if day == today {
			t.Fatalf("user profile must not include the current day: %v", profile.Days)
		}
	}
	if profile.Recent == nil || profile.Recent.Requests == 0 {
		t.Fatalf("user profile recent block = %+v, want the request just recorded", profile.Recent)
	}
	if profile.Credentials.Tiers == nil {
		t.Fatalf("user profile credentials histogram missing: %+v", profile.Credentials)
	}

	resetRecorder := httptest.NewRecorder()
	engine.ServeHTTP(resetRecorder, httptest.NewRequest(http.MethodPost, "/v0/management/probes/reset", nil))
	if resetRecorder.Code != http.StatusOK {
		t.Fatalf("reset status = %d, body = %s", resetRecorder.Code, resetRecorder.Body.String())
	}
	if days := stationProbes.snapshotDays(1); days[0].Total.Requests != 0 {
		t.Fatalf("reset did not clear the ledger: %+v", days[0].Total)
	}
}
