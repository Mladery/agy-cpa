package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// resetAntigravityDisabledModels clears the shared record between tests.
func resetAntigravityDisabledModels(t *testing.T) {
	t.Helper()
	antigravityDisabledModels.mu.Lock()
	antigravityDisabledModels.sets = nil
	antigravityDisabledModels.mu.Unlock()
	t.Cleanup(func() {
		antigravityDisabledModels.mu.Lock()
		antigravityDisabledModels.sets = nil
		antigravityDisabledModels.mu.Unlock()
	})
}

// The catalog names a family; callers ask for one thinking level of it. The
// record must block every level of a barred family.
func TestAntigravityModelDisabledCoversEveryThinkingLevel(t *testing.T) {
	resetAntigravityDisabledModels(t)
	now := time.Now()
	RecordAntigravityDisabledModels("cred.json", []string{"gemini-4-argon"}, now)

	for _, model := range []string{
		"gemini-4-argon",
		"gemini-4-argon-high",
		"gemini-4-argon-medium",
		"gemini-4-argon-low",
		"gemini-4-argon-high(32768)",
		"GEMINI-4-ARGON-HIGH",
	} {
		if !antigravityModelDisabled("cred.json", model, now) {
			t.Errorf("%q was not blocked, but its family is barred", model)
		}
	}
}

// A sibling that merely starts with the same characters is a different model.
func TestAntigravityModelDisabledRespectsSegmentBoundary(t *testing.T) {
	resetAntigravityDisabledModels(t)
	now := time.Now()
	RecordAntigravityDisabledModels("cred.json", []string{"gemini-4-argon"}, now)

	for _, model := range []string{"gemini-4-argonite", "gemini-4-argonx-high", "gemini-4-carbon-high"} {
		if antigravityModelDisabled("cred.json", model, now) {
			t.Errorf("%q was blocked, but only gemini-4-argon is barred", model)
		}
	}
}

// Only the credential that gave the answer is affected: the whole point is that
// two accounts with the same tier label disagree.
func TestAntigravityModelDisabledIsPerCredential(t *testing.T) {
	resetAntigravityDisabledModels(t)
	now := time.Now()
	RecordAntigravityDisabledModels("barred.json", []string{"gemini-4-argon"}, now)
	RecordAntigravityDisabledModels("entitled.json", nil, now)

	if !antigravityModelDisabled("barred.json", "gemini-4-argon-high", now) {
		t.Fatal("the barred credential was not blocked")
	}
	if antigravityModelDisabled("entitled.json", "gemini-4-argon-high", now) {
		t.Fatal("an account whose catalog barred nothing was blocked anyway")
	}
	if antigravityModelDisabled("unknown.json", "gemini-4-argon-high", now) {
		t.Fatal("a credential with no catalog answer was blocked on a guess")
	}
}

// "The catalog listed models and barred none" is an answer and must override an
// older record, otherwise a credential that gains a model stays out until the
// TTL expires.
func TestRecordAntigravityDisabledModelsReplacesEarlierAnswer(t *testing.T) {
	resetAntigravityDisabledModels(t)
	now := time.Now()
	RecordAntigravityDisabledModels("cred.json", []string{"gemini-4-argon"}, now)
	if !antigravityModelDisabled("cred.json", "gemini-4-argon-high", now) {
		t.Fatal("setup: the model should be barred before the second answer")
	}

	RecordAntigravityDisabledModels("cred.json", nil, now.Add(time.Minute))
	if antigravityModelDisabled("cred.json", "gemini-4-argon-high", now.Add(time.Minute)) {
		t.Fatal("the newer answer said nothing is barred, but the old record still blocks")
	}
}

// A record that aged out measures nothing, so it must stop blocking rather than
// keep a credential out on stale evidence.
func TestAntigravityModelDisabledExpires(t *testing.T) {
	resetAntigravityDisabledModels(t)
	now := time.Now()
	RecordAntigravityDisabledModels("cred.json", []string{"gemini-4-argon"}, now)

	after := now.Add(antigravityDisabledModelTTL + time.Minute)
	if antigravityModelDisabled("cred.json", "gemini-4-argon-high", after) {
		t.Fatal("an expired record still blocks the pair")
	}
}

func TestForgetAntigravityDisabledModels(t *testing.T) {
	resetAntigravityDisabledModels(t)
	now := time.Now()
	RecordAntigravityDisabledModels("cred.json", []string{"gemini-4-argon"}, now)
	ForgetAntigravityDisabledModels("cred.json")
	if antigravityModelDisabled("cred.json", "gemini-4-argon-high", now) {
		t.Fatal("a removed credential still has a disabled-model record")
	}
}

func TestRecordAntigravityDisabledModelsIgnoresEmptyAuthID(t *testing.T) {
	resetAntigravityDisabledModels(t)
	RecordAntigravityDisabledModels("  ", []string{"gemini-4-argon"}, time.Now())
	antigravityDisabledModels.mu.Lock()
	n := len(antigravityDisabledModels.sets)
	antigravityDisabledModels.mu.Unlock()
	if n != 0 {
		t.Fatalf("an empty auth id created %d records", n)
	}
}

// The scheduler must act on the catalog verdict: two credentials with the same
// provider and the same (or no) tier label disagree, and only the catalog knows.
//
// Both carry the measured gemini-4 flag, because that flag is a separate gate
// that runs first: without it neither credential would be selectable and the
// test would prove nothing about the catalog. The flag says "this account's
// catalog listed the family at all"; the record says which family ids it listed.
// One credential's record names gemini-4-argon as barred, so the difference has
// to come from the record.
func TestIsAuthBlockedForModelUsesCatalogVerdict(t *testing.T) {
	resetAntigravityDisabledModels(t)
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "user-creds.json")
	raw := `{
		"barred.json":   {"owner_id": "u1", "account_type": "pro-paid", "gemini4": true, "status": "active"},
		"entitled.json": {"owner_id": "u1", "account_type": "pro-paid", "gemini4": true, "status": "active"}
	}`
	if err := os.WriteFile(credsPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write user-creds.json: %v", err)
	}
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	now := time.Now()
	RecordAntigravityDisabledModels("barred.json", []string{"gemini-4-argon"}, now)
	RecordAntigravityDisabledModels("entitled.json", nil, now)

	barred := &Auth{ID: "barred.json", Provider: "antigravity", Status: StatusActive}
	entitled := &Auth{ID: "entitled.json", Provider: "antigravity", Status: StatusActive}

	if blocked, _, _ := isAuthBlockedForModel(barred, "gemini-4-argon-high", now); !blocked {
		t.Fatal("a credential whose catalog bars gemini-4-argon was still selected")
	}
	if blocked, _, _ := isAuthBlockedForModel(entitled, "gemini-4-argon-high", now); blocked {
		t.Fatal("a credential whose catalog bars nothing was excluded")
	}
	// Families the catalog said nothing about stay routable on both.
	for _, model := range []string{"gemini-3.8-flash-high", "claude-sonnet-4-6"} {
		if blocked, _, _ := isAuthBlockedForModel(barred, model, now); blocked {
			t.Errorf("%s was blocked on a credential that only bars gemini-4-argon", model)
		}
	}
}
