package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// Per-account sliding-window rate limiter (RPM).
//
// The limit lives in cfg.AccountRateLimits, keyed by the Discord account ID that
// owns the client key (CPA_USER_KEYS_FILE). It is read on every request, so
// management-API edits (the RPM panel) take effect without a restart, and it
// follows the account across key rotation.
//
// Three cases stay unlimited on purpose:
//   - an account absent from the map (the panel's blank row),
//   - an account whose entry is <= 0,
//   - a key that resolves to no Discord account at all — internal/test keys are
//     minted outside the gateway registry and must never be throttled.
//
// The bucket is keyed by account ID, not by key: two keys of the same account
// share one budget.
var (
	accountRateMu      sync.Mutex
	accountRateBuckets = map[string][]time.Time{}
)

// accountRateLimitExempt reports whether the account is on the explicit
// no-limit list (test/operator keys). Evaluated per request so config reloads
// land immediately.
func (s *Server) accountRateLimitExempt(userID string) bool {
	if s == nil || s.cfg == nil || userID == "" {
		return false
	}
	for _, exempt := range s.cfg.AccountRateLimitExempt {
		if exempt == userID {
			return true
		}
	}
	return false
}

// accountUnlimited reports whether the account is privileged on every
// account-scoped gate (RPM ceiling, daily budget, gemini-4 entitlement). It
// subsumes account-rate-limit-exempt so an operator entry that only meant "no
// RPM cap" keeps working, while account-unlimited also lifts the other two.
// Read per request, so a config reload applies immediately.
func (s *Server) accountUnlimited(userID string) bool {
	if s == nil || s.cfg == nil || userID == "" {
		return false
	}
	for _, id := range s.cfg.AccountUnlimited {
		if id == userID {
			return true
		}
	}
	return s.accountRateLimitExempt(userID)
}

// accountRateLimitKey extracts the client key from either header shape the
// proxy accepts: Authorization: Bearer and x-api-key (Anthropic-style clients).
func accountRateLimitKey(c *gin.Context) string {
	if h := strings.TrimSpace(c.GetHeader("Authorization")); h != "" {
		if strings.HasPrefix(strings.ToLower(h), "bearer ") {
			return strings.TrimSpace(h[len("bearer "):])
		}
		return h
	}
	return strings.TrimSpace(c.GetHeader("x-api-key"))
}

// accountRateLimitMiddleware enforces the per-account RPM ceiling.
func (s *Server) accountRateLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s == nil || s.cfg == nil || c == nil || c.Request == nil {
			c.Next()
			return
		}
		// Metadata reads never touch an upstream provider; charging them to the
		// account's minute budget only punishes clients that refresh the model
		// list, and can starve real generations during a burst.
		if metadataRequestExemptFromConcurrency(c) {
			c.Next()
			return
		}
		// Snapshot the map pointer once: handlers replace the map wholesale
		// (copy-on-write) instead of mutating it, so this read never races with
		// a concurrent management edit.
		limits := s.cfg.AccountRateLimits
		if len(limits) == 0 {
			c.Next()
			return
		}
		userID := logging.DiscordUserIDForKey(accountRateLimitKey(c))
		if userID == "" {
			c.Next()
			return
		}
		if s.accountUnlimited(userID) {
			c.Next()
			return
		}
		limit := limits[userID]
		if limit <= 0 {
			c.Next()
			return
		}

		now := time.Now()
		cutoff := now.Add(-time.Minute)
		accountRateMu.Lock()
		bucket := accountRateBuckets[userID]
		kept := bucket[:0]
		for _, t := range bucket {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(accountRateBuckets, userID)
		} else {
			accountRateBuckets[userID] = kept
		}
		if len(kept) >= limit {
			accountRateMu.Unlock()
			c.Header("Retry-After", "60")
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       fmt.Sprintf("rate limit exceeded: at most %d requests per minute allowed for this account", limit),
				"retry_after": 60,
			})
			c.Abort()
			return
		}
		accountRateBuckets[userID] = append(kept, now)
		accountRateMu.Unlock()
		c.Next()
	}
}
