package api

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/ocfree"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/tidwall/gjson"
)

// defaultUpstreamConcurrencyLimit is used when UpstreamConcurrencyLimit is unset
// (0) or invalid (<1), preserving the historical behaviour of bounding traffic
// to a small number of concurrent upstream requests.
const defaultUpstreamConcurrencyLimit = 3

// upstreamMaxQueue bounds how long a request waits for a concurrency slot before
// being rejected with 429, preventing unbounded goroutine pile-up.
//
// It is a var rather than a const so tests can shorten the wait; production
// never writes it.
var upstreamMaxQueue = 60 * time.Second

// Dynamic, config-driven counting semaphore that bounds concurrent upstream
// requests. The limit is read live from the server config on every acquire, so
// changing cfg.UpstreamConcurrencyLimit (via the management API or config
// reload) takes effect without restarting the process.
var (
	upstreamSemMu   sync.Mutex
	upstreamSemCur  int32 // currently executing upstream requests
	upstreamSemCond = sync.NewCond(&upstreamSemMu)
)

// upstreamConcurrencyLimit returns the effective limit for the current config.
func (s *Server) upstreamConcurrencyLimit() int32 {
	if s.cfg == nil {
		return defaultUpstreamConcurrencyLimit
	}
	l := s.cfg.UpstreamConcurrencyLimit
	if l < 1 {
		return defaultUpstreamConcurrencyLimit
	}
	return int32(l)
}

// upstreamAcquire blocks until a concurrency slot is free or the queue timeout
// elapses. It returns true when a slot was acquired (caller must release).
func (s *Server) upstreamAcquire() bool {
	limit := s.upstreamConcurrencyLimit()
	deadline := time.Now().Add(upstreamMaxQueue)
	upstreamSemMu.Lock()
	for upstreamSemCur >= limit {
		if time.Until(deadline) <= 0 {
			upstreamSemMu.Unlock()
			return false
		}
		timer := time.AfterFunc(time.Until(deadline), func() {
			upstreamSemCond.Broadcast()
		})
		upstreamSemCond.Wait()
		timer.Stop()
	}
	upstreamSemCur++
	upstreamSemMu.Unlock()
	return true
}

// upstreamRelease returns a concurrency slot and wakes one waiter.
func (s *Server) upstreamRelease() {
	upstreamSemMu.Lock()
	if upstreamSemCur > 0 {
		upstreamSemCur--
	}
	upstreamSemMu.Unlock()
	upstreamSemCond.Broadcast()
}

// upstreamWaiters counts requests currently blocked waiting to acquire the
// upstream semaphore (i.e. sitting in the queue pool). It is live and cheap to
// read so the dashboard can show how many callers are backed up.
var upstreamWaiters int32

// metadataRequestExemptFromConcurrency reports whether the request is a pure
// metadata read that never touches an upstream provider.
//
// Such a request must not compete for an upstream concurrency slot. When the
// global lane is saturated by long-running upstream calls - a slow or failing
// provider holds its slot for many seconds, and at upstream-concurrency-limit=15
// the lane sits at 12-14 active in production - a metadata read would otherwise
// queue for the full upstreamMaxQueue and then fail with 429. Clients render
// that as "cannot fetch the model list", even though listing models never needed
// the upstream at all (it is served from the in-process model registry).
//
// Only the exact default-model-list endpoints are exempt. Note that
// /v1beta/models/*action is NOT covered: those paths carry real generateContent
// traffic and must keep consuming a slot.
func metadataRequestExemptFromConcurrency(c *gin.Context) bool {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return false
	}
	if c.Request.Method != http.MethodGet {
		return false
	}
	switch path.Clean(c.Request.URL.Path) {
	case "/v1/models", "/v1beta/models":
		return true
	}
	return false
}

// upstreamConcurrencyMiddleware enforces a global concurrency limit on the real
// proxy endpoints. Additional requests wait up to upstreamMaxQueue before being
// rejected with 429. The limit is read live from config, so it is hot-updatable.
func (s *Server) upstreamConcurrencyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if metadataRequestExemptFromConcurrency(c) {
			c.Next()
			return
		}
		// free 通道有自己的名额，不参与全局闸的排队与计数。
		if s.isOcfreeRequest(c) {
			c.Next()
			return
		}
		atomic.AddInt32(&upstreamWaiters, 1)
		if !s.upstreamAcquire() {
			atomic.AddInt32(&upstreamWaiters, -1)
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       "server busy: global concurrency limit reached",
				"retry_after": 1,
			})
			c.Abort()
			return
		}
		atomic.AddInt32(&upstreamWaiters, -1)
		defer s.upstreamRelease()
		c.Next()
	}
}

// free 通道（ocfree）判定。
//
// 这条 lane 有自己的计数信号量（在 internal/ocfree 里，进程内），所以全局闸
// 必须直接放行 free 请求：全局 15 个名额被 free 占满时，AGY 等正常流量会跟着
// 排队；反过来 free 也会被全局闸卡在 15，配置的 20 永远用不满。
//
// 判定只能看模型名：中间件阶段还没有 provider 解析结果。清单本身是活的
// （ocfree 每 10 分钟对着上游 /models 对齐一次），所以这里不能像原来那样在
// init 时把 ModelIDs() 拍成一个静态 map —— 那样上游新增的免费模型会一直被
// 全局闸（15 个名额）卡着，而已经下线的模型还要继续白占 lane。
// ocfree.IsFreeModel 读的是原子快照，按名查找，成本与原先的 map 查找一致。

// isOcfreeRequest 判断请求是否落在 free 通道。
func (s *Server) isOcfreeRequest(c *gin.Context) bool {
	if s == nil || s.cfg == nil || !s.cfg.Ocfree.Enabled {
		return false
	}
	if c == nil || c.Request == nil {
		return false
	}
	model := requestModelName(c)
	if model == "" {
		return false
	}
	model = strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if model == "" {
		return false
	}
	return ocfree.IsFreeModel(model)
}

// requestModelName extracts the "model" field from the request body without
// consuming it, so downstream handlers still see the full payload.
func requestModelName(c *gin.Context) string {
	if c.Request.Body == nil {
		return ""
	}
	raw, errRead := io.ReadAll(io.LimitReader(c.Request.Body, requestModelPeekLimit))
	if errRead != nil {
		return ""
	}
	// Restore the body for the handler chain.
	c.Request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), c.Request.Body))
	if len(raw) == 0 {
		return ""
	}
	return gjson.GetBytes(raw, "model").String()
}

// requestModelPeekLimit bounds how much of a request body is read to find the
// model name, so a large payload is not buffered in the middleware.
const requestModelPeekLimit = 1 << 20

// Per-key rate limiting was removed in favour of the per-account limiter
// (account_rate_limit.go): the RPM panel is keyed by Discord account, and a
// second key-keyed window only made the same account's budget depend on which
// key it happened to use.

// apiKeyBreakerExempt reports whether the given client API key is excluded
// from the quota circuit breaker.
func (s *Server) apiKeyBreakerExempt(key string) bool {
	if key == "" || s.cfg == nil {
		return false
	}
	for _, exempt := range s.cfg.APIKeyBreakerExempt {
		if exempt == key {
			return true
		}
	}
	return false
}

// localOnlyMiddleware 只放行回环来源。内置 free 通道没有挂 AuthMiddleware
// （它的调用方就是 CPA 自己，带的是内部 key），所以必须靠来源地址把公网挡在
// 外面——否则任何人拿到站点地址就能直接打这条 lane。
func localOnlyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "internal endpoint"})
			return
		}
		host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
		if err != nil {
			host = c.Request.RemoteAddr
		}
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "internal endpoint"})
			return
		}
		c.Next()
	}
}

// handleQuotaStatus reports both lanes: the global upstream pool (AGY and every
// non-free provider) and the free (ocfree) lane, which has its own semaphore and
// therefore its own active/waiting/limit triple.
func (s *Server) handleQuotaStatus(c *gin.Context) {
	waiting := atomic.LoadInt32(&upstreamWaiters)
	upstreamSemMu.Lock()
	active := upstreamSemCur
	limit := s.upstreamConcurrencyLimit()
	upstreamSemMu.Unlock()

	fa, fw, fl := ocfree.Stats()
	freeEnabled := s != nil && s.cfg != nil && s.cfg.Ocfree.Enabled

	c.JSON(http.StatusOK, gin.H{
		"active":  active,
		"waiting": waiting,
		"limit":   limit,
		"free": gin.H{
			"enabled": freeEnabled,
			"active":  fa,
			"waiting": fw,
			"limit":   fl,
		},
	})
}
