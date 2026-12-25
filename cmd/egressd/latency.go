package main

import (
	"sync"
	"time"
)

// Latency preference.
//
// The pool exists to give every credential a stable exit IP, and the assignment
// already spreads credentials across distinct exit IPs before anything else. What
// it did not have was any notion of speed: with two equally loaded IPs the pick
// fell back to a name sort, so a credential could land on a node that answers in
// two seconds while a 90 ms node sat idle at the same load.
//
// Latency is therefore the second sort key, not the first: spreading (the share
// cap per exit IP) stays authoritative, and speed decides among candidates that
// are equally loaded. Ranking speed first would pile every credential onto the
// single fastest node until it hit the share cap, which is exactly the
// concentration the cap is there to prevent.

const (
	// rttBucketWidth quantises a measurement before it is compared. Public pool
	// latency jitters by tens of milliseconds between probes; without quantising,
	// two nodes that are effectively equal would swap rank on every refresh and
	// move live credentials between exit IPs for no reason.
	rttBucketWidth = 50 * time.Millisecond
	// rttUnknownBucket sorts a never-probed node behind every measured one, so a
	// fresh entry cannot win on speed before it has been measured once.
	rttUnknownBucket = int64(1) << 40
	// rttStaleAfter bounds how long a measurement is trusted. A node's route can
	// change under us, and a stale fast number would keep it ahead of a node that
	// is fast now.
	rttStaleAfter = 45 * time.Minute
	// rttSampleTimeout bounds one latency probe. It is deliberately shorter than
	// the availability probe: a node that needs longer than this to accept a
	// stream is unusable for a request anyway.
	rttSampleTimeout = 6 * time.Second
	// rttSmoothingDivisor halves the weight of a single new sample. One slow
	// probe should nudge a node down the order, not banish it.
	rttSmoothingDivisor = 2
)

// rttBucket returns the comparison bucket of one node. Unknown and stale
// measurements share the "unknown" bucket so they can only be picked when no
// measured candidate is left at the same load.
func (p *proxy) rttBucketLocked(node *Node, now time.Time) int64 {
	if p == nil || node == nil {
		return rttUnknownBucket
	}
	rtt, ok := p.rtt[node.Name]
	if !ok {
		return rttUnknownBucket
	}
	if at, hasAt := p.rttAt[node.Name]; hasAt && now.Sub(at) > rttStaleAfter {
		return rttUnknownBucket
	}
	if rtt <= 0 {
		return rttUnknownBucket
	}
	return int64(rtt / rttBucketWidth)
}

// recordRTTLocked stores one measurement, smoothed against the previous value.
func (p *proxy) recordRTTLocked(name string, sample time.Duration, now time.Time) {
	if p == nil || name == "" || sample <= 0 {
		return
	}
	if previous, ok := p.rtt[name]; ok && previous > 0 {
		sample = (previous + sample) / time.Duration(rttSmoothingDivisor)
	}
	if sample <= 0 {
		sample = time.Nanosecond
	}
	p.rtt[name] = sample
	p.rttAt[name] = now
}

// probeLatencies measures how long each healthy node takes to accept a stream.
//
// The measurement is a full SOCKS5 CONNECT through the slot to a Cloudflare
// endpoint, which is the same work a real request pays before its first byte:
// TCP to the listener, the proxy handshake, and the upstream dial including
// whatever DNS the remote side performs. A plain TCP connect to the listener
// would measure loopback and report the same number for every node.
func (p *proxy) probeLatencies(concurrency int, timeout time.Duration) {
	if p == nil || len(p.nodes) == 0 {
		return
	}
	if concurrency <= 0 {
		concurrency = 8
	}
	if timeout <= 0 {
		timeout = rttSampleTimeout
	}

	p.mu.RLock()
	candidates := make([]*Node, 0, len(p.nodes))
	for _, n := range p.nodes {
		if p.isBadLocked(n.Name) {
			continue
		}
		candidates = append(candidates, n)
	}
	p.mu.RUnlock()
	if len(candidates) == 0 {
		return
	}

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	measured := 0
	failed := 0
	started := time.Now()
	for _, n := range candidates {
		wg.Add(1)
		go func(node *Node) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			begin := time.Now()
			conn, err := p.dialNode(node, "cp.cloudflare.com:80", timeout)
			elapsed := time.Since(begin)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}
			_ = conn.Close()
			p.mu.Lock()
			p.recordRTTLocked(node.Name, elapsed, time.Now())
			p.mu.Unlock()
			mu.Lock()
			measured++
			mu.Unlock()
		}(n)
	}
	wg.Wait()

	p.mu.Lock()
	p.persistLocked()
	fastest := int64(rttUnknownBucket)
	known := 0
	now := time.Now()
	for _, n := range p.nodes {
		if bucket := p.rttBucketLocked(n, now); bucket != rttUnknownBucket {
			known++
			if bucket < fastest {
				fastest = bucket
			}
		}
	}
	p.mu.Unlock()

	fastestMS := "unknown"
	if known > 0 {
		fastestMS = (time.Duration(fastest) * rttBucketWidth).String()
	}
	p.logf("latency: %d measured, %d failed, %d known, fastest bucket ~%s (took %s)",
		measured, failed, known, fastestMS, time.Since(started).Round(time.Millisecond))
}
