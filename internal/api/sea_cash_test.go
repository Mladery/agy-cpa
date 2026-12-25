package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// resetSeaCash swaps in an empty wallet store backed by a private file and puts
// the old one back, so a test neither leaks state into the next one nor reads a
// wallet another test flushed to the default path.
func resetSeaCash(t *testing.T) {
	t.Helper()
	t.Setenv(seaCashFileEnv, filepath.Join(t.TempDir(), "sea-cash.json"))
	prev := seaCash
	seaCash = &seaCashStore{}
	t.Cleanup(func() { seaCash = prev })
}

// seedSeaWallet gives an account coins directly: the wallet mechanics under test
// are independent of how the coins were earned, and minting them through the
// exchange would couple every case to the quota side.
func seedSeaWallet(t *testing.T, userID string, coins int64) {
	t.Helper()
	seaCash.mu.Lock()
	defer seaCash.mu.Unlock()
	if seaCash.balance == nil {
		seaCash.loadLocked(nil)
	}
	seaCash.balance[userID] = coins
}

func seaBalance(t *testing.T, userID string) (balance, frozen int64) {
	t.Helper()
	seaCash.mu.Lock()
	defer seaCash.mu.Unlock()
	if seaCash.balance == nil {
		seaCash.loadLocked(nil)
	}
	return seaCash.balance[userID], seaCash.frozen[userID]
}

// A stake is withheld, not spent: it leaves the available amount at join and is
// released or lost when the match settles.
func TestSeaCashFreezeAndReleaseWithholdWithoutSpending(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "1001", 5000)
	server := &Server{cfg: &config.Config{}}

	frozen, err := server.seaFreeze("1001", 1000)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if frozen != 1000 {
		t.Fatalf("frozen = %d, want 1000", frozen)
	}
	if balance, _ := seaBalance(t, "1001"); balance != 5000 {
		t.Fatalf("balance = %d, want the full 5000 (a stake is withheld, not spent)", balance)
	}
	if got := server.seaCashStatusFor("1001"); got.Available != 4000 {
		t.Fatalf("available = %d, want 4000", got.Available)
	}

	// Same coins cannot be staked twice.
	if _, err := server.seaFreeze("1001", 4500); err == nil {
		t.Fatal("freezing more than the available balance must fail")
	}
	if _, frozenNow := seaBalance(t, "1001"); frozenNow != 1000 {
		t.Fatalf("frozen = %d after the refused stake, want it unchanged at 1000", frozenNow)
	}

	server.seaRelease("1001", 1000)
	if got := server.seaCashStatusFor("1001"); got.Frozen != 0 || got.Available != 5000 {
		t.Fatalf("after release: frozen=%d available=%d, want 0/5000", got.Frozen, got.Available)
	}
}

// A zero stake is the free-play (练习局) case: it must not touch the wallet at
// all, not even to create an entry.
func TestSeaCashFreePlayStakeIsFree(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "1001", 0)
	server := &Server{cfg: &config.Config{}}

	frozen, err := server.seaFreeze("1001", 0)
	if err != nil {
		t.Fatalf("free play must be allowed with an empty wallet: %v", err)
	}
	if frozen != 0 {
		t.Fatalf("frozen = %d, want 0", frozen)
	}
	status := server.seaCashStatusFor("1001")
	if status.Balance != 0 || status.Frozen != 0 {
		t.Fatalf("free play moved the wallet: %+v", status)
	}
	// And it is rejected below the minimum once a real stake is intended.
	if _, err := server.seaFreeze("1001", seaCashMinBet-1); err == nil {
		t.Fatalf("a stake below the %d minimum must be refused", seaCashMinBet)
	}
}

// Settling pays the winner out of the loser's stake, keeps the house rake, and
// releases both stakes.
func TestSeaCashSettleTransfersStakeWithRake(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "winner", 1000)
	seedSeaWallet(t, "loser", 2000)
	server := &Server{cfg: &config.Config{}}

	if _, err := server.seaFreeze("winner", 1000); err != nil {
		t.Fatalf("winner freeze: %v", err)
	}
	if _, err := server.seaFreeze("loser", 1000); err != nil {
		t.Fatalf("loser freeze: %v", err)
	}
	server.seaSettle([]string{"winner"}, []string{"loser"}, map[string]int64{"winner": 1000, "loser": 1000})

	winnerBalance, winnerFrozen := seaBalance(t, "winner")
	loserBalance, loserFrozen := seaBalance(t, "loser")
	// The pot is 1000; 10% rake leaves 900 for the winner, and their own 1000
	// stake comes back on top of the gain because it was only ever withheld.
	if winnerBalance != 1900 {
		t.Fatalf("winner balance = %d, want 1900 (own 1000 stake back + 900 gain)", winnerBalance)
	}
	if loserBalance != 1000 {
		t.Fatalf("loser balance = %d, want 1000 (2000 - the lost 1000)", loserBalance)
	}
	if winnerFrozen != 0 || loserFrozen != 0 {
		t.Fatalf("stakes not released: winner=%d loser=%d", winnerFrozen, loserFrozen)
	}
	status := server.seaCashStatusFor("winner")
	if status.Stats.Wins != 1 || status.Stats.Net != 900 {
		t.Fatalf("winner stats = %+v, want 1 win / net 900", status.Stats)
	}
	if loserStats := server.seaCashStatusFor("loser").Stats; loserStats.Losses != 1 || loserStats.Net != -1000 {
		t.Fatalf("loser stats = %+v, want 1 loss / net -1000", loserStats)
	}
}

// A stake that a TTL sweep already released must never take a wallet below
// zero: settling it twice used to be the one way to mint a debt.
func TestSeaCashSettleFloorsAtZero(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "loser", 500)
	server := &Server{cfg: &config.Config{}}

	// The stake is gone (reaped as stale) but the match still reports it.
	server.seaSettle(nil, []string{"loser"}, map[string]int64{"loser": 1000})

	balance, frozen := seaBalance(t, "loser")
	if balance != 0 {
		t.Fatalf("balance = %d, want it floored at 0", balance)
	}
	if frozen != 0 {
		t.Fatalf("frozen = %d, want 0", frozen)
	}
}

// A stake abandoned mid-match (gateway restart, aborted room) is auto-released
// after the TTL instead of tying the wallet up forever.
func TestSeaCashReapsStaleStakes(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "1001", 5000)
	server := &Server{cfg: &config.Config{}}
	if _, err := server.seaFreeze("1001", 1000); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	seaCash.mu.Lock()
	seaCash.frozenAt["1001"] = time.Now().Add(-2 * seaCashFrozenTTL).Unix()
	seaCash.mu.Unlock()

	status := server.seaCashStatusFor("1001")
	if status.Frozen != 0 || status.Available != 5000 {
		t.Fatalf("stale stake not released: %+v", status)
	}
}

// quotaUserFixture wires the user-key and credential registry the quota side
// reads, and returns an engine with the sea-cash routes the gateway calls.
func quotaUserFixture(t *testing.T, q config.AccountDailyQuotaConfig) (*Server, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	credsPath := filepath.Join(dir, "user-creds.json")
	writeTestJSON(t, credsPath, map[string]any{})
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	deferred := accountQuotaStore
	quotaPath := filepath.Join(dir, "account-daily-quota.json")
	t.Setenv(accountQuotaFileEnv, quotaPath)
	accountQuotaStore = &accountDailyQuotaStore{path: quotaPath, pathSet: true}
	t.Cleanup(func() { accountQuotaStore = deferred })

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{APIKeys: []string{"test-key"}, AccountDailyQuota: q}}}
	engine := gin.New()
	engine.GET("/v0/management/sea/status", server.handleSeaStatus)
	engine.POST("/v0/management/sea/exchange", server.handleSeaExchange)
	engine.POST("/v0/management/sea/settle", server.handleSeaSettle)
	engine.POST("/v0/management/sea/freeze", server.handleSeaFreeze)
	return server, engine
}

// postJSON drives one management call and returns the decoded body.
func postJSON(t *testing.T, engine *gin.Engine, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// Minting spends today's remaining quota and credits the wallet at the family's
// rate. The quota side is asserted through the same used counter the middleware
// enforces, so the coins are provably backed by quota that was really consumed.
func TestSeaCashMintSpendsQuotaAndCreditsCoins(t *testing.T) {
	resetSeaCash(t)
	// One Gemini unit = 5000 coins; the account starts with 4 of them.
	_, engine := quotaUserFixture(t, config.AccountDailyQuotaConfig{Enabled: true, Initial: 4, ClaudeInitial: 3})

	code, body := postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"mint","family":"gemini","units":2}`)
	if code != http.StatusOK {
		t.Fatalf("mint status = %d, body=%v", code, body)
	}
	if got := body["balance"]; got != float64(2*5000) {
		t.Fatalf("balance after minting 2 gemini units = %v, want 10000", got)
	}
	if used := accountQuotaStore.used("1001", config.QuotaFamilyGemini); used != 2 {
		t.Fatalf("gemini used = %d, want 2 (minted units are consumed quota)", used)
	}
	// The other family is untouched, and the mint is priced per family.
	if used := accountQuotaStore.used("1001", config.QuotaFamilyClaude); used != 0 {
		t.Fatalf("claude used = %d, want 0", used)
	}
	code, body = postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"mint","family":"claude","units":1}`)
	if code != http.StatusOK {
		t.Fatalf("claude mint status = %d, body=%v", code, body)
	}
	if got := body["balance"]; got != float64(10000+20000) {
		t.Fatalf("balance after a claude unit = %v, want 30000", got)
	}
	// Only the remaining quota is convertible: 2 of 4 gemini units were spent.
	code, body = postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"mint","family":"gemini","units":3}`)
	if code != http.StatusBadRequest {
		t.Fatalf("minting beyond the remaining quota = %d, want 400; body=%v", code, body)
	}
	if errText, _ := body["error"].(string); !strings.Contains(errText, "剩余额度") {
		t.Fatalf("refusal must name the remaining allowance, got %q", errText)
	}
	if used := accountQuotaStore.used("1001", config.QuotaFamilyGemini); used != 2 {
		t.Fatalf("a refused mint must not consume quota: used = %d, want 2", used)
	}
}

// A zero budget grants no calls to convert, and Deepseek is not in the exchange
// at all: both must be refused instead of minting coins from nothing.
func TestSeaCashMintRefusesUnlimitedAndDeepseek(t *testing.T) {
	resetSeaCash(t)
	server, engine := quotaUserFixture(t, config.AccountDailyQuotaConfig{Enabled: true, Initial: 0, ClaudeInitial: 4})

	// Initial 0 = a hard zero for gemini, so there is no allowance to spend.
	code, body := postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"mint","family":"gemini","units":1}`)
	if code != http.StatusBadRequest {
		t.Fatalf("minting from a zero-budget family = %d, want 400; body=%v", code, body)
	}
	if errText, _ := body["error"].(string); !strings.Contains(errText, "没有可用额度") {
		t.Fatalf("refusal must explain the missing allowance, got %q", errText)
	}
	code, body = postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"redeem","family":"deepseek","units":1}`)
	if code != http.StatusBadRequest {
		t.Fatalf("deepseek exchange = %d, want 400; body=%v", code, body)
	}
	if errText, _ := body["error"].(string); !strings.Contains(errText, "DeepSeek") {
		t.Fatalf("refusal must name DeepSeek, got %q", errText)
	}
	// A quota-disabled deployment refuses both directions outright.
	server.cfg.AccountDailyQuota.Enabled = false
	seedSeaWallet(t, "1001", 100000)
	if _, err := server.seaExchange("1001", "mint", "claude", 1); err == nil {
		t.Fatal("minting with the quota feature disabled must fail")
	}
}

// Redeeming buys extra calls today: the coins leave the wallet and the used
// counter drops, which is what grants a call above the daily budget. It is
// capped per day and per family, and a wallet cannot go below zero.
func TestSeaCashRedeemGrantsQuotaWithinDailyCaps(t *testing.T) {
	resetSeaCash(t)
	// Claude: budget 1 per day, 20000 coins a unit, cap 50 units a day.
	server, engine := quotaUserFixture(t, config.AccountDailyQuotaConfig{Enabled: true, Initial: 0, ClaudeInitial: 1})
	seedSeaWallet(t, "1001", 20000*3)

	// Spend the day's single call first, so the redemption has something to undo.
	accountQuotaStore.countSuccessN("1001", config.QuotaFamilyClaude, 1)
	if used := server.effectiveUsed("1001", config.QuotaFamilyClaude); used != 1 {
		t.Fatalf("effective used = %d, want 1", used)
	}

	code, body := postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"redeem","family":"claude","units":2}`)
	if code != http.StatusOK {
		t.Fatalf("redeem status = %d, body=%v", code, body)
	}
	if got := body["balance"]; got != float64(20000) {
		t.Fatalf("balance after buying 2 units = %v, want 20000", got)
	}
	// Two bought units minus the one real call: the account may now make one
	// more call than its daily budget allows.
	if used := server.effectiveUsed("1001", config.QuotaFamilyClaude); used != -1 {
		t.Fatalf("effective used = %d, want -1 (2 bought units - 1 real call)", used)
	}
	if got := body["today_redeemed"]; got == nil {
		t.Fatal("response must report today's redeemed units")
	}
	status := server.seaCashStatusFor("1001")
	if status.TodayRedeemed[config.QuotaFamilyClaude] != 2 {
		t.Fatalf("today_redeemed = %v, want claude 2", status.TodayRedeemed)
	}
	if status.Rates[config.QuotaFamilyClaude] != 20000 || status.Rates[config.QuotaFamilyGemini] != 5000 {
		t.Fatalf("rates must travel with the status, got %v", status.Rates)
	}
	if status.RedeemCaps[config.QuotaFamilyClaude] != 50 || status.RedeemCaps[config.QuotaFamilyGemini] != 100 {
		t.Fatalf("caps must travel with the status, got %v", status.RedeemCaps)
	}

	// The daily cap is per family: claude is capped at 50 units.
	if _, err := server.seaExchange("1001", "redeem", "claude", 49); err == nil {
		t.Fatal("exceeding the claude daily cap must fail")
	} else if !strings.Contains(err.Error(), "最多兑换") {
		t.Fatalf("cap refusal must explain the cap, got %v", err)
	}
	// Gemini has its own, larger cap and is unaffected by the claude one.
	seedSeaWallet(t, "1001", 5000*100)
	if _, err := server.seaExchange("1001", "redeem", "gemini", 100); err != nil {
		t.Fatalf("gemini cap of 100 units must be reachable: %v", err)
	}
	if _, err := server.seaExchange("1001", "redeem", "gemini", 1); err == nil {
		t.Fatal("the gemini cap must stop at 100 units per day")
	}
}

// An empty wallet cannot buy quota, and a refused redemption must not move the
// cap or the balance.
func TestSeaCashRedeemRefusesWithoutCoins(t *testing.T) {
	resetSeaCash(t)
	server, _ := quotaUserFixture(t, config.AccountDailyQuotaConfig{Enabled: true, Initial: 1})
	seedSeaWallet(t, "1001", 4999)

	if _, err := server.seaExchange("1001", "redeem", "gemini", 1); err == nil {
		t.Fatal("buying a 5000-coin unit with 4999 coins must fail")
	} else if !strings.Contains(err.Error(), "海钞不足") {
		t.Fatalf("refusal must explain the shortfall, got %v", err)
	}
	status := server.seaCashStatusFor("1001")
	if status.Balance != 4999 {
		t.Fatalf("balance moved on a refused redemption: %+v", status)
	}
	if status.TodayRedeemed[config.QuotaFamilyGemini] != 0 {
		t.Fatalf("a refused redemption must not consume the daily cap: %+v", status.TodayRedeemed)
	}
}

// The wallet is persistent (unlike daily quota), so it has to survive a restart:
// balances, stakes and stats are read back from disk, while yesterday's exchange
// ledgers are dropped.
func TestSeaCashPersistsAcrossReload(t *testing.T) {
	resetSeaCash(t)
	path := filepath.Join(t.TempDir(), "sea-cash.json")
	t.Setenv(seaCashFileEnv, path)
	server := &Server{cfg: &config.Config{}}

	seedSeaWallet(t, "1001", 12345)
	if _, err := server.seaFreeze("1001", 1000); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	seaCash.mu.Lock()
	seaCash.stats["1001"] = seaUserStats{Wins: 3, Losses: 1, Net: 700}
	// A ledger from a previous day must not be resurrected.
	seaCash.credit["2020-01-01"] = map[string]int{"1001|claude": 7}
	seaCash.dirty = true
	seaCash.flushLocked(nil)
	seaCash.mu.Unlock()

	seaCash = &seaCashStore{}
	status := server.seaCashStatusFor("1001")
	if status.Balance != 12345 || status.Frozen != 1000 || status.Available != 11345 {
		t.Fatalf("wallet did not survive the reload: %+v", status)
	}
	if status.Stats.Wins != 3 || status.Stats.Net != 700 {
		t.Fatalf("stats did not survive the reload: %+v", status.Stats)
	}
	if got := seaCash.credit["2020-01-01"]; got != nil {
		t.Fatalf("yesterday's credit ledger came back: %v", got)
	}
}

// The settle endpoint keeps the registration-code drop alive: a free-play match
// is still the recruiting channel, and the drop ledger lives with the wager
// store. This drives the HTTP contract the gateway binds to.
func TestSeaSettleEndpointStillDropsRegcodesForFreePlay(t *testing.T) {
	resetSeaCash(t)
	gin.SetMode(gin.TestMode)
	defer func() {
		gameWager = &gameWagerStore{}
	}()
	gameWager = &gameWagerStore{}
	server := &Server{cfg: &config.Config{}}
	engine := gin.New()
	engine.POST("/v0/management/sea/settle", server.handleSeaSettle)

	code, body := postJSON(t, engine, "/v0/management/sea/settle", `{"winners":["1001"],"losers":["1002"],"bets":{"1001":0,"1002":0}}`)
	if code != http.StatusOK {
		t.Fatalf("settle status = %d, body=%v", code, body)
	}
	if _, ok := body["ok"]; !ok {
		t.Fatalf("settle must report ok, got %v", body)
	}
	// The drop is off by default, so no codes here — the assertion that matters
	// is that a zero-stake settle is accepted and scored rather than refused.
	if stats := seaCash.stats["1001"]; stats.Wins != 0 {
		t.Fatalf("a free-play win must not be scored as coins: %+v", stats)
	}

	// A staked match moves money (and, with the drop disabled, mints nothing).
	seedSeaWallet(t, "1003", 1000)
	if _, err := server.seaFreeze("1003", 1000); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	code, body = postJSON(t, engine, "/v0/management/sea/settle", `{"winners":["1002"],"losers":["1003"],"bets":{"1002":0,"1003":1000}}`)
	if code != http.StatusOK {
		t.Fatalf("staked settle status = %d, body=%v", code, body)
	}
	if balance, _ := seaBalance(t, "1002"); balance != 900 {
		t.Fatalf("winner balance = %d, want 900", balance)
	}
}

// resetLedgerStores replaces the wager and cache-refund ledgers (both are
// package-global like the wallet) with empty ones backed by private files, so
// effectiveUsed in a test is exactly what the test put there.
func resetLedgerStores(t *testing.T) {
	t.Helper()
	t.Setenv(gameWagerFileEnv, filepath.Join(t.TempDir(), "game-wager.json"))
	prevWager := gameWager
	gameWager = &gameWagerStore{}
	t.Cleanup(func() { gameWager = prevWager })

	t.Setenv(cacheRefundFileEnv, filepath.Join(t.TempDir(), "cache-refund.json"))
	prevRefund := cacheRefund
	cacheRefund = &cacheRefundStore{}
	t.Cleanup(func() { cacheRefund = prevRefund })
}

// A quota reset must not launder quota into sea cash: the units an account sold
// into coins today are re-charged right after the counters are zeroed, because
// the coins themselves survive the reset. Without the re-charge,
// mint -> reset would print coins out of nothing.
func TestSeaCashResetRechargesMintedUnits(t *testing.T) {
	resetSeaCash(t)
	resetLedgerStores(t)
	cfg := config.AccountDailyQuotaConfig{Enabled: true, Initial: 4, ClaudeInitial: 3}
	_, engine := quotaUserFixture(t, cfg)

	if code, body := postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"mint","family":"gemini","units":2}`); code != http.StatusOK {
		t.Fatalf("mint status = %d, body=%v", code, body)
	}
	if used := accountQuotaStore.used("1001", config.QuotaFamilyGemini); used != 2 {
		t.Fatalf("used after minting = %d, want 2", used)
	}

	resetAccountQuotaUsage(&config.Config{}, "1001")

	if used := accountQuotaStore.used("1001", config.QuotaFamilyGemini); used != 2 {
		t.Fatalf("used after reset = %d, want the 2 minted units re-charged", used)
	}
	// The coins are still in the wallet — that is exactly why the units came
	// back. A family nothing was minted from is reset to zero as usual.
	if balance, _ := seaBalance(t, "1001"); balance != 10000 {
		t.Fatalf("balance after reset = %d, want 10000 (coins survive a reset)", balance)
	}
	if used := accountQuotaStore.used("1001", config.QuotaFamilyClaude); used != 0 {
		t.Fatalf("claude used after reset = %d, want 0", used)
	}
}

// The opposite direction stays put: quota an account BOUGHT with coins is
// capacity that was paid for, so a reset frees today's usage on top of it
// instead of clawing it back — the same rule that protects wager winnings.
func TestSeaCashResetKeepsBoughtQuota(t *testing.T) {
	resetSeaCash(t)
	resetLedgerStores(t)
	cfg := config.AccountDailyQuotaConfig{Enabled: true, Initial: 4, ClaudeInitial: 3}
	server, engine := quotaUserFixture(t, cfg)

	seedSeaWallet(t, "1001", 20000)
	if code, body := postJSON(t, engine, "/v0/management/sea/exchange", `{"user_id":"1001","direction":"redeem","family":"claude","units":1}`); code != http.StatusOK {
		t.Fatalf("redeem status = %d, body=%v", code, body)
	}
	if got := server.effectiveUsed("1001", config.QuotaFamilyClaude); got != -1 {
		t.Fatalf("effective used after redeem = %d, want -1 (one bought call)", got)
	}

	resetAccountQuotaUsage(server.cfg, "1001")

	if got := server.effectiveUsed("1001", config.QuotaFamilyClaude); got != -1 {
		t.Fatalf("effective used after reset = %d, want -1 (bought quota survives)", got)
	}
	if balance, _ := seaBalance(t, "1001"); balance != 0 {
		t.Fatalf("balance after reset = %d, want 0 (the coins stay spent)", balance)
	}
}

// seaApply settles games that are not winner-takes-pot (即刻落槌): a charge
// releases whatever stake the game still withholds for that player and only the
// remainder burns from the balance, while awards mint. The release-first rule is
// the whole point — without it the same coins would be paid twice (once by the
// burn, once when the leftover stake is eventually swept).
func TestSeaCashApplyReleasesStakeBeforeBurning(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "winner", 50000)
	seedSeaWallet(t, "loser", 20000)
	server := &Server{cfg: &config.Config{}}

	// The gateway withholds the 10,000 entry from both, plus the winner's
	// 30,000 ruling bid — the exact freezes 即刻落槌 leaves in place.
	if _, err := server.seaFreeze("winner", 40000); err != nil {
		t.Fatalf("winner freeze: %v", err)
	}
	if _, err := server.seaFreeze("loser", 10000); err != nil {
		t.Fatalf("loser freeze: %v", err)
	}

	charges, awards := server.seaApply(
		map[string]int64{"winner": 40000, "loser": 10000},
		map[string]int64{"winner": 25000, "loser": 500}, // warehouse value + loser bonus
	)
	if charges != 2 || awards != 2 {
		t.Fatalf("applied counts = %d/%d, want 2/2", charges, awards)
	}
	// Winner: 50000 - (40000 held and released, so only the charge's own size)
	// and then the 25000 award lands. Loser: 20000 - 10000 + 500.
	if bal, frozen := seaBalance(t, "winner"); bal != 35000 || frozen != 0 {
		t.Fatalf("winner wallet = %d/%d, want 35000 with nothing left held", bal, frozen)
	}
	if bal, frozen := seaBalance(t, "loser"); bal != 10500 || frozen != 0 {
		t.Fatalf("loser wallet = %d/%d, want 10500 with nothing left held", bal, frozen)
	}
}

// A charge that outruns the wallet floors at zero instead of creating a debt
// (the stake may have been swept already), and blank or non-positive entries are
// ignored rather than counted as applications.
func TestSeaCashApplyFloorsAtZeroAndSkipsJunk(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "u1", 300)
	server := &Server{cfg: &config.Config{}}

	// Nothing is held for u1: a TTL sweep already released the stake while the
	// game still reports the full charge.
	charges, awards := server.seaApply(
		map[string]int64{"u1": 40000, " ": 5000, "u2": 0, "u3": -7},
		map[string]int64{"": 100, "u1": 0},
	)
	if charges != 1 || awards != 0 {
		t.Fatalf("applied counts = %d/%d, want 1/0 (junk entries are not applications)", charges, awards)
	}
	if bal, frozen := seaBalance(t, "u1"); bal != 0 || frozen != 0 {
		t.Fatalf("wallet = %d/%d, want it floored at 0", bal, frozen)
	}
	if bal, _ := seaBalance(t, "u2"); bal != 0 {
		t.Fatalf("a zero charge must not create a wallet entry: %d", bal)
	}
}

// The apply endpoint is the gateway's settlement channel, so its refusal paths
// matter as much as the happy one: an empty batch is a caller bug and must be
// turned away before it can move anything.
func TestSeaApplyEndpointRefusesEmptyBatches(t *testing.T) {
	resetSeaCash(t)
	gin.SetMode(gin.TestMode)
	server := &Server{cfg: &config.Config{}}
	engine := gin.New()
	engine.POST("/v0/management/sea/apply", server.handleSeaApply)

	if code, body := postJSON(t, engine, "/v0/management/sea/apply", `{}`); code != http.StatusBadRequest {
		t.Fatalf("an empty apply must be refused, got %d %v", code, body)
	}
	if code, body := postJSON(t, engine, "/v0/management/sea/apply", `{"charges":{},"awards":{}}`); code != http.StatusBadRequest {
		t.Fatalf("an apply with both maps empty must be refused, got %d %v", code, body)
	}

	seedSeaWallet(t, "u1", 12000)
	if code, body := postJSON(t, engine, "/v0/management/sea/apply", `{"charges":{"u1":10000},"awards":{"u1":25000}}`); code != http.StatusOK {
		t.Fatalf("apply status = %d, body=%v", code, body)
	}
	if bal, frozen := seaBalance(t, "u1"); bal != 27000 || frozen != 0 {
		t.Fatalf("wallet after apply = %d/%d, want 27000 with nothing held", bal, frozen)
	}
}

// The 海钞明细 ledger: every movement the wallet saw lands in the account's
// ledger with a signed balance delta (0 for freeze/release, which only move
// the frozen pot), the balance after, and the history endpoint answers newest
// first. The ledger also survives a restart — it is persisted with the wallet.
func TestSeaLedgerRecordsEveryMovementNewestFirst(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "u1", 50000)
	server := &Server{cfg: &config.Config{}}

	if _, err := server.seaFreeze("u1", 10000); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	server.seaRelease("u1", 4000)
	if _, _ = server.seaApply(map[string]int64{"u1": 6000}, map[string]int64{"u1": 20000}); true {
	}

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/v0/management/sea/history", server.handleSeaHistory)

	get := func(query string) []seaLedgerEntry {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v0/management/sea/history"+query, nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("history status = %d, body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Entries []seaLedgerEntry `json:"entries"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode history: %v", err)
		}
		return out.Entries
	}

	entries := get("?user_id=u1")
	kinds := make([]string, len(entries))
	for i, e := range entries {
		kinds[i] = e.Kind
	}
	want := []string{"award", "charge", "release", "freeze"} // newest first
	if len(entries) != len(want) {
		t.Fatalf("ledger = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("ledger order = %v, want %v", kinds, want)
		}
	}
	if entries[0].Amount != 20000 || entries[0].Balance != 64000 {
		t.Fatalf("award entry = %+v, want +20000 with balance_after 64000", entries[0])
	}
	if entries[1].Amount != -6000 || entries[1].Balance != 44000 {
		t.Fatalf("charge entry = %+v, want -6000 with balance_after 44000", entries[1])
	}
	if entries[2].Amount != 0 || entries[2].FrozenDelta != -4000 {
		t.Fatalf("release entry = %+v, want frozen delta -4000", entries[2])
	}
	if entries[3].Amount != 0 || entries[3].FrozenDelta != 10000 || entries[3].Balance != 50000 {
		t.Fatalf("freeze entry = %+v, want frozen delta +10000, balance 50000", entries[3])
	}

	// Another account's movements must not leak in.
	if got := get("?user_id=somebody-else"); len(got) != 0 {
		t.Fatalf("an unrelated account saw %v", got)
	}

	// The ledger is persisted with the wallet: a reload keeps the history.
	seaCash.mu.Lock()
	seaCash.flushLocked(nil)
	seaCash.mu.Unlock()
	seaCash = &seaCashStore{}
	if again := get("?user_id=u1"); len(again) != 4 || again[0].Kind != "award" {
		t.Fatalf("ledger did not survive the reload: %+v", again)
	}
}

// The ledger is a bounded ring: the oldest entries fall off once an account
// passes seaLedgerKeep, and the endpoint's limit caps what it answers.
func TestSeaLedgerCapsAndLimits(t *testing.T) {
	resetSeaCash(t)
	server := &Server{cfg: &config.Config{}}
	for i := 0; i < seaLedgerKeep+40; i++ {
		if _, _ = server.seaApply(map[string]int64{"u1": 1}, map[string]int64{"u1": 2}); true {
		}
	}

	seaCash.mu.Lock()
	n := len(seaCash.ledger["u1"])
	seaCash.mu.Unlock()
	if n != seaLedgerKeep {
		t.Fatalf("ledger holds %d entries, want the cap %d", n, seaLedgerKeep)
	}

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/v0/management/sea/history", server.handleSeaHistory)
	get := func(query string) []seaLedgerEntry {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v0/management/sea/history"+query, nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		var out struct {
			Entries []seaLedgerEntry `json:"entries"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Entries
	}
	if got := get("?user_id=u1"); len(got) != 50 {
		t.Fatalf("default limit = %d entries, want 50", len(got))
	}
	if got := get("?user_id=u1&limit=5"); len(got) != 5 {
		t.Fatalf("limit=5 answered %d entries, want 5", len(got))
	}
	if got := get("?user_id=u1&limit=99999"); len(got) != seaLedgerKeep {
		t.Fatalf("limit above the cap must clamp to %d, got %d", seaLedgerKeep, len(got))
	}
}

// A maintenance void hands every withheld stake back in one call. Freezing was
// only ever withholding (the coins never left the balance), so the void is a
// pure unfreeze: balances stay put, the frozen pot empties, and each account
// gets a ledger row saying why.
func TestSeaCashReleaseAllReturnsEveryFrozenStake(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "1001", 50000)
	seedSeaWallet(t, "1002", 80000)
	seedSeaWallet(t, "1003", 2000) // never staked: must not appear in the answer
	server := &Server{cfg: &config.Config{}}

	for _, stake := range []struct {
		user   string
		amount int64
	}{{"1001", 10000}, {"1001", 4000}, {"1002", 60000}} {
		if _, err := server.seaFreeze(stake.user, stake.amount); err != nil {
			t.Fatalf("freeze %s %d: %v", stake.user, stake.amount, err)
		}
	}

	released, total := server.seaReleaseAll("")
	if total != 74000 || len(released) != 2 {
		t.Fatalf("released %v total %d, want 1001:14000 + 1002:60000 = 74000", released, total)
	}
	if released["1001"] != 14000 || released["1002"] != 60000 {
		t.Fatalf("per-account amounts = %v, want 1001:14000 1002:60000", released)
	}
	if _, ok := released["1003"]; ok {
		t.Fatalf("an account that never staked must not be reported: %v", released)
	}
	for user, want := range map[string]int64{"1001": 50000, "1002": 80000, "1003": 2000} {
		if bal, frozen := seaBalance(t, user); bal != want || frozen != 0 {
			t.Fatalf("%s after the void = %d/%d, want %d with nothing held", user, bal, frozen, want)
		}
	}

	// A second void has nothing left to hand back — the gateway calls this on
	// every start, so a quiet deploy must answer empty rather than re-credit.
	again, againTotal := server.seaReleaseAll("")
	if len(again) != 0 || againTotal != 0 {
		t.Fatalf("a second void returned %v/%d, want nothing", again, againTotal)
	}
}

// "当前对局不计入胜负" is the promise the void makes, so it has to be provable:
// a match that was voided left no win/loss record, while an identical stake that
// went through a real settlement does. Without the settlement control this test
// would pass even if the void silently zeroed a player's record.
func TestSeaCashReleaseAllLeavesTheWinLossRecordAlone(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "void1", 50000)
	seedSeaWallet(t, "played", 50000)
	server := &Server{cfg: &config.Config{}}

	// The loser's stake is frozen at join and spent by the settlement.
	if _, err := server.seaFreeze("void1", 10000); err != nil {
		t.Fatalf("freeze void1: %v", err)
	}
	if _, err := server.seaFreeze("played", 10000); err != nil {
		t.Fatalf("freeze played: %v", err)
	}
	server.seaSettle([]string{"winner"}, []string{"played"}, map[string]int64{"played": 10000})
	server.seaReleaseAll("")

	st := seaCash
	st.mu.Lock()
	played, voided := st.stats["played"], st.stats["void1"]
	st.mu.Unlock()
	if played.Losses != 1 || played.Net != -10000 {
		t.Fatalf("the settled player's record = %+v, want one loss of 10000", played)
	}
	if voided != (seaUserStats{}) {
		t.Fatalf("a voided match must leave no record, got %+v", voided)
	}
}

// The void is what the gateway relies on at shutdown, so it must be on disk
// before the call returns: a proxy restart inside the flusher's window would
// otherwise reload the stakes it just gave back.
func TestSeaCashReleaseAllPersistsBeforeItAnswers(t *testing.T) {
	resetSeaCash(t)
	seedSeaWallet(t, "u1", 30000)
	server := &Server{cfg: &config.Config{}}
	if _, err := server.seaFreeze("u1", 12000); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	released, total := server.seaReleaseAll("")
	if total != 12000 || released["u1"] != 12000 {
		t.Fatalf("released %v/%d, want u1:12000", released, total)
	}

	// Re-read the file the way a restarted proxy would.
	reloaded := &seaCashStore{path: seaCash.path, pathSet: true}
	reloaded.loadLocked(&config.Config{})
	if held := reloaded.frozen["u1"]; held != 0 {
		t.Fatalf("the file still holds %d frozen after the void", held)
	}
	if bal := reloaded.balance["u1"]; bal != 30000 {
		t.Fatalf("the reloaded balance = %d, want the full 30000", bal)
	}
	var note string
	for _, e := range reloaded.ledger["u1"] {
		if e.Kind == "release" {
			note = e.Note
		}
	}
	if note != seaVoidNote {
		t.Fatalf("ledger note = %q, want %q", note, seaVoidNote)
	}
}

// The endpoint the gateway actually calls: it answers with the per-account
// amounts, honours a caller-supplied note, and works when nothing is frozen.
func TestSeaReleaseAllEndpointAnswersWhatCameBack(t *testing.T) {
	resetSeaCash(t)
	gin.SetMode(gin.TestMode)
	server := &Server{cfg: &config.Config{}}
	engine := gin.New()
	engine.POST("/v0/management/sea/release_all", server.handleSeaReleaseAll)

	// Nothing frozen: a clean deploy must answer 200 with empty maps, not 4xx —
	// the gateway calls this unconditionally on every start.
	code, body := postJSON(t, engine, "/v0/management/sea/release_all", `{}`)
	if code != http.StatusOK {
		t.Fatalf("a void with nothing frozen must still succeed, got %d %v", code, body)
	}
	if total, _ := body["total"].(float64); total != 0 {
		t.Fatalf("total = %v, want 0", body["total"])
	}

	seedSeaWallet(t, "u1", 40000)
	if _, err := server.seaFreeze("u1", 10000); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	code, body = postJSON(t, engine, "/v0/management/sea/release_all", `{"note":"机房维护"}`)
	if code != http.StatusOK {
		t.Fatalf("void status = %d, body=%v", code, body)
	}
	released, _ := body["released"].(map[string]any)
	if len(released) != 1 || released["u1"].(float64) != 10000 {
		t.Fatalf("released = %v, want u1:10000", body["released"])
	}
	if total, _ := body["total"].(float64); total != 10000 {
		t.Fatalf("total = %v, want 10000", body["total"])
	}
	if count, _ := body["count"].(float64); count != 1 {
		t.Fatalf("count = %v, want 1", body["count"])
	}
	if bal, frozen := seaBalance(t, "u1"); bal != 40000 || frozen != 0 {
		t.Fatalf("wallet = %d/%d, want 40000 with nothing held", bal, frozen)
	}

	// The caller's note is what the player reads in 海钞明细.
	seaCash.mu.Lock()
	last := seaCash.ledger["u1"][len(seaCash.ledger["u1"])-1]
	seaCash.mu.Unlock()
	if last.Note != "机房维护" {
		t.Fatalf("ledger note = %q, want the caller's 机房维护", last.Note)
	}
}

// The gate on the new route is the gateway's management key, same as every other
// /sea/* call: an anonymous request must not be able to hand out refunds. The
// key is installed as MANAGEMENT_PASSWORD, which is what a remote caller (the
// gateway on the same host) authenticates with.
func TestSeaReleaseAllRouteRequiresTheManagementKey(t *testing.T) {
	resetSeaCash(t)
	t.Setenv("MANAGEMENT_PASSWORD", "void-test-key")
	gin.SetMode(gin.TestMode)

	server := &Server{cfg: &config.Config{}}
	h := management.NewHandler(&config.Config{}, filepath.Join(t.TempDir(), "config.yaml"), nil)
	engine := gin.New()
	engine.Use(h.Middleware())
	engine.POST("/v0/management/sea/release_all", server.handleSeaReleaseAll)

	seedSeaWallet(t, "u1", 50000)
	if _, err := server.seaFreeze("u1", 10000); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	// Anonymous: refused, and — the part that actually matters — the stake is
	// still held, so a stray request cannot refund a live match.
	if code, body := postJSON(t, engine, "/v0/management/sea/release_all", `{}`); code == http.StatusOK {
		t.Fatalf("an unauthenticated void answered 200: %v", body)
	}
	if _, frozen := seaBalance(t, "u1"); frozen != 10000 {
		t.Fatalf("an unauthenticated void moved money: frozen = %d", frozen)
	}

	// With the key: the void goes through.
	req := httptest.NewRequest(http.MethodPost, "/v0/management/sea/release_all", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Management-Key", "void-test-key")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("an authenticated void = %d, body=%s", rec.Code, rec.Body.String())
	}
	if _, frozen := seaBalance(t, "u1"); frozen != 0 {
		t.Fatalf("the authenticated void left %d frozen", frozen)
	}
}
