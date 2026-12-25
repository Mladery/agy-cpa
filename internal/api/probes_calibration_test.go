package api

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

func probeTestBucket(tokens int64, requests, success int64) probeBucket {
	return probeBucket{
		Requests: requests,
		Success:  success,
		Tokens:   probeTokens{Total: tokens},
	}
}

// probeTestApprox compares calibration numbers, which are float divisions of
// fractions and therefore never exactly round.
func probeTestApprox(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6*math.Max(1, math.Abs(want)) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func TestNormalizeProbeTierFoldsIntoFreeOrPro(t *testing.T) {
	cases := map[string]string{
		"":        "unknown",
		"unknown": "unknown",
		"Free":    "free",
		"free":    "free",
		"pro":     "pro",
		"Pro":     "pro",
		"elite":   "pro",
	}
	for input, want := range cases {
		if got := normalizeProbeTier(input); got != want {
			t.Errorf("normalizeProbeTier(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestProbesCalibrationPairsFractionDropsWithTokens(t *testing.T) {
	store := newTestProbesStore(t)
	gemini := probeQuotaSample{Credential: "p1", Tier: "pro", Family: "gemini", Window: probesCalibrationFiveH, Fraction: 0.80, Reset: "2026-09-11T15:00:00Z"}
	claude := probeQuotaSample{Credential: "p1", Tier: "pro", Family: "claude", Window: probesCalibrationWeekly, Fraction: 0.50, Reset: "2026-09-15T00:00:00Z"}

	// First sample only primes the token baseline: no drop can be attributed.
	store.sampleCalibration(
		[]probeQuotaSample{gemini, claude},
		map[string]probeBucket{"p1|gemini": probeTestBucket(1000, 1, 1), "p1|claude": probeTestBucket(4000, 1, 1)},
		probeTestNow,
	)
	cal, _ := store.calibrationSnapshot()
	if cal.Samples != 1 || len(cal.Rows) != 0 {
		t.Fatalf("baseline sample produced rows: %+v", cal)
	}

	// 2 percentage points of the 5h window for 5000 more tokens.
	gemini.Fraction = 0.78
	store.sampleCalibration(
		[]probeQuotaSample{gemini, claude},
		map[string]probeBucket{"p1|gemini": probeTestBucket(6000, 2, 2), "p1|claude": probeTestBucket(4000, 1, 1)},
		probeTestNow.Add(probesQuotaSampleInterval),
	)
	cal, tracked := store.calibrationSnapshot()
	if tracked != 1 {
		t.Fatalf("tracked credentials = %d, want 1", tracked)
	}
	row := cal.Rows["pro|gemini|5h"]
	if row == nil {
		t.Fatalf("missing gemini row: %+v", cal.Rows)
	}
	if row.TokensObserved != 5000 || row.Samples != 1 {
		t.Fatalf("gemini row = %+v, want 5000 tokens over one sample", row)
	}
	probeTestApprox(t, "fraction_drop_pct", row.FractionDropPct, 2)
	if _, ok := cal.Rows["pro|claude|weekly"]; ok {
		t.Fatalf("claude had no drop but a row was created")
	}

	// A window reset is not comparable and must be skipped, not counted.
	gemini.Fraction = 0.99
	gemini.Reset = "2026-09-11T20:00:00Z"
	store.sampleCalibration(
		[]probeQuotaSample{gemini},
		map[string]probeBucket{"p1|gemini": probeTestBucket(7000, 3, 3)},
		probeTestNow.Add(2*probesQuotaSampleInterval),
	)
	// A drop with no local traffic means somebody else drained the account.
	gemini.Reset = "2026-09-11T20:00:00Z"
	gemini.Fraction = 0.97
	store.sampleCalibration(
		[]probeQuotaSample{gemini},
		map[string]probeBucket{"p1|gemini": probeTestBucket(7000, 3, 3)},
		probeTestNow.Add(3*probesQuotaSampleInterval),
	)
	cal, _ = store.calibrationSnapshot()
	row = cal.Rows["pro|gemini|5h"]
	if row.SkippedResets != 2 {
		t.Fatalf("skipped = %d, want 2 (one reset, one untracked drop)", row.SkippedResets)
	}
	if row.TokensObserved != 5000 {
		t.Fatalf("skipped samples polluted the estimate: %+v", row)
	}
}

func TestBuildProbeCalibrationConvertsTokensIntoCallCounts(t *testing.T) {
	store := newTestProbesStore(t)
	gemini := probeQuotaSample{Credential: "p1", Tier: "pro", Family: "gemini", Window: probesCalibrationFiveH, Fraction: 0.90, Reset: "2026-09-11T15:00:00Z"}
	store.sampleCalibration([]probeQuotaSample{gemini}, map[string]probeBucket{"p1|gemini": probeTestBucket(0, 0, 0)}, probeTestNow)
	gemini.Fraction = 0.86
	store.sampleCalibration([]probeQuotaSample{gemini}, map[string]probeBucket{"p1|gemini": probeTestBucket(12000, 20, 10)}, probeTestNow.Add(probesQuotaSampleInterval))

	window := probeWindowView{probeAggregateView: probeAggregateView{
		TierFamilies: []probeBucketView{
			{Key: "pro|gemini", Requests: 20, Success: 10, Tokens: probeTokens{Total: 24000}},
		},
	}}
	view := buildProbeCalibration(store, window)
	if view.SampleIntervalSeconds != int(probesQuotaSampleInterval/time.Second) {
		t.Fatalf("sample interval = %d", view.SampleIntervalSeconds)
	}
	if len(view.Rows) != 1 {
		t.Fatalf("rows = %+v, want 1", view.Rows)
	}
	row := view.Rows[0]
	// 12000 tokens bought 4 percentage points => 3000 tokens per point.
	probeTestApprox(t, "tokens_per_percent", row.TokensPerPercent, 3000)
	// 24000 tokens over 10 successes = 2400 per success => 1.25 successes/point.
	probeTestApprox(t, "tokens_per_success", row.TokensPerSuccess, 2400)
	probeTestApprox(t, "successes_per_percent", row.SuccessesPerPercent, 1.25)
	probeTestApprox(t, "tokens_per_attempt", row.TokensPerAttempt, 1200)
	probeTestApprox(t, "attempts_per_percent", row.AttemptsPerPercent, 2.5)
	probeTestApprox(t, "ratio_p25", row.RatioP25, 3000)
	probeTestApprox(t, "ratio_p75", row.RatioP75, 3000)
}

func TestProbesCalibrationPersistsAcrossReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probes.json")
	t.Setenv(probesFileEnv, path)
	store := &probesStore{now: func() time.Time { return probeTestNow }}
	gemini := probeQuotaSample{Credential: "p1", Tier: "free", Family: "claude", Window: probesCalibrationWeekly, Fraction: 0.40, Reset: "2026-09-15T00:00:00Z"}
	store.sampleCalibration([]probeQuotaSample{gemini}, map[string]probeBucket{"p1|claude": probeTestBucket(100, 1, 1)}, probeTestNow)
	gemini.Fraction = 0.39
	store.sampleCalibration([]probeQuotaSample{gemini}, map[string]probeBucket{"p1|claude": probeTestBucket(900, 2, 2)}, probeTestNow.Add(probesQuotaSampleInterval))
	store.flushNow()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ledger not written: %v", err)
	}
	var ledger probeLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		t.Fatalf("ledger is not valid JSON: %v", err)
	}
	if ledger.Calibration == nil || ledger.Calibration.Rows["free|claude|weekly"] == nil {
		t.Fatalf("calibration missing from ledger: %+v", ledger.Calibration)
	}
	if len(ledger.QuotaSamples) == 0 {
		t.Fatalf("quota samples missing from ledger")
	}

	reloaded := &probesStore{now: func() time.Time { return probeTestNow }}
	cal, tracked := reloaded.calibrationSnapshot()
	row := cal.Rows["free|claude|weekly"]
	if row == nil || row.TokensObserved != 800 {
		t.Fatalf("reloaded row = %+v, want 800 tokens", row)
	}
	probeTestApprox(t, "reloaded fraction_drop_pct", row.FractionDropPct, 1)
	if tracked != 1 {
		t.Fatalf("reloaded tracked credentials = %d, want 1", tracked)
	}
}

// seedProbeQuotaCache stores one credential's quota entry under the cache key
// the collector uses, so calibration tests read exactly what a probe wrote.
func seedProbeQuotaCache(t *testing.T, name, email, projectID string, groups []quotaGroup) string {
	t.Helper()
	key := antigravityQuotaCredentialCacheKey(name, email)
	if key == "" {
		t.Fatalf("credential key for %q is empty", name)
	}
	antigravityQuotaCache.Store(key, quotaCacheItem{
		entry: antigravityQuotaEntry{
			Email:     email,
			ProjectID: projectID,
			Status:    "ok",
			Groups:    groups,
			UpdatedAt: probeTestNow.Format(time.RFC3339),
		},
		ts: probeTestNow,
	})
	t.Cleanup(func() { antigravityQuotaCache.Delete(key) })
	return key
}

func TestProbeCalibrationInputsReadPerCredentialQuota(t *testing.T) {
	projectID := "probe-test-project"
	authDir := t.TempDir()
	authFile := filepath.Join(authDir, "antigravity_pro.json")
	body := `{"type":"antigravity","project_id":"` + projectID + `","email":"probe@example.com"}`
	if err := os.WriteFile(authFile, []byte(body), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	credsPath := filepath.Join(t.TempDir(), "user-creds.json")
	if err := os.WriteFile(credsPath, []byte(`{"antigravity_pro.json":{"owner_id":"u1","account_type":"pro"}}`), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	// Seed the quota cache exactly like the upstream collector would: under the
	// credential key, never the shared project id.
	credentialKey := seedProbeQuotaCache(t, "antigravity_pro.json", "probe@example.com", projectID, []quotaGroup{
		{DisplayName: "Gemini Models", Buckets: []quotaBucket{
			{BucketID: "gemini-5h", Window: "5h", Fraction: 0.70, ResetTime: "2026-09-11T15:00:00Z"},
			{BucketID: "gemini-weekly", Window: "weekly", Fraction: 0.55, ResetTime: "2026-09-15T00:00:00Z"},
		}},
		{DisplayName: "Claude and GPT models", Buckets: []quotaBucket{
			{BucketID: "3p-weekly", Window: "weekly", Fraction: 0.30, ResetTime: "2026-09-14T00:00:00Z"},
		}},
	})

	t.Setenv(probesFileEnv, filepath.Join(t.TempDir(), "probes.json"))
	stationProbes.reset()
	t.Cleanup(stationProbes.reset)
	// Attribute real traffic to the credential so the token baseline is non-zero.
	stationProbes.observe(coreusage.Record{
		Model: "claude-sonnet-4-5", AuthID: "antigravity_pro.json", RequestedAt: probeTestNow,
		Detail: coreusage.Detail{InputTokens: 700, OutputTokens: 300, TotalTokens: 1000},
	})

	server := &Server{cfg: &config.Config{AuthDir: authDir}}
	samples, tokens := server.probeCalibrationInputs()
	if len(samples) != 3 {
		t.Fatalf("samples = %+v, want gemini 5h + gemini weekly + claude weekly", samples)
	}
	seen := map[string]string{}
	for _, sample := range samples {
		if sample.Credential != credentialKey {
			t.Fatalf("sample credential = %q, want %q", sample.Credential, credentialKey)
		}
		if sample.Tier != "pro" {
			t.Fatalf("sample tier = %q, want pro", sample.Tier)
		}
		seen[sample.Family+"|"+sample.Window] = sample.Reset
	}
	if seen["gemini|5h"] != "2026-09-11T15:00:00Z" || seen["claude|weekly"] != "2026-09-14T00:00:00Z" {
		t.Fatalf("window resets not carried through: %+v", seen)
	}
	// Both families must be present so the token baseline advances for windows
	// without a quota bucket too.
	geminiTokens, ok := tokens[credentialKey+"|gemini"]
	if !ok {
		t.Fatalf("tokens keyed by credential|family missing: %+v", tokens)
	}
	if geminiTokens.Tokens.Total != 0 {
		t.Fatalf("gemini tokens = %d, want 0 (only claude traffic was recorded)", geminiTokens.Tokens.Total)
	}
	claudeTokens, ok := tokens[credentialKey+"|claude"]
	if !ok {
		t.Fatalf("tokens keyed by credential|family missing: %+v", tokens)
	}
	if claudeTokens.Tokens.Total != 1000 {
		t.Fatalf("claude tokens = %d, want the credential's own 1000", claudeTokens.Tokens.Total)
	}
}

// Two credentials of one upstream project drain their own quota windows, so the
// sampler must keep them apart instead of aggregating the project.
func TestProbeCalibrationInputsKeepsProjectSiblingsApart(t *testing.T) {
	const projectID = "shared-project"
	authDir := t.TempDir()
	for _, name := range []string{"antigravity_a.json", "antigravity_b.json"} {
		body := `{"type":"antigravity","project_id":"` + projectID + `","email":"` + name + `@example.com"}`
		if err := os.WriteFile(filepath.Join(authDir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write auth file %s: %v", name, err)
		}
	}

	keyA := seedProbeQuotaCache(t, "antigravity_a.json", "antigravity_a.json@example.com", projectID, []quotaGroup{
		{DisplayName: "Claude and GPT models", Buckets: []quotaBucket{
			{BucketID: "3p-weekly", Window: "weekly", Fraction: 0.90, ResetTime: "2026-09-14T00:00:00Z"},
		}},
	})
	keyB := seedProbeQuotaCache(t, "antigravity_b.json", "antigravity_b.json@example.com", projectID, []quotaGroup{
		{DisplayName: "Claude and GPT models", Buckets: []quotaBucket{
			{BucketID: "3p-weekly", Window: "weekly", Fraction: 0.10, ResetTime: "2026-09-14T00:00:00Z"},
		}},
	})
	if keyA == keyB {
		t.Fatalf("sibling credentials collapsed onto one cache key %q", keyA)
	}

	t.Setenv(probesFileEnv, filepath.Join(t.TempDir(), "probes.json"))
	stationProbes.reset()
	t.Cleanup(stationProbes.reset)

	server := &Server{cfg: &config.Config{AuthDir: authDir}}
	samples, tokens := server.probeCalibrationInputs()

	fractions := map[string]float64{}
	for _, sample := range samples {
		if sample.Family != "claude" || sample.Window != probesCalibrationWeekly {
			t.Fatalf("unexpected sample %+v", sample)
		}
		fractions[sample.Credential] = sample.Fraction
	}
	if len(fractions) != 2 {
		t.Fatalf("samples = %+v, want one per credential of the shared project", samples)
	}
	if fractions[keyA] != 0.90 || fractions[keyB] != 0.10 {
		t.Fatalf("fractions = %+v, want each credential's own quota", fractions)
	}
	for _, key := range []string{keyA, keyB} {
		if _, ok := tokens[key+"|claude"]; !ok {
			t.Fatalf("token baseline missing for %q: %+v", key, tokens)
		}
	}
}

// Two credentials of one project must contribute to the same calibration row
// while staying separately counted.
func TestSampleCalibrationCountsProjectSiblingsSeparately(t *testing.T) {
	store := newTestProbesStore(t)
	a := probeQuotaSample{Credential: "cred-a", Tier: "pro", Family: "claude", Window: probesCalibrationWeekly, Fraction: 0.90, Reset: "2026-09-15T00:00:00Z"}
	b := probeQuotaSample{Credential: "cred-b", Tier: "pro", Family: "claude", Window: probesCalibrationWeekly, Fraction: 0.50, Reset: "2026-09-15T00:00:00Z"}
	tokens := map[string]probeBucket{
		"cred-a|claude": probeTestBucket(100, 1, 1),
		"cred-b|claude": probeTestBucket(400, 1, 1),
	}
	store.sampleCalibration([]probeQuotaSample{a, b}, tokens, probeTestNow)

	a.Fraction = 0.88 // 2 points for cred-a's own 1000 tokens
	b.Fraction = 0.48 // 2 points for cred-b's own 3000 tokens
	store.sampleCalibration([]probeQuotaSample{a, b}, map[string]probeBucket{
		"cred-a|claude": probeTestBucket(1100, 2, 2),
		"cred-b|claude": probeTestBucket(3400, 2, 2),
	}, probeTestNow.Add(probesQuotaSampleInterval))

	cal, tracked := store.calibrationSnapshot()
	row := cal.Rows["pro|claude|weekly"]
	if row == nil {
		t.Fatalf("missing claude row: %+v", cal.Rows)
	}
	if row.Credentials != 2 {
		t.Fatalf("row.Credentials = %d, want 2 distinct credentials", row.Credentials)
	}
	if row.Samples != 2 || row.TokensObserved != 4000 {
		t.Fatalf("row = %+v, want two samples over %d tokens", row, 4000)
	}
	if tracked != 2 {
		t.Fatalf("tracked credentials = %d, want 2", tracked)
	}
}

func TestProbeCredentialKeyCandidates(t *testing.T) {
	got := probeCredentialKeyCandidates(probeCredentialFile{Name: "antigravity_pro.json", Email: "probe@example.com"})
	want := []string{"antigravity_pro.json", "antigravity_pro", "probe@example.com"}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidates = %v, want %v", got, want)
		}
	}
}

func TestProbeQuantile(t *testing.T) {
	values := []float64{10, 20, 30, 40, 50}
	if got := probeQuantile(values, 0.25); got != 20 {
		t.Fatalf("p25 = %v, want 20", got)
	}
	if got := probeQuantile(values, 0.75); got != 40 {
		t.Fatalf("p75 = %v, want 40", got)
	}
	if got := probeQuantile(nil, 0.5); got != 0 {
		t.Fatalf("empty quantile = %v, want 0", got)
	}
}
