package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestManagerPersistKeepsStored403Disable is the regression guard for the 403
// storm: the manager's token-refresh persist must not write disabled=false back
// over a credential the executor already killed with 403.
func TestManagerPersistKeepsStored403Disable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dead.json")
	if errWrite := os.WriteFile(path, []byte(`{"disabled":false,"note":"403 PERMISSION_DENIED: The caller does not have permission"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	mgr := NewManager(&countingStore{}, nil, nil)
	clone := &Auth{
		ID:         "dead.json",
		Provider:   "antigravity",
		Metadata:   map[string]any{"type": "antigravity", "token": "fresh"},
		Attributes: map[string]string{AttributePath: path},
	}
	if errPersist := mgr.persist(context.Background(), clone); errPersist != nil {
		t.Fatalf("persist returned error: %v", errPersist)
	}
	if !clone.Disabled {
		t.Fatal("persist resurrected a 403-disabled credential")
	}
	if got, _ := clone.Metadata["disabled"].(bool); !got {
		t.Fatalf("persisted metadata disabled = %v, want true", clone.Metadata["disabled"])
	}
	if note, _ := clone.Metadata["note"].(string); !Is403DisableNote(note) {
		t.Fatalf("persisted metadata note = %q, want the stored 403 note", note)
	}
}

// TestPreserveStored403DisableUsesAttributePath covers the persist-path hook:
// the credential path travels in the auth attributes, and wiring it there is
// what stops a stale token refresh from resurrecting a dead credential.
func TestPreserveStored403DisableUsesAttributePath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dead.json")
	if errWrite := os.WriteFile(path, []byte(`{"disabled":false,"note":"403 PERMISSION_DENIED: The caller does not have permission","token":"old"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	// The refresh clone was taken before the 403: it shares the metadata map but
	// still carries Disabled=false.
	clone := &Auth{
		ID:         "dead.json",
		Disabled:   false,
		Metadata:   map[string]any{"token": "new"},
		Attributes: map[string]string{AttributePath: " " + path + " "},
	}
	preserveStored403Disable(clone)

	if !clone.Disabled {
		t.Fatal("stale clone must be re-disabled from the stored 403 note")
	}
	if clone.Status != StatusDisabled {
		t.Fatalf("status = %q, want %q", clone.Status, StatusDisabled)
	}
	if got, _ := clone.Metadata["disabled"].(bool); !got {
		t.Fatalf("metadata disabled = %v, want true", clone.Metadata["disabled"])
	}
	if note, _ := clone.Metadata["note"].(string); !Is403DisableNote(note) {
		t.Fatalf("metadata note = %q, want the stored 403 note", note)
	}
}

func TestPreserveStored403DisableWithoutPathIsNoop(t *testing.T) {
	clone := &Auth{ID: "runtime-only", Metadata: map[string]any{"token": "new"}}
	preserveStored403Disable(clone)
	if clone.Disabled {
		t.Fatal("auth without a file path must be left untouched")
	}
	preserveStored403Disable(nil)
}
