package main

// egressd is the single-port egress gateway for the Antigravity credential
// pool.
//
// It listens on exactly one TCP port speaking SOCKS5. The SOCKS5 username is
// the credential key (see CredentialKey), and that username — not a static
// per-credential config entry — decides which upstream node the stream leaves
// through. Credentials are packed share-per-egress-IP, and when one credential
// reports an egress-attributable failure the whole node is blacklisted and every
// credential that shared it is migrated elsewhere.
//
// Control operations (report a failure, inspect state) run over a UNIX socket
// so the process keeps showing a single listening port.

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var logger = log.New(os.Stdout, "", log.LstdFlags|log.Lmsgprefix)

func init() {
	logger.SetPrefix("[egressd] ")
}

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:7900", "SOCKS5 监听地址（全池唯一端口）")
	poolPath := flag.String("pool", "/opt/cli-proxy-api/pool-config.yaml", "节点池配置（读取 listeners 段）")
	slotPrefixFlag := flag.String("slot-prefix", "agy-slot-", "只接管该前缀的 lo 监听槽位，其余前缀留给别的产品")
	statePath := flag.String("state", "/opt/egressd/state.json", "凭证-节点分配与黑名单的落盘路径")
	controlPath := flag.String("control", "/opt/egressd/control.sock", "控制面 UNIX socket")
	share := flag.Int("share", shareDefault, "每个出口 IP 允许承载的凭证数")
	blackTTL := flag.Duration("blacklist-ttl", 30*time.Minute, "节点拉黑时长")
	probeIPs := flag.Bool("probe-ips", true, "启动时探测每个节点的真实出口 IP")
	probeAlive := flag.Bool("probe-alive", true, "启动时筛掉无法承载流的死节点")
	probeRTT := flag.Bool("probe-rtt", true, "启动时测量每个节点的握手延迟（节点选择的第二排序键）")
	probeConc := flag.Int("probe-concurrency", 48, "探测并发")
	healthEvery := flag.Duration("health", 10*time.Minute, "健康检查周期（复查拉黑节点与出口 IP）")
	genKey := flag.String("gen-key", "", "只打印某个 authID 对应的 SOCKS5 用户名后退出")
	showStatus := flag.Bool("status", false, "打印当前状态（读取 state 文件）后退出")
	flag.Parse()

	if v := strings.TrimSpace(*slotPrefixFlag); v != "" {
		slotPrefix = v
	}

	if *genKey != "" {
		fmt.Println(CredentialKey(*genKey))
		return
	}

	nodes, err := loadNodes(*poolPath)
	if err != nil {
		logger.Fatalf("load pool: %v", err)
	}
	logger.Printf("pool: %d %s* slots from %s", len(nodes), slotPrefix, *poolPath)

	if *showStatus {
		// Offline status: read the persisted state without starting the server.
		tmp := newProxy(nodes, *share, *blackTTL, *statePath)
		printStatus(tmp)
		return
	}

	p := newProxy(nodes, *share, *blackTTL, *statePath)
	if p.share <= 0 {
		p.share = shareDefault
	}

	// Screening runs before the listener opens: handing a credential to a dead
	// host turns its very first request into a transport failure, and the pool
	// always ships a long tail of dead entries. It is synchronous on purpose —
	// the whole pass takes a few seconds and the cost of skipping it is paid on
	// every fresh credential.
	if *probeAlive {
		p.probeAvailability(*probeConc, 8*time.Second, 2)
	}
	if *probeIPs {
		p.probeExitIPs(*probeConc, 12*time.Second)
	}
	// Latency runs last so it only measures nodes that survived screening, and in
	// the background so the listener opens immediately: unlike the availability
	// pass, a missing measurement is not a correctness problem (an unmeasured node
	// simply sorts behind measured ones), so the pool must not stay offline while
	// 250 nodes are timed.
	if *probeRTT {
		go p.probeLatencies(16, rttSampleTimeout)
	}

	go func() {
		if err := p.serveControl(*controlPath); err != nil {
			logger.Printf("control socket stopped: %v", err)
		}
	}()

	if *healthEvery > 0 {
		go p.healthLoop(*healthEvery)
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		logger.Fatalf("listen %s: %v", *listenAddr, err)
	}
	logger.Printf("SOCKS5 on %s (share=%d/ip, blacklist_ttl=%s, control=%s)", *listenAddr, p.share, p.blackTTL, *controlPath)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	// SIGHUP is the reload channel the pool refresh calls after it rewrites
	// pool-config.yaml and restarts mihomo. Restarting this process instead
	// would drop every live SOCKS5 stream, so the node set is swapped in place
	// and only the slots that vanished lose their credentials.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			rep, errReload := p.reloadPool(*poolPath)
			if errReload != nil {
				logger.Printf("reload: %v (keeping the node set already loaded)", errReload)
				continue
			}
			logger.Printf("reload: %d slots (+%d -%d, %d kept), %d credential(s) released",
				rep.Nodes, rep.Added, rep.Removed, rep.Kept, rep.Moved)
			// Screening on reload follows the same switch as boot: an operator who
			// turned it off did so for a reason. New slots are still held back by
			// the unknown-exit-IP rule in bestNodeLocked until probeExitIPs has
			// read an address for them, so a dead addition cannot take traffic.
			if *probeAlive && len(rep.New) > 0 {
				go p.probeNodeSet(rep.New, *probeConc, 8*time.Second, 2)
			}
			if *probeIPs {
				go p.probeExitIPs(*probeConc, 12*time.Second)
			}
			if *probeRTT {
				go p.probeLatencies(8, rttSampleTimeout)
			}
		}
	}()

	go func() {
		<-sig
		logger.Printf("shutting down")
		_ = ln.Close()
		p.mu.Lock()
		p.persistLocked()
		p.mu.Unlock()
		os.Exit(0)
	}()

	if err := p.serveSOCKS(ln); err != nil {
		logger.Fatalf("serve: %v", err)
	}
}

// healthLoop periodically re-probes blacklisted nodes that expired and refreshes
// the exit-IP map, so a node that recovered rejoins the pool without a restart.
// It also refreshes the latency table, because a route that degrades over hours
// would otherwise keep a stale fast number and stay ahead of a healthy node.
func (p *proxy) healthLoop(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for range t.C {
		p.mu.Lock()
		expired := make([]*Node, 0, 8)
		for name, mark := range p.bad {
			if time.Now().After(mark.Until) {
				if n := p.byName[name]; n != nil {
					expired = append(expired, n)
				}
				delete(p.bad, name)
			}
		}
		// Retire idle assignments here rather than on the request path: this is
		// the only place that can do it without holding up a caller, and doing it
		// keeps the assignment table inside slots*share so bestNodeLocked keeps
		// spreading instead of reporting every exit IP as full.
		swept := p.sweepAssignLocked(time.Now())
		if swept > 0 {
			p.persistLocked()
		}
		p.mu.Unlock()
		if len(expired) > 0 {
			p.logf("health: %d node(s) returned to the pool", len(expired))
		}
		if swept > 0 {
			p.logf("health: retired %d idle assignment(s)", swept)
		}
		p.probeExitIPs(12, 12*time.Second)
		p.probeLatencies(8, rttSampleTimeout)
	}
}

func printStatus(p *proxy) {
	st := p.Status()
	fmt.Printf("nodes=%v assignments=%v blacklisted=%v distinct_ips=%v share=%v\n",
		st["nodes"], st["assignments"], st["blacklisted"], st["distinct_ips"], st["share"])
	ips := make(map[string][]string)
	p.mu.RLock()
	for name, ip := range p.exitIP {
		ips[ip] = append(ips[ip], name)
	}
	p.mu.RUnlock()
	if len(ips) == 0 {
		return
	}
	var keys []string
	for k := range ips {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, ip := range keys {
		fmt.Printf("  %-16s %d node(s)\n", ip, len(ips[ip]))
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
