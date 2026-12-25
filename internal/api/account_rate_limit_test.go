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
)

// accountLimitFixture wires the per-account limiter in front of a trivial
// handler, with user-keys.json mapping account IDs to client keys.
func accountLimitFixture(t *testing.T, limits map[string]int, exempt []string, keys map[string]string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	registry := map[string]any{}
	for userID, key := range keys {
		registry[userID] = map[string]any{"key": key, "username": "user" + userID}
	}
	raw, errMarshal := json.Marshal(registry)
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

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{
		AccountRateLimits:      limits,
		AccountRateLimitExempt: exempt,
	}}}
	engine := gin.New()
	engine.Use(server.accountRateLimitMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	engine.POST("/v1/messages", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	return engine
}

func doLimitedRequest(engine *gin.Engine, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)
	return rr
}

// The configured RPM must actually reject: the panel has always advertised this
// number, and before the middleware existed every value in it was decorative.
func TestAccountRateLimitRejectsOverBudget(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1001": 2}, nil, map[string]string{"1001": "sk-a"})

	for i := 0; i < 2; i++ {
		if rr := doLimitedRequest(engine, "sk-a"); rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, rr.Code)
		}
	}
	rr := doLimitedRequest(engine, "sk-a")
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("third request status = %d, want 429", rr.Code)
	}
	if got := rr.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	var body struct {
		Error      string `json:"error"`
		RetryAfter int    `json:"retry_after"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.RetryAfter != 60 || body.Error == "" {
		t.Fatalf("body = %+v, want retry_after 60 and a message", body)
	}
}

// A blank row in the panel means unlimited: the account is absent from the map.
func TestAccountRateLimitAbsentAccountUnlimited(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1002": 1}, nil, map[string]string{"1001": "sk-a"})
	for i := 0; i < 6; i++ {
		if rr := doLimitedRequest(engine, "sk-a"); rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200 (no limit configured)", i+1, rr.Code)
		}
	}
}

// Internal/test keys are not registered in the gateway, so they resolve to no
// account and must never be throttled ("测试 key 保持无限 RPM").
func TestAccountRateLimitUnknownKeyUnlimited(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1001": 1}, nil, map[string]string{"1001": "sk-a"})
	for i := 0; i < 6; i++ {
		if rr := doLimitedRequest(engine, "sk-internal-test"); rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200 (key has no Discord account)", i+1, rr.Code)
		}
	}
}

// The budget is per account: one account hitting its ceiling must not throttle
// another one.
func TestAccountRateLimitIsolatedPerAccount(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1001": 1, "1002": 1}, nil, map[string]string{
		"1001": "sk-a",
		"1002": "sk-b",
	})
	if rr := doLimitedRequest(engine, "sk-a"); rr.Code != http.StatusOK {
		t.Fatalf("account 1001 first request status = %d, want 200", rr.Code)
	}
	if rr := doLimitedRequest(engine, "sk-a"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("account 1001 second request status = %d, want 429", rr.Code)
	}
	if rr := doLimitedRequest(engine, "sk-b"); rr.Code != http.StatusOK {
		t.Fatalf("account 1002 first request status = %d, want 200 (separate budget)", rr.Code)
	}
}

// A non-positive value means the row was cleared: unlimited.
func TestAccountRateLimitZeroUnlimited(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1001": 0}, nil, map[string]string{"1001": "sk-a"})
	for i := 0; i < 6; i++ {
		if rr := doLimitedRequest(engine, "sk-a"); rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200 (limit <= 0)", i+1, rr.Code)
		}
	}
}

// The explicit exemption list wins over a row the gateway wrote: test keys stay
// unlimited even after a key rotation re-adds them.
func TestAccountRateLimitExemptAccountUnlimited(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1001": 1}, []string{"1001"}, map[string]string{"1001": "sk-a"})
	for i := 0; i < 6; i++ {
		if rr := doLimitedRequest(engine, "sk-a"); rr.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200 (account exempt)", i+1, rr.Code)
		}
	}
}

// Anthropic-style clients authenticate with x-api-key; the account must be
// resolved from that header too, otherwise they would bypass the cap.
func TestAccountRateLimitResolvesXAPIKey(t *testing.T) {
	engine := accountLimitFixture(t, map[string]int{"1001": 1}, nil, map[string]string{"1001": "sk-a"})
	do := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.Header.Set("x-api-key", "sk-a")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}
	if code := do(); code != http.StatusOK {
		t.Fatalf("first x-api-key request status = %d, want 200", code)
	}
	if code := do(); code != http.StatusTooManyRequests {
		t.Fatalf("second x-api-key request status = %d, want 429", code)
	}
}
