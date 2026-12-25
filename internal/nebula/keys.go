package nebula

// Multi-key channels: one endpoint may carry several upstream keys (for
// example one free account per key). The key list is tried in rotation, and a
// key that answers 429/401 is benched on its own so the rest of the pool keeps
// serving. A single-key endpoint is the one-element case and behaves exactly as
// before.

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	keyCooldown429  = 60 * time.Second
	keyCooldownAuth = 10 * time.Minute
	keyMaxCooldown  = 6 * time.Hour
)

// effectiveKeys is the authoritative key list for an endpoint. APIKeys wins
// when present; APIKey keeps single-key channels (and older readers) working.
func effectiveKeys(e Endpoint) []string {
	if len(e.APIKeys) > 0 {
		return e.APIKeys
	}
	if k := strings.TrimSpace(e.APIKey); k != "" {
		return []string{k}
	}
	return nil
}

func primaryKey(e Endpoint) string {
	keys := effectiveKeys(e)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

// normalizeAPIKeys trims, drops blanks and deduplicates while keeping order.
func normalizeAPIKeys(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		key := strings.TrimSpace(raw)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

type endpointKeys struct {
	mu        sync.Mutex
	keys      []string
	next      int
	coolUntil []time.Time
	fails     []int
}

var (
	keyPoolsMu sync.Mutex
	keyPools   = map[string]*endpointKeys{}
)

func sameKeySet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// keyPoolFor returns the rotation state for ep, rebuilding it when the key
// list changed so a panel edit takes effect on the next request.
func keyPoolFor(ep Endpoint) *endpointKeys {
	keys := effectiveKeys(ep)
	keyPoolsMu.Lock()
	defer keyPoolsMu.Unlock()
	if st := keyPools[ep.ID]; st != nil && sameKeySet(st.keys, keys) {
		return st
	}
	st := &endpointKeys{
		keys:      append([]string(nil), keys...),
		coolUntil: make([]time.Time, len(keys)),
		fails:     make([]int, len(keys)),
	}
	keyPools[ep.ID] = st
	return st
}

func forgetKeys(id string) {
	keyPoolsMu.Lock()
	defer keyPoolsMu.Unlock()
	delete(keyPools, id)
}

// candidates returns every key of this endpoint in the order it should be
// tried: round-robin starting at next, live keys before cooling ones. One key
// always yields that key, even while cooling, so the caller still learns the
// upstream's answer and benches the channel as a whole.
func (k *endpointKeys) candidates() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.keys) == 0 {
		return nil
	}
	if len(k.keys) == 1 {
		return []string{k.keys[0]}
	}
	n := len(k.keys)
	now := time.Now()
	start := k.next % n
	live := make([]int, 0, n)
	cooling := make([]int, 0, n)
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		if k.coolUntil[idx].After(now) {
			cooling = append(cooling, idx)
		} else {
			live = append(live, idx)
		}
	}
	if len(live) > 0 {
		k.next = (live[0] + 1) % n
	}
	order := append(live, cooling...)
	out := make([]string, 0, n)
	for _, idx := range order {
		out = append(out, k.keys[idx])
	}
	return out
}

func (k *endpointKeys) indexOf(key string) int {
	for i, v := range k.keys {
		if v == key {
			return i
		}
	}
	return -1
}

// markKeySuccess clears both the cooldown and the failure streak of one key.
func markKeySuccess(ep Endpoint, key string) {
	if key == "" {
		return
	}
	st := keyPoolFor(ep)
	st.mu.Lock()
	defer st.mu.Unlock()
	idx := st.indexOf(key)
	if idx < 0 {
		return
	}
	st.coolUntil[idx] = time.Time{}
	st.fails[idx] = 0
}

func retryAfterDuration(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// markKeyFailure benches one key after a key-level verdict. 429 backs off
// exponentially when no Retry-After is given (a daily free quota has no short
// recovery, so the backoff climbs toward the cap), while 401/403 uses a fixed
// longer bench for a revoked key.
func markKeyFailure(ep Endpoint, key string, status int, h http.Header) {
	if key == "" {
		return
	}
	st := keyPoolFor(ep)
	st.mu.Lock()
	defer st.mu.Unlock()
	idx := st.indexOf(key)
	if idx < 0 {
		return
	}
	base := keyCooldown429
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		base = keyCooldownAuth
	}
	st.fails[idx]++
	cooldown := base
	for i := 1; i < st.fails[idx]; i++ {
		cooldown *= 2
		if cooldown >= keyMaxCooldown {
			cooldown = keyMaxCooldown
			break
		}
	}
	if status == http.StatusTooManyRequests {
		if ra := retryAfterDuration(h); ra > cooldown {
			cooldown = ra
		}
	}
	if cooldown > keyMaxCooldown {
		cooldown = keyMaxCooldown
	}
	st.coolUntil[idx] = time.Now().Add(cooldown)
}

// liveKeyFor returns the first key that should serve a metadata probe.
func liveKeyFor(ep Endpoint) string {
	cands := keyPoolFor(ep).candidates()
	if len(cands) == 0 {
		return ""
	}
	return cands[0]
}
