package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIs403DisableNote(t *testing.T) {
	cases := []struct {
		note string
		want bool
	}{
		{"403 PERMISSION_DENIED UNSUPPORTED_LOCATION: not eligible", true},
		{"403 PERMISSION_DENIED TOS_VIOLATION: disabled", true},
		{"403 PERMISSION_DENIED VALIDATION_REQUIRED: verify", true},
		{"403 PERMISSION_DENIED: no permission", true},
		{"403 banned: account banned by the backend", true}, // freebuff ban auto-disable
		{"403 country_blocked: anonymous_network", false},   // egress issue, not credential death
		{"", false},
		{"custom note", false},
		{"403 something-not-an-error", false},
	}
	for _, tc := range cases {
		if got := Is403DisableNote(tc.note); got != tc.want {
			t.Errorf("Is403DisableNote(%q) = %v, want %v", tc.note, got, tc.want)
		}
	}
}

func TestPreserveStored403DisableRestoresClobberedState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	// The disable already wrote the file...
	if err := os.WriteFile(path, []byte(`{"disabled":true,"note":"403 PERMISSION_DENIED VALIDATION_REQUIRED: verify your account","access_token":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// ...but a stale refresh clone (no note, disabled=false) is about to persist.
	stale := &Auth{
		ID:       "auth.json",
		Disabled: false,
		Metadata: map[string]any{"access_token": "newtok"},
	}
	PreserveStored403Disable(path, stale)
	if !stale.Disabled {
		t.Fatal("PreserveStored403Disable did not restore Disabled=true")
	}
	if stale.Metadata["disabled"] != true {
		t.Fatalf("metadata disabled = %v, want true", stale.Metadata["disabled"])
	}
	if note, _ := stale.Metadata["note"].(string); note == "" || !Is403DisableNote(note) {
		t.Fatalf("metadata note = %q, want restored 403 note", note)
	}
	if stale.Status != StatusDisabled {
		t.Fatalf("status = %q, want %q", stale.Status, StatusDisabled)
	}
}

func TestPreserveStored403DisableLeavesActiveAuthAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(`{"disabled":true,"note":"disabled via management API"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	active := &Auth{ID: "auth.json", Disabled: false, Metadata: map[string]any{"access_token": "tok"}}
	PreserveStored403Disable(path, active)
	if active.Disabled {
		t.Fatal("active auth must not be disabled by a non-403 note")
	}
}

func TestPreserveStored403DisableReappliesEvenWhenFileFlagReverted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	// The note is the source of truth: even if a stale persist already reverted
	// the disabled flag to false, the presence of a 403 note must re-disable.
	if err := os.WriteFile(path, []byte(`{"disabled":false,"note":"403 PERMISSION_DENIED TOS_VIOLATION: old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := &Auth{ID: "auth.json", Disabled: false, Metadata: map[string]any{"access_token": "tok"}}
	PreserveStored403Disable(path, stale)
	if !stale.Disabled {
		t.Fatal("stale persist must be re-disabled by the surviving 403 note")
	}
	if note, _ := stale.Metadata["note"].(string); note == "" {
		t.Fatal("note must be restored onto the stale clone")
	}
}
