package watcher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func writeConfigFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("failed to write config %s: %v", path, err)
	}
}

// writeConfigAtomic reproduces what config.SaveConfigPreserveComments does on disk: write a
// sibling temp file, then rename it over the destination.
func writeConfigAtomic(t *testing.T, path string, port int, authDir string) {
	t.Helper()
	body := fmt.Sprintf("port: %d\nauth-dir: %s\n", port, authDir)
	tmp := filepath.Join(filepath.Dir(path), "config.yaml.tmp-"+strconv.Itoa(port))
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("failed to atomically replace config: %v", err)
	}
}

// TestConfigRegressionReason covers both the detections and, just as importantly, the
// transitions that must NOT be flagged - otherwise the guard would be a blanket rejection
// that silently disables hot reload.
func TestConfigRegressionReason(t *testing.T) {
	longAuth := "/opt/cli-proxy-api/auths"
	cases := []struct {
		name        string
		active      *config.Config
		fileAuthDir string
		mirrored    string
		next        *config.Config
		wantFlag    bool
	}{
		{
			name:        "legitimate port change",
			active:      &config.Config{Port: 8317, AuthDir: longAuth},
			fileAuthDir: longAuth,
			next:        &config.Config{Port: 9090, AuthDir: longAuth},
			wantFlag:    false,
		},
		{
			name:        "port dropped to zero",
			active:      &config.Config{Port: 8317, AuthDir: longAuth},
			fileAuthDir: longAuth,
			next:        &config.Config{Port: 0, AuthDir: longAuth},
			wantFlag:    true,
		},
		{
			name:        "port was never configured",
			active:      &config.Config{Port: 0, AuthDir: longAuth},
			fileAuthDir: longAuth,
			next:        &config.Config{Port: 0, AuthDir: longAuth},
			wantFlag:    false,
		},
		{
			name:        "auth-dir absent in the file, still absent",
			active:      &config.Config{Port: 8317},
			fileAuthDir: "",
			next:        &config.Config{Port: 8317},
			wantFlag:    false,
		},
		{
			name:        "auth-dir added where none existed",
			active:      &config.Config{Port: 8317},
			fileAuthDir: "",
			next:        &config.Config{Port: 8317, AuthDir: longAuth},
			wantFlag:    false,
		},
		{
			name:        "auth-dir removed from the file",
			active:      &config.Config{Port: 8317, AuthDir: longAuth},
			fileAuthDir: longAuth,
			next:        &config.Config{Port: 8317},
			wantFlag:    true,
		},
		{
			name:        "auth-dir reduced to whitespace",
			active:      &config.Config{Port: 8317, AuthDir: longAuth},
			fileAuthDir: longAuth,
			next:        &config.Config{Port: 8317, AuthDir: "   "},
			wantFlag:    true,
		},
		{
			name:        "auth-dir removed but pinned by the token store",
			active:      &config.Config{Port: 8317, AuthDir: longAuth},
			fileAuthDir: longAuth,
			mirrored:    longAuth,
			next:        &config.Config{Port: 8317},
			wantFlag:    false,
		},
		{
			name:        "no previous config",
			active:      nil,
			fileAuthDir: longAuth,
			next:        &config.Config{Port: 0},
			wantFlag:    false,
		},
		{
			name:        "next config missing",
			active:      &config.Config{Port: 8317},
			fileAuthDir: longAuth,
			next:        nil,
			wantFlag:    false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			w := &Watcher{mirroredAuthDir: tc.mirrored, lastFileAuthDir: tc.fileAuthDir}
			w.config = tc.active
			got := w.configRegressionReason(tc.next)
			if tc.wantFlag && got == "" {
				t.Fatal("expected the transition to be flagged as a regression")
			}
			if !tc.wantFlag && got != "" {
				t.Fatalf("innocent transition was flagged: %s", got)
			}
		})
	}
}

func assertActiveConfig(t *testing.T, w *Watcher, port int, authDir string) {
	t.Helper()
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	if w.config == nil {
		t.Fatal("active config is nil")
	}
	if w.config.Port != port || w.config.AuthDir != authDir {
		t.Fatalf("active config was changed unexpectedly: port=%d auth-dir=%q", w.config.Port, w.config.AuthDir)
	}
}

// TestReloadConfigRefusesDamagedRewrite is the end-to-end guard test: a truncated config must
// not replace the running one, and the clients must not be reloaded from it.
func TestReloadConfigRefusesDamagedRewrite(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatalf("failed to create auth dir: %v", err)
	}
	configPath := filepath.Join(dir, "config.yaml")

	// prepare starts from a healthy file so SetConfig records the auth-dir the file carries.
	prepare := func(t *testing.T) (*Watcher, *int32) {
		t.Helper()
		writeConfigFile(t, configPath, fmt.Sprintf("port: 8317\nauth-dir: %s\n", authDir))
		var reloads int32
		w := &Watcher{
			configPath:     configPath,
			authDir:        authDir,
			lastAuthHashes: make(map[string]string),
			reloadCallback: func(*config.Config) { atomic.AddInt32(&reloads, 1) },
		}
		w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})
		if w.lastFileAuthDir == "" {
			t.Fatal("test setup failed: the file auth-dir was not recorded")
		}
		return w, &reloads
	}

	t.Run("port lost", func(t *testing.T) {
		w, reloads := prepare(t)
		writeConfigFile(t, configPath, "debug: true\n")

		if ok := w.reloadConfig(); ok {
			t.Fatal("damaged config was accepted by the hot-reload path")
		}
		assertActiveConfig(t, w, 8317, authDir)
		if got := atomic.LoadInt32(reloads); got != 0 {
			t.Fatalf("clients were reloaded from a damaged config (%d callbacks)", got)
		}
	})

	t.Run("auth-dir lost while port survives", func(t *testing.T) {
		w, reloads := prepare(t)
		// Only the auth-dir is gone. The port check cannot catch this, so a pass here proves
		// the auth-dir check works on its own rather than by accident.
		writeConfigFile(t, configPath, "port: 8317\n")

		if ok := w.reloadConfig(); ok {
			t.Fatal("config that lost its auth-dir was accepted")
		}
		assertActiveConfig(t, w, 8317, authDir)
		if got := atomic.LoadInt32(reloads); got != 0 {
			t.Fatalf("clients were reloaded from a damaged config (%d callbacks)", got)
		}
	})
}

// TestReloadConfigAcceptsLegitimateEdits is the positive control for the guard: ordinary
// edits must still hot-load, otherwise the guard would silently disable hot reload entirely.
func TestReloadConfigAcceptsLegitimateEdits(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatalf("failed to create auth dir: %v", err)
	}
	configPath := filepath.Join(dir, "config.yaml")

	t.Run("port change", func(t *testing.T) {
		writeConfigFile(t, configPath, fmt.Sprintf("port: 9090\nauth-dir: %s\n", authDir))
		w := &Watcher{
			configPath:     configPath,
			authDir:        authDir,
			lastAuthHashes: make(map[string]string),
		}
		w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})
		if ok := w.reloadConfig(); !ok {
			t.Fatal("a legitimate port change was refused")
		}
		w.clientsMutex.RLock()
		defer w.clientsMutex.RUnlock()
		if w.config.Port != 9090 {
			t.Fatalf("expected port 9090 to be applied, got %d", w.config.Port)
		}
	})

	t.Run("auth-dir filled in", func(t *testing.T) {
		writeConfigFile(t, configPath, fmt.Sprintf("port: 8317\nauth-dir: %s\n", authDir))
		w := &Watcher{
			configPath:     configPath,
			authDir:        authDir,
			lastAuthHashes: make(map[string]string),
		}
		w.SetConfig(&config.Config{Port: 8317})
		if ok := w.reloadConfig(); !ok {
			t.Fatal("adding an auth-dir was refused")
		}
		w.clientsMutex.RLock()
		defer w.clientsMutex.RUnlock()
		if w.config.AuthDir == "" {
			t.Fatal("auth-dir was not applied")
		}
	})

	t.Run("deployment that never sets auth-dir in the file", func(t *testing.T) {
		// Nothing can be "lost" when the file never carried an auth-dir, so edits must keep
		// hot-reloading. This is the control that proves the auth-dir check is not a blanket
		// rejection for such deployments.
		writeConfigFile(t, configPath, "port: 8317\n")
		w := &Watcher{
			configPath:     configPath,
			authDir:        authDir,
			lastAuthHashes: make(map[string]string),
		}
		w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})
		if w.lastFileAuthDir != "" {
			t.Fatalf("expected no file auth-dir to be recorded, got %q", w.lastFileAuthDir)
		}

		writeConfigFile(t, configPath, "port: 9090\n")
		if ok := w.reloadConfig(); !ok {
			t.Fatal("a deployment without auth-dir in the file must keep hot-reloading")
		}
		w.clientsMutex.RLock()
		defer w.clientsMutex.RUnlock()
		if w.config.Port != 9090 {
			t.Fatalf("expected port 9090, got %d", w.config.Port)
		}
	})
}

// TestStartWatchesConfigDirectoryNotFile pins the mechanism that makes atomic writes safe to
// hot-reload: the watcher must register the parent directory. Registering the file itself
// would be killed by the inode swap performed on every atomic replace.
func TestStartWatchesConfigDirectoryNotFile(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatalf("failed to create auth dir: %v", err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	writeConfigFile(t, configPath, fmt.Sprintf("port: 8317\nauth-dir: %s\n", authDir))

	fw, errWatcher := fsnotify.NewWatcher()
	if errWatcher != nil {
		t.Fatalf("failed to create fsnotify watcher: %v", errWatcher)
	}
	w := &Watcher{
		configPath:     configPath,
		authDir:        authDir,
		lastAuthHashes: make(map[string]string),
		watcher:        fw,
	}
	w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if errStart := w.Start(ctx); errStart != nil {
		t.Fatalf("Start failed: %v", errStart)
	}
	defer w.Stop()

	watched := map[string]bool{}
	for _, p := range fw.WatchList() {
		watched[w.normalizeAuthPath(p)] = true
	}
	if !watched[w.normalizeAuthPath(dir)] {
		t.Fatalf("config directory %s is not watched (watched: %v)", dir, fw.WatchList())
	}
	if watched[w.normalizeAuthPath(configPath)] {
		t.Fatal("config file itself is watched: an atomic replace would silently kill the watch")
	}
	if !watched[w.normalizeAuthPath(authDir)] {
		t.Fatalf("auth directory %s is not watched (watched: %v)", authDir, fw.WatchList())
	}
}

// TestStartTracksAtomicConfigReplace is the behavioural counterpart: after the config is
// replaced by a rename, the running watcher must hot-reload the new values.
func TestStartTracksAtomicConfigReplace(t *testing.T) {
	dir := t.TempDir()
	authDir := filepath.Join(dir, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatalf("failed to create auth dir: %v", err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	writeConfigAtomic(t, configPath, 8317, authDir)

	var reloads int32
	fw, errWatcher := fsnotify.NewWatcher()
	if errWatcher != nil {
		t.Fatalf("failed to create fsnotify watcher: %v", errWatcher)
	}
	w := &Watcher{
		configPath:     configPath,
		authDir:        authDir,
		lastAuthHashes: make(map[string]string),
		watcher:        fw,
		reloadCallback: func(*config.Config) { atomic.AddInt32(&reloads, 1) },
	}
	w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if errStart := w.Start(ctx); errStart != nil {
		t.Fatalf("Start failed: %v", errStart)
	}
	defer w.Stop()

	// Apply a legitimate change through the same rename path the saver uses.
	writeConfigAtomic(t, configPath, 9090, authDir)

	deadline := time.Now().Add(5 * time.Second)
	for {
		w.clientsMutex.RLock()
		port := 0
		if w.config != nil {
			port = w.config.Port
		}
		w.clientsMutex.RUnlock()
		if port == 9090 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watcher did not pick up the atomically replaced config (port=%d, watchers=%v)", port, fw.WatchList())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&reloads); got < 2 {
		t.Fatalf("expected at least the startup and the change reload, got %d callbacks", got)
	}
}
