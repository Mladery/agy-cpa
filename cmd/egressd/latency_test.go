package main

import (
	"testing"
	"time"
)

// newLatencyTestProxy builds a proxy whose nodes all resolve to distinct exit IPs
// with no credentials assigned, which is the state a fresh pool starts in.
func newLatencyTestProxy(t *testing.T, names ...string) *proxy {
	t.Helper()
	nodes := make([]*Node, 0, len(names))
	for index, name := range names {
		nodes = append(nodes, &Node{Name: name, Port: 9000 + index})
	}
	p := newProxy(nodes, 3, 30*time.Minute, "")
	for index, name := range names {
		p.exitIP[name] = "10.0.0." + string(rune('1'+index))
		p.exitAt[name] = time.Now()
	}
	return p
}

func setRTT(p *proxy, name string, rtt time.Duration) {
	now := time.Now()
	p.rtt[name] = rtt
	p.rttAt[name] = now
}

// TestBestNodePrefersLowerLatencyAtEqualLoad is the headline behaviour: with two
// equally loaded exit IPs, the faster node wins.
func TestBestNodePrefersLowerLatencyAtEqualLoad(t *testing.T) {
	t.Parallel()

	p := newLatencyTestProxy(t, "slow", "fast")
	setRTT(p, "slow", 900*time.Millisecond)
	setRTT(p, "fast", 80*time.Millisecond)

	for round := 0; round < 20; round++ {
		picked := p.bestNodeLocked("cred-" + string(rune('a'+round)))
		if picked == nil {
			t.Fatalf("round %d: no node picked", round)
		}
		if picked.Name != "fast" {
			t.Fatalf("round %d picked %q, want fast", round, picked.Name)
		}
	}
}

// TestBestNodePrefersSpreadOverSpeed pins the ordering: an exit IP that already
// carries the share cap must lose to a free one even when it is much faster.
func TestBestNodePrefersSpreadOverSpeed(t *testing.T) {
	t.Parallel()

	p := newLatencyTestProxy(t, "fast-busy", "slow-free")
	setRTT(p, "fast-busy", 80*time.Millisecond)
	setRTT(p, "slow-free", 900*time.Millisecond)
	// Fill the fast node's exit IP up to the share cap.
	p.assign["c1"] = "fast-busy"
	p.assign["c2"] = "fast-busy"
	p.assign["c3"] = "fast-busy"

	picked := p.bestNodeLocked("fresh")
	if picked == nil {
		t.Fatal("no node picked")
	}
	if picked.Name != "slow-free" {
		t.Fatalf("picked %q, want slow-free (the fast IP is at the share cap)", picked.Name)
	}
}

// TestBestNodePutsUnmeasuredLast checks that a node nobody measured cannot win on
// speed by default: unmeasured supply must not outrank measured supply.
func TestBestNodePutsUnmeasuredLast(t *testing.T) {
	t.Parallel()

	p := newLatencyTestProxy(t, "unknown", "measured")
	setRTT(p, "measured", 2*time.Second)

	picked := p.bestNodeLocked("cred")
	if picked == nil {
		t.Fatal("no node picked")
	}
	if picked.Name != "measured" {
		t.Fatalf("picked %q, want measured (unknown latency sorts last)", picked.Name)
	}
}

// TestBestNodeTreatsStaleLatencyAsUnknown checks the staleness rule: a fast
// number from an hour ago must not keep a node ahead of a node measured now.
func TestBestNodeTreatsStaleLatencyAsUnknown(t *testing.T) {
	t.Parallel()

	p := newLatencyTestProxy(t, "stale-fast", "fresh-slow")
	p.rtt["stale-fast"] = 10 * time.Millisecond
	p.rttAt["stale-fast"] = time.Now().Add(-2 * rttStaleAfter)
	setRTT(p, "fresh-slow", 3*time.Second)

	picked := p.bestNodeLocked("cred")
	if picked == nil {
		t.Fatal("no node picked")
	}
	if picked.Name != "fresh-slow" {
		t.Fatalf("picked %q, want fresh-slow (stale measurement is ignored)", picked.Name)
	}
}

// TestBestNodeSpreadsWithinBestTier checks that a batch of fresh credentials is
// still spread across equally fast nodes instead of all landing on one.
func TestBestNodeSpreadsWithinBestTier(t *testing.T) {
	t.Parallel()

	p := newLatencyTestProxy(t, "a", "b", "c", "d")
	for _, name := range []string{"a", "b", "c", "d"} {
		setRTT(p, name, 100*time.Millisecond)
	}

	seen := make(map[string]int)
	for index := 0; index < 60; index++ {
		picked := p.bestNodeLocked("cred-" + string(rune('A'+index)))
		if picked == nil {
			t.Fatalf("index %d: no node picked", index)
		}
		seen[picked.Name]++
	}
	// The credential hash only rotates inside the tier, so a 60-credential batch
	// must reach more than one node. Requiring all four would over-specify the
	// hash, but a single node means the rotation collapsed.
	if len(seen) < 3 {
		t.Fatalf("credentials collapsed onto %d node(s): %v", len(seen), seen)
	}
}
