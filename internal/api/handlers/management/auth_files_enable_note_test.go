package management

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// TestExplicitEnableClearsStale403Note pins the counterpart of the 403
// auto-disable: the stored 403 note is authoritative and is re-applied on every
// persist, so a deliberate re-enable has to clear it or the enable would be
// silently undone minutes later.
func TestExplicitEnableClearsStale403Note(t *testing.T) {
	auth := &coreauth.Auth{
		ID:       "dead.json",
		Disabled: true,
		Metadata: map[string]any{
			"disabled": true,
			"note":     "403 PERMISSION_DENIED: The caller does not have permission",
		},
	}
	applyAuthDisabledState(auth, false)
	if auth.Disabled {
		t.Fatal("explicit enable must mark the auth active")
	}
	if _, ok := auth.Metadata["note"]; ok {
		t.Fatalf("stale 403 note survived an explicit enable: %v", auth.Metadata["note"])
	}
	if disabled, _ := auth.Metadata["disabled"].(bool); disabled {
		t.Fatalf("metadata disabled = %v, want false", auth.Metadata["disabled"])
	}
}

func TestExplicitEnableKeepsUnrelatedNote(t *testing.T) {
	auth := &coreauth.Auth{
		ID:       "ok.json",
		Disabled: true,
		Metadata: map[string]any{"disabled": true, "note": "temporary quota ban"},
	}
	applyAuthDisabledState(auth, false)
	if got, _ := auth.Metadata["note"].(string); got != "temporary quota ban" {
		t.Fatalf("note = %q, want it preserved for non-403 notes", got)
	}
}

func TestSetSourceAuthFileDisabledClearsStale403Note(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dead.json")
	body := `{"disabled":true,"note":"403 PERMISSION_DENIED VALIDATION_REQUIRED: verify your account","token":"tok"}`
	if errWrite := os.WriteFile(path, []byte(body), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errSet := setSourceAuthFileDisabled(path, false); errSet != nil {
		t.Fatal(errSet)
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	var parsed map[string]any
	if errUnmarshal := json.Unmarshal(raw, &parsed); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if disabled, _ := parsed["disabled"].(bool); disabled {
		t.Fatal("file still disabled after enable")
	}
	if _, ok := parsed["note"]; ok {
		t.Fatalf("stale 403 note survived on disk: %v", parsed["note"])
	}
	if parsed["token"] != "tok" {
		t.Fatalf("token field was lost: %v", parsed["token"])
	}
}
