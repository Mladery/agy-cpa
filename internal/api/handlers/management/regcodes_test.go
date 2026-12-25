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

func regcodesTestHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "regcodes.json")
	setTestEnv(t, envRegcodesFile, path)
	h := &Handler{cfg: &config.Config{}}
	return h, path
}

// GameDropRegcodes mints count fresh single-use codes (一码一人) into the
// shared regcode file; without CPA_REGCODES_FILE it is a silent no-op.
func TestGameDropRegcodes(t *testing.T) {
	// No regcode file configured -> no-op, no error.
	setTestEnv(t, envRegcodesFile, "")
	codes, err := GameDropRegcodes(3)
	if err != nil || codes != nil {
		t.Fatalf("unconfigured: codes=%v err=%v, want nil/nil", codes, err)
	}

	_, path := regcodesTestHandler(t)
	codes, err = GameDropRegcodes(3)
	if err != nil {
		t.Fatalf("mint 3: %v", err)
	}
	if len(codes) != 3 {
		t.Fatalf("mint 3 -> %d codes, want 3", len(codes))
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if seen[normalizeRegcodeCode(c)] {
			t.Fatalf("duplicate dropped code %s", c)
		}
		seen[normalizeRegcodeCode(c)] = true
	}
	// Each dropped code is single-use and marked as a game drop.
	d, err := readRegcodes()
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	for _, c := range codes {
		e := d.Codes[normalizeRegcodeCode(c)]
		if e.MaxUses != 1 {
			t.Fatalf("code %s max_uses = %d, want 1 (一码一人)", c, e.MaxUses)
		}
		if e.Note != "轮盘赌掉落" {
			t.Fatalf("code %s note = %q, want 轮盘赌掉落", c, e.Note)
		}
	}
	// Count clamps: <=0 -> 1, >50 -> 50.
	codes, err = GameDropRegcodes(0)
	if err != nil || len(codes) != 1 {
		t.Fatalf("mint 0 -> %v codes, err %v; want 1, nil", len(codes), err)
	}
	codes, err = GameDropRegcodes(999)
	if err != nil || len(codes) != 50 {
		t.Fatalf("mint 999 -> %v codes, err %v; want 50, nil", len(codes), err)
	}
	_ = path
}

func TestGetRegcodes_EmptyWhenEnvUnset(t *testing.T) {
	setTestEnv(t, envRegcodesFile, "")

	h := &Handler{cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/regcodes", nil)

	h.GetRegcodes(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Enabled bool          `json:"enabled"`
		Stats   regcodeStats  `json:"stats"`
		Codes   []regcodeView `json:"codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if resp.Enabled {
		t.Fatal("gate should be disabled when not configured")
	}
	if len(resp.Codes) != 0 || resp.Stats.Total != 0 {
		t.Fatalf("expected empty: %+v", resp)
	}
}

// Generate mints ONE reusable code with a redemption seat limit equal to count.
func TestRegcodes_Lifecycle(t *testing.T) {
	h, path := regcodesTestHandler(t)

	// Generate one code usable by up to 3 distinct users.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/generate", strings.NewReader(`{"count": 3, "note": "round 1"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesGenerate(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("generate status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var gen struct {
		Codes   []string `json:"codes"`
		MaxUses int      `json:"max_uses"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gen); err != nil {
		t.Fatalf("decode generate: %v", err)
	}
	if len(gen.Codes) != 1 {
		t.Fatalf("generated %d codes, want 1 (one reusable code)", len(gen.Codes))
	}
	if gen.MaxUses != 3 {
		t.Fatalf("max_uses = %d, want 3", gen.MaxUses)
	}
	code := gen.Codes[0]
	if len(code) != 14 { // XXXX-XXXX-XXXX
		t.Fatalf("code %q len %d", code, len(code))
	}

	// The file on disk carries normalized keys + formatted values + max_uses.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read regcodes: %v", err)
	}
	if !strings.Contains(string(raw), "\"note\": \"round 1\"") || !strings.Contains(string(raw), "\"max_uses\": 3") {
		t.Fatalf("note/max_uses missing: %s", raw)
	}

	// Enable the gate.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/enabled", strings.NewReader(`{"enabled": true}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesEnabled(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("enabled status = %d", rec2.Code)
	}

	// Simulate the gateway letting two distinct users redeem the same code.
	d, err := readRegcodes()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	normalized := normalizeRegcodeCode(code)
	entry := d.Codes[normalized]
	entry.Uses = append(entry.Uses,
		regcodeUse{UsedByID: "1001", UsedByName: "alice"},
		regcodeUse{UsedByID: "1002", UsedByName: "bob"},
	)
	d.Codes[normalized] = entry
	if err := writeRegcodes(d); err != nil {
		t.Fatalf("write: %v", err)
	}

	// List reflects usage: used=1, max_uses=3, used_count=2, remaining=1.
	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodGet, "/v0/management/regcodes", nil)
	h.GetRegcodes(c3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("get status = %d", rec3.Code)
	}
	var resp struct {
		Enabled bool `json:"enabled"`
		Stats   struct {
			Total   int `json:"total"`
			Unused  int `json:"unused"`
			Used    int `json:"used"`
			Revoked int `json:"revoked"`
		} `json:"stats"`
		Codes []struct {
			Code      string `json:"code"`
			MaxUses   int    `json:"max_uses"`
			UsedCount int    `json:"used_count"`
			Remaining int    `json:"remaining"`
			Used      bool   `json:"used"`
		} `json:"codes"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	if !resp.Enabled {
		t.Fatal("gate should be enabled")
	}
	if resp.Stats.Total != 1 || resp.Stats.Unused != 0 || resp.Stats.Used != 1 {
		t.Fatalf("stats = %+v, want total 1 unused 0 used 1", resp.Stats)
	}
	if len(resp.Codes) != 1 || !resp.Codes[0].Used {
		t.Fatalf("code list = %+v", resp.Codes)
	}
	if resp.Codes[0].MaxUses != 3 || resp.Codes[0].UsedCount != 2 || resp.Codes[0].Remaining != 1 {
		t.Fatalf("progress = %+v, want max 3 used 2 remaining 1", resp.Codes[0])
	}

	// Generate a second code, revoke it, and delete a third — CRUD still works.
	rec4 := httptest.NewRecorder()
	c4, _ := gin.CreateTestContext(rec4)
	c4.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/generate", strings.NewReader(`{"count": 5}`))
	c4.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesGenerate(c4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("generate2 status = %d", rec4.Code)
	}
	var gen2 struct {
		Codes []string `json:"codes"`
	}
	if err := json.Unmarshal(rec4.Body.Bytes(), &gen2); err != nil {
		t.Fatalf("decode gen2: %v", err)
	}
	if len(gen2.Codes) != 1 {
		t.Fatalf("gen2 codes = %d, want 1", len(gen2.Codes))
	}

	rec5 := httptest.NewRecorder()
	c5, _ := gin.CreateTestContext(rec5)
	c5.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/revoke", strings.NewReader(`{"code": "`+gen2.Codes[0]+`"}`))
	c5.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesRevoke(c5)
	if rec5.Code != http.StatusOK {
		t.Fatalf("revoke status = %d; body=%s", rec5.Code, rec5.Body.String())
	}

	rec6 := httptest.NewRecorder()
	c6, _ := gin.CreateTestContext(rec6)
	c6.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/delete", strings.NewReader(`{"code": "`+code+`"}`))
	c6.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesDelete(c6)
	if rec6.Code != http.StatusOK {
		t.Fatalf("delete status = %d; body=%s", rec6.Code, rec6.Body.String())
	}

	rec7 := httptest.NewRecorder()
	c7, _ := gin.CreateTestContext(rec7)
	c7.Request = httptest.NewRequest(http.MethodGet, "/v0/management/regcodes", nil)
	h.GetRegcodes(c7)
	var after struct {
		Stats struct {
			Total   int `json:"total"`
			Unused  int `json:"unused"`
			Used    int `json:"used"`
			Revoked int `json:"revoked"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(rec7.Body.Bytes(), &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if after.Stats.Total != 1 || after.Stats.Unused != 0 || after.Stats.Used != 0 || after.Stats.Revoked != 1 {
		t.Fatalf("final stats = %+v, want total 1 unused 0 used 0 revoked 1", after.Stats)
	}
}

func TestRegcodes_Validation(t *testing.T) {
	h, _ := regcodesTestHandler(t)

	// Revoke/delete unknown code -> 404.
	for _, act := range []string{"revoke", "delete"} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/"+act, strings.NewReader(`{"code": "NOPE-NOPE-NOPE"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		if act == "revoke" {
			h.PostRegcodesRevoke(c)
		} else {
			h.PostRegcodesDelete(c)
		}
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s unknown code status = %d", act, rec.Code)
		}
	}

	// Missing code -> 400.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/revoke", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesRevoke(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty code status = %d", rec.Code)
	}

	// Generate with count capped at 200 (seat limit), still ONE code.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v0/management/regcodes/generate", strings.NewReader(`{"count": 99999}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	h.PostRegcodesGenerate(c2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("generate big status = %d", rec2.Code)
	}
	var gen struct {
		Codes   []string `json:"codes"`
		MaxUses int      `json:"max_uses"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &gen); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(gen.Codes) != 1 {
		t.Fatalf("codes = %d, want 1", len(gen.Codes))
	}
	if gen.MaxUses != 200 {
		t.Fatalf("max_uses = %d, want capped 200", gen.MaxUses)
	}
}

// A legacy single-use file (used_by_id, no uses/max_uses) loads and surfaces
// with max_uses=1 / used_count=1 after migration.
func TestRegcodes_LegacyFileMigrates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "regcodes.json")
	if err := os.WriteFile(path, []byte(`{
  "enabled": true,
  "codes": {
    "7KLM8NPQ9RST": {"code": "7KLM-8NPQ-9RST", "created_at": "2026-08-29T00:00:00Z",
      "used_by_id": "777", "used_by_name": "legacy", "used_at": "2026-08-30T00:00:00Z"}
  }
}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	setTestEnv(t, envRegcodesFile, path)

	h := &Handler{cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/regcodes", nil)
	h.GetRegcodes(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Codes []struct {
			Code      string `json:"code"`
			MaxUses   int    `json:"max_uses"`
			UsedCount int    `json:"used_count"`
			Remaining int    `json:"remaining"`
			Used      bool   `json:"used"`
		} `json:"codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Codes) != 1 {
		t.Fatalf("codes = %+v, want 1 migrated", resp.Codes)
	}
	if resp.Codes[0].MaxUses != 1 || resp.Codes[0].UsedCount != 1 || resp.Codes[0].Remaining != 0 || !resp.Codes[0].Used {
		t.Fatalf("legacy progress = %+v, want max 1 used 1 remaining 0", resp.Codes[0])
	}
}
