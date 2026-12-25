package logging

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// The gateway (discord-gateway) persists its per-user key registry as
// user-keys.json: { "<discord user id>": { "key": "sk-...", "username": "..." } }.
// When CPA_USER_KEYS_FILE points at that file, request logs can annotate each
// request with the Discord account that owns the API key used.
const userKeysFileEnv = "CPA_USER_KEYS_FILE"

type discordIdentity struct {
	ID       string
	Username string
}

type userKeyResolver struct {
	mu      sync.Mutex
	path    string
	byKey   map[string]discordIdentity
	modTime time.Time
	checked bool
}

var userKeysResolver = &userKeyResolver{}

// ConfigureUserKeysFile enables Discord identity enrichment in request logs.
// Pass an empty path to disable. Called once at server startup.
func ConfigureUserKeysFile(path string) {
	userKeysResolver.mu.Lock()
	userKeysResolver.path = strings.TrimSpace(path)
	userKeysResolver.byKey = nil
	userKeysResolver.checked = false
	userKeysResolver.mu.Unlock()
}

// UserKeysFileEnv returns the environment variable name used to configure the
// user-keys.json path (exported for documentation/CLI use).
func UserKeysFileEnv() string { return userKeysFileEnv }

func (r *userKeyResolver) lookup(authHeader string) discordIdentity {
	return r.lookupKey(bearerKey(authHeader))
}

// lookupKey resolves a bare API key to its Discord identity. Callers must not
// hold r.mu.
func (r *userKeyResolver) lookupKey(key string) discordIdentity {
	key = strings.TrimSpace(key)
	if key == "" {
		return discordIdentity{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.path == "" {
		return discordIdentity{}
	}
	r.refreshIfChanged()
	if r.byKey == nil {
		return discordIdentity{}
	}
	return r.byKey[key]
}

// refreshIfChanged reloads the key registry when the file mtime changes.
// Callers must hold r.mu.
func (r *userKeyResolver) refreshIfChanged() {
	fi, err := os.Stat(r.path)
	if err != nil {
		return
	}
	if r.checked && fi.ModTime().Equal(r.modTime) {
		return
	}
	r.checked = true
	r.modTime = fi.ModTime()
	r.byKey = r.load()
}

// load reads the gateway user-keys.json into a key -> identity map.
// Callers must hold r.mu.
func (r *userKeyResolver) load() map[string]discordIdentity {
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return map[string]discordIdentity{}
	}
	var m map[string]struct {
		Key      string `json:"key"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return map[string]discordIdentity{}
	}
	out := make(map[string]discordIdentity, len(m))
	for id, entry := range m {
		if entry.Key != "" {
			out[entry.Key] = discordIdentity{ID: id, Username: entry.Username}
		}
	}
	return out
}

func bearerKey(authHeader string) string {
	authHeader = strings.TrimSpace(authHeader)
	for _, prefix := range []string{"Bearer ", "bearer "} {
		if strings.HasPrefix(authHeader, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(authHeader, prefix))
		}
	}
	if authHeader != "" && !strings.Contains(authHeader, " ") {
		return authHeader
	}
	return ""
}

// RealClientIP resolves the real client IP from downstream headers set by the
// Cloudflare tunnel (CF-Connecting-IP, then the first X-Forwarded-For entry),
// falling back to the TCP remote address.
func RealClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			return strings.TrimSpace(first)
		}
		return xff
	}
	return r.RemoteAddr
}

// RealClientIPFromHeaderMap is the header-map variant used by the file request
// logger, which works from a captured request-headers map.
func RealClientIPFromHeaderMap(headers map[string][]string) string {
	for key, values := range headers {
		if strings.EqualFold(key, "CF-Connecting-IP") && len(values) > 0 {
			return strings.TrimSpace(values[0])
		}
	}
	for key, values := range headers {
		if strings.EqualFold(key, "X-Forwarded-For") && len(values) > 0 {
			first := strings.TrimSpace(values[0])
			if p, _, ok := strings.Cut(first, ","); ok {
				return strings.TrimSpace(p)
			}
			return first
		}
	}
	return ""
}

// DiscordUsernameForHeader returns the Discord username owning the API key in
// the given Authorization header value, or "" when unknown or disabled.
func DiscordUsernameForHeader(authHeader string) string {
	return userKeysResolver.lookup(authHeader).Username
}

// DiscordUserIDForHeader returns the Discord account ID owning the API key in
// the given Authorization header value, or "" when unknown or disabled. This
// is the identity key used by the per-account daily quota feature.
func DiscordUserIDForHeader(authHeader string) string {
	return userKeysResolver.lookup(authHeader).ID
}

// DiscordUserIDForKey returns the Discord account ID owning the given bare API
// key, or "" when the key is unknown or the registry is not configured. Usage
// records carry the raw key, so this is how station traffic is attributed to the
// user who made it.
func DiscordUserIDForKey(key string) string {
	return userKeysResolver.lookupKey(key).ID
}

// UserKeyIdentity describes one gateway Discord account registry entry.
type UserKeyIdentity struct {
	UserID   string
	Username string
	Key      string
}

// ListUserKeyIdentities returns every Discord account registered in the
// gateway user-keys.json (when configured), newest-first is not guaranteed.
func ListUserKeyIdentities() []UserKeyIdentity {
	userKeysResolver.mu.Lock()
	defer userKeysResolver.mu.Unlock()
	if userKeysResolver.path == "" {
		return nil
	}
	userKeysResolver.refreshIfChanged()
	out := make([]UserKeyIdentity, 0, len(userKeysResolver.byKey))
	seen := make(map[string]bool, len(userKeysResolver.byKey))
	for key, id := range userKeysResolver.byKey {
		if seen[id.ID] {
			continue
		}
		seen[id.ID] = true
		out = append(out, UserKeyIdentity{UserID: id.ID, Username: id.Username, Key: key})
	}
	return out
}

// MaskedAPIKey extracts the API key from an Authorization header and masks it
// for safe logging, e.g. "sk-3f9a…Kq2x". Returns "" when no key is present.
func MaskedAPIKey(authHeader string) string {
	key := bearerKey(authHeader)
	if key == "" {
		return ""
	}
	if len(key) <= 12 {
		return key
	}
	return key[:8] + "…" + key[len(key)-4:]
}

// DiscordUsernameForHeaderMap is the header-map variant used by the file
// request logger.
func DiscordUsernameForHeaderMap(headers map[string][]string) string {
	for key, values := range headers {
		if strings.EqualFold(key, "Authorization") && len(values) > 0 {
			return DiscordUsernameForHeader(values[0])
		}
	}
	return ""
}
