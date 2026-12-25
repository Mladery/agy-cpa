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

// unlimitedRegistry wires user-keys.json for one account and resets the
// package-level rate buckets so each case starts from an empty minute.
func unlimitedRegistry(t *testing.T, userID, key string) {
	t.Helper()
	raw, errMarshal := json.Marshal(map[string]any{
		userID: map[string]any{"key": key, "username": "operator"},
	})
	if errMarshal != nil {
		t.Fatalf("marshal registry: %v", errMarshal)
	}
	path := filepath.Join(t.TempDir(), "user-keys.json")
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("write registry: %v", errWrite)
	}
	t.Setenv(logging.UserKeysFileEnv(), path)
	logging.ConfigureUserKeysFile(path)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	accountRateMu.Lock()
	accountRateBuckets = map[string][]time.Time{}
	accountRateMu.Unlock()
}

// An account on account-unlimited is not capped by a row the gateway wrote into
// account-rate-limits. This is the whole point of the list: a privileged account
// must stay privileged across key rotations that re-add its row.
func TestAccountUnlimitedBeatsRateLimitRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	unlimitedRegistry(t, "9001", "sk-operator")

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{
		AccountRateLimits: map[string]int{"9001": 1},
		AccountUnlimited:  []string{"9001"},
	}}}
	engine := gin.New()
	engine.Use(server.accountRateLimitMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("Authorization", "Bearer sk-operator")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200 (account unlimited)", i+1, rr.Code)
		}
	}
}

// A privileged account is never refused by the daily budget, and its calls are
// not counted either: a counter that keeps rising under "unlimited" renders a
// shrinking quota tile, which is the same lie as a refusal.
func TestAccountUnlimitedSkipsDailyBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	unlimitedRegistry(t, "9001", "sk-operator")
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{
		AccountUnlimited: []string{"9001"},
		AccountDailyQuota: config.AccountDailyQuotaConfig{
			Enabled: true,
			Initial: 1,
		},
	}}}
	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	do := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"gemini-3.8-flash-high"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-operator")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	for i := 0; i < 4; i++ {
		if code := do(); code != http.StatusOK {
			t.Fatalf("call %d status = %d, want 200 (budget 1 must not apply)", i+1, code)
		}
	}
	if got := accountQuotaStore.used("9001", "gemini"); got != 0 {
		t.Fatalf("counted used = %d, want 0 (unlimited accounts are not metered)", got)
	}
}

// A non-privileged account keeps the old behaviour: the second call over a
// budget of one is refused, so the exemption above cannot be silently global.
func TestDailyBudgetStillAppliesToOrdinaryAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	unlimitedRegistry(t, "7777", "sk-other")
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{
		AccountUnlimited: []string{"9001"},
		AccountDailyQuota: config.AccountDailyQuotaConfig{
			Enabled: true,
			Initial: 1,
		},
	}}}
	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	do := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"gemini-3.8-flash-high"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-other")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	if code := do(); code != http.StatusOK {
		t.Fatalf("first call status = %d, want 200", code)
	}
	if code := do(); code != http.StatusTooManyRequests {
		t.Fatalf("second call status = %d, want 429 (budget 1, not privileged)", code)
	}
}

// The gemini-4 entitlement gate exempts a privileged account: the gate exists to
// stop a credential-less account from riding someone else's quota, not to lock
// the operator out of their own pool.
func TestAccountUnlimitedSkipsGemini4Gate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	unlimitedRegistry(t, "9001", "sk-operator")
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{
		AccountUnlimited: []string{"9001"},
	}}}
	engine := gin.New()
	engine.Use(server.gemini4EntitlementMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-4-argon-high"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-operator")
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("gemini-4 request status = %d body = %s, want 200", rr.Code, rr.Body.String())
	}
}

// And an ordinary account still meets the gate, so the exemption is not a
// blanket removal of the entitlement check.
func TestGemini4GateStillAppliesToOrdinaryAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	unlimitedRegistry(t, "7777", "sk-other")
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{
		AccountUnlimited: []string{"9001"},
	}}}
	engine := gin.New()
	engine.Use(server.gemini4EntitlementMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-4-argon-high"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-other")
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("gemini-4 request status = %d, want 403 gemini4_credential_required", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "gemini4_credential_required") {
		t.Fatalf("body = %s, want gemini4_credential_required", rr.Body.String())
	}
}
