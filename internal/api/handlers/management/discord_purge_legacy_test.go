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

func seedPurgeEnv(t *testing.T, dir string) (keysPath string) {
	t.Helper()
	keysPath = filepath.Join(dir, "user-keys.json")
	keysData := `{
  "1001": {"key": "sk-live-user", "username": "alice", "created_at": "2026-08-01T00:00:00Z"},
  "1002": {"key": "sk-redeemed", "username": "bob", "created_at": "2026-08-02T00:00:00Z"},
  "1003": {"key": "sk-dead-cred", "username": "carol", "created_at": "2026-07-01T00:00:00Z"},
  "1004": {"key": "sk-legacy-only", "username": "dave", "created_at": "2026-07-01T00:00:00Z"}
}`
	if err := os.WriteFile(keysPath, []byte(keysData), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	credsPath := filepath.Join(dir, "user-creds.json")
	credsData := `{
  "antigravity-live@example.com.json": {
    "name": "antigravity-live@example.com.json",
    "filename": "antigravity-live@example.com.json",
    "owner_id": "1001",
    "owner_name": "alice",
    "account_type": "pro",
    "created_at": "2026-08-03T00:00:00Z",
    "disabled": false,
    "liveness": "active"
  },
  "antigravity-dead@example.com.json": {
    "name": "antigravity-dead@example.com.json",
    "filename": "antigravity-dead@example.com.json",
    "owner_id": "1003",
    "owner_name": "carol",
    "account_type": "free",
    "created_at": "2026-07-10T00:00:00Z",
    "disabled": true,
    "liveness": "failed"
  }
}`
	if err := os.WriteFile(credsPath, []byte(credsData), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	regPath := filepath.Join(dir, "regcodes.json")
	regData := `{
  "enabled": true,
  "codes": {
    "K7QX-3MTP-9ZDF": {
      "code": "K7QX-3MTP-9ZDF",
      "created_at": "2026-08-01T00:00:00Z",
      "used_by_id": "1002",
      "used_by_name": "bob",
      "used_at": "2026-08-04T00:00:00Z",
      "revoked": false
    }
  }
}`
	if err := os.WriteFile(regPath, []byte(regData), 0o600); err != nil {
		t.Fatalf("write regcodes: %v", err)
	}
	setTestEnv(t, envUserKeysFile, keysPath)
	setTestEnv(t, envUserCredsFile, credsPath)
	setTestEnv(t, envRegcodesFile, regPath)
	return keysPath
}

// Only the account with neither a live credential nor a redeemed code is swept.
func TestPostDiscordPurgeLegacy_DryRunListsLegacyOnly(t *testing.T) {
	dir := t.TempDir()
	_ = seedPurgeEnv(t, dir)

	h := &Handler{cfg: &config.Config{SDKConfig: config.SDKConfig{
		APIKeys:           []string{"sk-live-user", "sk-redeemed", "sk-dead-cred", "sk-legacy-only"},
		AccountRateLimits: map[string]int{"1001": 3, "1002": 3, "1003": 3, "1004": 3},
	}}}
	h.configFilePath = writeTestConfigFile(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/discord/purge-legacy", strings.NewReader(`{"dry_run":true}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.PostDiscordPurgeLegacy(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		DryRun     bool `json:"dry_run"`
		PurgeCount int  `json:"purge_count"`
		Kept       int  `json:"kept"`
		Purged     []struct {
			UserID string `json:"user_id"`
		} `json:"purged"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.DryRun {
		t.Fatal("dry_run must be true")
	}
	// 1003 owns a (disabled) credential record -> entitled and kept. Only 1004
	// (no credential record, no redeemed code) is swept.
	if resp.PurgeCount != 1 || resp.Kept != 3 {
		t.Fatalf("purge_count/kept = %d/%d, want 1/3", resp.PurgeCount, resp.Kept)
	}
	if len(resp.Purged) != 1 || resp.Purged[0].UserID != "1004" {
		t.Fatalf("purged = %+v, want only 1004", resp.Purged)
	}

	// Dry run must not mutate anything.
	raw, err := os.ReadFile(filepath.Join(dir, "user-keys.json"))
	if err != nil {
		t.Fatalf("read keys after dry-run: %v", err)
	}
	if !strings.Contains(string(raw), "1003") {
		t.Fatal("dry run must not remove accounts from user-keys.json")
	}
	if len(h.cfg.APIKeys) != 4 {
		t.Fatalf("dry run must not revoke keys, got %v", h.cfg.APIKeys)
	}
}

// Executing the sweep revokes the legacy key, drops the account entry and
// clears its credential-ownership records; entitled accounts are untouched.
func TestPostDiscordPurgeLegacy_ExecuteRemovesLegacy(t *testing.T) {
	dir := t.TempDir()
	keysPath := seedPurgeEnv(t, dir)

	h := &Handler{cfg: &config.Config{SDKConfig: config.SDKConfig{
		APIKeys:           []string{"sk-live-user", "sk-redeemed", "sk-dead-cred", "sk-legacy-only"},
		AccountRateLimits: map[string]int{"1001": 3, "1002": 3, "1003": 3, "1004": 3},
	}}}
	h.configFilePath = writeTestConfigFile(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/discord/purge-legacy", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.PostDiscordPurgeLegacy(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		PurgedCount int `json:"purged_count"`
		Kept        int `json:"kept"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PurgedCount != 1 || resp.Kept != 3 {
		t.Fatalf("purged_count/kept = %d/%d, want 1/3", resp.PurgedCount, resp.Kept)
	}

	// user-keys.json: 1004 gone, 1001/1002/1003 kept.
	raw, err := os.ReadFile(keysPath)
	if err != nil {
		t.Fatalf("read keys: %v", err)
	}
	var keys map[string]userKeysEntry
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("decode keys: %v", err)
	}
	if len(keys) != 3 {
		t.Fatalf("keys after purge = %d, want 3: %s", len(keys), string(raw))
	}
	if _, ok := keys["1004"]; ok {
		t.Fatal("1004 must be removed from user-keys.json")
	}
	if _, ok := keys["1001"]; !ok {
		t.Fatal("1001 (live credential) must be kept")
	}
	if _, ok := keys["1002"]; !ok {
		t.Fatal("1002 (redeemed code) must be kept")
	}
	// 1003 owns a disabled credential record: membership holds, kept.
	if _, ok := keys["1003"]; !ok {
		t.Fatal("1003 (disabled-credential owner) must be kept")
	}

	// Proxy config: legacy key revoked, entitled keys kept; rate limit cleared for 1004 only.
	joined := strings.Join(h.cfg.APIKeys, ",")
	if strings.Contains(joined, "sk-legacy-only") {
		t.Fatalf("legacy key not revoked from config: %v", h.cfg.APIKeys)
	}
	if !strings.Contains(joined, "sk-live-user") || !strings.Contains(joined, "sk-redeemed") || !strings.Contains(joined, "sk-dead-cred") {
		t.Fatalf("entitled keys must stay: %v", h.cfg.APIKeys)
	}
	if _, ok := h.cfg.AccountRateLimits["1004"]; ok {
		t.Fatalf("rate limit for 1004 must be removed: %v", h.cfg.AccountRateLimits)
	}
	if _, ok := h.cfg.AccountRateLimits["1003"]; !ok {
		t.Fatal("rate limit for 1003 (kept member) must stay")
	}

	// user-creds.json: the swept user's records are untouched only if none exist;
	// here the disabled-credential owner (1003) is kept, so its record stays.
	rawCreds, err := os.ReadFile(filepath.Join(dir, "user-creds.json"))
	if err != nil {
		t.Fatalf("read creds: %v", err)
	}
	if !strings.Contains(string(rawCreds), "antigravity-dead@example.com.json") {
		t.Fatalf("kept member's credential record must stay: %s", string(rawCreds))
	}
	if !strings.Contains(string(rawCreds), "antigravity-live@example.com.json") {
		t.Fatalf("entitled user's credential record must stay: %s", string(rawCreds))
	}
}

// Everyone entitled -> nothing swept, idempotent rerun.
func TestPostDiscordPurgeLegacy_AllEntitled(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "user-keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"1001": {"key": "sk-live", "username": "alice"}}`), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	credsPath := filepath.Join(dir, "user-creds.json")
	if err := os.WriteFile(credsPath, []byte(`{"antigravity-live@example.com.json": {"name": "antigravity-live@example.com.json", "owner_id": "1001", "owner_name": "alice", "disabled": false, "liveness": "active"}}`), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	regPath := filepath.Join(dir, "regcodes.json")
	if err := os.WriteFile(regPath, []byte(`{"enabled": true, "codes": {}}`), 0o600); err != nil {
		t.Fatalf("write regcodes: %v", err)
	}
	setTestEnv(t, envUserKeysFile, keysPath)
	setTestEnv(t, envUserCredsFile, credsPath)
	setTestEnv(t, envRegcodesFile, regPath)

	h := &Handler{cfg: &config.Config{SDKConfig: config.SDKConfig{APIKeys: []string{"sk-live"}}}}
	h.configFilePath = writeTestConfigFile(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/discord/purge-legacy", nil)

	h.PostDiscordPurgeLegacy(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		PurgedCount int `json:"purged_count"`
		Kept        int `json:"kept"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PurgedCount != 0 || resp.Kept != 1 {
		t.Fatalf("purged_count/kept = %d/%d, want 0/1", resp.PurgedCount, resp.Kept)
	}
	if len(h.cfg.APIKeys) != 1 || h.cfg.APIKeys[0] != "sk-live" {
		t.Fatalf("api keys changed unexpectedly: %v", h.cfg.APIKeys)
	}
}
