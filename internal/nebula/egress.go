package nebula

// Per-channel egress pools.
//
// A channel may declare its own proxy list (Endpoint.Proxies). That exists for
// upstreams where the source address is part of the account: ten API keys of
// one free service all leaving from the same exit IP look like one operator,
// no matter how many accounts sit behind them. The pool therefore gives every
// API key its own sticky proxy: distinct exit IPs first, lowest measured
// latency second, and a broken proxy only costs the key a reassignment.
//
// The pool measures two things per proxy on a background schedule:
//   - latency to the channel's own /models endpoint (also proves the proxy
//     still reaches the upstream with a real key);
//   - the exit IP as seen by the outside world (api.ipify.org), so spreading
//     keys by proxy does not accidentally put two keys behind one IP when
//     several proxy ports share an exit.
//
// Measurements and key assignments are persisted under NEBULA_HOME so a
// restart does not reshuffle every key onto a new IP.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	egressProbeTTL     = 20 * time.Minute
	egressProbeTimeout = 10 * time.Second
	egressExitTimeout  = 6 * time.Second
	egressProbeConc    = 12
	egressFailCooldown = 3 * time.Minute
	egressStateFile    = "proxy-pool.json"
	// egressProbeMaxAge bounds how long a persisted measurement is trusted for
	// ordering right after a restart. Older values are ignored (the pool
	// probes again in the background) but the assignment itself is kept.
	egressProbeMaxAge = 2 * time.Hour
	// egressRTTBucket quantises latency so two proxies that are effectively
	// equal do not swap rank on every probe.
	egressRTTBucket     = 50 * time.Millisecond
	egressUnknownBucket = int64(1) << 40
)

// egressExitIPURL is a variable so tests can point the exit-IP probe at their
// own stub instead of the public internet.
var egressExitIPURL = "https://api.ipify.org"

// normalizeProxies trims, validates and deduplicates proxy URLs. A bare
// host:port is an HTTP proxy. A nil input stays nil and an explicit empty list
// stays an empty non-nil list, because UpsertEndpoint tells "field omitted"
// from "field cleared" by nil-ness.
func normalizeProxies(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if !strings.Contains(v, "://") {
			v = "http://" + v
		}
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			continue
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

type egressProbeState struct {
	RTTms  int64  `json:"rtt_ms"`
	ExitIP string `json:"exit_ip,omitempty"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"`
	At     int64  `json:"at"`
}

type egressEndpointState struct {
	Probes map[string]egressProbeState `json:"probes,omitempty"`
	Assign map[string]string           `json:"assign,omitempty"`
}

type egressPoolState struct {
	Endpoints map[string]*egressEndpointState `json:"endpoints"`
}

type egressEntry struct {
	url       string
	client    *http.Client
	transport *http.Transport

	rtt         time.Duration
	rttSet      bool
	exitIP      string
	probed      bool
	probeOK     bool
	probeStatus int
	probeAt     time.Time

	badUntil time.Time
	badWhy   string
}

func (e *egressEntry) usable(now time.Time) bool {
	return e.badUntil.IsZero() || now.After(e.badUntil)
}

type egressPool struct {
	id       string
	sig      string
	baseURL  string
	probeKey string
	entries  []*egressEntry
	byURL    map[string]*egressEntry

	mu       sync.Mutex
	assign   map[string]string // key hash -> proxy URL
	probing  bool
	probedAt time.Time
}

var (
	egressMu    sync.Mutex
	egressPools = map[string]*egressPool{}

	egressStateMu sync.Mutex
)

func egressStatePath() string { return join(Home(), egressStateFile) }

func egressKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:12]
}

func egressTransport(proxyURL string) *http.Transport {
	t := &http.Transport{
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     60 * time.Second,
	}
	if u, err := url.Parse(proxyURL); err == nil && u.Host != "" {
		t.Proxy = http.ProxyURL(u)
	}
	return t
}

func loadEgressState() map[string]*egressEndpointState {
	raw, err := readFile(egressStatePath())
	if err != nil {
		return map[string]*egressEndpointState{}
	}
	var st egressPoolState
	if err := unmarshal(raw, &st); err != nil || st.Endpoints == nil {
		return map[string]*egressEndpointState{}
	}
	return st.Endpoints
}

func saveEgressEndpointState(id string, snap *egressEndpointState) {
	if snap == nil {
		return
	}
	egressStateMu.Lock()
	defer egressStateMu.Unlock()
	st := egressPoolState{Endpoints: loadEgressState()}
	if st.Endpoints == nil {
		st.Endpoints = map[string]*egressEndpointState{}
	}
	st.Endpoints[id] = snap
	_ = writeJSONAtomic(egressStatePath(), st)
}

// egressPoolFor returns the pool for an endpoint, rebuilding it when the
// endpoint's proxy list, base URL or primary key changed. Nil when the
// endpoint does not opt into a per-channel pool.
func egressPoolFor(ep Endpoint) *egressPool {
	if IsLoopbackBaseURL(ep.BaseURL) {
		return nil
	}
	proxies := normalizeProxies(ep.Proxies)
	if len(proxies) == 0 {
		return nil
	}
	sig := ep.BaseURL + "\n" + primaryKey(ep) + "\n" + strings.Join(proxies, "\n")

	egressMu.Lock()
	defer egressMu.Unlock()
	if p := egressPools[ep.ID]; p != nil && p.sig == sig {
		return p
	}
	p := newEgressPool(ep, proxies, sig)
	egressPools[ep.ID] = p
	return p
}

func newEgressPool(ep Endpoint, proxies []string, sig string) *egressPool {
	p := &egressPool{
		id:       ep.ID,
		sig:      sig,
		baseURL:  strings.TrimRight(ep.BaseURL, "/"),
		probeKey: primaryKey(ep),
		entries:  make([]*egressEntry, 0, len(proxies)),
		byURL:    make(map[string]*egressEntry, len(proxies)),
		assign:   map[string]string{},
	}
	for _, raw := range proxies {
		e := &egressEntry{url: raw, transport: egressTransport(raw)}
		e.client = &http.Client{Transport: e.transport}
		p.entries = append(p.entries, e)
		p.byURL[raw] = e
	}

	egressStateMu.Lock()
	st := loadEgressState()[ep.ID]
	egressStateMu.Unlock()
	if st != nil {
		now := time.Now()
		var newest time.Time
		for _, e := range p.entries {
			ps, ok := st.Probes[e.url]
			if !ok {
				continue
			}
			at := time.Unix(ps.At, 0)
			if ps.At == 0 || now.Sub(at) > egressProbeMaxAge {
				continue
			}
			e.probed = true
			e.probeOK = ps.OK
			e.probeStatus = ps.Status
			e.probeAt = at
			e.rtt = time.Duration(ps.RTTms) * time.Millisecond
			e.rttSet = ps.OK && ps.RTTms > 0
			e.exitIP = ps.ExitIP
			if at.After(newest) {
				newest = at
			}
		}
		if !newest.IsZero() {
			p.probedAt = newest
		}
		for kh, raw := range st.Assign {
			if _, ok := p.byURL[raw]; ok {
				p.assign[kh] = raw
			}
		}
	}
	return p
}

func (p *egressPool) probeSnapshot() ([]*egressEntry, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*egressEntry(nil), p.entries...), p.probeKey
}

func (p *egressPool) snapshotLocked() *egressEndpointState {
	st := &egressEndpointState{Probes: map[string]egressProbeState{}}
	for _, e := range p.entries {
		if !e.probed {
			continue
		}
		st.Probes[e.url] = egressProbeState{
			RTTms:  e.rtt.Milliseconds(),
			ExitIP: e.exitIP,
			OK:     e.probeOK,
			Status: e.probeStatus,
			At:     e.probeAt.Unix(),
		}
	}
	if len(p.assign) > 0 {
		st.Assign = make(map[string]string, len(p.assign))
		for k, v := range p.assign {
			st.Assign[k] = v
		}
	} else {
		st.Assign = map[string]string{}
	}
	return st
}

func (p *egressPool) persistStateLocked() {
	snap := p.snapshotLocked()
	egressStateMu.Lock()
	defer egressStateMu.Unlock()
	st := egressPoolState{Endpoints: loadEgressState()}
	if st.Endpoints == nil {
		st.Endpoints = map[string]*egressEndpointState{}
	}
	st.Endpoints[p.id] = snap
	_ = writeJSONAtomic(egressStatePath(), st)
}

// startProbeLocked kicks a background probe pass when the measurements are
// missing or stale. Caller holds p.mu.
func (p *egressPool) startProbeLocked() {
	if p.probing {
		return
	}
	if !p.probedAt.IsZero() && time.Since(p.probedAt) < egressProbeTTL {
		return
	}
	p.probing = true
	go p.probeAll()
}

// probeAll measures every proxy of the pool and persists the result.
func (p *egressPool) probeAll() {
	entries, key := p.probeSnapshot()
	sem := make(chan struct{}, egressProbeConc)
	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Add(1)
		go func(e *egressEntry) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			st := probeEgressEntry(e, p.baseURL, key)
			now := time.Now()
			p.mu.Lock()
			e.probed = true
			e.probeOK = st.OK
			e.probeStatus = st.Status
			e.probeAt = time.Unix(st.At, 0)
			if st.OK {
				e.rtt = time.Duration(st.RTTms) * time.Millisecond
				e.rttSet = true
				if st.ExitIP != "" {
					e.exitIP = st.ExitIP
				}
				if e.badWhy == "probe" {
					e.badUntil = time.Time{}
					e.badWhy = ""
				}
			} else {
				e.rttSet = false
				if e.badUntil.Before(now) || e.badWhy == "probe" {
					e.badUntil = now.Add(egressFailCooldown)
					e.badWhy = "probe"
				}
			}
			p.mu.Unlock()
		}(e)
	}
	wg.Wait()

	p.mu.Lock()
	p.probing = false
	p.probedAt = time.Now()
	p.persistStateLocked()
	p.mu.Unlock()
}

func probeEgressEntry(e *egressEntry, baseURL, key string) egressProbeState {
	st := egressProbeState{At: time.Now().Unix()}
	target := baseURL + "/models"
	ctx, cancel := context.WithTimeout(context.Background(), egressProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return st
	}
	if key != "" {
		req.Header.Set("authorization", "Bearer "+key)
	}
	req.Header.Set("accept-encoding", "identity")
	start := time.Now()
	res, err := e.client.Do(req)
	if err != nil {
		return st
	}
	elapsed := time.Since(start)
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	_ = res.Body.Close()
	st.RTTms = elapsed.Milliseconds()
	st.Status = res.StatusCode
	st.OK = (res.StatusCode >= 200 && res.StatusCode < 300) || res.StatusCode == http.StatusTooManyRequests
	if !st.OK {
		return st
	}

	// Exit IP is a second request on purpose: it is the address the upstream
	// sees, which is what the per-key spreading must keep distinct.
	ctx2, cancel2 := context.WithTimeout(context.Background(), egressExitTimeout)
	defer cancel2()
	req2, err := http.NewRequestWithContext(ctx2, http.MethodGet, egressExitIPURL, nil)
	if err != nil {
		return st
	}
	res2, err := e.client.Do(req2)
	if err != nil {
		return st
	}
	raw, _ := io.ReadAll(io.LimitReader(res2.Body, 64))
	_ = res2.Body.Close()
	if ip := strings.TrimSpace(string(raw)); net.ParseIP(ip) != nil {
		st.ExitIP = ip
	}
	return st
}

type egressRank struct {
	ipClash     int
	urlUse      int
	unknownExit int
	rttBucket   int64
	index       int
}

func (a egressRank) less(b egressRank) bool {
	if a.ipClash != b.ipClash {
		return a.ipClash < b.ipClash
	}
	if a.urlUse != b.urlUse {
		return a.urlUse < b.urlUse
	}
	if a.unknownExit != b.unknownExit {
		return a.unknownExit < b.unknownExit
	}
	if a.rttBucket != b.rttBucket {
		return a.rttBucket < b.rttBucket
	}
	return a.index < b.index
}

// pick returns the sticky proxy for one API key, assigning a fresh one when
// the key has none or its proxy is benched. Distinct exit IPs win over speed:
// spreading keys is the whole point, and latency only orders candidates that
// are equally free.
func (p *egressPool) pick(key string) (*egressEntry, error) {
	kh := egressKeyHash(key)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startProbeLocked()

	now := time.Now()
	if raw, ok := p.assign[kh]; ok {
		if e := p.byURL[raw]; e != nil && e.usable(now) {
			return e, nil
		}
		delete(p.assign, kh)
	}

	urlUse := map[string]int{}
	ipUse := map[string]int{}
	for other, raw := range p.assign {
		if other == kh {
			continue
		}
		urlUse[raw]++
		if e := p.byURL[raw]; e != nil && e.exitIP != "" {
			ipUse[e.exitIP]++
		}
	}

	var best *egressEntry
	var bestRank egressRank
	for i, e := range p.entries {
		if !e.usable(now) {
			continue
		}
		rank := egressRank{
			urlUse:      urlUse[e.url],
			unknownExit: 0,
			rttBucket:   egressUnknownBucket,
			index:       i,
		}
		if e.exitIP != "" {
			rank.ipClash = ipUse[e.exitIP]
		} else {
			rank.unknownExit = 1
		}
		if e.rttSet {
			rank.rttBucket = int64(e.rtt / egressRTTBucket)
		}
		if best == nil || rank.less(bestRank) {
			best, bestRank = e, rank
		}
	}
	if best == nil {
		return nil, fmt.Errorf("nebula: no usable egress proxy for %s", p.id)
	}
	p.assign[kh] = best.url
	p.persistStateLocked()
	return best, nil
}

// reportFailure benches the proxy after a transport error and drops the key's
// assignment so the next attempt moves the key to another exit.
func (p *egressPool) reportFailure(key, proxyURL, why string) {
	kh := egressKeyHash(key)
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.byURL[proxyURL]; e != nil {
		e.badUntil = time.Now().Add(egressFailCooldown)
		e.badWhy = "transport: " + truncate([]byte(why), 120)
	}
	if p.assign[kh] == proxyURL {
		delete(p.assign, kh)
	}
	p.persistStateLocked()
}

func (p *egressPool) reportSuccess(key, proxyURL string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.byURL[proxyURL]; e != nil {
		if !e.badUntil.IsZero() || e.badWhy != "" {
			e.badUntil = time.Time{}
			e.badWhy = ""
		}
	}
	_ = key
}
