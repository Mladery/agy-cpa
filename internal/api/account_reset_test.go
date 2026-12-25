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
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// resetQuotaTestSetup wires a clean daily-quota counter store (persisted to a
// temp file) plus a clean game-wager store, and returns the counters file path.
func resetQuotaTestSetup(t *testing.T) (*config.Config, string) {
	t.Helper()
	cfg := testWagerConfig(t)
	quotaPath := filepath.Join(t.TempDir(), "account-daily-quota.json")
	t.Setenv(accountQuotaFileEnv, quotaPath)

	accountQuotaStore = &accountDailyQuotaStore{path: quotaPath, pathSet: true}

	// Load the wager store so its maps exist before the test seeds them.
	gameWager.mu.Lock()
	if gameWager.frozen == nil {
		gameWager.loadLocked(cfg)
	}
	gameWager.mu.Unlock()
	return cfg, quotaPath
}

// TestResetAccountQuotaUsageZeroesOnlyThatUser is the core contract of a reset
// code: redeeming one frees the account's whole day across every family it uses,
// survives whatever holds the counters (memory + the persisted file) and leaves
// every other account untouched.
func TestResetAccountQuotaUsageZeroesOnlyThatUser(t *testing.T) {
	cfg, quotaPath := resetQuotaTestSetup(t)
	day := quotaDayKey(time.Now())

	// u1 used both families today, u2 only gemini.
	accountQuotaStore.countSuccessN("u1", "gemini", 7)
	accountQuotaStore.countSuccessN("u1", "claude", 3)
	accountQuotaStore.countSuccessN("u2", "gemini", 5)

	// u1 also lost quota at roulette (positive adjustment = consumed) and won
	// some later (negative adjustment = earned). Only the loss may be cleared.
	gameWager.mu.Lock()
	gameWager.adjust[day] = map[string]int{
		gameWagerKey("u1", "gemini"): 12, // lost -> consumed quota, cleared
		gameWagerKey("u1", "claude"): -4, // won -> must survive the reset
		gameWagerKey("u2", "gemini"): 9,  // another account: untouched
	}
	gameWager.dirty = true
	gameWager.flushLocked(cfg)
	gameWager.mu.Unlock()

	families := resetAccountQuotaUsage(cfg, "u1")
	if len(families) != 2 || families[0] != "claude" || families[1] != "gemini" {
		t.Fatalf("reset families = %v, want [claude gemini]", families)
	}

	// In memory: u1 is zero, u2 keeps its usage.
	if got := accountQuotaStore.used("u1", "gemini"); got != 0 {
		t.Fatalf("u1 gemini used = %d, want 0", got)
	}
	if got := accountQuotaStore.used("u1", "claude"); got != 0 {
		t.Fatalf("u1 claude used = %d, want 0", got)
	}
	if got := accountQuotaStore.used("u2", "gemini"); got != 5 {
		t.Fatalf("u2 gemini used = %d, want 5 (other users must be untouched)", got)
	}

	// The game ledger: the loss is gone, the winnings stay, u2 keeps its loss.
	if got := gameWager.usedAdjust(cfg, "u1", "gemini"); got != 0 {
		t.Fatalf("u1 gemini wager adjustment = %d, want 0", got)
	}
	if got := gameWager.usedAdjust(cfg, "u1", "claude"); got != -4 {
		t.Fatalf("u1 claude wager adjustment = %d, want -4 (won quota must survive a reset)", got)
	}
	if got := gameWager.usedAdjust(cfg, "u2", "gemini"); got != 9 {
		t.Fatalf("u2 gemini wager adjustment = %d, want 9", got)
	}

	// On disk: the counters file no longer holds u1's rows.
	raw, errRead := os.ReadFile(quotaPath)
	if errRead != nil {
		t.Fatalf("read counters file: %v", errRead)
	}
	var persisted map[string]int64
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode counters file: %v", err)
	}
	for key := range persisted {
		if _, userID, _, ok := parseQuotaCountKey(key); ok && userID == "u1" {
			t.Fatalf("u1 counter %q survived the reset in %s", key, raw)
		}
	}
	if persisted[quotaCountKey(day, "u2", "gemini")] != 5 {
		t.Fatalf("u2 counter missing from the persisted file: %s", raw)
	}
}

// TestResetAccountQuotaUsageIsVisibleInUsageEndpointImmediately pins the
// user-visible half: the management usage endpoint must report 0 for the account
// right after the reset, not the value the short-TTL response cache still holds.
func TestResetAccountQuotaUsageIsVisibleInUsageEndpointImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg, _ := resetQuotaTestSetup(t)
	cfg.AccountDailyQuota = config.AccountDailyQuotaConfig{Enabled: true, Initial: 30}

	keysPath := filepath.Join(t.TempDir(), "user-keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"u1":{"key":"sk-u1","username":"alice"}}`), 0o600); err != nil {
		t.Fatalf("write user-keys: %v", err)
	}
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	server := &Server{cfg: cfg}
	engine := gin.New()
	engine.GET("/usage", server.handleAccountDailyQuotaUsage)

	usage := func() string {
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("usage status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}

	accountQuotaStore.countSuccessN("u1", "gemini", 6)
	accountQuotaStore.countSuccessN("u1", "claude", 2)

	// Prime the endpoint so its short-TTL cache holds the non-zero body.
	before := usage()
	if !strings.Contains(before, `"used":6`) {
		t.Fatalf("usage before reset does not report the usage: %s", before)
	}

	resetAccountQuotaUsage(cfg, "u1")

	after := usage()
	if strings.Contains(after, `"used":6`) || strings.Contains(after, `"used":2`) {
		t.Fatalf("usage after reset still reports consumed quota: %s", after)
	}
	if !strings.Contains(after, `"used":0`) {
		t.Fatalf("usage after reset must report zero: %s", after)
	}
}
