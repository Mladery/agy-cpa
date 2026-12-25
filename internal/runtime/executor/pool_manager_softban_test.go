package executor

import (
	"testing"
	"time"
)

func poolTestHas(nodes []string, want string) bool {
	for _, n := range nodes {
		if n == want {
			return true
		}
	}
	return false
}

// An edge block (Google's front end refusing this node's egress IP) is a
// property of the node's current reputation, not of the account it carried, so
// the node must cool down for a bounded window and come back on its own. One
// production block wave removed 61 nodes from the pool in a single minute when
// these were kicked permanently.
func TestPoolSoftBanNodeReturnsAfterWindow(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1", "n2", "n3"})

	m.SoftBanNode("n2", "edge-403", poolEdgeBlockSoftBanDuration)
	allowed := m.AllowedNodes()
	if poolTestHas(allowed, "n2") {
		t.Fatalf("edge-blocked node still selectable: %v", allowed)
	}
	if len(allowed) != 2 {
		t.Fatalf("allowed nodes = %v, want the two untouched nodes", allowed)
	}

	// The ban is temporary: once its deadline passes the node is selectable again
	// without any manual reset.
	m.mu.Lock()
	m.soft["n2"] = time.Now().Add(-time.Second)
	m.mu.Unlock()
	if !poolTestHas(m.AllowedNodes(), "n2") {
		t.Fatalf("node did not return after its edge-block ban expired")
	}
}

// A node kicked for a region block must stay out even if an edge block of the
// same node is soft-banned later: the temporary penalty must never resurrect a
// permanent decision.
func TestPoolSoftBanNodeDoesNotResurrectKickedNode(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1", "n2"})

	m.KickNode("n2", "location-blocked")
	m.SoftBanNode("n2", "edge-403", poolEdgeBlockSoftBanDuration)
	m.mu.Lock()
	m.soft["n2"] = time.Now().Add(-time.Second)
	m.mu.Unlock()

	if poolTestHas(m.AllowedNodes(), "n2") {
		t.Fatalf("a permanently kicked node came back through an expired soft ban")
	}
}

// A caller that passes no duration gets the standard timeout cool-off rather
// than a ban that expires instantly.
func TestPoolSoftBanNodeDefaultsDuration(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1", "n2"})

	m.SoftBanNode("n1", "edge-403", 0)
	m.mu.Lock()
	until, banned := m.soft["n1"]
	m.mu.Unlock()
	if !banned {
		t.Fatalf("node was not soft-banned")
	}
	if remaining := time.Until(until); remaining < poolSoftBanDuration-time.Minute {
		t.Fatalf("soft ban lasts %s, want about %s", remaining, poolSoftBanDuration)
	}
}

// A disabled pool controller must make the call a no-op instead of recording
// state that nothing can act on.
func TestPoolSoftBanNodeNoopWithoutController(t *testing.T) {
	var m *poolManager
	m.SoftBanNode("n1", "edge-403", poolEdgeBlockSoftBanDuration)

	empty := newPoolManager("", "", "", "", 0)
	empty.SoftBanNode("n1", "edge-403", poolEdgeBlockSoftBanDuration)
}
