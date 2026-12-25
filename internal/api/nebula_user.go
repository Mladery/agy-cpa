package api

// Nebula identity: who is calling, for the per-person allowance and the
// personal switch.
//
// The gateway's only durable identity is the API key. The portal keeps the
// mapping to Discord ids in CPA_USER_KEYS_FILE ({"<user id>": {"key": ...}}),
// so it is inverted once and cached; an unknown key is not a portal account and
// answers to the global switch alone (see nebula.Caller).

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/callerctx"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/nebula"
)

const nebulaKeysFileEnv = "CPA_USER_KEYS_FILE"

// nebulaKeyCacheWindow is short on purpose: a key minted by the portal must be
// recognised a few seconds later without a restart, and re-reading a small JSON
// file every three seconds is cheaper than being wrong about identity.
const nebulaKeyCacheWindow = 3 * time.Second

type nebulaKeyIndex struct {
	mu    sync.Mutex
	at    time.Time
	byKey map[string]string
}

var nebulaKeys nebulaKeyIndex
var nebulaIdentityOnce sync.Once

// initNebulaIdentity wires the resolver once, on first routed request. Doing it
// lazily matters: the process env (cpa.env) is loaded before the listener
// starts, but a package init() can run earlier.
func initNebulaIdentity() {
	nebulaIdentityOnce.Do(func() {
		nebula.SetUserResolver(nebulaCallerOf)
	})
}

func nebulaCallerOf(ctx context.Context) nebula.Caller {
	key := strings.TrimSpace(callerctx.Caller(ctx))
	if key == "" {
		return nebula.Caller{}
	}
	owner, ok := nebulaKeys.ownerOf(key)
	if !ok {
		// Not a portal account: the management key, a probe, a raw key someone
		// pasted into their client. It keeps its own bucket so it cannot spend
		// a user's allowance, but no personal switch applies.
		return nebula.Caller{ID: key}
	}
	return nebula.Caller{ID: owner, Known: true}
}

func (idx *nebulaKeyIndex) ownerOf(key string) (string, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if time.Since(idx.at) < nebulaKeyCacheWindow && idx.byKey != nil {
		owner, ok := idx.byKey[key]
		return owner, ok
	}
	idx.byKey = loadNebulaKeyIndex()
	idx.at = time.Now()
	owner, ok := idx.byKey[key]
	return owner, ok
}

// loadNebulaKeyIndex inverts user-keys.json. A missing or unreadable file
// yields an empty index rather than an error: identity is an enhancement, and a
// proxy without a portal must still serve the pool.
func loadNebulaKeyIndex() map[string]string {
	path := strings.TrimSpace(os.Getenv(nebulaKeysFileEnv))
	if path == "" {
		return map[string]string{}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	return parseNebulaRegistry(raw)
}

// parseNebulaRegistry turns the on-disk shape ({"<user id>": {"key": ...}})
// into key -> user id.
func parseNebulaRegistry(raw []byte) map[string]string {
	var registry map[string]struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(raw, &registry) != nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(registry))
	for userID, entry := range registry {
		key := strings.TrimSpace(entry.Key)
		userID = strings.TrimSpace(userID)
		if key != "" && userID != "" {
			out[key] = userID
		}
	}
	return out
}
