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

func TestPoolCredentialLimit_RoundTrip(t *testing.T) {
	h := &Handler{
		cfg:            &config.Config{},
		configFilePath: writeTestConfigFile(t),
	}

	// Unset config -> legacy default surfaced.
	recGet := httptest.NewRecorder()
	cGet, _ := gin.CreateTestContext(recGet)
	cGet.Request = httptest.NewRequest(http.MethodGet, "/v0/management/pool-credential-limit", nil)
	h.GetPoolCredentialLimit(cGet)
	var raw map[string]map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	lim := raw["pool-credential-limit"]
	// The raw config is what the panel edits; normalization happens in the
	// consumers (EffectivePoolCredentialLimit / gateway default).
	if lim["enabled"] != false || lim["max-creds"] != float64(0) {
		t.Fatalf("unset limit = %v, want zero config", lim)
	}

	// PUT sets it.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPut, "/v0/management/pool-credential-limit",
		strings.NewReader(`{"value":{"enabled":true,"max-creds":120}}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PutPoolCredentialLimit(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("put status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if h.cfg.PoolCredentialLimit.Enabled != true || h.cfg.PoolCredentialLimit.MaxCreds != 120 {
		t.Fatalf("cfg after put = %+v, want enabled=120", h.cfg.PoolCredentialLimit)
	}

	// Negative max is clamped to 0 (disabled semantics), never negative.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPut, "/v0/management/pool-credential-limit",
		strings.NewReader(`{"value":{"enabled":true,"max-creds":-5}}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	h.PutPoolCredentialLimit(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("clamp status = %d", rec2.Code)
	}
	if h.cfg.PoolCredentialLimit.MaxCreds != 0 {
		t.Fatalf("negative max must clamp to 0, got %d", h.cfg.PoolCredentialLimit.MaxCreds)
	}
}

func TestEffectivePoolCredentialLimit(t *testing.T) {
	const def = config.DefaultPoolCredentialLimit
	cases := []struct {
		name        string
		cfg         config.PoolCredentialLimitConfig
		wantEnabled bool
		wantMax     int
	}{
		{"zero config -> legacy default", config.PoolCredentialLimitConfig{}, true, def},
		{"enabled explicit", config.PoolCredentialLimitConfig{Enabled: true, MaxCreds: 120}, true, 120},
		{"disabled", config.PoolCredentialLimitConfig{Enabled: false, MaxCreds: 120}, false, 120},
		{"max zero -> disabled", config.PoolCredentialLimitConfig{Enabled: true, MaxCreds: 0}, false, 0},
		{"max negative -> disabled", config.PoolCredentialLimitConfig{Enabled: true, MaxCreds: -1}, false, 0},
	}
	for _, tc := range cases {
		gotE, gotM := config.EffectivePoolCredentialLimit(tc.cfg)
		if gotE != tc.wantEnabled || gotM != tc.wantMax {
			t.Fatalf("%s: got (%v,%d), want (%v,%d)", tc.name, gotE, gotM, tc.wantEnabled, tc.wantMax)
		}
	}
}

func TestPoolCredentialLimitReached(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.json", "b.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(`{}`), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	withLimit := func(enabled bool, max int) *config.Config {
		return &config.Config{SDKConfig: config.SDKConfig{
			PoolCredentialLimit: config.PoolCredentialLimitConfig{Enabled: enabled, MaxCreds: max},
		}}
	}
	if !poolCredentialLimitReached(dir, withLimit(true, 2)) {
		t.Fatal("2 files at max=2 must count as reached")
	}
	if poolCredentialLimitReached(dir, withLimit(true, 5)) {
		t.Fatal("2 files at max=5 must not be reached")
	}
	if poolCredentialLimitReached(dir, withLimit(false, 2)) {
		t.Fatal("disabled limit must never block")
	}
	if poolCredentialLimitReached(t.TempDir(), &config.Config{}) {
		t.Fatal("empty dir with default config must not be reached")
	}
}
