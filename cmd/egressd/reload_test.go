package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writePoolConfig renders a pool-config.yaml carrying the given slot names as
// agy slots, numbered from 1 in the order they appear. Slot names map to a fixed
// port so a test can assert on either side of the swap.
func writePoolConfig(t *testing.T, path string, slots ...string) {
	t.Helper()
	body := "listeners:\n"
	for index, name := range slots {
		port := 8351 + index
		body += "  - name: " + name + "\n" +
			"    type: mixed\n" +
			"    port: " + itoa(port) + "\n" +
			"    listen: 127.0.0.1\n" +
			"    proxy: " + name + "\n"
	}
	// A foreign slot family shares the file and must never be taken over.
	body += "  - name: ais-slot-001\n    type: mixed\n    port: 8101\n    listen: 127.0.0.1\n    proxy: ais-slot-001\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write pool config: %v", err)
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}

// TestReloadPoolSwapsNodesAndReleasesVanishedSlot is the headline behaviour: a
// refresh that drops a slot must retire that slot's node, free the credentials
// that sat on it, and adopt the new slot without touching the survivors.
func TestReloadPoolSwapsNodesAndReleasesVanishedSlot(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pool-config.yaml")
	writePoolConfig(t, path, "agy-slot-001", "agy-slot-002")

	first, errLoad := loadNodes(path)
	if errLoad != nil {
		t.Fatalf("loadNodes: %v", errLoad)
	}
	p := newProxy(first, 3, 30*time.Minute, "")
	p.assign["cred-keeps"] = "agy-slot-001"
	p.assign["cred-loses"] = "agy-slot-002"

	// The refresh drops agy-slot-002 and adds agy-slot-003.
	writePoolConfig(t, path, "agy-slot-001", "agy-slot-003")

	rep, errReload := p.reloadPool(path)
	if errReload != nil {
		t.Fatalf("reloadPool: %v", errReload)
	}
	if rep.Nodes != 2 || rep.Added != 1 || rep.Removed != 1 || rep.Kept != 1 || rep.Moved != 1 {
		t.Fatalf("report = %+v, want nodes=2 added=1 removed=1 kept=1 moved=1", rep)
	}
	if len(rep.New) != 1 || rep.New[0].Name != "agy-slot-003" {
		t.Fatalf("report.New = %v, want [agy-slot-003]", rep.New)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.nodes) != 2 {
		t.Fatalf("nodes = %d, want 2", len(p.nodes))
	}
	if p.byName["agy-slot-002"] != nil {
		t.Fatal("agy-slot-002 survived the reload")
	}
	if p.byName["agy-slot-003"] == nil {
		t.Fatal("agy-slot-003 was not adopted")
	}
	if got := p.assign["cred-keeps"]; got != "agy-slot-001" {
		t.Fatalf("cred-keeps -> %q, want agy-slot-001", got)
	}
	if _, ok := p.assign["cred-loses"]; ok {
		t.Fatal("cred-loses kept an assignment to a slot that no longer exists")
	}
}

// TestReloadPoolDropsStateOfVanishedNode checks the per-node tables: a retired
// slot must not keep contributing an exit IP or a latency to the ranking, and it
// must not keep an old blacklist that would resurface under a future node that
// reuses the name.
func TestReloadPoolDropsStateOfVanishedNode(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pool-config.yaml")
	writePoolConfig(t, path, "agy-slot-001", "agy-slot-002")
	first, _ := loadNodes(path)
	p := newProxy(first, 3, 30*time.Minute, "")
	p.exitIP["agy-slot-002"] = "10.9.9.9"
	p.exitAt["agy-slot-002"] = time.Now()
	p.rtt["agy-slot-002"] = 40 * time.Millisecond
	p.rttAt["agy-slot-002"] = time.Now()
	p.bad["agy-slot-002"] = badMark{Reason: "probe", Until: time.Now().Add(time.Hour)}

	writePoolConfig(t, path, "agy-slot-001", "agy-slot-003")
	if _, errReload := p.reloadPool(path); errReload != nil {
		t.Fatalf("reloadPool: %v", errReload)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if ip, ok := p.exitIP["agy-slot-002"]; ok {
		t.Fatalf("retired slot kept exit IP %q", ip)
	}
	if _, ok := p.rtt["agy-slot-002"]; ok {
		t.Fatal("retired slot kept a latency sample")
	}
	if _, ok := p.bad["agy-slot-002"]; ok {
		t.Fatal("retired slot kept a blacklist mark")
	}
}

// TestReloadPoolAgesMeasurementsSoProbesRerun pins the invalidation rule: the
// host behind a surviving slot name can change, so its measurements must read as
// stale afterwards. The value itself stays, because wiping it would make every
// exit IP look unknown at once and collapse the per-IP spreading.
func TestReloadPoolAgesMeasurementsSoProbesRerun(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pool-config.yaml")
	writePoolConfig(t, path, "agy-slot-001")
	first, _ := loadNodes(path)
	p := newProxy(first, 3, 30*time.Minute, "")
	p.exitIP["agy-slot-001"] = "10.0.0.1"
	p.exitAt["agy-slot-001"] = time.Now()
	p.rtt["agy-slot-001"] = 30 * time.Millisecond
	p.rttAt["agy-slot-001"] = time.Now()

	writePoolConfig(t, path, "agy-slot-001")
	if _, errReload := p.reloadPool(path); errReload != nil {
		t.Fatalf("reloadPool: %v", errReload)
	}

	p.mu.RLock()
	ip := p.exitIP["agy-slot-001"]
	ipAge := time.Since(p.exitAt["agy-slot-001"])
	rttAge := time.Since(p.rttAt["agy-slot-001"])
	p.mu.RUnlock()

	if ip != "10.0.0.1" {
		t.Fatalf("exit IP = %q, want the value to survive the reload", ip)
	}
	if ipAge < exitIPMaxAge {
		t.Fatalf("exit IP aged %s, want >= %s so probeExitIPs re-reads it", ipAge, exitIPMaxAge)
	}
	if rttAge < rttStaleAfter {
		t.Fatalf("latency aged %s, want >= %s so probeLatencies re-reads it", rttAge, rttStaleAfter)
	}
}

// TestReloadPoolIgnoresForeignSlotFamily checks the ownership boundary: the AIS
// slots live in the same file and must not be adopted here.
func TestReloadPoolIgnoresForeignSlotFamily(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pool-config.yaml")
	writePoolConfig(t, path, "agy-slot-001")
	first, _ := loadNodes(path)
	p := newProxy(first, 3, 30*time.Minute, "")

	writePoolConfig(t, path, "agy-slot-001", "agy-slot-002")
	if _, errReload := p.reloadPool(path); errReload != nil {
		t.Fatalf("reloadPool: %v", errReload)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.byName["ais-slot-001"] != nil {
		t.Fatal("reload adopted an ais-slot-* listener")
	}
}

// TestReloadPoolKeepsOldSetWhenConfigIsUnreadable is the failure direction: a
// refresh that writes a truncated file must not leave the pool empty. The old
// node set has to stay live so traffic keeps flowing until the next SIGHUP.
func TestReloadPoolKeepsOldSetWhenConfigIsUnreadable(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pool-config.yaml")
	writePoolConfig(t, path, "agy-slot-001", "agy-slot-002")
	first, _ := loadNodes(path)
	p := newProxy(first, 3, 30*time.Minute, "")

	if err := os.WriteFile(path, []byte("listeners: [\n"), 0o600); err != nil {
		t.Fatalf("truncate pool config: %v", err)
	}
	if _, errReload := p.reloadPool(path); errReload == nil {
		t.Fatal("reloadPool accepted a truncated config")
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.nodes) != 2 || p.byName["agy-slot-002"] == nil {
		t.Fatalf("failed reload damaged the live set: %d nodes", len(p.nodes))
	}
}

// TestBestNodeHoldsBackUnmeasuredExitIP pins the guard that keeps a freshly
// added slot from taking traffic before its exit address is known. An unknown-IP
// node has ipLd 0 by construction and skips the per-IP share check entirely, so
// without the ordering rule a reload would hand every new credential to the
// least verified node in the pool — and a reload is exactly when unverified
// nodes appear.
func TestBestNodeHoldsBackUnmeasuredExitIP(t *testing.T) {
	t.Parallel()

	p := newProxy([]*Node{{Name: "measured", Port: 9000}, {Name: "fresh", Port: 9001}}, 3, 30*time.Minute, "")
	p.exitIP["measured"] = "10.0.0.1"
	p.exitAt["measured"] = time.Now()

	for round := 0; round < 20; round++ {
		picked := p.bestNodeLocked("cred-" + itoa(round))
		if picked == nil {
			t.Fatalf("round %d: no node picked", round)
		}
		if picked.Name != "measured" {
			t.Fatalf("round %d picked %q, want measured: an unmeasured exit IP must lose even when equally loaded", round, picked.Name)
		}
	}
}

// TestBestNodeHandsOutAnUnmeasuredNodeWhenItIsAllThereIs is the other side: if
// no address has been read yet (probe disabled, or every probe failed) the pool
// still has to serve traffic rather than return "no egress".
func TestBestNodeHandsOutAnUnmeasuredNodeWhenItIsAllThereIs(t *testing.T) {
	t.Parallel()

	p := newProxy([]*Node{{Name: "only", Port: 9000}}, 3, 30*time.Minute, "")
	picked := p.bestNodeLocked("cred-1")
	if picked == nil || picked.Name != "only" {
		t.Fatalf("picked %v, want the only node", picked)
	}
}

// TestStatusReportsDistinctExitIPs pins the operator snapshot: distinct_ips must
// count the public addresses the assigned credentials actually leave through.
// The loop used to read the map key (a credential) and look it up in the exit-IP
// table, so the field read 0 no matter how well the pool was spread out.
func TestStatusReportsDistinctExitIPs(t *testing.T) {
	t.Parallel()

	p := newProxy([]*Node{{Name: "a", Port: 9000}, {Name: "b", Port: 9001}, {Name: "c", Port: 9002}}, 3, 30*time.Minute, "")
	p.exitIP["a"], p.exitIP["b"], p.exitIP["c"] = "10.0.0.1", "10.0.0.2", "10.0.0.1"
	p.assign["cred-1"] = "a"
	p.assign["cred-2"] = "b"
	p.assign["cred-3"] = "c"

	st := p.Status()
	if got := st["distinct_ips"]; got != 2 {
		t.Fatalf("distinct_ips = %v, want 2 (a and c share one address)", got)
	}
	if got := st["assignments"]; got != 3 {
		t.Fatalf("assignments = %v, want 3", got)
	}
}

// TestSweepAssignDropsIdleCredentials pins the retirement rule that keeps the
// assignment table inside slots*share. Without it the table only grows, and past
// the ceiling bestNodeLocked reports every exit IP as full for everyone.
func TestSweepAssignDropsIdleCredentials(t *testing.T) {
	t.Parallel()

	p := newProxy([]*Node{{Name: "a", Port: 9000}}, 3, 30*time.Minute, "")
	now := time.Now()
	p.assign["idle"] = "a"
	p.assignAt["idle"] = now.Add(-assignIdleTTL - time.Minute)
	p.assign["busy"] = "a"
	p.assignAt["busy"] = now.Add(-time.Minute)

	if got := p.sweepAssignLocked(now); got != 1 {
		t.Fatalf("swept %d entries, want 1", got)
	}
	if _, ok := p.assign["idle"]; ok {
		t.Fatal("idle credential kept its node")
	}
	if _, ok := p.assignAt["idle"]; ok {
		t.Fatal("idle credential kept its timestamp")
	}
	if p.assign["busy"] != "a" {
		t.Fatal("active credential lost its node")
	}
}

// TestPickTouchesAssignmentAge is the other half: a credential that keeps
// calling must not be swept, so every hit has to refresh its age.
func TestPickTouchesAssignmentAge(t *testing.T) {
	t.Parallel()

	p := newProxy([]*Node{{Name: "a", Port: 9000}}, 3, 30*time.Minute, "")
	p.exitIP["a"] = "10.0.0.1"
	p.assign["cred"] = "a"
	stale := time.Now().Add(-assignIdleTTL + time.Minute)
	p.assignAt["cred"] = stale

	if _, err := p.pick("cred"); err != nil {
		t.Fatalf("pick: %v", err)
	}
	if !p.assignAt["cred"].After(stale) {
		t.Fatalf("pick did not refresh the assignment age (still %s)", p.assignAt["cred"])
	}
}
