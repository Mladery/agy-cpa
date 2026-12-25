// ocfree 把 opencode 的免费模型包装成本地 OpenAI 兼容端点。
//
// 关键点：opencode 的免费闸门要求两件事同时成立 ——
//  1. TLS 指纹必须是它自家客户端(Bun/BoringSSL)的形状，curl/Go 一律 429；
//  2. 请求体要带 agent 工具集，纯 chat 请求会被判成 FreeUsageLimitError。
//
// 所以这里用 utls 复刻抓到的 ClientHello，并在请求缺 tools 时补上工具集。
package ocfree

import (
	"bufio"
	"bytes"
	crand "crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	utls "github.com/refraction-networking/utls"
)

// 指纹样本与 gate 模板内嵌进二进制，部署时不需要附带数据文件；
// Configure 传入的路径若存在则覆盖内嵌值，方便模板更新后热替换。
//
//go:embed ch.bin
var embeddedHello []byte

//go:embed tmpl.json
var embeddedTemplate []byte

// Config 是一个 ocfree 通道实例的启动参数，等价于原二进制的命令行开关。
type Config struct {
	Upstream       string   // 上游 host:port，默认 opencode.ai:443
	Path           string   // 上游路径
	ProxiesFile    string   // SOCKS5 出口列表，每行 host:port
	EgressFile     string   // 标注用：每行 port<TAB>出口IP
	MaxConcurrency int      // 通道并发上限
	SessionRotate  int      // 每 N 个请求换会话；0 = 按 UTC 日锁定
	Session        string   // 固定会话（调试）
	SessionFile    string   // 当日会话落盘路径
	Project        string   // 覆盖 x-opencode-project（调试）
	APITokens      []string // 允许的客户端 key；空 = 不校验
	SpecPath       string   // 外部 ClientHello 样本，覆盖内嵌
	TemplatePath   string   // 外部 gate 模板，覆盖内嵌
	NoInject       bool     // 调试：不注入 system/tools
	Merge          bool     // 合并客户端 system/tools
	MergeTail      bool     // 配合 Merge：客户端 system 作主体，只保留原版尾部
}

var (
	listenAddr  = ""
	specPath    = ""
	tmplPath    = ""
	upstream    = "opencode.ai:443"
	path        = "/inference/openai/v1/chat/completions"
	proxyAddr   = ""
	proxiesFile = ""
	apiKeys     = ""
	maxConc     = 20
	egressFile  = ""
	sessionRot  = 0
	sessionFlag = ""
	sessionFile = ""
	projectFlag = ""
	noInject    = false
	mergeFlag   = false
	mergeTail   = false
)

var (
	rawHello []byte
	tmpl     struct {
		System string `json:"system"`
		Tools  []any  `json:"tools"`
	}
	specMu sync.Mutex
)

// embeddedFreeModels 是编译期兜底清单，只在首次成功从上游拉到清单之前有效。
// 运行时以 models.go 里的快照为准：上游 /inference/openai/v1/models 会随灰度
// 批次增删模型，写死在这里的名单必然过期（实测 110 条里有 10 条免费 chat 模型，
// 与本清单并不一致）。
var embeddedFreeModels = []string{
	"big-pickle",
	"mimo-v2.6-flash-free",
	"deepseek-v4.1-flash-free",
	"iceman-free",
	"beam-free",
	"flint-40b-free",
	"nemotron-3.5-super-vl-free",
	"nemotron-3.5-lightning-free",
	"hy4-flash-free",
}

var pool *proxyPool

// 通道自己的计数信号量。active 是正在跑上游的请求数，waiting 是排队等名额的
// 请求数。两者分开计数，quota 页面要直接读 —— 只看 channel 长度拿不到等待者。
// 这条 lane 与 CPA 的全局并发闸完全独立：free 请求不占全局名额，全局请求也不
// 占这里的名额。
var (
	concMu      sync.Mutex
	concActive  int32
	concWaiting int32
	concLimit   int32 = 20
	concCond          = sync.NewCond(&concMu)
)

// queueTimeout 是排队等名额的上限，超过就回 429 让客户端重试。
var queueTimeout = 90 * time.Second

func initConcurrency(limit int) {
	concMu.Lock()
	concLimit = int32(limit)
	concMu.Unlock()
}

// acquireSlot 阻塞直到拿到一个名额或排队超时，返回是否拿到。
func acquireSlot() bool {
	deadline := time.Now().Add(queueTimeout)
	atomic.AddInt32(&concWaiting, 1)
	concMu.Lock()
	for concActive >= concLimit {
		if time.Until(deadline) <= 0 {
			concMu.Unlock()
			atomic.AddInt32(&concWaiting, -1)
			return false
		}
		timer := time.AfterFunc(time.Until(deadline), func() { concCond.Broadcast() })
		concCond.Wait()
		timer.Stop()
	}
	concActive++
	concMu.Unlock()
	atomic.AddInt32(&concWaiting, -1)
	return true
}

func releaseSlot() {
	concMu.Lock()
	if concActive > 0 {
		concActive--
	}
	concMu.Unlock()
	concCond.Broadcast()
}

// Stats 返回这条通道的 (active, waiting, limit)。
func Stats() (int, int, int) {
	concMu.Lock()
	a, l := concActive, concLimit
	concMu.Unlock()
	return int(a), int(atomic.LoadInt32(&concWaiting)), int(l)
}

// authed 校验客户端 key。没配 -api-keys 时一律放行（内网用法）。
func authed(r *http.Request) bool {
	if apiKeys == "" {
		return true
	}
	h := r.Header.Get("Authorization")
	tok := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("X-Api-Key"))
	}
	if tok == "" {
		tok = r.URL.Query().Get("key")
	}
	if tok == "" {
		return false
	}
	for _, k := range strings.Split(apiKeys, ",") {
		k = strings.TrimSpace(k)
		if k != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(k)) == 1 {
			return true
		}
	}
	return false
}

var crlf = string([]byte{13, 10})

// proxyPool 按请求轮转多个 SOCKS5 出口。opencode 的免费层按出口 IP 判，
// 全压一个 IP 会被单点打死；轮转既摊开压力，也让日志能看出是哪条出口被拒。
type proxyPool struct {
	mu     sync.RWMutex
	addrs  []string
	next   uint64
	egress map[string]string
}

func newProxyPool() *proxyPool {
	p := &proxyPool{egress: map[string]string{}}
	if proxiesFile != "" {
		data, err := os.ReadFile(proxiesFile)
		if err != nil {
			log.Fatalf("读取代理列表: %v", err)
		}
		for _, ln := range strings.Split(string(data), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" || strings.HasPrefix(ln, "#") {
				continue
			}
			if _, _, err := net.SplitHostPort(ln); err != nil {
				log.Printf("跳过非法代理 %q: %v", ln, err)
				continue
			}
			p.addrs = append(p.addrs, ln)
		}
	}
	if proxyAddr != "" {
		p.addrs = append(p.addrs, proxyAddr)
	}
	if len(p.addrs) == 0 {
		log.Printf("出口池为空，全部直连")
		return p
	}
	sort.Strings(p.addrs)
	log.Printf("出口池 %d 条", len(p.addrs))
	return p
}

func (p *proxyPool) pick() string {
	if len(p.addrs) == 0 {
		return ""
	}
	n := atomic.AddUint64(&p.next, 1)
	return p.addrs[int(n)%len(p.addrs)]
}

func (p *proxyPool) ipOf(addr string) string {
	if addr == "" {
		return "direct"
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if ip, ok := p.egress[addr]; ok {
		return ip
	}
	return "-"
}

func (p *proxyPool) loadEgress(file string) int {
	data, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	m := map[string]string{}
	for _, ln := range strings.Split(string(data), "\n") {
		f := strings.Fields(ln)
		if len(f) >= 2 {
			m[f[0]] = f[1]
		}
	}
	p.mu.Lock()
	p.egress = m
	p.mu.Unlock()
	return len(m)
}

func buildSpec() (*utls.ClientHelloSpec, error) {
	fp := &utls.Fingerprinter{}
	spec, err := fp.FingerprintClientHello(rawHello)
	if err != nil {
		return nil, err
	}
	for _, e := range spec.Extensions {
		if _, ok := e.(*utls.SNIExtension); ok {
			return spec, nil
		}
	}
	spec.Extensions = append([]utls.TLSExtension{&utls.SNIExtension{ServerName: "opencode.ai"}}, spec.Extensions...)
	return spec, nil
}

func socks5Dial(proxy, host string, port int, timeout time.Duration) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", proxy, timeout)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		c.Close()
		return nil, err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(c, resp); err != nil || resp[0] != 5 || resp[1] != 0 {
		c.Close()
		return nil, fmt.Errorf("socks5 握手失败")
	}
	req := []byte{5, 1, 0, 3, byte(len(host))}
	req = append(req, host...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := c.Write(req); err != nil {
		c.Close()
		return nil, err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		c.Close()
		return nil, err
	}
	if head[1] != 0 {
		c.Close()
		return nil, fmt.Errorf("socks5 连接被拒: %d", head[1])
	}
	extra := 4
	if head[3] == 4 {
		extra = 16
	}
	if _, err := io.ReadFull(c, make([]byte, extra+2)); err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	return c, nil
}

func dialUpstream(proxy string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(upstream)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(portStr)
	if proxy != "" {
		return socks5Dial(proxy, host, port, 15*time.Second)
	}
	return net.DialTimeout("tcp", upstream, 15*time.Second)
}

// doRequest 发一次请求；连接层失败（节点挂了/握手失败）就换一个出口再试。
//
// 只在**连接层**重试，不在 HTTP 状态码上重试：429 必须原样透传并记录，
// 那是「这个出口被限流了」的证据，自动换出口重试会把证据抹掉 —— 灰测要看
// 的正是它。
func doRequest(payload []byte) (*http.Response, net.Conn, string, error) {
	var lastErr error
	proxy := ""
	for attempt := 0; attempt < 2; attempt++ {
		proxy = pool.pick()
		resp, conn, err := doRequestOnce(payload, proxy)
		if err == nil {
			return resp, conn, proxy, nil
		}
		lastErr = err
		if attempt == 0 {
			log.Printf("出口 %s 连接失败，换下一个重试: %v", proxy, err)
		}
	}
	return nil, nil, proxy, lastErr
}

func doRequestOnce(payload []byte, proxy string) (*http.Response, net.Conn, error) {
	specMu.Lock()
	spec, err := buildSpec()
	specMu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	conn, err := dialUpstream(proxy)
	if err != nil {
		return nil, nil, err
	}
	conn.SetDeadline(time.Now().Add(180 * time.Second))
	u := utls.UClient(conn, &utls.Config{ServerName: "opencode.ai"}, utls.HelloCustom)
	if err := u.ApplyPreset(spec); err != nil {
		conn.Close()
		return nil, nil, err
	}
	if err := u.Handshake(); err != nil {
		conn.Close()
		return nil, nil, err
	}
	host, _, _ := net.SplitHostPort(upstream)
	session := currentSession()
	trace := randomHex(32)
	// 头必须与 opencode 2.4.0 CLI 逐项一致：多一个 x-opencode-request
	// 就会被 gate 当成「不是原版请求」，UA 与 project 同理。
	head := "POST " + path + " HTTP/1.1" + crlf +
		"Authorization: Bearer public" + crlf +
		"Content-Type: application/json" + crlf +
		"User-Agent: opencode/latest/2.4.0/cli" + crlf +
		"b3: " + trace + "-" + randomHex(16) + "-1-" + randomHex(16) + crlf +
		"traceparent: 00-" + trace + "-" + randomHex(16) + "-01" + crlf +
		"x-opencode-client: cli" + crlf +
		"x-opencode-project: " + currentProject() + crlf +
		"x-opencode-session: " + session + crlf +
		"x-opencode-session-id: " + session + crlf +
		"x-session-affinity: " + session + crlf +
		"x-session-id: " + session + crlf +
		"Connection: keep-alive" + crlf +
		"Accept: */*" + crlf +
		"Host: " + host + crlf +
		"Accept-Encoding: gzip, deflate, br, zstd" + crlf +
		"Content-Length: " + strconv.Itoa(len(payload)) + crlf + crlf
	if _, err := u.Write(append([]byte(head), payload...)); err != nil {
		conn.Close()
		return nil, nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(u), nil)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return resp, conn, nil
}

// 服务端会校验这些 id 的形状：opencode 自己发的是 msg_/ses_ 加 26 位
// 大小写字母数字混合，纯小写 hex 会被当成伪造客户端。
const alnum = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// projectID 是 x-opencode-project 的兜底取值。2.4.0 客户端发的是 40 位 hex
// （本机为 09d316…）。免费额度按 project 记账，所以默认按 UTC 日派生一个新的
// project id，避免与官方客户端的桶互相挤占。
const projectID = "09d316790ad6d1065a53594da8cc677f99ffde52"

// currentProject 返回本次请求用的 project id：-project 优先，否则用 2.4.0
// 客户端在本机抓到的真实值（保持与已验证可用的请求逐字节一致）。
func currentProject() string {
	if projectFlag != "" {
		return projectFlag
	}
	return projectID
}

// randomHex 生成 n 位小写 hex，用于 b3/traceparent 的 trace id。
func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := crand.Read(b); err != nil {
		return strings.Repeat("0", n)
	}
	return fmt.Sprintf("%x", b)[:n]
}

// 免费额度按 UTC 日池分配：新会话要从当日池里分一份配额，池子空了新会话
// 一律 429，而已经分到配额的会话继续可用（实测：当日成功过的会话连续 3 次
// 200，随机/历史会话全部 429，Retry-After 精确等于距 UTC 零点的秒数）。
// 所以策略是「每天锁定一个会话、全天复用」：每请求换新只会白烧当日名额。
const legacySession = "ses_dfd4ca3c1ffeCcvmgZCKRbRS72"

var (
	sessionMu   sync.Mutex
	sessionID   string
	sessionDay  string
	sessionLeft int
)

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

type sessionState struct {
	ID  string `json:"id"`
	Day string `json:"day"`
}

func loadSessionState() (sessionState, bool) {
	if sessionFile == "" {
		return sessionState{}, false
	}
	b, err := os.ReadFile(sessionFile)
	if err != nil {
		return sessionState{}, false
	}
	var st sessionState
	if json.Unmarshal(b, &st) != nil || st.ID == "" {
		return sessionState{}, false
	}
	return st, true
}

// saveSessionState 原子替换，避免重启时读到半截文件而白烧一个当日名额。
func saveSessionState(st sessionState) {
	if sessionFile == "" {
		return
	}
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := sessionFile + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, sessionFile)
	}
}

// sessionCounter 复刻 opencode 的降序 id 计数器。上游要求 hex 段的低 12 位
// 等于 0xfff-counter 且 counter <= 63，所以在 64 处回绕。
var sessionCounter uint64

// newSessionID 生成 ses_<12 位小写 hex><14 位 base62>。
// hex 段 = ~(unix_ms*4096 + counter) 截断到 48 位，与 opencode 客户端
// packages/schema/src/identifier.ts 的降序 id 一致。上游会校验这个形状：
// 长度、小写 hex、尾部恰好 14 位，任一不符直接判成非官方客户端。
func newSessionID() string {
	c := atomic.AddUint64(&sessionCounter, 1) - 1
	v := ^(uint64(time.Now().UnixMilli())*4096 + c%64)
	return "ses_" + fmt.Sprintf("%012x", v&0xffffffffffff) + randomID(14)
}

// currentSession 返回本次请求要用的会话 id。默认按 UTC 日锁定：当天首次
// 拿到新会话后落盘复用，跨日自动换新。只有显式给 -session-rotate N 才会
// 每 N 个请求轮转（消耗当日名额，仅用于测试）。
func currentSession() string {
	if sessionFlag != "" {
		return sessionFlag
	}
	sessionMu.Lock()
	defer sessionMu.Unlock()
	if sessionRot > 0 {
		if sessionID == "" || sessionLeft <= 0 {
			sessionID = newSessionID()
			sessionLeft = sessionRot
		}
		sessionLeft--
		return sessionID
	}
	day := todayUTC()
	if sessionID != "" && sessionDay == day {
		return sessionID
	}
	if st, ok := loadSessionState(); ok && st.Day == day {
		sessionID, sessionDay = st.ID, st.Day
		log.Printf("复用当日会话 %s（UTC %s）", sessionID, day)
		return sessionID
	}
	sessionID = newSessionID()
	sessionDay = day
	saveSessionState(sessionState{ID: sessionID, Day: day})
	log.Printf("新建当日会话 %s（UTC %s）", sessionID, day)
	return sessionID
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := io.ReadFull(crand.Reader, b); err != nil {
		for i := range b {
			b[i] = byte(time.Now().UnixNano() >> uint(i%8))
		}
	}
	out := make([]byte, n)
	for i, v := range b {
		out[i] = alnum[int(v)%len(alnum)]
	}
	return string(out)
}

// Configure 初始化通道：读指纹与模板、建出口池、装上并发闸。
// 等价于原二进制的 main() 前半段，但不再监听端口 —— 请求由 CPA 直接投递。
func Configure(cfg Config) error {
	if cfg.Upstream != "" {
		upstream = cfg.Upstream
	}
	if cfg.Path != "" {
		path = cfg.Path
	}
	if cfg.ProxiesFile != "" {
		proxiesFile = cfg.ProxiesFile
	}
	if cfg.EgressFile != "" {
		egressFile = cfg.EgressFile
	}
	if cfg.MaxConcurrency > 0 {
		maxConc = cfg.MaxConcurrency
	}
	if cfg.SessionRotate > 0 {
		sessionRot = cfg.SessionRotate
	}
	if cfg.Session != "" {
		sessionFlag = cfg.Session
	}
	if cfg.SessionFile != "" {
		sessionFile = cfg.SessionFile
	}
	if cfg.Project != "" {
		projectFlag = cfg.Project
	}
	if len(cfg.APITokens) > 0 {
		apiKeys = strings.Join(cfg.APITokens, ",")
	}
	noInject = cfg.NoInject
	mergeFlag = cfg.Merge
	mergeTail = cfg.MergeTail

	rawHello = embeddedHello
	if cfg.SpecPath != "" {
		if b, err := os.ReadFile(cfg.SpecPath); err == nil {
			rawHello = b
		} else {
			log.Printf("ocfree: 外部指纹样本不可读(%v)，用内嵌样本", err)
		}
	}
	tmplRaw := embeddedTemplate
	if cfg.TemplatePath != "" {
		if b, err := os.ReadFile(cfg.TemplatePath); err == nil {
			tmplRaw = b
		} else {
			log.Printf("ocfree: 外部模板不可读(%v)，用内嵌模板", err)
		}
	}
	if err := json.Unmarshal(tmplRaw, &tmpl); err != nil {
		return fmt.Errorf("解析 gate 模板: %w", err)
	}
	if len(tmpl.Tools) == 0 {
		return fmt.Errorf("gate 模板里没有工具集")
	}
	if _, err := buildSpec(); err != nil {
		return fmt.Errorf("反推 ClientHello 失败: %w", err)
	}

	pool = newProxyPool()
	if maxConc < 1 {
		maxConc = 1
	}
	initConcurrency(maxConc)
	if egressFile != "" {
		if n := pool.loadEgress(egressFile); n > 0 {
			log.Printf("ocfree: 出口 IP 映射已载入 %d 条", n)
		}
		go func() {
			var last time.Time
			for range time.Tick(60 * time.Second) {
				if st, err := os.Stat(egressFile); err == nil && st.ModTime() != last {
					last = st.ModTime()
					if n := pool.loadEgress(egressFile); n > 0 {
						log.Printf("ocfree: 出口 IP 映射已刷新 %d 条", n)
					}
				}
			}
		}()
	}
	log.Printf("ocfree 已并入主程序：上游 %s%s，出口 %d 条，并发上限 %d",
		upstream, path, len(pool.addrs), maxConc)
	return nil
}

// Handler 提供与 /v1/chat/completions 同形状的处理器。
func Handler() http.Handler { return http.HandlerFunc(handleChat) }

// ModelsHandler 返回这条通道对外暴露的模型清单。
func ModelsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeAuthError(w)
			return
		}
		details := ModelDetails()
		data := make([]map[string]any, 0, len(details))
		for _, m := range details {
			entry := map[string]any{"id": m.ID, "object": "model", "owned_by": "opencode"}
			if m.Name != "" {
				entry["name"] = m.Name
			}
			if m.ContextLength > 0 {
				entry["context_length"] = m.ContextLength
			}
			data = append(data, entry)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	})
}

func writeAuthError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"message": "invalid api key", "type": "invalid_request_error", "code": "invalid_api_key"}})
}

func modelName(payload map[string]any) string {
	if s, ok := payload["model"].(string); ok && s != "" {
		return s
	}
	return "-"
}

// mergeClientShape 保留 gate 要求的原版形状，同时让客户端的 system/tools 生效。
//
// 实测（2026-11-26，big-pickle，单出口对照）：
//   - system 只需保留原版尾部约 650 字符（<env> 块）就能过，主体可任意替换；
//     纯自定义且不带原版尾部一律 429。
//   - tools 必须保留官方完整集合（新版 14 个或旧版 11 个），可在其后追加自定义
//     工具；description 与顺序不影响判定，删减官方工具或只传自编工具则 429。
func mergeClientShape(payload map[string]any) {
	if tmpl.System != "" {
		const keepTail = 1500
		tail := tmpl.System
		if len(tail) > keepTail {
			tail = tail[len(tail)-keepTail:]
		}
		var clientSys []string
		rest := make([]any, 0, 8)
		if list, ok := payload["messages"].([]any); ok {
			for _, m := range list {
				mm, ok := m.(map[string]any)
				if !ok {
					continue
				}
				if mm["role"] == "system" {
					if s, ok := mm["content"].(string); ok && strings.TrimSpace(s) != "" {
						clientSys = append(clientSys, s)
					}
					continue
				}
				rest = append(rest, m)
			}
		}
		content := tail
		if len(clientSys) > 0 {
			if mergeTail {
				content = strings.Join(clientSys, "\n\n") + "\n\n" + tail
			} else {
				content = tmpl.System + "\n\n" + strings.Join(clientSys, "\n\n")
			}
		} else {
			content = tmpl.System
		}
		payload["messages"] = append([]any{map[string]any{"role": "system", "content": content}}, rest...)
	}

	merged := make([]any, 0, len(tmpl.Tools)+8)
	seen := make(map[string]bool, len(tmpl.Tools))
	for _, t := range tmpl.Tools {
		merged = append(merged, t)
		seen[toolFuncName(t)] = true
	}
	if list, ok := payload["tools"].([]any); ok {
		for _, t := range list {
			n := toolFuncName(t)
			if n == "" || seen[n] {
				continue
			}
			seen[n] = true
			merged = append(merged, t)
		}
	}
	payload["tools"] = merged
}

func toolFuncName(t any) string {
	m, ok := t.(map[string]any)
	if !ok {
		return ""
	}
	f, ok := m["function"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := f["name"].(string)
	return s
}

// tcAcc 累积流式返回里的 tool_calls 分片：arguments 按段拼接，name/id 以后到的
// 非空值为准。非流式聚合必须把它还原，否则自定义工具调用会在聚合层被丢掉。
type tcAcc struct {
	id, typ, name, args string
}

func handleChat(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	if !authed(r) {
		writeAuthError(w)
		return
	}
	// 通道自己的并发闸：与 CPA 的全局闸互不占用。
	if !acquireSlot() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"message": "ocfree channel busy: concurrency limit reached",
			"type":    "rate_limit_error", "code": "channel_busy"}})
		return
	}
	defer releaseSlot()

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "读取请求体失败", http.StatusBadRequest)
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		http.Error(w, "请求体不是合法 JSON", http.StatusBadRequest)
		return
	}
	// gate 要的是"整份请求就是 opencode agent 的形状"：system 提示和工具集
	// 都必须是原版。只补 tools、或者换成自己写的 system，一律 429。
	if !noInject {
		if mergeFlag {
			mergeClientShape(payload)
		} else {
			payload["tools"] = tmpl.Tools
			if tmpl.System != "" {
				msgs := []any{map[string]any{"role": "system", "content": tmpl.System}}
				if list, ok := payload["messages"].([]any); ok {
					for _, m := range list {
						if mm, ok := m.(map[string]any); ok && mm["role"] == "system" {
							continue
						}
						msgs = append(msgs, m)
					}
				}
				payload["messages"] = msgs
			}
		}
	}
	if _, ok := payload["max_tokens"]; !ok {
		payload["max_tokens"] = 32000
	}
	// 非流式请求走内部流式再聚合：gate 只认 stream=true。
	wantStream, _ := payload["stream"].(bool)
	payload["stream"] = true
	if _, ok := payload["stream_options"]; !ok {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "重组请求体失败", http.StatusInternalServerError)
		return
	}
	resp, conn, egress, err := doRequest(body)
	if err != nil {
		log.Printf("上游失败 model=%s egress=%s egress_ip=%s err=%v",
			modelName(payload), egress, pool.ipOf(egress), err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": err.Error(), "type": "upstream_error"}})
		return
	}
	if conn != nil {
		defer conn.Close()
	}
	defer resp.Body.Close()
	// 一次请求一行结构化日志：灰测要判"是不是单个出口被打死"，就必须能按
	// 出口聚合成败率，只记总数看不出是 IP 还是段的问题。
	defer func() {
		log.Printf("req model=%s egress=%s egress_ip=%s status=%d dur=%dms",
			modelName(payload), egress, pool.ipOf(egress), resp.StatusCode,
			time.Since(t0).Milliseconds())
	}()
	// 上游拒绝（429 免费额度用尽 / 401 / 5xx）必须原样透传：非流式分支会把
	// body 当 SSE 解析，解析不出内容就回一个 200 空答案 —— 那会把"被限流"
	// 伪装成"成功但模型不说话"，灰测数据全废。
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		for k, vs := range resp.Header {
			lk := strings.ToLower(k)
			if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" || lk == "content-encoding" {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		w.Write(bodyBytes)
		return
	}
	if !wantStream {
		// gate 只认 stream=true，所以内部一定走流式；非流式客户端这边把
		// SSE 片段拼回一个完整的 chat.completion。
		var text, reasoning strings.Builder
		var id, modelName, finishReason string
		acc := map[int]*tcAcc{}
		br := bufio.NewReader(resp.Body)
		for {
			line, rerr := br.ReadString('\n')
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if data == "[DONE]" {
					break
				}
				var chunk struct {
					ID      string `json:"id"`
					Model   string `json:"model"`
					Choices []struct {
						Delta struct {
							Content          string `json:"content"`
							ReasoningContent string `json:"reasoning_content"`
							Reasoning        string `json:"reasoning"`
							ToolCalls        []struct {
								Index    int    `json:"index"`
								ID       string `json:"id"`
								Type     string `json:"type"`
								Function struct {
									Name      string `json:"name"`
									Arguments string `json:"arguments"`
								} `json:"function"`
							} `json:"tool_calls"`
						} `json:"delta"`
						FinishReason string `json:"finish_reason"`
					} `json:"choices"`
				}
				if json.Unmarshal([]byte(data), &chunk) == nil {
					if chunk.ID != "" {
						id = chunk.ID
					}
					if chunk.Model != "" {
						modelName = chunk.Model
					}
					for _, c := range chunk.Choices {
						text.WriteString(c.Delta.Content)
						if c.Delta.ReasoningContent != "" {
							reasoning.WriteString(c.Delta.ReasoningContent)
						} else if c.Delta.Reasoning != "" {
							reasoning.WriteString(c.Delta.Reasoning)
						}
						for _, tc := range c.Delta.ToolCalls {
							a := acc[tc.Index]
							if a == nil {
								a = &tcAcc{}
								acc[tc.Index] = a
							}
							if tc.ID != "" {
								a.id = tc.ID
							}
							if tc.Type != "" {
								a.typ = tc.Type
							}
							if tc.Function.Name != "" {
								a.name = tc.Function.Name
							}
							a.args += tc.Function.Arguments
						}
						if c.FinishReason != "" {
							finishReason = c.FinishReason
						}
					}
				}
			}
			if rerr != nil {
				break
			}
		}
		msg := map[string]any{"role": "assistant", "content": text.String()}
		if reasoning.Len() > 0 {
			msg["reasoning_content"] = reasoning.String()
		}
		if len(acc) > 0 {
			maxIdx := -1
			for i := range acc {
				if i > maxIdx {
					maxIdx = i
				}
			}
			calls := make([]any, 0, len(acc))
			for i := 0; i <= maxIdx; i++ {
				a, ok := acc[i]
				if !ok {
					continue
				}
				typ := a.typ
				if typ == "" {
					typ = "function"
				}
				calls = append(calls, map[string]any{
					"id": a.id, "type": typ,
					"function": map[string]any{"name": a.name, "arguments": a.args},
				})
			}
			msg["tool_calls"] = calls
		}
		if finishReason == "" {
			finishReason = "stop"
		}
		out := map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   modelName,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finishReason}},
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(out)
		return
	}
	for k, vs := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" || lk == "content-encoding" {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 8192)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

var _ = bytes.MinRead
var _ = tls.VersionTLS13
