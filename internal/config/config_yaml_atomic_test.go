package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func assertNoTempLeftovers(t *testing.T, dir string) {
	t.Helper()
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		t.Fatalf("failed to read dir %s: %v", dir, errRead)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

// TestWriteFileAtomicSwapsInode pins the mechanism: the destination must be replaced by a
// rename, which changes the file identity. A truncate-in-place writer (the previous os.Create
// implementation) keeps the same file and fails this test.
//
// Skipped on Windows: os.SameFile compares the volume/file-index pair, and Go's Windows Stat
// path does not populate them reliably - it reports the same identity for two files that a
// rename demonstrably exchanged (verified on this checkout). The POSIX guarantee is verified
// on the target platform (Linux) instead.
func TestWriteFileAtomicSwapsInode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.SameFile cannot distinguish files on Windows; identity is verified on Linux")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if errSeed := os.WriteFile(path, []byte("port: 8317\n"), 0o600); errSeed != nil {
		t.Fatalf("failed to seed config: %v", errSeed)
	}
	before, errStat := os.Stat(path)
	if errStat != nil {
		t.Fatalf("stat before failed: %v", errStat)
	}

	if errWrite := writeFileAtomic(path, []byte("port: 9090\n")); errWrite != nil {
		t.Fatalf("writeFileAtomic failed: %v", errWrite)
	}

	after, errStat := os.Stat(path)
	if errStat != nil {
		t.Fatalf("stat after failed: %v", errStat)
	}
	if os.SameFile(before, after) {
		t.Fatal("destination unchanged: file was truncated in place instead of replaced")
	}

	got, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read back failed: %v", errRead)
	}
	if string(got) != "port: 9090\n" {
		t.Fatalf("unexpected content: %q", string(got))
	}
	if perm := after.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected permissions 0600 to be preserved, got %o", perm)
	}
	assertNoTempLeftovers(t, dir)
}

// TestWriteFileAtomicNeverExposesPartialContent floods readers while a large payload is
// rewritten repeatedly. The reader must only ever observe a complete file: a truncating
// writer would let it catch the empty or half-written window, which is exactly how a
// production config was hot-loaded with port 0. A failed replace is tolerated but must also
// leave a complete file behind.
func TestWriteFileAtomicNeverExposesPartialContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	payload := []byte(strings.Repeat("# comment line\nport: 8317\nauth-dir: /opt/x/auths\n", 500))
	if errSeed := os.WriteFile(path, payload, 0o644); errSeed != nil {
		t.Fatalf("failed to seed config: %v", errSeed)
	}
	want := len(payload)

	var reads, truncated, failedReplaces int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			data, errRead := os.ReadFile(path)
			if errRead != nil {
				// Losing the race against the replace is not a correctness violation.
				continue
			}
			atomic.AddInt64(&reads, 1)
			if len(data) != want {
				atomic.AddInt64(&truncated, 1)
			}
		}
	}()

	for i := 0; i < 150; i++ {
		if errWrite := writeFileAtomic(path, payload); errWrite != nil {
			atomic.AddInt64(&failedReplaces, 1)
			data, errRead := os.ReadFile(path)
			if errRead == nil && len(data) != want {
				close(stop)
				<-done
				t.Fatalf("failed replace left a partial file at iteration %d: %d bytes", i, len(data))
			}
		}
	}
	close(stop)
	<-done

	if got := atomic.LoadInt64(&reads); got == 0 {
		t.Fatal("reader made no successful read: the test proved nothing")
	}
	if got := atomic.LoadInt64(&truncated); got != 0 {
		t.Fatalf("%d of %d reads observed a partial/empty config", got, atomic.LoadInt64(&reads))
	}
	assertNoTempLeftovers(t, dir)
	t.Logf("reads=%d failedReplaces=%d", atomic.LoadInt64(&reads), atomic.LoadInt64(&failedReplaces))
}

// TestSaveConfigPreserveCommentsRoundTrip is the positive control: the atomic writer must not
// have broken ordinary saving. Fields change, comments survive, nothing is left behind.
func TestSaveConfigPreserveCommentsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auths")
	if errMkdir := os.MkdirAll(authDir, 0o755); errMkdir != nil {
		t.Fatalf("failed to create auth dir: %v", errMkdir)
	}
	path := filepath.Join(dir, "config.yaml")
	seed := "# listener port\nport: 8317\n\n# credential directory\nauth-dir: " + authDir + "\n\ndebug: false\n"
	if errSeed := os.WriteFile(path, []byte(seed), 0o644); errSeed != nil {
		t.Fatalf("failed to seed config: %v", errSeed)
	}

	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatalf("LoadConfig failed: %v", errLoad)
	}
	cfg.Port = 9090
	if errSave := SaveConfigPreserveComments(path, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments failed: %v", errSave)
	}

	reloaded, errReload := LoadConfig(path)
	if errReload != nil {
		t.Fatalf("reload failed: %v", errReload)
	}
	if reloaded.Port != 9090 {
		t.Fatalf("expected port 9090 after save, got %d", reloaded.Port)
	}
	if reloaded.AuthDir != authDir {
		t.Fatalf("expected auth-dir %q to survive the save, got %q", authDir, reloaded.AuthDir)
	}

	// A second save on the file produced by the first one must work too: the atomic writer
	// must not leave the destination in a state it cannot read back (e.g. a stale temp name).
	reloaded.Port = 8318
	if errSave := SaveConfigPreserveComments(path, reloaded); errSave != nil {
		t.Fatalf("second SaveConfigPreserveComments failed: %v", errSave)
	}
	third, errThird := LoadConfig(path)
	if errThird != nil {
		t.Fatalf("third load failed: %v", errThird)
	}
	if third.Port != 8318 || third.AuthDir != authDir {
		t.Fatalf("second save lost fields: port=%d auth-dir=%q", third.Port, third.AuthDir)
	}

	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read back failed: %v", errRead)
	}
	if !strings.Contains(string(raw), "# listener port") {
		t.Fatal("comment was lost by the save")
	}
	assertNoTempLeftovers(t, dir)
}

// TestSaveConfigPreserveCommentsUpdateNestedScalarAtomic covers the second write path, which
// LoadConfig uses to persist a hashed management secret key.
func TestSaveConfigPreserveCommentsUpdateNestedScalarAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if errSeed := os.WriteFile(path, []byte("port: 8317\nremote-management:\n  secret-key: \"\"\n"), 0o644); errSeed != nil {
		t.Fatalf("failed to seed config: %v", errSeed)
	}

	if errSave := SaveConfigPreserveCommentsUpdateNestedScalar(path, []string{"remote-management", "secret-key"}, "$2b$hashed"); errSave != nil {
		t.Fatalf("nested scalar update failed: %v", errSave)
	}

	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read back failed: %v", errRead)
	}
	if !strings.Contains(string(raw), "$2b$hashed") {
		t.Fatalf("updated value missing from config: %s", string(raw))
	}
	if !strings.Contains(string(raw), "port: 8317") {
		t.Fatalf("unrelated keys were dropped by the nested update: %s", string(raw))
	}
	assertNoTempLeftovers(t, dir)
}

// TestWriteFileAtomicKeepsOldFileOnFailure checks the failure path does not destroy the
// destination: the temp file is written elsewhere and cleanup must not touch the target.
func TestWriteFileAtomicKeepsOldFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if errSeed := os.WriteFile(path, []byte("port: 8317\n"), 0o644); errSeed != nil {
		t.Fatalf("failed to seed config: %v", errSeed)
	}

	// A regular file cannot act as a directory, so creating the temp file fails.
	broken := filepath.Join(path, "nested.yaml")
	if errWrite := writeFileAtomic(broken, []byte("port: 1\n")); errWrite == nil {
		t.Fatal("expected writeFileAtomic to fail for a target under a regular file")
	}

	got, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("original config unreadable after failed write: %v", errRead)
	}
	if string(got) != "port: 8317\n" {
		t.Fatalf("original config was modified by a failed write: %q", string(got))
	}
	assertNoTempLeftovers(t, dir)
}
