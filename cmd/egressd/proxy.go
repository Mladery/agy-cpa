package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Failure reasons reported by the caller. Only node-attributable failures may
// blacklist an egress; a dead credential has nothing to do with the IP it used.
const (
	reasonTransport = "transport" // EOF / timeout / reset: the node path broke
	reasonGeoBlock  = "geo"       // upstream refused the location: the egress IP is unusable
	reasonEdgeBlock = "edge"      // Google front end served a block page for this IP
	reasonQuota     = "quota"     // account quota exhausted: never blames the node
	reasonAccount   = "account"   // credential-level 403: never blames the node
)

func nodeAttributable(reason string) bool {
	switch reason {
	case reasonTransport, reasonGeoBlock, reasonEdgeBlock:
		return true
	}
	return false
}

// shareDefault is how many credentials may ride one egress IP.
const shareDefault = 3

// assignIdleTTL is how long an assignment survives without a request.
//
// The table is otherwise append-only: every credential that ever made a request
// keeps a slot until its node disappears or is blacklisted. On a 205-slot pool
// with share=3 that ceiling is 615, and once the table passes it every single
// exit IP reads as full — bestNodeLocked then falls back to "least busy" for
// everyone, which silently turns off the per-IP spreading that keeps upstream
// from seeing a whole fleet behind one address. Six hours matches the gateway's
// own session-affinity TTL, so a credential is retired here at the same time the
// session layer stops routing to it.
const assignIdleTTL = 6 * time.Hour

// errNoEgress is returned when no slot can take the credential: the pool is
// empty or every candidate is blacklisted.
var errNoEgress = errors.New("no egress available")

// proxy owns the credential -> egress mapping.
type proxy struct {
	mu sync.RWMutex

	nodes  []*Node
	byName map[string]*Node
	assign map[string]string // credential key -> node name
	// assignAt records when each assignment was last used. Assignments are only
	// dropped once they go idle for assignIdleTTL; see sweepAssignLocked.
	assignAt map[string]time.Time
	bad      map[string]badMark
	failCnt  map[string]int
	exitIP   map[string]string // node name -> last observed egress IP
	exitAt   map[string]time.Time
	// rtt holds the smoothed handshake latency per node and rttAt when it was
	// measured. Both feed the speed tie-break in bestNodeLocked.
	rtt   map[string]time.Duration
	rttAt map[string]time.Time

	share     int
	blackTTL  time.Duration
	statePath string
	conns     *connTracker

	// dialNode is swappable for tests.
	dialNode func(node *Node, dest string, timeout time.Duration) (net.Conn, error)
}

type badMark struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

type persistedState struct {
	Assign  map[string]string  `json:"assign"`
	Bad     map[string]badMark `json:"bad"`
	ExitIP  map[string]string  `json:"exit_ip"`
	RTTms   map[string]int64   `json:"rtt_ms,omitempty"`
	SavedAt string             `json:"saved_at"`
}

func newProxy(nodes []*Node, share int, blackTTL time.Duration, statePath string) *proxy {
	p := &proxy{
		nodes:     nodes,
		byName:    make(map[string]*Node, len(nodes)),
		assign:    make(map[string]string),
		assignAt:  make(map[string]time.Time),
		bad:       make(map[string]badMark),
		failCnt:   make(map[string]int),
		exitIP:    make(map[string]string),
		exitAt:    make(map[string]time.Time),
		rtt:       make(map[string]time.Duration),
		rttAt:     make(map[string]time.Time),
		share:     share,
		blackTTL:  blackTTL,
		statePath: statePath,
		conns:     newConnTracker(),
		dialNode: func(node *Node, dest string, timeout time.Duration) (net.Conn, error) {
			return dialTarget(node, dest, timeout)
		},
	}
	for _, n := range nodes {
		p.byName[n.Name] = n
	}
	p.loadState()
	return p
}

func (p *proxy) logf(format string, args ...any) {
	logger.Printf(format, args...)
}

// ---------------------------------------------------------------- assignment

// pick returns the node a credential must exit through, assigning one on first
// use. Assignment is sticky: the same credential keeps the same node so the
// upstream never sees its address jump between requests.
func (p *proxy) pick(cred string) (*Node, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweepBadLocked()

	if name, ok := p.assign[cred]; ok {
		if n := p.byName[name]; n != nil && !p.isBadLocked(name) {
			// Touch on every use: an active credential must never be swept out
			// from under a live conversation, only an idle one.
			p.assignAt[cred] = time.Now()
			return n, nil
		}
		delete(p.assign, cred)
		delete(p.assignAt, cred)
	}

	best := p.bestNodeLocked(cred)
	if best == nil {
		return nil, errNoEgress
	}
	p.assign[cred] = best.Name
	p.assignAt[cred] = time.Now()
	p.persistLocked()
	p.logf("assign cred=%s node=%s ip=%s load=%d/%d", shortKey(cred), best.Name, p.exitIP[best.Name], p.loadOfIPLocked(p.exitIP[best.Name]), p.share)
	return best, nil
}

// bestNodeLocked chooses the least loaded healthy node, spreading credentials
// across distinct egress IPs first: 206 entry nodes collapse onto a handful of
// Cloudflare egress addresses, so counting nodes alone would put far more than
// shareDefault accounts behind one public IP.
//
// Order of authority: exit-IP load, then handshake latency, then per-node load,
// then name. Latency sits below the IP load on purpose — spreading is what keeps
// an upstream from seeing a whole customer base behind one address, and it must
// not be traded for a few milliseconds. Among candidates that are equally loaded
// it is the only thing left to decide on, which is where it belongs.
func (p *proxy) bestNodeLocked(cred string) *Node {
	ipLoad := make(map[string]int, len(p.byName))
	for _, name := range p.assign {
		if ip := p.exitIP[name]; ip != "" {
			ipLoad[ip]++
		}
	}
	now := time.Now()
	type cand struct {
		node   *Node
		ip     string
		known  bool // exit address measured at least once
		ipLd   int
		nodeLd int
		rtt    int64
	}
	cands := make([]cand, 0, len(p.nodes))
	for _, n := range p.nodes {
		if p.isBadLocked(n.Name) {
			continue
		}
		ip := p.exitIP[n.Name]
		ipLd := ipLoad[ip]
		if ip != "" && ipLd >= p.share {
			continue
		}
		cands = append(cands, cand{
			node:   n,
			ip:     ip,
			known:  ip != "",
			ipLd:   ipLd,
			nodeLd: p.assignCountLocked(n.Name),
			rtt:    p.rttBucketLocked(n, now),
		})
	}
	if len(cands) == 0 {
		// Everything is saturated on distinct IPs. Fall back to the least
		// loaded healthy node so a request still gets an egress; the operator
		// sees the overload warning instead of a hard outage.
		for _, n := range p.nodes {
			if p.isBadLocked(n.Name) {
				continue
			}
			ip := p.exitIP[n.Name]
			cands = append(cands, cand{
				node:   n,
				ip:     ip,
				known:  ip != "",
				ipLd:   ipLoad[ip],
				nodeLd: p.assignCountLocked(n.Name),
				rtt:    p.rttBucketLocked(n, now),
			})
		}
		if len(cands) == 0 {
			return nil
		}
		p.logf("warn: every egress IP is at share=%d, overloading the least busy node", p.share)
	}
	// Deterministic tie-break on the credential keeps assignment reproducible
	// across restarts instead of depending on map iteration order.
	h := sha256.Sum256([]byte(cred))
	rot := int(h[0]) % len(cands)
	sort.SliceStable(cands, func(i, j int) bool {
		// A slot whose exit address has never been read sorts behind every
		// measured one. Its ipLd is 0 by construction (no credential appears
		// behind an unknown address) and its share check is skipped, so without
		// this rule a just-added slot — the one most likely to be dead — would
		// win every comparison and soak up credentials until a probe caught up.
		if cands[i].known != cands[j].known {
			return cands[i].known
		}
		if cands[i].ipLd != cands[j].ipLd {
			return cands[i].ipLd < cands[j].ipLd
		}
		if cands[i].rtt != cands[j].rtt {
			return cands[i].rtt < cands[j].rtt
		}
		if cands[i].nodeLd != cands[j].nodeLd {
			return cands[i].nodeLd < cands[j].nodeLd
		}
		return cands[i].node.Name < cands[j].node.Name
	})
	// Spread only inside the best tier. The previous code rotated the credential
	// hash across the whole candidate list, which would put a credential on a
	// slower node even when a faster one was equally loaded and free — the speed
	// ranking would have been computed and then thrown away.
	best := cands[0]
	tier := 1
	for tier < len(cands) {
		c := cands[tier]
		if c.known != best.known || c.ipLd != best.ipLd || c.rtt != best.rtt || c.nodeLd != best.nodeLd {
			break
		}
		tier++
	}
	return cands[rot%tier].node
}

// loadOfIPLocked counts how many credentials currently exit through ip.
func (p *proxy) loadOfIPLocked(ip string) int {
	if ip == "" {
		return 0
	}
	n := 0
	for _, name := range p.assign {
		if p.exitIP[name] == ip {
			n++
		}
	}
	return n
}

func (p *proxy) assignCountLocked(node string) int {
	n := 0
	for _, name := range p.assign {
		if name == node {
			n++
		}
	}
	return n
}

func shortKey(cred string) string {
	if len(cred) <= 8 {
		return cred
	}
	return cred[:8]
}

// CredentialKey derives the stable per-credential identifier the SOCKS5
// username carries. It matches the proxy the CPA side builds.
func CredentialKey(authID string) string {
	sum := sha256.Sum256([]byte("egressd\x00" + authID))
	return hex.EncodeToString(sum[:8])
}

// ------------------------------------------------------------- failure paths

// reportFailure attributes a failure. A node-attributable failure blacklists the
// whole egress and migrates every credential that shared it, which is the
// "one account reports unusable -> move its whole IP" rule.
func (p *proxy) reportFailure(cred string, node *Node, reason, detail string) {
	if node == nil || !nodeAttributable(reason) {
		return
	}
	p.mu.Lock()
	name := node.Name
	p.failCnt[name]++
	fails := p.failCnt[name]
	// Transport blips are common on a public pool: require two in a row before
	// pulling an egress out. Geo/edge blocks are decisive on the first hit.
	threshold := 2
	if reason != reasonTransport {
		threshold = 1
	}
	if fails < threshold {
		p.mu.Unlock()
		p.logf("fail cred=%s node=%s reason=%s (%d/%d) detail=%s", shortKey(cred), name, reason, fails, threshold, truncate(detail, 120))
		return
	}
	p.blacklistLocked(name, reason, fmt.Sprintf("%s: %s", reason, truncate(detail, 100)))
	p.failCnt[name] = 0
	moved := p.migrateLocked(name)
	p.persistLocked()
	ip := p.exitIP[name]
	p.mu.Unlock()

	killed := p.conns.closeNode(name)
	p.logf("blacklist node=%s ip=%s reason=%s moved=%d dropped_conns=%d detail=%s", name, ip, reason, moved, killed, truncate(detail, 120))
}

func (p *proxy) blacklistLocked(node, reason, detail string) {
	until := time.Now().Add(p.blackTTL)
	p.bad[node] = badMark{Reason: detail, Until: until}
	delete(p.assign, node)
}

// migrateLocked drops every assignment pointing at node so the next request on
// each credential re-runs pick(). Health of the target nodes is re-evaluated at
// that moment, which keeps migration honest when several nodes die at once.
func (p *proxy) migrateLocked(node string) int {
	moved := 0
	for cred, name := range p.assign {
		if name == node {
			delete(p.assign, cred)
			delete(p.assignAt, cred)
			moved++
		}
	}
	return moved
}

// sweepAssignLocked retires credentials that have not made a request within
// assignIdleTTL. Without it the table is append-only and eventually exceeds
// slots*share, at which point bestNodeLocked reports every exit IP as full and
// stops spreading (see assignIdleTTL). It returns how many were dropped so the
// caller can log and persist only when something actually changed.
func (p *proxy) sweepAssignLocked(now time.Time) int {
	dropped := 0
	for cred, at := range p.assignAt {
		if now.Sub(at) < assignIdleTTL {
			continue
		}
		delete(p.assignAt, cred)
		delete(p.assign, cred)
		dropped++
	}
	return dropped
}

// isBadLocked reports whether a node is currently blacklisted. It is read-only
// so callers may hold the read lock; expired marks are swept by the health loop
// and by pick.
func (p *proxy) isBadLocked(node string) bool {
	mark, ok := p.bad[node]
	if !ok {
		return false
	}
	return time.Now().Before(mark.Until)
}

// sweepBadLocked drops expired blacklist marks. Caller holds the write lock.
func (p *proxy) sweepBadLocked() {
	now := time.Now()
	for name, mark := range p.bad {
		if now.After(mark.Until) {
			delete(p.bad, name)
		}
	}
}

// ------------------------------------------------------------ control socket

// controlRequest is the body the CPA side posts after an upstream failure it can
// attribute to the egress rather than to the credential.
type controlRequest struct {
	Cred   string `json:"cred"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// serveControl exposes a UNIX-socket control plane. Keeping it off TCP is what
// lets the pool show exactly one listening port to the operator.
func (p *proxy) serveControl(path string) error {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen control socket %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	mux := http.NewServeMux()
	mux.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req controlRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		node := p.nodeOf(req.Cred)
		p.reportFailure(req.Cred, node, req.Reason, req.Detail)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "node": nodeName(node)})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Status())
	})
	mux.HandleFunc("/nodes", func(w http.ResponseWriter, r *http.Request) {
		p.mu.RLock()
		now := time.Now()
		type row struct {
			Name   string `json:"name"`
			Server string `json:"server"`
			ExitIP string `json:"exit_ip"`
			Load   int    `json:"load"`
			RTTms  int64  `json:"rtt_ms,omitempty"`
			Bad    string `json:"bad,omitempty"`
			Until  string `json:"until,omitempty"`
		}
		rows := make([]row, 0, len(p.nodes))
		for _, n := range p.nodes {
			r := row{Name: n.Name, Server: n.addr(), ExitIP: p.exitIP[n.Name], Load: p.assignCountLocked(n.Name)}
			if rtt, ok := p.rtt[n.Name]; ok && p.rttBucketLocked(n, now) != rttUnknownBucket {
				r.RTTms = rtt.Milliseconds()
			}
			if m, ok := p.bad[n.Name]; ok {
				r.Bad, r.Until = m.Reason, m.Until.Format(time.RFC3339)
			}
			rows = append(rows, r)
		}
		p.mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"count": len(rows), "nodes": rows})
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.bad = make(map[string]badMark)
		p.failCnt = make(map[string]int)
		p.persistLocked()
		p.mu.Unlock()
		p.logf("control: blacklist reset")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return srv.Serve(ln)
}

func nodeName(n *Node) string {
	if n == nil {
		return ""
	}
	return n.Name
}

func (p *proxy) nodeOf(cred string) *Node {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.byName[p.assign[cred]]
}

// ------------------------------------------------------------- pool reload

// exitIPMaxAge bounds how long a measured egress address is trusted. A pool
// refresh can point a surviving slot at a different host, so the value is always
// re-read at least this often.
const exitIPMaxAge = 6 * time.Hour

// reloadReport summarises one SIGHUP-driven reload for the log line.
type reloadReport struct {
	Nodes   int     // slots in the new config
	Added   int     // slots that were not in the previous set
	Removed int     // slots that disappeared
	Kept    int     // slots present in both
	Moved   int     // credentials released because their slot vanished
	New     []*Node // the added slots, so the caller can screen them
}

// reloadPool re-reads the slot listeners and swaps the node set in place.
//
// A refresh rewrites pool-config.yaml and restarts mihomo, which can add slots,
// drop them, and point a surviving slot at a different upstream host. Restarting
// egressd instead would cut every live SOCKS5 stream and rebuild the assignment
// table from disk, so the pool sends SIGHUP: a credential whose slot survived
// keeps its assignment, and a credential on a vanished slot is re-picked on its
// next request instead of being pinned to a port nobody listens on.
//
// Measurements outlive the reload as values but are aged to "stale", so the
// background probes re-read them: the host behind a slot name may have changed,
// and a stale address would keep packing credentials onto one public IP under
// the belief that they are still spread out.
func (p *proxy) reloadPool(path string) (reloadReport, error) {
	fresh, err := loadNodes(path)
	if err != nil {
		return reloadReport{}, err
	}
	rep := reloadReport{Nodes: len(fresh)}
	keep := make(map[string]*Node, len(fresh))
	for _, n := range fresh {
		keep[n.Name] = n
	}

	p.mu.Lock()
	for name := range p.byName {
		if _, ok := keep[name]; ok {
			continue
		}
		delete(p.byName, name)
		delete(p.exitIP, name)
		delete(p.exitAt, name)
		delete(p.rtt, name)
		delete(p.rttAt, name)
		delete(p.bad, name)
		delete(p.failCnt, name)
		rep.Removed++
	}
	for name, n := range keep {
		if _, ok := p.byName[name]; ok {
			rep.Kept++
		} else {
			rep.Added++
			rep.New = append(rep.New, n)
		}
		p.byName[name] = n
	}
	p.nodes = fresh
	for cred, name := range p.assign {
		if _, ok := keep[name]; !ok {
			delete(p.assign, cred)
			rep.Moved++
		}
	}
	for name := range keep {
		if at, ok := p.exitAt[name]; ok {
			p.exitAt[name] = at.Add(-exitIPMaxAge)
		}
		if at, ok := p.rttAt[name]; ok {
			p.rttAt[name] = at.Add(-rttStaleAfter)
		}
	}
	p.persistLocked()
	p.mu.Unlock()

	sort.Slice(rep.New, func(i, j int) bool { return rep.New[i].Port < rep.New[j].Port })
	return rep, nil
}

// ------------------------------------------------------------ health probing

// probeExitIPs resolves the real public address behind each node once, so the
// assignment can spread credentials across distinct egress IPs rather than
// distinct entry hostnames.
func (p *proxy) probeExitIPs(concurrency int, timeout time.Duration) {
	if concurrency <= 0 {
		concurrency = 24
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	updated := 0
	for _, n := range p.nodes {
		p.mu.RLock()
		ip, at := p.exitIP[n.Name], p.exitAt[n.Name]
		bad := p.isBadLocked(n.Name)
		p.mu.RUnlock()
		if bad {
			continue
		}
		if ip != "" && time.Since(at) < exitIPMaxAge {
			continue
		}
		wg.Add(1)
		go func(n *Node) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ip, err := probeIPThrough(p, n, timeout)
			if err != nil || ip == "" {
				return
			}
			p.mu.Lock()
			p.exitIP[n.Name] = ip
			p.exitAt[n.Name] = time.Now()
			p.mu.Unlock()
			mu.Lock()
			updated++
			mu.Unlock()
		}(n)
	}
	wg.Wait()
	p.mu.Lock()
	p.persistLocked()
	known := len(p.exitIP)
	uniq := make(map[string]struct{}, known)
	for _, ip := range p.exitIP {
		uniq[ip] = struct{}{}
	}
	p.mu.Unlock()
	p.logf("egress probe: %d refreshed, %d nodes mapped to %d distinct exit IPs", updated, known, len(uniq))
}

// probeAvailability walks the whole pool through a tiny cleartext request and
// blacklists entries that cannot carry a stream at all. A public subscription
// list always ships a tail of dead hosts; letting them into the assignment only
// turns the first request of every fresh credential into a failure.
func (p *proxy) probeAvailability(concurrency int, timeout time.Duration, rounds int) {
	p.probeNodeSet(nil, concurrency, timeout, rounds)
}

// probeNodeSet is probeAvailability over an explicit node list. A nil set means
// "every slot"; a non-nil set lets a reload screen only the slots it just added,
// which is the difference between a 12-second pass and a 40-second one after a
// refresh that changed a handful of entries.
func (p *proxy) probeNodeSet(only []*Node, concurrency int, timeout time.Duration, rounds int) {
	if concurrency <= 0 {
		concurrency = 64
	}
	if rounds <= 0 {
		rounds = 2
	}
	alive := 0
	dead := make([]*Node, 0, 64)
	for round := 0; round < rounds; round++ {
		p.mu.Lock()
		candidates := make([]*Node, 0, len(p.nodes))
		pool := only
		if pool == nil {
			pool = p.nodes
		}
		for _, n := range pool {
			if p.isBadLocked(n.Name) {
				continue
			}
			if round > 0 {
				// Later rounds only re-check what failed before.
				if p.failCnt[n.Name] == 0 {
					continue
				}
			}
			candidates = append(candidates, n)
		}
		p.mu.Unlock()

		var wg sync.WaitGroup
		var mu sync.Mutex
		okCount := 0
		sem := make(chan struct{}, concurrency)
		for _, n := range candidates {
			wg.Add(1)
			go func(n *Node) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if err := probeStream(p, n, timeout); err != nil {
					p.mu.Lock()
					p.failCnt[n.Name]++
					p.mu.Unlock()
					return
				}
				p.mu.Lock()
				p.failCnt[n.Name] = 0
				p.mu.Unlock()
				mu.Lock()
				okCount++
				mu.Unlock()
			}(n)
		}
		wg.Wait()
		alive = okCount
		p.logf("availability round %d/%d: %d/%d reachable", round+1, rounds, okCount, len(candidates))
		if round == rounds-1 {
			p.mu.Lock()
			for _, n := range candidates {
				if p.failCnt[n.Name] > 0 && !p.isBadLocked(n.Name) {
					p.blacklistLocked(n.Name, "probe", "unreachable on every probe round")
					dead = append(dead, n)
					p.failCnt[n.Name] = 0
				}
			}
			p.persistLocked()
			p.mu.Unlock()
		}
	}
	p.logf("availability: %d usable, %d blacklisted as unreachable", alive, len(dead))
}

// probeStream performs one minimal end-to-end stream through a node: a
// cleartext HTTP request to Cloudflare's own generate_204 endpoint. Going
// cleartext keeps the probe cheap — the expensive half (TLS to the worker) is
// still exercised, which is what the probe is for.
func probeStream(p *proxy, n *Node, timeout time.Duration) error {
	conn, err := p.dialNode(n, "cp.cloudflare.com:80", timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	req := "GET / HTTP/1.1\r\nHost: cp.cloudflare.com\r\nUser-Agent: egressd\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return err
	}
	head := make([]byte, 64)
	nRead, err := io.ReadAtLeast(conn, head, 12)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(head[:nRead]), "HTTP/1.") {
		return fmt.Errorf("unexpected probe response %q", truncate(string(head[:nRead]), 40))
	}
	return nil
}

// probeIPThrough asks an IP echo service over one node.
//
// Port 80 on purpose: this sends a cleartext HTTP request, and ipify's 443 port
// only speaks TLS. Pointing this at 443 made every probe fail the TLS handshake,
// which left every node's exit IP unknown and silently disabled the per-IP
// spreading in bestNodeLocked.
func probeIPThrough(p *proxy, n *Node, timeout time.Duration) (string, error) {
	conn, err := p.dialNode(n, "api.ipify.org:80", timeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	req := "GET /?format=text HTTP/1.1\r\nHost: api.ipify.org\r\nUser-Agent: egressd\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(conn, 4096))
	if err != nil && len(raw) == 0 {
		return "", err
	}
	body := string(raw)
	if i := strings.Index(body, "\r\n\r\n"); i >= 0 {
		body = body[i+4:]
	}
	ip := strings.TrimSpace(body)
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("unexpected probe body %q", truncate(ip, 60))
	}
	return ip, nil
}

// Status renders a compact operator snapshot.
func (p *proxy) Status() map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()
	bad := make(map[string]string, len(p.bad))
	for name, m := range p.bad {
		if time.Now().Before(m.Until) {
			bad[name] = m.Reason
		}
	}
	ips := make(map[string]int, len(p.exitIP))
	// assign is keyed by credential, so the loop variable has to be the value
	// (the node name). Reading the key here made distinct_ips report 0 forever,
	// which looked like the per-IP spreading had collapsed while it was fine.
	for _, name := range p.assign {
		if ip := p.exitIP[name]; ip != "" {
			ips[ip]++
		}
	}
	return map[string]any{
		"nodes":         len(p.nodes),
		"assignments":   len(p.assign),
		"blacklisted":   len(bad),
		"distinct_ips":  len(ips),
		"share":         p.share,
		"live_streams":  p.conns.count(),
		"blacklist_ttl": p.blackTTL.String(),
	}
}

// ------------------------------------------------------------- state on disk

func (p *proxy) loadState() {
	if p.statePath == "" {
		return
	}
	raw, err := os.ReadFile(p.statePath)
	if err != nil {
		return
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		p.logf("state %s unparsable, starting fresh: %v", p.statePath, err)
		return
	}
	for cred, name := range st.Assign {
		if p.byName[name] != nil {
			p.assign[cred] = name
			// A restart does not age the table: the entries were live when the
			// process stopped, and treating them as six hours idle would move
			// every credential to a new exit IP on the first request after a
			// deploy, which is exactly the address jump the pool exists to stop.
			p.assignAt[cred] = time.Now()
		}
	}
	for name, mark := range st.Bad {
		if p.byName[name] != nil && time.Now().Before(mark.Until) {
			p.bad[name] = mark
		}
	}
	for name, ip := range st.ExitIP {
		if net.ParseIP(ip) != nil {
			p.exitIP[name] = ip
			p.exitAt[name] = time.Now()
		}
	}
	loadedRTT := 0
	for name, ms := range st.RTTms {
		if p.byName[name] == nil || ms <= 0 {
			continue
		}
		p.rtt[name] = time.Duration(ms) * time.Millisecond
		// A restored measurement is not fresh: keep the value but age it so a
		// restart does not freeze a node's rank forever.
		p.rttAt[name] = time.Now().Add(-rttStaleAfter / 2)
		loadedRTT++
	}
	p.logf("state loaded: %d assignments, %d blacklisted, %d exit IPs, %d latencies", len(p.assign), len(p.bad), len(p.exitIP), loadedRTT)
}

func (p *proxy) persistLocked() {
	if p.statePath == "" {
		return
	}
	st := persistedState{
		Assign:  p.assign,
		Bad:     p.bad,
		ExitIP:  p.exitIP,
		SavedAt: time.Now().Format(time.RFC3339),
	}
	if len(p.rtt) > 0 {
		st.RTTms = make(map[string]int64, len(p.rtt))
		for name, rtt := range p.rtt {
			if ms := rtt.Milliseconds(); ms > 0 {
				st.RTTms[name] = ms
			}
		}
	}
	raw, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		p.logf("persist: marshal: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(p.statePath), 0o755); err != nil {
		p.logf("persist: mkdir: %v", err)
		return
	}
	tmp := p.statePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		p.logf("persist: write: %v", err)
		return
	}
	if err := os.Rename(tmp, p.statePath); err != nil {
		p.logf("persist: rename: %v", err)
	}
}

func truncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

var errBadReason = errors.New("unknown failure reason")
