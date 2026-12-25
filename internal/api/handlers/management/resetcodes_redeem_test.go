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

// redeem drives the redemption endpoint the gateway posts to.
func redeem(t *testing.T, userID string) (int, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/resetcodes/redeem",
		strings.NewReader(`{"user_id":"`+userID+`"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	(&Handler{cfg: &config.Config{}}).PostResetcodesRedeem(ctx)

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode redeem response %q: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

// The redemption endpoint is the only capacity-changing half of a reset code:
// whatever hook the proxy installs is what actually frees the quota, and the
// response is what the gateway records in its ledger. A missing hook must be
// reported as "nothing was reset" rather than as success with a silently zero
// effect.
func TestPostResetcodesRedeemCallsTheHookAndReportsItsFamilies(t *testing.T) {
	t.Setenv(envResetcodesLedgerFile, filepath.Join(t.TempDir(), "resetcodes-ledger.json"))

	original := ResetAccountQuota
	t.Cleanup(func() { ResetAccountQuota = original })

	var gotUser string
	var gotCfg *config.Config
	ResetAccountQuota = func(cfg *config.Config, userID string) []string {
		gotUser, gotCfg = userID, cfg
		return []string{"claude", "gemini"}
	}

	status, body := redeem(t, "1537840457533366272")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if gotUser != "1537840457533366272" {
		t.Fatalf("hook user = %q, want the requested account", gotUser)
	}
	if gotCfg == nil {
		t.Fatal("hook must receive the proxy config so the wager store can be located")
	}
	if got, want := body["status"], "ok"; got != want {
		t.Fatalf("status field = %v, want %v", got, want)
	}
	families, _ := body["reset_families"].([]any)
	if len(families) != 2 || families[0] != "claude" || families[1] != "gemini" {
		t.Fatalf("reset_families = %v, want [claude gemini]", body["reset_families"])
	}
	if cleared, _ := body["cleared_families"].(float64); cleared != 2 {
		t.Fatalf("cleared_families = %v, want 2", body["cleared_families"])
	}

	// The ledger detail is what the panel and the gateway's history show, so the
	// family list has to survive into it.
	raw, err := os.ReadFile(os.Getenv(envResetcodesLedgerFile))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if !strings.Contains(string(raw), `"detail": "claude,gemini"`) {
		t.Fatalf("ledger must record the cleared families, got %s", raw)
	}
}

// The account that drove the bug report had nothing left to free (its day had
// already rolled over), and the endpoint answered 200 with an empty family list.
// That answer must stay explicit: an empty list means "nothing was freed", and
// the ledger keeps an empty detail rather than inventing a family.
func TestPostResetcodesRedeemReportsAnEmptyReset(t *testing.T) {
	t.Setenv(envResetcodesLedgerFile, filepath.Join(t.TempDir(), "resetcodes-ledger.json"))

	original := ResetAccountQuota
	t.Cleanup(func() { ResetAccountQuota = original })
	ResetAccountQuota = func(*config.Config, string) []string { return nil }

	status, body := redeem(t, "999999999999999999")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	// A JSON array, never null: the gateway must be able to tell "nothing was
	// freed" apart from "the answer did not carry the field".
	if families, ok := body["reset_families"].([]any); !ok || len(families) != 0 {
		t.Fatalf("reset_families = %v (%T), want an empty JSON array", body["reset_families"], body["reset_families"])
	}
	if cleared, _ := body["cleared_families"].(float64); cleared != 0 {
		t.Fatalf("cleared_families = %v, want 0", body["cleared_families"])
	}
	raw, err := os.ReadFile(os.Getenv(envResetcodesLedgerFile))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	// The ledger records the attempt with no detail: that is exactly what a reader
	// (panel history, gateway history) must interpret as "freed nothing".
	var ledger resetcodeLedgerFileData
	if err := json.Unmarshal(raw, &ledger); err != nil {
		t.Fatalf("decode ledger %s: %v", raw, err)
	}
	if len(ledger.Entries) != 1 {
		t.Fatalf("ledger entries = %d, want 1", len(ledger.Entries))
	}
	if got := ledger.Entries[0].Detail; got != "" {
		t.Fatalf("ledger detail = %q, want empty (nothing was freed)", got)
	}
	if got := ledger.Entries[0].Result; got != "ok" {
		t.Fatalf("ledger result = %q, want ok", got)
	}
}

// A redemption without a user id cannot reset anything and must be refused.
func TestPostResetcodesRedeemRequiresUserID(t *testing.T) {
	original := ResetAccountQuota
	t.Cleanup(func() { ResetAccountQuota = original })
	called := false
	ResetAccountQuota = func(*config.Config, string) []string { called = true; return nil }

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/resetcodes/redeem",
		strings.NewReader(`{"user_id":"  "}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	(&Handler{cfg: &config.Config{}}).PostResetcodesRedeem(ctx)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if called {
		t.Fatal("the hook must not run without a user id")
	}
}
