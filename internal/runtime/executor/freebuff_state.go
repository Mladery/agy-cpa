package executor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	freebuffauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/freebuff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	log "github.com/sirupsen/logrus"
)

// freebuffStateVersion is bumped when the persisted state layout changes.
const freebuffStateVersion = 1

// freebuffSessionBook is the persisted bookkeeping of the credential's current
// free session. It lets a restarted process resume the same instance, its
// heartbeat cadence and its step counter instead of starting over (which would
// create another hourly session).
type freebuffSessionBook struct {
	InstanceID    string `json:"instance_id,omitempty"`
	Model         string `json:"model,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	LastHeartbeat string `json:"last_heartbeat,omitempty"`
	// Step is the last llm_step_number used inside this session.
	Step int `json:"step,omitempty"`
}

// freebuffCredentialState is everything persisted per credential: the abuse
// circuit breaker, the stable client identity and the session bookkeeping.
type freebuffCredentialState struct {
	// ClientID is the stable 11 character base36 id the official client sends as
	// codebuff_metadata.client_id.
	ClientID string `json:"client_id,omitempty"`
	// ClientSessionID is the stable "anon_<uuid>" identifier used by the CLI's
	// telemetry records and analytics events.
	ClientSessionID string `json:"client_session_id,omitempty"`
	// FingerprintID/FingerprintHash are the credential's device fingerprint values,
	// persisted so the CLI identity stays stable across restarts.
	FingerprintID   string `json:"fingerprint_id,omitempty"`
	FingerprintHash string `json:"fingerprint_hash,omitempty"`

	// Disabled is set when upstream reports the account as banned. A disabled
	// credential is never used again.
	Disabled       bool   `json:"disabled,omitempty"`
	DisabledReason string `json:"disabled_reason,omitempty"`
	DisabledAt     string `json:"disabled_at,omitempty"`

	// CooldownUntil/CooldownReason hold the abuse circuit breaker state.
	CooldownUntil  string `json:"cooldown_until,omitempty"`
	CooldownReason string `json:"cooldown_reason,omitempty"`

	// Session is the current free session of this credential.
	Session *freebuffSessionBook `json:"session,omitempty"`

	// Telemetry timers, so a restart resumes the cadence instead of restarting it.
	LastHealthAt    string `json:"last_health_at,omitempty"`
	LastLogsAt      string `json:"last_logs_at,omitempty"`
	LastAnalyticsAt string `json:"last_analytics_at,omitempty"`
	LastStreakAt    string `json:"last_streak_at,omitempty"`
	LastMeAt        string `json:"last_me_at,omitempty"`
	LastAdsAt       string `json:"last_ads_at,omitempty"`
	// ValidateDone records that the one-off agent validation was sent.
	ValidateDone bool `json:"validate_done,omitempty"`
}

// freebuffPersistedState is the on-disk document.
type freebuffPersistedState struct {
	Version     int                                 `json:"version"`
	Credentials map[string]*freebuffCredentialState `json:"credentials,omitempty"`
}

// freebuffStateStore owns the state file. All access is serialized, so a burst of
// concurrent requests cannot interleave writes.
type freebuffStateStore struct {
	path string

	mu   sync.Mutex
	data freebuffPersistedState
}

// newFreebuffStateStore resolves the state file path and loads whatever is on
// disk. A missing or corrupt file is not an error: the provider starts empty.
func newFreebuffStateStore(cfg *config.Config) *freebuffStateStore {
	settings := cfg.FreebuffSettings()
	store := &freebuffStateStore{path: resolveFreebuffStatePath(cfg, settings)}
	store.load()
	return store
}

// resolveFreebuffStatePath picks the state file location: the configured path,
// then "<auth-dir>/<default name>", then the process working directory.
func resolveFreebuffStatePath(cfg *config.Config, settings config.FreebuffConfig) string {
	name := strings.TrimSpace(settings.StateFile)
	if name == "" {
		name = config.DefaultFreebuffStateFileName
	}
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) {
		return expandFreebuffHome(name)
	}
	if cfg != nil {
		if dir := strings.TrimSpace(expandFreebuffHome(cfg.AuthDir)); dir != "" {
			return filepath.Join(dir, name)
		}
	}
	if dir, err := os.Getwd(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, name)
	}
	return name
}

// expandFreebuffHome expands a leading "~" the way the auth directory default does.
func expandFreebuffHome(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	if trimmed != "~" && !strings.HasPrefix(trimmed, "~/") && !strings.HasPrefix(trimmed, `~\`) {
		return trimmed
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return trimmed
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(trimmed, "~"), "/")
	rest = strings.TrimPrefix(rest, `\`)
	if rest == "" {
		return home
	}
	return filepath.Join(home, rest)
}

// load reads the state file. A corrupt file is reported at debug level and
// treated as empty, so a damaged state file can never take the provider down.
func (s *freebuffStateStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = freebuffPersistedState{Version: freebuffStateVersion, Credentials: map[string]*freebuffCredentialState{}}
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: cannot read %s: %v", s.path, err)
		}
		return
	}
	var parsed freebuffPersistedState
	if err := json.Unmarshal(raw, &parsed); err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: ignoring corrupt state file %s: %v", s.path, err)
		return
	}
	if parsed.Credentials == nil {
		parsed.Credentials = map[string]*freebuffCredentialState{}
	}
	parsed.Version = freebuffStateVersion
	s.data = parsed
}

// credential returns a copy of the credential state, creating it when absent.
// The copy keeps callers from mutating the store without persisting.
func (s *freebuffStateStore) credential(key string) freebuffCredentialState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.data.Credentials[key]; ok && entry != nil {
		return *entry
	}
	return freebuffCredentialState{}
}

// update mutates one credential state and writes the file atomically.
func (s *freebuffStateStore) update(key string, mutate func(*freebuffCredentialState)) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	entry, ok := s.data.Credentials[key]
	if !ok || entry == nil {
		entry = &freebuffCredentialState{}
		s.data.Credentials[key] = entry
	}
	mutate(entry)
	snapshot := freebuffPersistedState{Version: freebuffStateVersion, Credentials: s.data.Credentials}
	s.mu.Unlock()
	s.save(snapshot)
}

// save writes the state file through a temporary file plus rename, so a crash
// mid-write can never truncate the state.
func (s *freebuffStateStore) save(snapshot freebuffPersistedState) {
	if s == nil || s.path == "" {
		return
	}
	payload, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: encode failed: %v", err)
		return
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: cannot create %s: %v", dir, err)
			return
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(s.path)+".tmp*")
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: cannot create temporary file: %v", err)
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		if errClose := tmp.Close(); errClose != nil {
			log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: close failed: %v", errClose)
		}
		if errRemove := os.Remove(tmpName); errRemove != nil {
			log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: cleanup failed: %v", errRemove)
		}
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: write failed: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: close failed: %v", err)
		return
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		if errRemove := os.Remove(tmpName); errRemove != nil {
			log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: cleanup failed: %v", errRemove)
		}
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff state: rename failed: %v", err)
	}
}

// stateTime parses a persisted timestamp, tolerating empty and malformed values.
func freebuffStateTime(value string) time.Time {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// stateTimeString renders a timestamp for persistence; the zero time is stored as
// an empty string.
func freebuffStateTimeString(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}
