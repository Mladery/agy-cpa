package nebula

// Per-caller switches.
//
// The management panel decides whether the router exists and which entry points
// are open. The portal's settings page decides whether *this account* wants to
// use it: the switch there is personal, stored per caller, default off. That is
// why there is a second file next to settings.json — mixing both into one file
// would make "everyone off" and "router off" the same value and one admin click
// could not express the difference.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type userEntry struct {
	Enabled   bool  `json:"enabled"`
	UpdatedAt int64 `json:"updated_at,omitempty"`
}

type userFile struct {
	Users map[string]userEntry `json:"users"`
}

func usersPath() string { return join(Home(), "users.json") }

// Caller is who the gateway thinks is calling.
//
// Known is false for a key that is not a portal account (the management key, a
// probe, the loopback bridge): those answer to the global switch alone, because
// their allowance belongs to the operator and there is no portal page where
// they could flip a personal switch.
type Caller struct {
	ID    string
	Known bool
}

var (
	userMu   sync.Mutex
	resolver atomic.Value // func(context.Context) Caller
)

// SetUserResolver installs the identity function the data plane uses to find
// out who is calling. The api layer owns the mapping (API key -> Discord user
// id); this package must not read the gateway's credential files itself.
//
// A nil resolver, or one that returns an empty id, means "anonymous": the
// request still counts, under the "" bucket, and is not subject to a personal
// switch.
func SetUserResolver(fn func(context.Context) Caller) {
	if fn == nil {
		resolver = atomic.Value{}
		return
	}
	resolver.Store(fn)
}

// CallerOf resolves the caller identity for a request context.
func CallerOf(ctx context.Context) Caller {
	v := resolver.Load()
	fn, ok := v.(func(context.Context) Caller)
	if !ok || fn == nil || ctx == nil {
		return Caller{}
	}
	c := fn(ctx)
	c.ID = strings.TrimSpace(c.ID)
	if c.ID == "" {
		c.Known = false
	}
	return c
}

// Owner resolves just the bucket id.
func Owner(ctx context.Context) string { return CallerOf(ctx).ID }

func loadUsersLocked() userFile {
	raw, err := readFile(usersPath())
	if err != nil {
		return userFile{Users: map[string]userEntry{}}
	}
	var f userFile
	if unmarshal(raw, &f) != nil || f.Users == nil {
		return userFile{Users: map[string]userEntry{}}
	}
	return f
}

// UserEnabled reports this caller's switch. A portal account is off until it
// opts in — the settings page is opt-in and a missing row is exactly "never
// opted in". A caller the gateway cannot map to a portal account keeps working
// while the global switch is on.
func UserEnabled(c Caller) bool {
	if !c.Known || c.ID == "" {
		return true
	}
	owner := strings.TrimSpace(c.ID)
	userMu.Lock()
	defer userMu.Unlock()
	return loadUsersLocked().Users[owner].Enabled
}

// SaveUserEnabled flips one caller's switch.
func SaveUserEnabled(owner string, enabled bool) error {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return ErrNoOwner
	}
	userMu.Lock()
	defer userMu.Unlock()
	f := loadUsersLocked()
	if f.Users == nil {
		f.Users = map[string]userEntry{}
	}
	f.Users[owner] = userEntry{Enabled: enabled, UpdatedAt: time.Now().Unix()}
	return writeJSONAtomic(usersPath(), f)
}

// SetUsersEnabled flips several callers in one write. The bulk action in the
// management panel touches every known account, and one atomic rewrite is what
// keeps that from being a few hundred sequential renames.
func SetUsersEnabled(owners []string, enabled bool) (int, error) {
	userMu.Lock()
	defer userMu.Unlock()
	f := loadUsersLocked()
	if f.Users == nil {
		f.Users = map[string]userEntry{}
	}
	now := time.Now().Unix()
	n := 0
	for _, raw := range owners {
		owner := strings.TrimSpace(raw)
		if owner == "" {
			continue
		}
		f.Users[owner] = userEntry{Enabled: enabled, UpdatedAt: now}
		n++
	}
	if n == 0 {
		return 0, nil
	}
	if err := writeJSONAtomic(usersPath(), f); err != nil {
		return 0, err
	}
	return n, nil
}

// ErrNoOwner is a per-user write without an identity.
var ErrNoOwner = errNoOwner{}

type errNoOwner struct{}

func (errNoOwner) Error() string { return "nebula: caller id is required" }

// UserToggle is what the portal renders: this caller's switch plus their own
// usage, never the pool totals.
func UserToggle(owner string) map[string]any {
	owner = strings.TrimSpace(owner)
	return map[string]any{
		"owner":   owner,
		"enabled": UserEnabled(Caller{ID: owner, Known: owner != ""}),
		"quota":   QuotaFor(owner),
	}
}

// UserCount is how many callers have opted in today, for the panel's summary.
func UserCount() int {
	userMu.Lock()
	defer userMu.Unlock()
	n := 0
	for _, e := range loadUsersLocked().Users {
		if e.Enabled {
			n++
		}
	}
	return n
}
