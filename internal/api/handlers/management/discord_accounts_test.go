package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// setTestEnv configures an env var for the test duration. Tests that touch env
// vars must NOT call t.Parallel (env vars are process-global).
func setTestEnv(t *testing.T, key, value string) {
	t.Helper()
	t.Setenv(key, value)
}

func TestGetDiscordAccounts_EmptyWhenEnvUnset(t *testing.T) {
	setTestEnv(t, envUserKeysFile, "")
	setTestEnv(t, envUserCredsFile, "")

	h := &Handler{cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/discord/accounts", nil)

	h.GetDiscordAccounts(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(resp.Accounts) != 0 {
		t.Fatalf("accounts = %v, want empty", resp.Accounts)
	}
}

func TestGetDiscordAccounts_ReadsUserKeysAndCreds(t *testing.T) {
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	keysData := `{
  "1001": {"key": "sk-user1", "username": "alice", "created_at": "2026-08-29T00:00:00Z"},
  "1002": {"key": "sk-user2", "username": "bob", "created_at": "2026-08-29T01:00:00Z"}
}`
	if err := os.WriteFile(keysPath, []byte(keysData), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	credsPath := filepath.Join(dir, "user-creds.json")
	credsData := `{
  "antigravity-a@example.com.json": {
    "name": "antigravity-a@example.com.json",
    "filename": "antigravity-a@example.com.json",
    "owner_id": "1001",
    "owner_name": "alice",
    "account_type": "pro",
    "created_at": "2026-08-29T02:00:00Z",
    "disabled": false
  }
}`
	if err := os.WriteFile(credsPath, []byte(credsData), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	setTestEnv(t, envUserKeysFile, keysPath)
	setTestEnv(t, envUserCredsFile, credsPath)

	h := &Handler{cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/discord/accounts", nil)

	h.GetDiscordAccounts(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Accounts []struct {
			UserID      string `json:"user_id"`
			Username    string `json:"username"`
			APIKey      string `json:"api_key"`
			Credentials []struct {
				Name string `json:"name"`
			} `json:"credentials"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(resp.Accounts) != 2 {
		t.Fatalf("accounts len = %d, want 2", len(resp.Accounts))
	}
	// Sorted by user id: 1001 first.
	if resp.Accounts[0].UserID != "1001" || resp.Accounts[0].Username != "alice" {
		t.Fatalf("first account = %+v", resp.Accounts[0])
	}
	if resp.Accounts[0].APIKey != "sk-user1" {
		t.Fatalf("first account key = %q", resp.Accounts[0].APIKey)
	}
	if len(resp.Accounts[0].Credentials) != 1 || resp.Accounts[0].Credentials[0].Name != "antigravity-a@example.com.json" {
		t.Fatalf("first account creds = %+v", resp.Accounts[0].Credentials)
	}
	if len(resp.Accounts[1].Credentials) != 0 {
		t.Fatalf("bob should have no creds, got %+v", resp.Accounts[1].Credentials)
	}
}

func TestPostDiscordBindCredential_WritesOwnership(t *testing.T) {
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"1001": {"key": "sk-user1", "username": "alice"}}`), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	credsPath := filepath.Join(dir, "user-creds.json")
	if err := os.WriteFile(credsPath, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}

	authDir := filepath.Join(dir, "auths")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("mkdir auths: %v", err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "antigravity-x@example.com.json"), []byte(`{"type":"antigravity","tier":"free"}`), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}

	setTestEnv(t, envUserKeysFile, keysPath)
	setTestEnv(t, envUserCredsFile, credsPath)

	h := &Handler{cfg: &config.Config{AuthDir: authDir}}
	body := `{"name": "antigravity-x@example.com.json", "user_id": "1001"}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/discord/credentials/bind", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	h.PostDiscordBindCredential(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("read creds: %v", err)
	}
	var creds map[string]map[string]any
	if err := json.Unmarshal(raw, &creds); err != nil {
		t.Fatalf("decode creds: %v", err)
	}
	entry, ok := creds["antigravity-x@example.com.json"]
	if !ok {
		t.Fatalf("credential not recorded: %s", string(raw))
	}
	if entry["owner_id"] != "1001" || entry["owner_name"] != "alice" {
		t.Fatalf("owner = %v, want 1001/alice", entry)
	}
	if entry["account_type"] != "free" {
		t.Fatalf("account_type = %v, want free", entry["account_type"])
	}
}

func TestPostDiscordUnbindCredential_RemovesOwnership(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "user-creds.json")
	if err := os.WriteFile(credsPath, []byte(`{"antigravity-a@example.com.json": {"name": "antigravity-a@example.com.json", "owner_id": "1001", "owner_name": "alice"}}`), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	setTestEnv(t, envUserKeysFile, filepath.Join(dir, "user-keys.json"))
	setTestEnv(t, envUserCredsFile, credsPath)

	h := &Handler{cfg: &config.Config{}}
	body := `{"name": "antigravity-a@example.com.json"}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/discord/credentials/unbind", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	h.PostDiscordUnbindCredential(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("read creds: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "{}" {
		t.Fatalf("creds after unbind = %s, want {}", string(raw))
	}
}

func TestAccountRateLimits_RoundTrip(t *testing.T) {
	t.Parallel()

	h := &Handler{
		cfg: &config.Config{},
	}
	h.configFilePath = writeTestConfigFile(t)

	// PATCH sets one account.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/account-rate-limits", strings.NewReader(`{"user_id":"1001","rpm":3}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PatchAccountRateLimits(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if h.cfg.AccountRateLimits["1001"] != 3 {
		t.Fatalf("rate limits = %v, want 1001:3", h.cfg.AccountRateLimits)
	}

	// GET returns the map.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/v0/management/account-rate-limits", nil)
	h.GetAccountRateLimits(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("get status = %d", rec2.Code)
	}
	var resp struct {
		Limits map[string]int `json:"account-rate-limits"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Limits["1001"] != 3 {
		t.Fatalf("get limits = %v", resp.Limits)
	}

	// PATCH with rpm<=0 removes the account.
	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/account-rate-limits", strings.NewReader(`{"user_id":"1001","rpm":0}`))
	c3.Request.Header.Set("Content-Type", "application/json")
	h.PatchAccountRateLimits(c3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("patch-remove status = %d", rec3.Code)
	}
	if _, ok := h.cfg.AccountRateLimits["1001"]; ok {
		t.Fatalf("account should be removed, limits = %v", h.cfg.AccountRateLimits)
	}
}
