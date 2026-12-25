package nebula

import (
	"math/rand"
	"sync"
	"time"
)

// Health is the only state that survives between requests. An entry that just
// failed is skipped (or heavily de-weighted) for a short while, so one dead
// free API cannot eat a share of traffic proportional to its weight while a
// live one sits idle.
type Health struct {
	mu      sync.Mutex
	entries map[string]*healthState
}

type healthState struct {
	// Sink is the zero-weight window after a failure. While it is in the
	// future the entry is skipped entirely for retries, which is what keeps a
	// hard-down upstream from being tried again inside the same request.
	sink time.Duration
	// CooldownUntil is absolute, computed on read so the state does not need a
	// goroutine to expire.
	cooldownUntil time.Time
	failures      int
	successes     int
	lastError     string
	lastStatus    int
	lastAt        time.Time
}

var health = &Health{
	entries: map[string]*healthState{},
}

func (h *Health) stateLocked(id string) *healthState {
	st := h.entries[id]
	if st == nil {
		st = &healthState{}
		h.entries[id] = st
	}
	return st
}

// cooling reports how long the entry is still benched, 0 when it is live.
func (h *Health) cooling(id string) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.entries[id]
	if st == nil || st.cooldownUntil.IsZero() {
		return 0
	}
	if left := time.Until(st.cooldownUntil); left > 0 {
		return left
	}
	return 0
}

// markFailure records a failed attempt and, when the failure is a verdict on
// the channel, benches it. The cooldown grows with consecutive failures so a
// permanently dead key stops competing at all, but never grows past the cap: a
// recovered upstream has to come back without an operator restart.
//
// A zero base means "record, do not bench". Caller-side errors (400/404/413/…)
// land here: they describe the request, not the upstream, and benching on them
// would take a healthy channel out of rotation for everyone because one request
// was malformed. The failure counter is left alone too — otherwise a run of bad
// payloads would ratchet the next real bench straight to the cap.
func (h *Health) markFailure(id, reason string, status int, base time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.stateLocked(id)
	st.lastError = reason
	st.lastStatus = status
	st.lastAt = time.Now()
	if base <= 0 {
		return
	}
	st.failures++
	cooldown := base
	for i := 1; i < st.failures && cooldown < maxCooldown; i++ {
		cooldown *= 2
	}
	if cooldown > maxCooldown {
		cooldown = maxCooldown
	}
	st.cooldownUntil = time.Now().Add(cooldown)
}

func (h *Health) markSuccess(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.stateLocked(id)
	st.successes++
	st.failures = 0
	st.lastError = ""
	st.lastStatus = 0
	st.lastAt = time.Now()
	st.cooldownUntil = time.Time{}
}

// forgetHealth drops all state for a deleted entry so an id reuse cannot inherit
// an old bench.
func forgetHealth(id string) {
	health.mu.Lock()
	defer health.mu.Unlock()
	delete(health.entries, id)
}

// HealthView is the read-only per-entry state the panel shows.
type HealthView struct {
	ID         string `json:"id"`
	Failures   int    `json:"failures"`
	Successes  int    `json:"successes"`
	LastStatus int    `json:"last_status"`
	LastError  string `json:"last_error"`
	LastAt     string `json:"last_at"`
	Cooldown   int    `json:"cooldown"`
}

func healthView(id string) HealthView {
	health.mu.Lock()
	defer health.mu.Unlock()
	v := HealthView{ID: id}
	st := health.entries[id]
	if st == nil {
		return v
	}
	v.Failures = st.failures
	v.Successes = st.successes
	v.LastStatus = st.lastStatus
	v.LastError = st.lastError
	if !st.lastAt.IsZero() {
		v.LastAt = st.lastAt.Format("15:04:05")
	}
	if left := time.Until(st.cooldownUntil); left > 0 {
		v.Cooldown = int(left.Seconds()) + 1
	}
	return v
}

// weightedOrder performs a weighted random draw without replacement: the first
// element is picked proportionally to weight, the second from the remainder,
// and so on. That gives a retry chain whose head honours the weights while the
// tail still tries every live upstream exactly once.
func weightedOrder(targets []routeTarget) []routeTarget {
	if len(targets) <= 1 {
		return targets
	}
	live := make([]routeTarget, 0, len(targets))
	for _, t := range targets {
		if health.cooling(t.endpoint.ID) == 0 {
			live = append(live, t)
		}
	}
	// If every entry is benched, fall back to the full set in weight order
	// rather than failing the request: a stale bench is still worth a try when
	// the alternative is a guaranteed error.
	if len(live) == 0 {
		live = append(live, targets...)
	}

	remaining := make([]routeTarget, len(live))
	copy(remaining, live)
	out := make([]routeTarget, 0, len(remaining))
	for len(remaining) > 0 {
		total := 0
		for _, t := range remaining {
			total += weightOf(t.weight)
		}
		if total <= 0 {
			out = append(out, remaining...)
			break
		}
		pick := draw(total)
		idx := 0
		for i, t := range remaining {
			pick -= weightOf(t.weight)
			if pick < 0 {
				idx = i
				break
			}
		}
		out = append(out, remaining[idx])
		remaining = append(remaining[:idx], remaining[idx+1:]...)
	}
	return out
}

// draw returns a value in [0,total). rand.Rand is not safe for concurrent use,
// and requests arrive on many goroutines, so the draw is serialised separately
// from the health map.
var (
	rngMu   sync.Mutex
	rngLock = rand.New(rand.NewSource(time.Now().UnixNano()))
)

func draw(total int) int {
	if total <= 0 {
		return 0
	}
	rngMu.Lock()
	defer rngMu.Unlock()
	return rngLock.Intn(total)
}

func weightOf(w int) int {
	if w <= 0 {
		return 0
	}
	return w
}
