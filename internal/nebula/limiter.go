package nebula

// Per-channel rate limits.
//
// Free-tier upstreams hand out an RPM and a concurrency cap per key, and
// stepping over either one burns the key for the rest of the day far more
// reliably than it produces a useful error. A channel therefore carries both
// numbers and the router walks past a channel that is currently over budget
// instead of queueing behind it: queueing would turn one slow upstream into a
// slow request for every caller.

import (
	"sync"
	"time"
)

// minuteWindow is how far back the RPM check looks. A fixed one-minute window
// is what the upstreams themselves enforce; a sliding window would be stricter
// than the contract and would idle capacity for no reason.
const minuteWindow = time.Minute

type channelGate struct {
	mu sync.Mutex
	// stamps holds the start times of calls inside the current window, oldest
	// first. It is kept as a ring by trimming the prefix.
	stamps []time.Time
	within int
	limit  int
}

type gateTable struct {
	mu      sync.Mutex
	entries map[string]*channelGate
}

var gates = &gateTable{entries: map[string]*channelGate{}}

// acquire reserves one call on the channel. The returned release must be called
// when that call finishes — including on error — otherwise the concurrency
// count leaks and the channel slowly becomes unusable.
//
// ok is false when the channel cannot take the call right now. wait is a hint
// for the log line only; the caller moves on to the next route.
func acquireChannel(ep Endpoint, now time.Time) (release func(), ok bool, reason string) {
	gates.mu.Lock()
	g := gates.entries[ep.ID]
	if g == nil {
		g = &channelGate{}
		gates.entries[ep.ID] = g
	}
	gates.mu.Unlock()

	g.mu.Lock()
	defer g.mu.Unlock()

	// A limit of 0 or below means "not configured" — the panel treats an empty
	// field as unlimited, and an accidental 0 must not disable a channel.
	if limit := ep.RPM; limit > 0 {
		cutoff := now.Add(-minuteWindow)
		kept := g.stamps[:0]
		for _, t := range g.stamps {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		g.stamps = kept
		if len(g.stamps) >= limit {
			return nil, false, "rpm"
		}
	}
	if ceiling := ep.MaxConcurrency; ceiling > 0 {
		if g.within >= ceiling {
			return nil, false, "concurrency"
		}
	}
	if ep.RPM > 0 {
		g.stamps = append(g.stamps, now)
	}
	g.within++
	return func() {
		g.mu.Lock()
		if g.within > 0 {
			g.within--
		}
		g.mu.Unlock()
	}, true, ""
}

// channelStats is what the panel shows next to each channel: how many calls are
// in flight and how much of the per-minute budget is left.
type channelStats struct {
	RPM       int `json:"rpm"`
	Used      int `json:"rpm_used"`
	Inflight  int `json:"inflight"`
	MaxInflux int `json:"max_concurrency"`
}

func statsOf(ep Endpoint, now time.Time) channelStats {
	gates.mu.Lock()
	g := gates.entries[ep.ID]
	gates.mu.Unlock()
	out := channelStats{RPM: ep.RPM, MaxInflux: ep.MaxConcurrency}
	if g == nil {
		return out
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cutoff := now.Add(-minuteWindow)
	for _, t := range g.stamps {
		if t.After(cutoff) {
			out.Used++
		}
	}
	out.Inflight = g.within
	return out
}

func forgetGate(id string) {
	gates.mu.Lock()
	delete(gates.entries, id)
	gates.mu.Unlock()
}
