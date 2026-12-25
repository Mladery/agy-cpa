package executor

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestMarkAntigravityCredential403Disabled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "antigravity-test@example.com.json")
	auth := &cliproxyauth.Auth{
		ID:    "antigravity-test@example.com.json",
		Label: "test",
		Attributes: map[string]string{
			cliproxyauth.AttributePath: path,
		},
	}

	if err := os.WriteFile(path, []byte(`{"type":"antigravity","email":"test@example.com","project_id":"p-1"}`), 0o600); err != nil {
		t.Fatalf("seed auth file: %v", err)
	}

	markAntigravityCredential403Disabled(auth, []byte(`{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`))

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read auth file after disable: %v", err)
	}
	if !bytes.Contains(data, []byte(`"disabled":true`)) {
		t.Fatalf("expected disabled:true in auth file, got: %s", data)
	}
	// Original fields must be preserved.
	if !bytes.Contains(data, []byte(`"project_id":"p-1"`)) {
		t.Fatalf("original metadata lost after disable: %s", data)
	}
	// The disable reason must be recorded as the note.
	if !bytes.Contains(data, []byte(`TOS_VIOLATION`)) {
		t.Fatalf("expected 403 reason in note, got: %s", data)
	}

	// Second call is a no-op and must not rewrite the file content (guard map hit).
	before, _ := os.ReadFile(path)
	markAntigravityCredential403Disabled(auth, []byte(`{}`))
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatalf("second disable call rewrote the file")
	}

	// Already-disabled auth: no crash, no write.
	disabledAuth := &cliproxyauth.Auth{ID: "already-disabled.json", Disabled: true}
	markAntigravityCredential403Disabled(disabledAuth, nil)

	// Auth without a file path: no crash.
	noPath := &cliproxyauth.Auth{ID: "no-path.json"}
	markAntigravityCredential403Disabled(noPath, nil)
}
