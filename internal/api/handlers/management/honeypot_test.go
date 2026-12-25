package management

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

func honeypotTestHandler(t *testing.T) (*Handler, string, string) {
	t.Helper()
	dir := t.TempDir()
	swPath := filepath.Join(dir, "honeypot.json")
	bansPath := filepath.Join(dir, "bans.json")
	setTestEnv(t, envHoneypotFile, swPath)
	setTestEnv(t, envBansFile, bansPath)
	h := &Handler{cfg: &config.Config{}}
	return h, swPath, bansPath
}

func TestGetHoneypot_EmptyWhenEnvUnset(t *testing.T) {
	setTestEnv(t, envHoneypotFile, "")
	setTestEnv(t, envBansFile, "")

	h := &Handler{cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/honeypot", nil)

	h.GetHoneypot(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Enabled bool `json:"enabled"`
		Stats   struct {
			Users int `json:"users"`
			IPs   int `json:"ips"`
		} `json:"stats"`
		Bans []honeypotBanView `json:"bans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if resp.Enabled {
		t.Fatal("trap should be disabled when not configured")
	}
	if len(resp.Bans) != 0 || resp.Stats.Users != 0 || resp.Stats.IPs != 0 {
		t.Fatalf("expected empty: %+v", resp)
	}
}

// Toggle switch + unban lifecycle against files in the gateway's format.
func TestHoneypot_Lifecycle(t *testing.T) {
	h, swPath, bansPath := honeypotTestHandler(t)

	// Seed a ban file in the gateway's shape (as the gateway would write it).
	seed := honeypotBanFile{
		Users: map[string]honeypotBanRecord{
			"111222333444555666": {
				Reason:   "honeypot: pasted spoiler-wrapped registration code",
				Username: "trap_test_user",
				IP:       "203.0.113.9",
				Code:     "||K7QX-3MTP-9ZDF||",
				BannedAt: time.Now().Add(-time.Minute),
			},
		},
		IPs: map[string]honeypotBanRecord{
			"203.0.113.9": {
				Reason:   "honeypot: pasted spoiler-wrapped registration code",
				Username: "trap_test_user",
				IP:       "203.0.113.9",
				Code:     "||K7QX-3MTP-9ZDF||",
				BannedAt: time.Now().Add(-time.Minute),
			},
		},
	}
	raw, _ := json.MarshalIndent(seed, "", "  ")
	if err := os.WriteFile(bansPath, raw, 0o600); err != nil {
		t.Fatalf("seed bans: %v", err)
	}

	// List -> 1 user + 1 ip.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/honeypot", nil)
	h.GetHoneypot(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Enabled bool              `json:"enabled"`
		Stats   map[string]int    `json:"stats"`
		Bans    []honeypotBanView `json:"bans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if listed.Stats["users"] != 1 || listed.Stats["ips"] != 1 {
		t.Fatalf("stats = %+v, want users=1 ips=1", listed.Stats)
	}
	if len(listed.Bans) != 2 {
		t.Fatalf("bans len = %d, want 2", len(listed.Bans))
	}

	// Toggle the switch on -> persisted to the gateway-shared file.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v0/management/honeypot/enabled", strings.NewReader(`{"enabled": true}`))
	h.PostHoneypotEnabled(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("enable status = %d; body=%s", rec2.Code, rec2.Body.String())
	}
	var sw honeypotSwitch
	swRaw, err := os.ReadFile(swPath)
	if err != nil {
		t.Fatalf("read switch: %v", err)
	}
	if err := json.Unmarshal(swRaw, &sw); err != nil {
		t.Fatalf("decode switch: %v", err)
	}
	if !sw.Enabled {
		t.Fatal("switch file should be enabled=true after toggle")
	}

	// Unban the user -> file no longer contains the account.
	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/v0/management/honeypot/unban", strings.NewReader(`{"kind":"user","key":"111222333444555666"}`))
	h.PostHoneypotUnban(c3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("unban status = %d; body=%s", rec3.Code, rec3.Body.String())
	}
	bans, err := readHoneypotBans()
	if err != nil {
		t.Fatalf("read bans: %v", err)
	}
	if _, ok := bans.Users["111222333444555666"]; ok {
		t.Fatal("user should be unbanned")
	}
	if _, ok := bans.IPs["203.0.113.9"]; !ok {
		t.Fatal("IP ban must remain after unbanning only the user")
	}

	// Unban the IP as well.
	rec4 := httptest.NewRecorder()
	c4, _ := gin.CreateTestContext(rec4)
	c4.Request = httptest.NewRequest(http.MethodPost, "/v0/management/honeypot/unban", strings.NewReader(`{"kind":"ip","key":"203.0.113.9"}`))
	h.PostHoneypotUnban(c4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("unban ip status = %d; body=%s", rec4.Code, rec4.Body.String())
	}
	bans, err = readHoneypotBans()
	if err != nil {
		t.Fatalf("read bans: %v", err)
	}
	if len(bans.Users) != 0 || len(bans.IPs) != 0 {
		t.Fatalf("ban list should be empty, got users=%d ips=%d", len(bans.Users), len(bans.IPs))
	}
}

func TestPostHoneypotUnban_Validation(t *testing.T) {
	h, _, _ := honeypotTestHandler(t)

	cases := []string{
		`{}`,
		`{"kind":"bogus","key":"x"}`,
		`{"kind":"user"}`,
	}
	for _, body := range cases {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/honeypot/unban", strings.NewReader(body))
		h.PostHoneypotUnban(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status = %d, want 400", body, rec.Code)
		}
	}
}
