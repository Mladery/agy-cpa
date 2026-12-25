package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// cacheRefundTestUserKeys writes a one-account user-keys.json and points the
// identity resolver at it, so a usage record's API key resolves to "1001" —
// the same identity the daily quota middleware charges.
func cacheRefundTestUserKeys(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user-keys.json")
	writeTestJSON(t, path, map[string]any{
		"1001": map[string]any{"key": "sk-cache-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), path)
	logging.ConfigureUserKeysFile(path)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })
	return "sk-cache-1"
}

// cacheRefundTestSetup installs a clean ledger persisted to a temp file, a
// resolved caller key, and a pinned clock inside today's Beijing day. It
// returns the config, the ledger path and a base observation time whose bucket
// is the 02:00 one, far from any day boundary.
func cacheRefundTestSetup(t *testing.T, enabled bool) (*config.Config, *cacheRefundStore, string, time.Time) {
	t.Helper()
	_ = cacheRefundTestUserKeys(t)

	cfg := &config.Config{}
	cfg.AccountDailyQuota = config.AccountDailyQuotaConfig{
		Enabled:            true,
		Initial:            100,
		ClaudeInitial:      100,
		CacheRefundEnabled: enabled,
	}

	ledgerPath := filepath.Join(t.TempDir(), "cache-refund.json")
	t.Setenv(cacheRefundFileEnv, ledgerPath)

	st := &cacheRefundStore{enabled: enabled}
	previous := cacheRefund
	cacheRefund = st

	base := time.Now().In(beijingLocation)
	base = time.Date(base.Year(), base.Month(), base.Day(), 2, 0, 0, 0, beijingLocation)

	previousClock := cacheRefundClock
	now := base
	cacheRefundClock = func() time.Time { return now }

	t.Cleanup(func() {
		cacheRefundClock = previousClock
		cacheRefund = previous
	})
	return cfg, st, ledgerPath, base
}

// observeRefund feeds one upstream usage record through the ledger, exactly as
// the usage plugin would.
func observeRefund(st *cacheRefundStore, cfg *config.Config, requestKey, model string, at time.Time, inputTokens, cacheReadTokens int64) {
	st.observe(cfg, coreusage.Record{
		Model:       model,
		APIKey:      requestKey,
		RequestedAt: at,
		Detail: coreusage.Detail{
			InputTokens:     inputTokens,
			CacheReadTokens: cacheReadTokens,
		},
	})
}

// settleRefund advances the pinned clock past the end of the bucket started at
// `after` (a bucket runs [start, start+30m), so the clock has to leave it) and
// returns the account's settled refund for today.
func settleRefund(st *cacheRefundStore, cfg *config.Config, after time.Time, userID string) int64 {
	cacheRefundClock = func() time.Time { return after.Add(cacheRefundBucket).Add(cacheRefundBucket) }
	return st.refundUnits(cfg, userID)
}

// TestCacheRefundWorkedExamples covers the two worked examples the operator
// gave: 2 Sonnet calls hitting 24% and 98% refund 1 unit, and 3 Opus calls
// hitting 45%, 55% and 49% refund 6 units.
func TestCacheRefundWorkedExamples(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)

	// Sonnet: (0.24 + 0.98) * 1 * 0.8 = 0.976 -> 1 unit.
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 24)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 98)
	if got := settleRefund(st, cfg, base, "1001"); got != 1 {
		t.Fatalf("sonnet bucket refund = %d, want 1", got)
	}

	// The next bucket is independent: Opus, (0.45+0.55+0.49) * 5 * 0.8 = 5.96 -> 6.
	second := base.Add(cacheRefundBucket)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", second, 100, 45)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", second, 100, 55)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", second, 100, 49)
	if got := settleRefund(st, cfg, second, "1001"); got != 1+6 {
		t.Fatalf("sonnet+opus bucket refund = %d, want 7", got)
	}
}

// TestCacheRefundRoundsPerModelNotTotal pins the rounding granularity: the rule
// rounds each model inside a bucket and then adds the models up, so one bucket
// holding two models keeps both roundings instead of rounding their sum.
//
// Sonnet ratio 0.78 -> 0.78*1*0.8 = 0.624 -> 1; Opus ratio 0.90 ->
// 0.90*5*0.8 = 3.6 -> 4; 1 + 4 = 5. Rounding the combined 4.224 would give 4.
func TestCacheRefundRoundsPerModelNotTotal(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)

	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 78)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 90)

	got := settleRefund(st, cfg, base, "1001")
	if got != 5 {
		t.Fatalf("per-model rounding refund = %d, want 5 (rounding the total would give 4)", got)
	}
}

// TestCacheRefundBucketBoundary verifies the 30-minute wall-clock bucket: a call
// one second after a bucket closes lands in the next bucket, and settling only
// claims the window that has actually closed.
func TestCacheRefundBucketBoundary(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)

	// Last second of the first window: 0.60 * 1 * 0.8 = 0.48 -> 0.
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base.Add(cacheRefundBucket-time.Second), 100, 60)

	// The call sits in the window of the wall-clock bucket it was made in: the
	// clock is still inside it (base is the bucket start), so it stays open.
	wantFirst := cacheRefundBucketStart(base)
	st.mu.Lock()
	firstBucket, firstCalls := int64(0), int64(0)
	for key, acc := range st.buckets {
		firstBucket, firstCalls = key.Bucket, acc.Calls
	}
	st.mu.Unlock()
	if len(st.buckets) != 1 || firstBucket != wantFirst || firstCalls != 1 {
		t.Fatalf("after the first call: bucket %d / %d calls, want %d / 1", firstBucket, firstCalls, wantFirst)
	}

	// A call one second AFTER the bucket closed lands in the next bucket, and
	// settling the boundary claims only the window that has actually closed.
	next := base.Add(cacheRefundBucket)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", next, 100, 75)

	wantNext := cacheRefundBucketStart(next)
	st.mu.Lock()
	got := map[int64]bool{}
	for key := range st.buckets {
		got[key.Bucket] = true
	}
	st.mu.Unlock()
	if !got[wantNext] || len(got) != 1 {
		t.Fatalf("buckets after the boundary call = %v, want only the next window %d", got, wantNext)
	}

	// With the clock advanced past both windows only the second one rounds up:
	// 0.48 -> 0 and 0.6 -> 1.
	if gotRefund := settleRefund(st, cfg, base, "1001"); gotRefund != 1 {
		t.Fatalf("boundary refund = %d, want 1 (0.48 rounds to 0, 0.6 rounds to 1)", gotRefund)
	}
	st.mu.Lock()
	left := len(st.buckets)
	st.mu.Unlock()
	if left != 0 {
		t.Fatalf("buckets left after both windows closed = %d, want 0", left)
	}
}

// TestCacheRefundBucketEdgeIsNotMergedByRounding checks that a call on the last
// second of a window and a call on the first second of the next one never share
// an accumulator: the closed window settles on its own, and the open one keeps
// its own call and only contributes when its own window closes.
func TestCacheRefundBucketEdgeIsNotMergedByRounding(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)

	// Last second of the first window: 0.90 * 1 * 0.8 = 0.72 -> 1.
	edge := base.Add(cacheRefundBucket - time.Second)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", edge, 100, 90)
	// First second of the next window: 0.10 * 1 * 0.8 = 0.08 -> 0.
	next := base.Add(cacheRefundBucket)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", next, 100, 10)

	// Leave the first window but stay inside the second one, then read: only the
	// closed window settles.
	cacheRefundClock = func() time.Time { return next.Add(time.Second) }
	if got := st.refundUnits(cfg, "1001"); got != 1 {
		t.Fatalf("refund with the second window open = %d, want 1", got)
	}
	st.mu.Lock()
	bucketCount := len(st.buckets)
	openBucket := int64(0)
	openCalls := int64(0)
	openHitSum := 0.0
	for key, acc := range st.buckets {
		openBucket = key.Bucket
		openCalls = acc.Calls
		openHitSum = acc.HitSum
	}
	st.mu.Unlock()
	if bucketCount != 1 {
		t.Fatalf("buckets after the first window settled = %d, want 1 open bucket", bucketCount)
	}
	if openBucket != cacheRefundBucketStart(next) || openCalls != 1 || openHitSum != 0.1 {
		t.Fatalf("open bucket = start %d / %d calls / hit sum %v, want start %d / 1 call / 0.1",
			openBucket, openCalls, openHitSum, cacheRefundBucketStart(next))
	}

	// When that window closes its single 0.08 contribution rounds to 0, so the
	// day stays at 1: the two calls never merged.
	cacheRefundClock = func() time.Time { return next.Add(cacheRefundBucket).Add(cacheRefundBucket) }
	if got := st.refundUnits(cfg, "1001"); got != 1 {
		t.Fatalf("refund after the second window closed = %d, want 1 (0.08 rounds to 0)", got)
	}
}

// TestCacheRefundDisabledRefundsNothing proves the operator's switch: while it is
// off a cache hit earns nothing, effectiveUsed is untouched, and flipping the
// switch on makes the very next call count.
func TestCacheRefundDisabledRefundsNothing(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, false)

	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 100)
	if got := st.refundUnits(cfg, "1001"); got != 0 {
		t.Fatalf("refund while disabled = %d, want 0", got)
	}
	previousQuota := accountQuotaStore
	accountQuotaStore = &accountDailyQuotaStore{}
	t.Cleanup(func() { accountQuotaStore = previousQuota })
	accountQuotaStore.countSuccessN("1001", "claude", 4)
	server := &Server{cfg: cfg}
	if got := server.effectiveUsed("1001", "claude"); got != 4 {
		t.Fatalf("effectiveUsed while disabled = %d, want 4 (unreduced)", got)
	}

	// Arm the switch at runtime: the next call is observed and settled.
	st.setEnabled(cfg, true)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base.Add(cacheRefundBucket), 100, 100)
	if got := settleRefund(st, cfg, base.Add(cacheRefundBucket), "1001"); got != 1 {
		t.Fatalf("refund after arming = %d, want 1", got)
	}
}

// TestCacheRefundPersistsAcrossReload flushes the ledger and reloads it into a
// fresh store, the way a restart does, and expects today's refund to survive.
func TestCacheRefundPersistsAcrossReload(t *testing.T) {
	cfg, st, ledgerPath, base := cacheRefundTestSetup(t, true)

	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 45)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 55)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 49)

	// One call in the following bucket stays open, so it is the unsettled state
	// that must survive the round trip.
	open := base.Add(cacheRefundBucket)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", open, 100, 100)

	st.mu.Lock()
	st.settleBeforeLocked(cacheRefundBucketStart(open))
	st.flushLocked(cfg)
	st.mu.Unlock()

	if _, err := os.Stat(ledgerPath); err != nil {
		t.Fatalf("ledger file not written: %v", err)
	}

	// Simulate a restart: a brand-new store reading the same file.
	reloaded := &cacheRefundStore{enabled: true}
	cacheRefund = reloaded
	reloaded.mu.Lock()
	reloaded.loadLocked(cfg)
	reloaded.mu.Unlock()

	if got := reloaded.refundUnits(cfg, "1001"); got != 6 {
		t.Fatalf("refund after reload = %d, want 6", got)
	}
	// The still-open bucket came back too, so settling it after the restart keeps
	// the full day rather than losing the part that was in flight.
	if got := settleRefund(reloaded, cfg, open, "1001"); got != 6+4 {
		t.Fatalf("refund after reload + open bucket = %d, want 10", got)
	}
}

// TestCacheRefundResetClearsIt verifies the reset paths (reset codes, daily
// reset) clear the refund as well, for that account only.
func TestCacheRefundResetClearsIt(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)

	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 45)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 55)
	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 49)
	// A second account's refund must survive the first account's reset.
	st.mu.Lock()
	other := st.bucketAccumLocked(cacheRefundBucketStart(base), "2002", "claude-sonnet-4")
	other.HitSum = 0.976
	other.Calls = 2
	st.mu.Unlock()

	if got := settleRefund(st, cfg, base, "1001"); got != 6 {
		t.Fatalf("refund before reset = %d, want 6", got)
	}
	if !st.resetUser(cfg, "1001") {
		t.Fatal("resetUser reported nothing cleared")
	}
	if got := st.refundUnits(cfg, "1001"); got != 0 {
		t.Fatalf("refund after reset = %d, want 0", got)
	}
	if got := st.refundUnits(cfg, "2002"); got != 1 {
		t.Fatalf("other account's refund after reset = %d, want 1 (untouched)", got)
	}
}

// TestCacheRefundIgnoresZeroInputAndNonClaude covers the two filters: a call
// without an input token count has no ratio to compute, and a non-Claude family
// (Gemini) never refunds because its backend does not prefix-cache.
func TestCacheRefundIgnoresZeroInputAndNonClaude(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)

	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 0, 500)         // zero input
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, -5, 500)        // defensive
	observeRefund(st, cfg, "sk-cache-1", "gemini-3.7-flash-high", base, 100, 100) // non-Claude
	observeRefund(st, cfg, "sk-cache-1", "claude-3-5-haiku-20241022", base.Add(time.Hour), 0, 0)

	st.mu.Lock()
	pending := len(st.buckets)
	st.mu.Unlock()
	if pending != 0 {
		t.Fatalf("buckets after filtered calls = %d, want 0 (every call must be dropped before accumulation)", pending)
	}
	if got := settleRefund(st, cfg, base, "1001"); got != 0 {
		t.Fatalf("refund from filtered calls = %d, want 0", got)
	}
}

// TestCacheRefundFoldsIntoEffectiveUsedAndUsageRows proves the refund lands
// where the portal reads it: the effective used counter (so remaining calls move)
// and the usage snapshot rows behind /v0/management/account-daily-quota/usage.
func TestCacheRefundFoldsIntoEffectiveUsedAndUsageRows(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)
	// Use a private counter store and drop the package-level usage response cache,
	// so a neighbouring test's snapshot cannot be served for this one.
	previousQuota := accountQuotaStore
	accountQuotaStore = &accountDailyQuotaStore{}
	t.Cleanup(func() {
		accountQuotaStore = previousQuota
		accountUsageCache.invalidateUsageCache()
	})
	accountUsageCache.invalidateUsageCache()

	// Four successful Sonnet calls consumed 4 units, and the prompt cache gave
	// back 1 of them.
	accountQuotaStore.countSuccessN("1001", "claude", 4)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 24)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 98)
	settleRefund(st, cfg, base, "1001")

	server := &Server{cfg: cfg}
	if got := server.effectiveUsed("1001", "claude"); got != 3 {
		t.Fatalf("claude effectiveUsed = %d, want 3 (4 calls - 1 refunded)", got)
	}
	// The Gemini family is untouched by the refund.
	if got := server.effectiveUsed("1001", "gemini"); got != 0 {
		t.Fatalf("gemini effectiveUsed = %d, want 0", got)
	}

	// The usage endpoint reports the same reduced number and the unchanged limit.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/account-daily-quota/usage", nil)
	server.handleAccountDailyQuotaUsage(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("usage status = %d, want 200", rec.Code)
	}
	var body struct {
		Usage []struct {
			UserID string `json:"user_id"`
			Family string `json:"family"`
			Used   int64  `json:"used"`
			Budget int    `json:"budget"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("usage decode: %v", err)
	}
	found := false
	for _, row := range body.Usage {
		if row.UserID != "1001" || row.Family != "claude" {
			continue
		}
		found = true
		if row.Used != 3 {
			t.Fatalf("usage row used = %d, want 3 (refund included)", row.Used)
		}
		if row.Budget != 100 {
			t.Fatalf("usage row budget = %d, want 100 (limit never moves)", row.Budget)
		}
	}
	if !found {
		t.Fatalf("no claude usage row for 1001 in %s", rec.Body.String())
	}
}

// TestCacheRefundLedgerIsClaudeOnlyAndDayScoped verifies a new day starts empty:
// buckets and totals from a previous day are dropped when the ledger reloads.
func TestCacheRefundNewDayStartsEmpty(t *testing.T) {
	cfg, st, ledgerPath, base := cacheRefundTestSetup(t, true)

	observeRefund(st, cfg, "sk-cache-1", "claude-opus-4-6", base, 100, 100)
	st.mu.Lock()
	st.settleBeforeLocked(cacheRefundBucketStart(base.Add(cacheRefundBucket)))
	st.flushLocked(cfg)
	st.mu.Unlock()

	raw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("ledger read: %v", err)
	}
	var file cacheRefundStoreFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("ledger decode: %v", err)
	}
	if len(file.Days) != 1 || len(file.Buckets) != 0 {
		t.Fatalf("ledger contents = %d days / %d buckets, want 1 day / 0 buckets", len(file.Days), len(file.Buckets))
	}

	// Move the clock to the next Beijing day and reload: everything is gone.
	cacheRefundClock = func() time.Time { return base.AddDate(0, 0, 1) }
	reloaded := &cacheRefundStore{enabled: true}
	cacheRefund = reloaded
	reloaded.mu.Lock()
	reloaded.loadLocked(cfg)
	reloaded.mu.Unlock()
	if got := reloaded.refundUnits(cfg, "1001"); got != 0 {
		t.Fatalf("refund on a new day = %d, want 0", got)
	}
}

// TestCacheRefundUsagePluginObservesRecord exercises the real hook: the usage
// plugin the proxy registers on sdk/cliproxy/usage, resolving the account from
// the record's API key exactly as the daily quota attributes usage.
func TestCacheRefundUsagePluginObservesRecord(t *testing.T) {
	cfg, st, _, base := cacheRefundTestSetup(t, true)
	previousRoot := cacheRefundConfig
	cacheRefundConfig = cfg
	t.Cleanup(func() { cacheRefundConfig = previousRoot })

	// HandleUsage normally runs on the usage dispatcher goroutine; calling it
	// directly keeps the test independent of that queue's timing.
	cacheRefundUsagePlugin{}.HandleUsage(context.Background(), coreusage.Record{
		Model:       "claude-opus-4-6",
		APIKey:      "sk-cache-1",
		RequestedAt: base,
		Detail: coreusage.Detail{
			InputTokens:     100,
			CacheReadTokens: 45,
		},
	})
	cacheRefundUsagePlugin{}.HandleUsage(context.Background(), coreusage.Record{
		Model:       "claude-opus-4-6",
		APIKey:      "sk-cache-1",
		RequestedAt: base,
		Detail: coreusage.Detail{
			InputTokens:     100,
			CacheReadTokens: 55,
		},
	})

	// (0.45 + 0.55) * 5 * 0.8 = 4 units, attributed to the account owning the key.
	if got := settleRefund(st, cfg, base, "1001"); got != 4 {
		t.Fatalf("plugin refund = %d, want 4", got)
	}
}

// TestCacheRefundManagementEndpoint exercises the panel-facing contract:
// GET returns the switch plus today's refunded units, POST flips the switch at
// runtime (no restart) and persists it into the config.
func TestCacheRefundManagementEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg, st, _, base := cacheRefundTestSetup(t, false)

	// Install the management hooks the same way the server does at startup.
	previousStatus := management.CacheRefundStatus
	previousSet := management.CacheRefundSetEnabled
	previousConstants := management.CacheRefundConstants
	previousRoot := cacheRefundConfig
	cacheRefundConfig = cfg
	management.CacheRefundStatus = cacheRefundStatusFor
	management.CacheRefundConstants = func() (float64, int64) {
		return cacheRefundFactor, cacheRefundBucketSeconds
	}
	management.CacheRefundSetEnabled = func(target *config.Config, enabled bool) error {
		st.setEnabled(target, enabled)
		return nil
	}
	t.Cleanup(func() {
		management.CacheRefundStatus = previousStatus
		management.CacheRefundSetEnabled = previousSet
		management.CacheRefundConstants = previousConstants
		cacheRefundConfig = previousRoot
	})

	h := management.NewHandler(cfg, filepath.Join(t.TempDir(), "config.yaml"), nil)

	get := func() management.CacheRefundStatusView {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/quota/cache-refund", nil)
		h.GetQuotaCacheRefund(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", rec.Code)
		}
		var got management.CacheRefundStatusView
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("GET decode: %v", err)
		}
		if got.BucketSeconds != int64(cacheRefundBucket/time.Second) || got.Factor != cacheRefundFactor {
			t.Fatalf("GET constants = %d/%v, want %d/%v", got.BucketSeconds, got.Factor,
				int64(cacheRefundBucket/time.Second), cacheRefundFactor)
		}
		return got
	}

	before := get()
	if before.Enabled {
		t.Fatal("GET enabled = true, want false by default")
	}
	if len(before.RefundedToday) != 0 {
		t.Fatalf("GET refunded_today = %v, want empty", before.RefundedToday)
	}

	// POST arms the switch at runtime and writes the choice to the config.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/cache-refund",
		strings.NewReader(`{"enabled":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PostQuotaCacheRefund(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !cfg.AccountDailyQuota.CacheRefundEnabled {
		t.Fatal("POST did not persist the switch into the config")
	}
	if !st.isEnabled() {
		t.Fatal("POST did not flip the running ledger")
	}

	// With the switch on, today's refunded units show up in the payload.
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 24)
	observeRefund(st, cfg, "sk-cache-1", "claude-sonnet-4", base, 100, 98)
	settleRefund(st, cfg, base, "1001")
	after := get()
	if !after.Enabled {
		t.Fatal("GET enabled = false after POST")
	}
	if after.RefundedToday["1001"] != 1 {
		t.Fatalf("GET refunded_today = %v, want 1001 -> 1", after.RefundedToday)
	}

	// An invalid body is a 400, not a silent flip.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/cache-refund",
		strings.NewReader(`{}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	h.PostQuotaCacheRefund(c2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("POST invalid body status = %d, want 400", rec2.Code)
	}
}
