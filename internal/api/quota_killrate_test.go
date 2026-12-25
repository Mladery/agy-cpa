package api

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

// The note an executor writes is the only record of why a credential left the
// pool, so the parser has to read the exact tokens the executors emit and must
// never fall back to a substring search: the detail after the colon is arbitrary
// upstream prose and can contain any word, including another reason code.
func TestAntigravityNoteReason(t *testing.T) {
	cases := []struct {
		name      string
		note      string
		wantCode  string
		wantGuest bool
	}{
		{"tos", "403 PERMISSION_DENIED TOS_VIOLATION: This service has been disabled in this account.", "TOS_VIOLATION", true},
		{"validation", "403 PERMISSION_DENIED VALIDATION_REQUIRED: Verify your account to continue.", "VALIDATION_REQUIRED", true},
		{"subscription", "403 PERMISSION_DENIED SUBSCRIPTION_REQUIRED: You do not have access.", "SUBSCRIPTION_REQUIRED", true},
		{"bare permission denied", "403 PERMISSION_DENIED: The caller does not have permission", "PERMISSION_DENIED", true},
		{"no colon", "403 PERMISSION_DENIED TOS_VIOLATION", "TOS_VIOLATION", true},
		{"status only", "403", "403", true},
		{"surrounding space", "  403 PERMISSION_DENIED TOS_VIOLATION: x  ", "TOS_VIOLATION", true},
		{"lower case still classifies", "403 permission_denied tos_violation: x", "TOS_VIOLATION", true},

		// Reverse controls: these must NOT be read as disable notes.
		{"empty", "", "", false},
		{"blank", "   ", "", false},
		{"no 403 prefix", "UNSUPPORTED_LOCATION: region not supported", "", false},
		{"free text", "hello: world", "", false},
		{"detail mentions another reason", "403 PERMISSION_DENIED SUBSCRIPTION_REQUIRED: see TOS_VIOLATION docs", "SUBSCRIPTION_REQUIRED", true},
	}
	for _, tc := range cases {
		code, isNote := antigravityNoteReason(tc.note)
		if code != tc.wantCode || isNote != tc.wantGuest {
			t.Errorf("%s: antigravityNoteReason(%q) = (%q, %v), want (%q, %v)",
				tc.name, tc.note, code, isNote, tc.wantCode, tc.wantGuest)
		}
	}
}

func writeAuthFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// The pool is defined by the same "type" field the rest of the proxy resolves a
// provider from, so anything else in the directory must stay out of the numbers.
func TestCollectKillRateSeparatesBansFromUnsupported(t *testing.T) {
	dir := t.TempDir()
	writeAuthFile(t, dir, "antigravity-a.json", `{"type":"antigravity"}`)
	writeAuthFile(t, dir, "antigravity-b.json", `{"type":"antigravity","disabled":false}`)
	writeAuthFile(t, dir, "credential-c.json",
		`{"type":"antigravity","disabled":true,"note":"403 PERMISSION_DENIED TOS_VIOLATION: This service has been disabled in this account."}`)
	writeAuthFile(t, dir, "credential-d.json",
		`{"type":"antigravity","disabled":true,"note":"403 PERMISSION_DENIED: The caller does not have permission"}`)
	writeAuthFile(t, dir, "credential-e.json",
		`{"type":"antigravity","disabled":true,"note":"403 PERMISSION_DENIED VALIDATION_REQUIRED: Verify your account."}`)

	// Reverse controls: none of these belong to the Antigravity pool.
	writeAuthFile(t, dir, "freebuff-f.json", `{"type":"freebuff","disabled":true,"note":"403 banned: x"}`)
	writeAuthFile(t, dir, "typeless-g.json", `{"disabled":true}`)
	// The logs directory holds runtime state (model-gate.json, sea-cash.json …)
	// that is not a credential at all; the scan is top level only.
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	writeAuthFile(t, filepath.Join(dir, "logs"), "model-gate.json", `{"type":"antigravity"}`)
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}

	server := &Server{cfg: &config.Config{AuthDir: dir}}
	got := server.collectKillRate()

	if got.Total != 5 {
		t.Fatalf("total = %d, want 5 (only type=antigravity files)", got.Total)
	}
	if got.Dead != 3 || got.Alive != 2 {
		t.Fatalf("dead/alive = %d/%d, want 3/2", got.Dead, got.Alive)
	}
	if got.RealKilled != 1 {
		t.Fatalf("real_killed = %d, want 1 (TOS_VIOLATION only)", got.RealKilled)
	}
	if got.Unsupported != 1 {
		t.Fatalf("unsupported = %d, want 1 (bare PERMISSION_DENIED is not a ban)", got.Unsupported)
	}
	if want := 1.0 / 5.0; got.RealKillRate != want {
		t.Fatalf("real_kill_rate = %v, want %v", got.RealKillRate, want)
	}
	if want := 3.0 / 5.0; got.DisabledRatio != want {
		t.Fatalf("disabled_ratio = %v, want %v", got.DisabledRatio, want)
	}

	// The ban bucket has to be first: it is the number the page leads with.
	if len(got.Reasons) == 0 || got.Reasons[0].Reason != antigravityReasonTOSViolation {
		t.Fatalf("first reason = %+v, want %s", got.Reasons, antigravityReasonTOSViolation)
	}
	if !got.Reasons[0].IsBan {
		t.Fatalf("the TOS_VIOLATION bucket must be flagged as a ban: %+v", got.Reasons[0])
	}
	// Every reason row must add up to the pool, or the page would show a
	// breakdown that contradicts its own headline number.
	sum := 0
	for _, row := range got.Reasons {
		sum += row.Total
		if row.Total != row.Dead+row.Alive {
			t.Fatalf("row %s: total %d != dead %d + alive %d", row.Reason, row.Total, row.Dead, row.Alive)
		}
	}
	if sum != got.Total {
		t.Fatalf("reason rows sum to %d, want the pool total %d", sum, got.Total)
	}
}

// An empty pool must not divide by zero or report a rate.
func TestCollectKillRateEmptyPool(t *testing.T) {
	server := &Server{cfg: &config.Config{AuthDir: t.TempDir()}}
	got := server.collectKillRate()
	if got.Total != 0 || got.RealKillRate != 0 || got.DisabledRatio != 0 {
		t.Fatalf("empty pool = %+v, want zeroed counters", got)
	}
	if got.GeneratedAt == "" {
		t.Fatal("generated_at must be stamped even when the pool is empty")
	}
}

// The endpoint is public, so the payload must carry aggregate counts only: no
// mailbox, no project id, no file name may leak through the JSON.
func TestKillRateEndpointLeaksNoCredentialIdentity(t *testing.T) {
	dir := t.TempDir()
	writeAuthFile(t, dir, "credential-secret@example.com.json",
		`{"type":"antigravity","disabled":true,"email":"secret@example.com","project_id":"secret-project","refresh_token":"1//secret","note":"403 PERMISSION_DENIED TOS_VIOLATION: x"}`)

	server := &Server{cfg: &config.Config{AuthDir: dir}}
	engine := gin.New()
	engine.GET("/api/quota/killrate", server.handleQuotaKillRate)

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/quota/killrate?force=1", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	for _, secret := range []string{"secret@example.com", "secret-project", "1//secret", "credential-secret"} {
		if strings.Contains(body, secret) {
			t.Fatalf("response leaks %q: %s", secret, body)
		}
	}
	var payload killRateSnapshot
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if payload.Total != 1 || payload.RealKilled != 1 {
		t.Fatalf("payload = %+v, want a single counted ban", payload)
	}
}
