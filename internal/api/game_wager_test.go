package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// normalizeCodeKey uppercases and strips separators, mirroring how the regcode
// file keys codes, so test assertions can find a formatted code in the file.
func normalizeCodeKey(raw string) string {
	return strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(raw)), "-", "")
}

func testWagerConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(gameWagerFileEnv, filepath.Join(dir, "game-wager.json"))
	// Isolate the daily quota counters too. The store is package-global, so a
	// test that only nils its counts resumes from whatever file the store still
	// points at — which is how another test's flushed counters (e.g. 25 calls
	// charged to u1|gemini) used to reappear here and eat the budget.
	quotaPath := filepath.Join(dir, "account-daily-quota.json")
	t.Setenv(accountQuotaFileEnv, quotaPath)
	prevQuotaStore := accountQuotaStore
	accountQuotaStore = &accountDailyQuotaStore{path: quotaPath, pathSet: true}
	t.Cleanup(func() { accountQuotaStore = prevQuotaStore })
	cfg := &config.Config{}
	cfg.AccountDailyQuota = config.AccountDailyQuotaConfig{
		Enabled:         true,
		Initial:         30,
		FreeBonus:       30,
		ProBonus:        100,
		ClaudeInitial:   15,
		ClaudeFreeBonus: 10,
		ClaudeProBonus:  30,
	}
	gameWager.mu.Lock()
	gameWager.frozen = nil
	gameWager.frozenAt = nil
	gameWager.adjust = nil
	gameWager.stats = nil
	gameWager.dirty = false
	gameWager.pathSet = false
	gameWager.mu.Unlock()
	return cfg
}

func TestFreezeBetUnderRemainingQuota(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}

	// No credentials -> gemini budget 30, claude 15. Remaining must match.
	rem := s.gameRemainingForBet("u1", "gemini")
	if rem != 30 {
		t.Fatalf("gemini remaining = %d, want 30", rem)
	}
	rem = s.gameRemainingForBet("u1", "claude")
	if rem != 15 {
		t.Fatalf("claude remaining = %d, want 15", rem)
	}

	frozen, err := s.freezeBet("u1", "gemini", 20)
	if err != nil || frozen != 20 {
		t.Fatalf("freeze 20 = %d, %v; want 20, nil", frozen, err)
	}
	// After freezing 20, only 10 left to bet.
	rem = s.gameRemainingForBet("u1", "gemini")
	if rem != 10 {
		t.Fatalf("gemini remaining after freeze = %d, want 10", rem)
	}
	// Claude untouched.
	rem = s.gameRemainingForBet("u1", "claude")
	if rem != 15 {
		t.Fatalf("claude remaining after gemini freeze = %d, want 15", rem)
	}
	// Betting 11 more must fail (only 10 left).
	if _, err := s.freezeBet("u1", "gemini", 11); err == nil {
		t.Fatal("freeze 11 after 20/30 should fail")
	}
}

func TestFreezeRejectsBelowMin(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}
	if _, err := s.freezeBet("u1", "gemini", 5); err == nil {
		t.Fatal("bet below minimum should fail")
	}
}

// A free-play (zero-bet) win with drops enabled mints the configured number
// of single-use codes and hands them to the gateway via the settle result.
// This is the newcomer-recruiting channel: only 0-quota matches drop.
func TestSettleDropsRegcodeForFreePlayWin(t *testing.T) {
	cfg := testWagerConfig(t)
	regPath := filepath.Join(t.TempDir(), "regcodes.json")
	t.Setenv("CPA_REGCODES_FILE", regPath)
	s := &Server{cfg: cfg}

	origRoll := gameDropRoll
	defer func() { gameDropRoll = origRoll }()
	gameDropRoll = func() int { return 0 } // always hit

	st := gameWager
	st.mu.Lock()
	st.loadLocked(cfg)
	st.dropCfg = normalizeDropConfig(gameDropConfig{Enabled: true, Probability: 100, TotalLimit: 20})
	st.mu.Unlock()

	bets := map[string]int{
		gameWagerKey("u1", "gemini"): 0,
		gameWagerKey("u2", "gemini"): 0,
	}
	drop := s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets)
	if drop == nil || len(drop.Codes) != 1 {
		t.Fatalf("drop = %+v, want 1 code (one per person)", drop)
	}
	st.mu.Lock()
	if st.dropSt.Drops != 1 {
		t.Fatalf("drops total = %d, want 1", st.dropSt.Drops)
	}
	if st.dropSt.Misses["u1"] != 0 {
		t.Fatalf("winner pity = %d, want 0 (reset on hit)", st.dropSt.Misses["u1"])
	}
	st.mu.Unlock()
	// The codes really landed in the shared regcode file.
	raw, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatalf("regcode file: %v", err)
	}
	for _, c := range drop.Codes {
		n := normalizeCodeKey(c)
		if !strings.Contains(string(raw), n) {
			t.Fatalf("dropped code %s missing from regcode file", c)
		}
	}
}

// Staked (real-quota) matches never drop codes: the drop is a newcomer perk
// for the free-play pool, so paid games must not farm registration codes.
func TestSettleNoDropForStakedMatch(t *testing.T) {
	cfg := testWagerConfig(t)
	regPath := filepath.Join(t.TempDir(), "regcodes.json")
	t.Setenv("CPA_REGCODES_FILE", regPath)
	s := &Server{cfg: cfg}

	origRoll := gameDropRoll
	defer func() { gameDropRoll = origRoll }()
	gameDropRoll = func() int { return 0 } // would always hit

	st := gameWager
	st.mu.Lock()
	st.loadLocked(cfg)
	st.dropCfg = normalizeDropConfig(gameDropConfig{Enabled: true, Probability: 100, TotalLimit: 20})
	st.mu.Unlock()

	bets := map[string]int{
		gameWagerKey("u1", "gemini"): 20,
		gameWagerKey("u2", "gemini"): 20,
	}
	drop := s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets)
	if drop != nil {
		t.Fatalf("staked match must not drop codes, got %+v", drop)
	}
	if raw, err := os.ReadFile(regPath); err == nil && len(raw) > 0 {
		t.Fatalf("regcode file must stay untouched for staked matches, got %s", raw)
	}
}

// Pity boost: each free-play win without a drop raises that winner's chance
// by BoostPerMiss percent until their next hit, which resets the counter.
func TestSettleDropPityBoost(t *testing.T) {
	cfg := testWagerConfig(t)
	regPath := filepath.Join(t.TempDir(), "regcodes.json")
	t.Setenv("CPA_REGCODES_FILE", regPath)
	s := &Server{cfg: cfg}

	origRoll := gameDropRoll
	defer func() { gameDropRoll = origRoll }()

	st := gameWager
	st.mu.Lock()
	st.loadLocked(cfg)
	// Base 0%: only the pity boost can trigger a drop; +10% per miss, cap 50%.
	st.dropCfg = normalizeDropConfig(gameDropConfig{
		Enabled: true, Probability: 0, TotalLimit: 20,
		BoostEnabled: true, BoostPerMiss: 10, BoostCap: 50,
	})
	st.mu.Unlock()

	// Zero-bet free-play matches: no quota moves, no freeze needed.
	bets := func(winner, loser string) map[string]int {
		return map[string]int{
			gameWagerKey(winner, "gemini"): 0,
			gameWagerKey(loser, "gemini"):  0,
		}
	}

	// Match 1: roll 99 -> miss (0%), pity 1.
	gameDropRoll = func() int { return 99 }
	if drop := s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets("u1", "u2")); drop != nil {
		t.Fatalf("match 1 must miss, got %+v", drop)
	}
	// Match 2: roll 99 -> still miss (chance 10%), pity 2.
	gameDropRoll = func() int { return 99 }
	if drop := s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u3", "gemini")}, bets("u1", "u3")); drop != nil {
		t.Fatalf("match 2 must miss, got %+v", drop)
	}
	st.mu.Lock()
	if st.dropSt.Misses["u1"] != 2 {
		t.Fatalf("pity = %d, want 2", st.dropSt.Misses["u1"])
	}
	st.mu.Unlock()
	// Match 3: roll 5 < 20% (0 + 2*10) -> hit, pity resets.
	gameDropRoll = func() int { return 5 }
	drop := s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u4", "gemini")}, bets("u1", "u4"))
	if drop == nil || len(drop.Codes) != 1 {
		t.Fatalf("match 3 must hit, got %+v", drop)
	}
	st.mu.Lock()
	if st.dropSt.Misses["u1"] != 0 {
		t.Fatalf("pity after hit = %d, want 0", st.dropSt.Misses["u1"])
	}
	// The pity counter survives a flush/reload (restart) round-trip.
	st.flushLocked(cfg)
	st.frozen = nil
	st.pathSet = false
	st.loadLocked(cfg)
	if st.dropCfg.Probability != 0 || !st.dropCfg.BoostEnabled || st.dropSt.Drops != 1 {
		t.Fatalf("drop config/state lost on reload: %+v / %+v", st.dropCfg, st.dropSt)
	}
	st.mu.Unlock()
}

// The channel has a total headcount limit (可补充): once Drops reaches
// TotalLimit no more codes mint, misses are not counted meanwhile, and
// raising the limit resumes drops without resetting the pity ledger.
func TestSettleDropTotalLimitResume(t *testing.T) {
	cfg := testWagerConfig(t)
	regPath := filepath.Join(t.TempDir(), "regcodes.json")
	t.Setenv("CPA_REGCODES_FILE", regPath)
	s := &Server{cfg: cfg}

	origRoll := gameDropRoll
	defer func() { gameDropRoll = origRoll }()
	gameDropRoll = func() int { return 0 } // always hit

	st := gameWager
	st.mu.Lock()
	st.loadLocked(cfg)
	// Only 1 person may come in through this channel.
	st.dropCfg = normalizeDropConfig(gameDropConfig{
		Enabled: true, Probability: 100, TotalLimit: 1,
		BoostEnabled: true, BoostPerMiss: 10, BoostCap: 50,
	})
	st.mu.Unlock()

	bets := func(winner, loser string) map[string]int {
		return map[string]int{
			gameWagerKey(winner, "gemini"): 0,
			gameWagerKey(loser, "gemini"):  0,
		}
	}

	// First hit mints 1 code and fills the channel.
	drop := s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets("u1", "u2"))
	if drop == nil || len(drop.Codes) != 1 {
		t.Fatalf("first hit = %+v, want 1 code", drop)
	}
	// Second hit: quota exhausted, no code, no pity counted.
	if drop := s.settleMatch([]string{gameWagerKey("u3", "gemini")}, []string{gameWagerKey("u4", "gemini")}, bets("u3", "u4")); drop != nil {
		t.Fatalf("hit past limit must not drop, got %+v", drop)
	}
	st.mu.Lock()
	if st.dropSt.Drops != 1 {
		t.Fatalf("drops = %d, want 1 (limit reached)", st.dropSt.Drops)
	}
	if len(st.dropSt.Misses) != 0 {
		t.Fatalf("misses = %v, want none while channel full", st.dropSt.Misses)
	}
	st.mu.Unlock()

	// 补充: raise the limit and drops resume immediately (pity ledger intact).
	st.mu.Lock()
	st.dropCfg = normalizeDropConfig(gameDropConfig{
		Enabled: true, Probability: 100, TotalLimit: 5,
		BoostEnabled: true, BoostPerMiss: 10, BoostCap: 50,
	})
	st.mu.Unlock()
	if drop := s.settleMatch([]string{gameWagerKey("u5", "gemini")}, []string{gameWagerKey("u6", "gemini")}, bets("u5", "u6")); drop == nil || len(drop.Codes) != 1 {
		t.Fatalf("drop after raising limit = %+v, want 1 code", drop)
	}
	st.mu.Lock()
	if st.dropSt.Drops != 2 {
		t.Fatalf("drops = %d, want 2 after refill", st.dropSt.Drops)
	}
	st.mu.Unlock()
}

// GET/POST /v0/management/game/drop-config let the panel read and adjust the
// drop knobs; invalid values are clamped, and the pity cap is raised to at
// least the base probability when boosting is on.
func TestGameDropConfigEndpoints(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}

	// GET returns sane defaults.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/game/drop-config", nil)
	s.handleGameDropConfigGet(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	var got struct {
		Config gameDropConfig `json:"config"`
		State  struct {
			Drops int `json:"drops"`
		} `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET decode: %v", err)
	}
	if got.Config.Probability != 5 || got.Config.TotalLimit != 20 || got.Config.Enabled {
		t.Fatalf("defaults wrong: %+v", got.Config)
	}

	// POST saves and clamps (cap 1 -> raised to probability 7; limit 9999 -> 1000).
	body := `{"enabled":true,"probability_percent":7,"total_limit":9999,"boost_enabled":true,"boost_per_miss_percent":2,"boost_cap_percent":1}`
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v0/management/game/drop-config", strings.NewReader(body))
	c2.Request.Header.Set("Content-Type", "application/json")
	s.handleGameDropConfigSet(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200; body=%s", rec2.Code, rec2.Body.String())
	}
	var saved struct {
		Config gameDropConfig `json:"config"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &saved); err != nil {
		t.Fatalf("POST decode: %v", err)
	}
	cfg2 := saved.Config
	if !cfg2.Enabled || cfg2.Probability != 7 || cfg2.TotalLimit != 1000 || !cfg2.BoostEnabled || cfg2.BoostCap != 7 {
		t.Fatalf("saved config wrong: %+v", cfg2)
	}
}

func TestFreezeAllowsZeroBetFreePlay(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}

	// A zero bet is a free-play match: accepted even with any remaining quota,
	// withholds nothing, and leaves the ledger untouched.
	frozen, err := s.freezeBet("u1", "gemini", 0)
	if err != nil || frozen != 0 {
		t.Fatalf("freeze 0 = %d, %v; want 0, nil", frozen, err)
	}
	if got := s.gameRemainingForBet("u1", "gemini"); got != 30 {
		t.Fatalf("remaining after zero freeze = %d, want 30 (untouched)", got)
	}
	if got := gameWager.frozenAmount(s.cfg, "u1", "gemini"); got != 0 {
		t.Fatalf("frozen after zero freeze = %d, want 0", got)
	}
	// Zero-bet matches must also settle without touching the ledger.
	bets := map[string]int{
		gameWagerKey("u1", "gemini"): 0,
		gameWagerKey("u2", "gemini"): 0,
	}
	s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets)
	if got := s.gameRemainingForBet("u1", "gemini"); got != 30 {
		t.Fatalf("winner remaining after zero settle = %d, want 30 (untouched)", got)
	}
	if got := s.gameRemainingForBet("u2", "gemini"); got != 30 {
		t.Fatalf("loser remaining after zero settle = %d, want 30 (untouched)", got)
	}
}

func TestSettleShiftsUsedNotLimit(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}

	// u1 (winner) bets 20 gemini, u2 (loser) bets 20 gemini.
	if _, err := s.freezeBet("u1", "gemini", 20); err != nil {
		t.Fatalf("freeze u1: %v", err)
	}
	if _, err := s.freezeBet("u2", "gemini", 20); err != nil {
		t.Fatalf("freeze u2: %v", err)
	}

	// Loser pool 20, rake 10% -> winners share 18.
	bets := map[string]int{
		gameWagerKey("u1", "gemini"): 20,
		gameWagerKey("u2", "gemini"): 20,
	}
	s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets)

	// Budget (limit) must be unchanged: 30 for gemini both users.
	budgetU1 := s.accountQuotaBudget("u1", "gemini", cfg.AccountDailyQuota)
	budgetU2 := s.accountQuotaBudget("u2", "gemini", cfg.AccountDailyQuota)
	if budgetU1 != 30 || budgetU2 != 30 {
		t.Fatalf("budgets changed by wager: u1=%d u2=%d, want 30/30", budgetU1, budgetU2)
	}

	// Loser: used count rises by the bet, cutting remaining calls 30 -> 10.
	if got := s.effectiveUsed("u2", "gemini"); got != 20 {
		t.Fatalf("loser effective used = %d, want 20", got)
	}
	if rem := s.gameRemainingForBet("u2", "gemini"); rem != 10 {
		t.Fatalf("loser remaining = %d, want 10", rem)
	}
	// Winner who already burned quota gets it back: 25 real calls (near the
	// 30 limit) plus a +18 gain restores 18 of them.
	for i := 0; i < 25; i++ {
		accountQuotaStore.countSuccess("u1", "gemini")
	}
	if got := s.effectiveUsed("u1", "gemini"); got != 7 {
		t.Fatalf("winner effective used with 25 real calls +18 gain = %d, want 7", got)
	}
	if rem := s.gameRemainingForBet("u1", "gemini"); rem != 23 {
		t.Fatalf("winner remaining after win = %d, want 23", rem)
	}

	// Frozen bets all released.
	if f := gameWager.frozenAmount(cfg, "u1", "gemini"); f != 0 {
		t.Fatalf("u1 still frozen %d, want 0", f)
	}
	if f := gameWager.frozenAmount(cfg, "u2", "gemini"); f != 0 {
		t.Fatalf("u2 still frozen %d, want 0", f)
	}

	// Stats: u1 1 win net +18, u2 1 loss net -20.
	st := gameWager
	st.mu.Lock()
	defer st.mu.Unlock()
	s1 := st.stats["u1"]
	if s1.Wins != 1 || s1.Net != 18 {
		t.Fatalf("u1 stats = %+v, want wins=1 net=18", s1)
	}
	s2 := st.stats["u2"]
	if s2.Losses != 1 || s2.Net != -20 {
		t.Fatalf("u2 stats = %+v, want losses=1 net=-20", s2)
	}
}

func TestSettleDrawRefundsWinner(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}
	if _, err := s.freezeBet("u1", "claude", 10); err != nil {
		t.Fatalf("freeze u1: %v", err)
	}
	if _, err := s.freezeBet("u2", "claude", 10); err != nil {
		t.Fatalf("freeze u2: %v", err)
	}
	// A draw has no losers: both players are winners, the pool is zero, and
	// each player's own bet is refunded (no quota changes hands).
	bets := map[string]int{
		gameWagerKey("u1", "claude"): 10,
		gameWagerKey("u2", "claude"): 10,
	}
	s.settleMatch(
		[]string{gameWagerKey("u1", "claude"), gameWagerKey("u2", "claude")},
		nil,
		bets,
	)
	if got := s.effectiveUsed("u1", "claude"); got != 0 {
		t.Fatalf("u1 effective used after draw = %d, want 0", got)
	}
	if got := s.effectiveUsed("u2", "claude"); got != 0 {
		t.Fatalf("u2 effective used after draw = %d, want 0", got)
	}
	if f := gameWager.frozenAmount(cfg, "u1", "claude"); f != 0 {
		t.Fatalf("u1 still frozen %d after draw, want 0", f)
	}
	if f := gameWager.frozenAmount(cfg, "u2", "claude"); f != 0 {
		t.Fatalf("u2 still frozen %d after draw, want 0", f)
	}
}

func TestWagerPersistsAcrossReload(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}
	if _, err := s.freezeBet("u1", "gemini", 15); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	bets := map[string]int{gameWagerKey("u1", "gemini"): 15}
	s.settleMatch([]string{gameWagerKey("u1", "gemini")}, nil, bets) // no losers -> refund
	// flush now
	gameWager.mu.Lock()
	gameWager.flushLocked(cfg)
	gameWager.mu.Unlock()

	// Simulate restart: reset the store and reload from disk.
	gameWager.mu.Lock()
	gameWager.frozen = nil
	gameWager.frozenAt = nil
	gameWager.adjust = nil
	gameWager.stats = nil
	gameWager.dirty = false
	gameWager.pathSet = false
	gameWager.mu.Unlock()

	if got := gameWager.frozenAmount(cfg, "u1", "gemini"); got != 0 {
		t.Fatalf("frozen after reload = %d, want 0", got)
	}
	if got := s.effectiveUsed("u1", "gemini"); got != 0 {
		t.Fatalf("effective used after reload = %d, want 0 (refund)", got)
	}
	gameWager.mu.Lock()
	p := gameWager.path
	gameWager.mu.Unlock()
	_ = os.Remove(p)
}

// TestStaleFrozenAutoReleased verifies the TTL sweeper frees a frozen bet that
// has outlived gameWagerFrozenTTL, so a crash can't permanently eat quota.
func TestStaleFrozenAutoReleased(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}
	if _, err := s.freezeBet("u1", "gemini", 20); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if rem := s.gameRemainingForBet("u1", "gemini"); rem != 10 {
		t.Fatalf("gemini remaining after freeze = %d, want 10", rem)
	}
	// Age the frozen bet past the TTL.
	gameWager.mu.Lock()
	key := gameWagerKey("u1", "gemini")
	gameWager.frozenAt[key] = time.Now().Unix() - int64(gameWagerFrozenTTL.Seconds()) - 1
	gameWager.mu.Unlock()
	gameWager.mu.Lock()
	gameWager.reapStaleFrozenLocked(cfg)
	gameWager.mu.Unlock()
	if f := gameWager.frozenAmount(cfg, "u1", "gemini"); f != 0 {
		t.Fatalf("stale frozen not released: %d", f)
	}
	if rem := s.gameRemainingForBet("u1", "gemini"); rem != 30 {
		t.Fatalf("gemini remaining after stale release = %d, want 30", rem)
	}
}

// TestMissingTimestampReapedAsStale verifies a frozen entry persisted before
// the TTL existed (no frozen_at) is treated as stale and released immediately.
func TestMissingTimestampReapedAsStale(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}
	// Simulate an old file that only has "frozen", no "frozen_at".
	gameWager.mu.Lock()
	gameWager.frozen = map[string]int{gameWagerKey("u1", "gemini"): 5}
	gameWager.frozenAt = map[string]int64{}
	gameWager.mu.Unlock()
	gameWager.mu.Lock()
	gameWager.reapStaleFrozenLocked(cfg)
	gameWager.mu.Unlock()
	if f := gameWager.frozenAmount(cfg, "u1", "gemini"); f != 0 {
		t.Fatalf("old-format frozen not reaped: %d", f)
	}
	_ = s
}

// TestWinnerWithZeroUsageExceedsBudget verifies that when a user with 0 calls
// wins a match, their remaining quota correctly increases above their base budget
// rather than being clamped to 0.
func TestWinnerWithZeroUsageExceedsBudget(t *testing.T) {
	cfg := testWagerConfig(t)
	s := &Server{cfg: cfg}

	// u1 bets 10, u2 bets 10. Base budget for both is 30.
	if _, err := s.freezeBet("u1", "gemini", 10); err != nil {
		t.Fatalf("freeze u1: %v", err)
	}
	if _, err := s.freezeBet("u2", "gemini", 10); err != nil {
		t.Fatalf("freeze u2: %v", err)
	}

	// u1 wins, u2 loses. Loser pool 10, rake 10% -> winner gains 9.
	bets := map[string]int{
		gameWagerKey("u1", "gemini"): 10,
		gameWagerKey("u2", "gemini"): 10,
	}
	s.settleMatch([]string{gameWagerKey("u1", "gemini")}, []string{gameWagerKey("u2", "gemini")}, bets)

	// u1 had 0 usage, so effectiveUsed must be -9.
	if got := s.effectiveUsed("u1", "gemini"); got != -9 {
		t.Fatalf("winner effective used = %d, want -9", got)
	}
	// u1's remaining bettable quota must be 30 - (-9) = 39.
	if rem := s.gameRemainingForBet("u1", "gemini"); rem != 39 {
		t.Fatalf("winner remaining = %d, want 39", rem)
	}
}
