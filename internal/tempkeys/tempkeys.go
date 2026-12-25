// Package tempkeys holds the live set of **temporary API keys** issued while the
// model gate ("推车") is open.
//
// 为什么单独一个包：这份数据有**两个读者**，分属两条互不相干的调用路径 ——
//
//	· 鉴权层（internal/access/config_access）需要知道"这把 key 认不认"；
//	· 模型闸门（internal/api）既要签发、又要在关闸时统一销毁。
//
// 如果让鉴权层直接去 import internal/api，就成环了；所以把活体集合放在这个
// 零依赖的小包里，两边都只依赖它。
//
// ⚠️ 这个包**是内存里的活体视图，不是真相的来源**。真相在
//
//	internal/api 的 modelGateStore（落盘 JSON），它每次变更都会调用
//	Replace() 把最新快照灌进来。也就是说：重启后只要模型闸门 load 过一次，
//	这里就会被重建 —— 所以启动时必须显式触发一次 load（见 Server.initModelGate），
//	否则第一波请求会拿不到还在有效期内的临时 key。
//
// ⚠️ Lookup 里**再做一次过期判定**。闸门的销毁是权威的，但"忘了调"或
//
//	"时间刚好错开"都可能发生；这里拒掉一个过期的 key 是免费的，而放过一个
//	本该死掉的 key 意味着有人在关闸后还能继续白嫖生图。
package tempkeys

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// Entry describes one issued temporary key.
type Entry struct {
	// Key is the credential itself, e.g. "sk-qwen-tmp-<hex>".
	Key string
	// Label is a human-facing note shown on the panel ("访客" by default).
	Label string
	// IssuedAt / ExpiresAt bound the credential's life. ExpiresAt is always
	// capped by the gate's own expiry, so a key can never outlive the round.
	IssuedAt  time.Time
	ExpiresAt time.Time
	// Source is the originating hint (e.g. a masked client IP) for abuse
	// tracing on the panel. Optional.
	Source string
}

// Expired reports whether the entry is past its own expiry.
func (e Entry) Expired(now time.Time) bool {
	return !e.ExpiresAt.IsZero() && !now.Before(e.ExpiresAt)
}

var (
	mu   sync.RWMutex
	live = map[string]Entry{}
)

// Replace swaps the whole live set for the given snapshot. Called by the model
// gate after every mutation (issue / revoke-all / open / close / load).
func Replace(entries map[string]Entry) {
	next := make(map[string]Entry, len(entries))
	for k, v := range entries {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		next[k] = v
	}
	mu.Lock()
	live = next
	mu.Unlock()
}

// Clear drops everything.
func Clear() {
	mu.Lock()
	live = map[string]Entry{}
	mu.Unlock()
}

// Lookup returns the entry for key when it exists and has not expired.
// An expired entry is treated as absent and dropped on the way out.
func Lookup(key string) (Entry, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return Entry{}, false
	}
	now := time.Now()

	mu.RLock()
	entry, ok := live[key]
	mu.RUnlock()
	if !ok {
		return Entry{}, false
	}
	if entry.Expired(now) {
		mu.Lock()
		// Re-check under the write lock: another goroutine may have replaced
		// the whole set in the meantime, and we must not delete a fresh entry
		// that happens to share this key.
		if cur, still := live[key]; still && cur.Expired(now) {
			delete(live, key)
		}
		mu.Unlock()
		return Entry{}, false
	}
	return entry, true
}

// Count reports how many entries are currently held (expired ones included, so
// the caller sees the same number the gate believes it has).
func Count() int {
	mu.RLock()
	defer mu.RUnlock()
	return len(live)
}

// Snapshot returns the live entries sorted by issue time (oldest first), so the
// panel's list is stable between refreshes.
func Snapshot() []Entry {
	mu.RLock()
	out := make([]Entry, 0, len(live))
	for _, e := range live {
		out = append(out, e)
	}
	mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].IssuedAt.Equal(out[j].IssuedAt) {
			return out[i].Key < out[j].Key
		}
		return out[i].IssuedAt.Before(out[j].IssuedAt)
	})
	return out
}
