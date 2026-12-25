package auth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type testTokenStorage struct {
	meta map[string]any
}

func (s *testTokenStorage) SetMetadata(meta map[string]any) { s.meta = meta }

func (s *testTokenStorage) SaveTokenToFile(authFilePath string) error {
	raw, err := json.Marshal(s.meta)
	if err != nil {
		return err
	}
	return os.WriteFile(authFilePath, raw, 0o600)
}

func TestFileTokenStore_Save_DisabledPersistsFlagForTokenStorage(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "disabled.json")

	if err := os.WriteFile(path, []byte(`{"type":"test","disabled":true}`), 0o600); err != nil {
		t.Fatalf("seed auth file: %v", err)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	storage := &testTokenStorage{}

	auth := &cliproxyauth.Auth{
		ID:       "disabled.json",
		Provider: "test",
		FileName: "disabled.json",
		Disabled: true,
		Storage:  storage,
		Metadata: map[string]any{"type": "test"},
	}

	if _, err := store.Save(ctx, auth); err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read auth file: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("unmarshal auth file: %v", err)
	}
	if disabled, _ := meta["disabled"].(bool); !disabled {
		t.Fatalf("disabled=%v, want true (raw=%s)", meta["disabled"], string(raw))
	}
}

// A disabled credential without a project id is loaded without any project
// discovery round trip, so no upstream call is attempted and the file on disk is
// left exactly as it was.
//
// Context for the behaviour being pinned: every antigravity auth file lacking a
// project id used to be sent through project discovery, disabled ones included.
// A production start-up stalled for hours inside that path with dozens of such
// leftovers, and each successful discovery also rewrote the file. What this test
// asserts is the local, deterministic part of the fix: the file is not rewritten
// and the credential comes back marked disabled. It cannot reproduce the stall
// itself, because the token here is deliberately unusable and a live-but-silent
// upstream is what produced the hang.
func TestFileTokenStore_SkipsProjectDiscoveryForDisabledCredentials(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "antigravity-disabled-no-project.json")

	// Deliberately unusable token: discovery, if it ran, would fail against the
	// upstream rather than succeed and rewrite the file.
	seed := `{"type":"antigravity","access_token":"ya29.disabled-no-project","refresh_token":"1//r","email":"c@example.invalid","disabled":true}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatalf("seed auth file: %v", err)
	}
	before, errStat := os.Stat(path)
	if errStat != nil {
		t.Fatalf("stat seeded file: %v", errStat)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)

	start := time.Now()
	auths, err := store.List(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("List() took %v for a disabled credential, want no upstream round trip", elapsed)
	}
	if len(auths) != 1 {
		t.Fatalf("List() returned %d auths, want 1", len(auths))
	}
	if !auths[0].Disabled {
		t.Fatalf("auth Disabled = false, want true for a disabled credential")
	}

	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read auth file: %v", errRead)
	}
	if string(raw) != seed {
		t.Fatalf("auth file was rewritten while loading a disabled credential:\n got %s\nwant %s", string(raw), seed)
	}
	after, errStatAfter := os.Stat(path)
	if errStatAfter != nil {
		t.Fatalf("stat auth file: %v", errStatAfter)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("auth file mtime changed from %v to %v, want untouched", before.ModTime(), after.ModTime())
	}
}
