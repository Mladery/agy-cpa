package management

import (
	"os"
	"path/filepath"
	"testing"
)

// writeCredState drops a credential-health file at the path the checker reads.
func writeCredState(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user-creds.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write cred state: %v", err)
	}
	t.Setenv("CPA_USER_CREDS_FILE", path)
}

// TestValidateDailyQuotaCredentialsReadsLiveness pins the field the portal
// actually writes. It records the health verdict as "liveness", while the
// checker originally read only "status", so a pool full of live credentials
// reported itself as empty and the daily quota could never be enabled.
func TestValidateDailyQuotaCredentialsReadsLiveness(t *testing.T) {
	writeCredState(t, `{"a.json":{"disabled":false,"liveness":"active"}}`)

	h := &Handler{}
	if err := h.validateDailyQuotaCredentials(); err != nil {
		t.Fatalf("liveness=active must satisfy the check: %v", err)
	}
}

// TestValidateDailyQuotaCredentialsAcceptsStatusField keeps the gateway-side
// spelling working: both names must be honoured, not either/or.
func TestValidateDailyQuotaCredentialsAcceptsStatusField(t *testing.T) {
	writeCredState(t, `{"a.json":{"disabled":false,"status":"active"}}`)

	h := &Handler{}
	if err := h.validateDailyQuotaCredentials(); err != nil {
		t.Fatalf("status=active must satisfy the check: %v", err)
	}
}

// TestValidateDailyQuotaCredentialsRejectsNoLiveCredential is the negative
// direction: disabled entries never count, and a non-active verdict does not.
func TestValidateDailyQuotaCredentialsRejectsNoLiveCredential(t *testing.T) {
	writeCredState(t, `{"a.json":{"disabled":true,"liveness":"active"},"b.json":{"disabled":false,"liveness":"dead"}}`)

	h := &Handler{}
	if err := h.validateDailyQuotaCredentials(); err == nil {
		t.Fatal("expected the check to fail with no live credential")
	}
}

// TestValidateDailyQuotaCredentialsUsesAvailableFallback covers the older file
// shape that carried only a boolean.
func TestValidateDailyQuotaCredentialsUsesAvailableFallback(t *testing.T) {
	writeCredState(t, `{"a.json":{"disabled":false,"available":true}}`)

	h := &Handler{}
	if err := h.validateDailyQuotaCredentials(); err != nil {
		t.Fatalf("available=true must satisfy the check: %v", err)
	}
}
