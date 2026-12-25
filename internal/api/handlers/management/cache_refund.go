package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// Cache refund (缓存返还) management endpoints.
//
// When enabled, part of what a Claude call consumed is given back as daily
// quota units when its prompt hit the upstream prompt cache. The ledger itself
// lives in internal/api (see internal/api/cache_refund.go), which owns the
// daily quota counters the refund reduces, so this package only serves the two
// endpoints and reports whatever the ledger says.
//
// The switch is the config key account-daily-quota.cache-refund-enabled; the
// ledger seeds itself from it at startup and POST here flips both the running
// ledger (no restart) and the persisted config (see the handler), so an
// operator can arm the feature from the management side and have it survive a
// restart.
//
// Like ResetAccountQuota, both hooks are nil in a plain proxy install or in a
// unit test that does not wire internal/api.

// CacheRefundStatus reports the switch and today's refunded units per Discord
// account. Installed by internal/api at startup; nil means "feature absent",
// in which case the handler falls back to the config value and an empty ledger.
var CacheRefundStatus func(cfg *config.Config) CacheRefundStatusView

// CacheRefundSetEnabled flips the runtime switch and persists the ledger so a
// restart keeps the choice. Installed by internal/api at startup.
var CacheRefundSetEnabled func(cfg *config.Config, enabled bool) error

// CacheRefundConstants reports the refund factor and bucket length in seconds,
// so this package's fallback payload cannot drift from the ledger's named
// constants. Installed by internal/api at startup.
var CacheRefundConstants func() (factor float64, bucketSeconds int64)

// CacheRefundStatusView is the payload shape shared with internal/api. The
// fields mirror that package's cacheRefundStatus; the JSON names are the
// contract with the panel and the portal.
type CacheRefundStatusView struct {
	Enabled       bool             `json:"enabled"`
	Date          string           `json:"date"`
	BucketSeconds int64            `json:"bucket_seconds"`
	Factor        float64          `json:"factor"`
	RefundedToday map[string]int64 `json:"refunded_today"`
}

// GetQuotaCacheRefund reports whether the cache refund is armed and how many
// units it has already returned today, per Discord account:
//
//	{"enabled": bool, "date": "yyyy-mm-dd", "bucket_seconds": 1800,
//	 "factor": 0.8, "refunded_today": {"<userID>": <units>}}
func (h *Handler) GetQuotaCacheRefund(c *gin.Context) {
	cfg := h.cacheRefundConfig()
	if CacheRefundStatus == nil {
		factor, bucketSeconds := cacheRefundConstants()
		c.JSON(http.StatusOK, CacheRefundStatusView{
			Enabled:       cacheRefundEnabledFromConfig(cfg),
			BucketSeconds: bucketSeconds,
			Factor:        factor,
			RefundedToday: map[string]int64{},
		})
		return
	}
	c.JSON(http.StatusOK, CacheRefundStatus(cfg))
}

// PostQuotaCacheRefund flips the switch at runtime:
//
//	{"enabled": true|false}
//
// The running ledger applies the change immediately (no restart) and persists
// it, so the choice survives one; the in-memory config is updated too, so the
// status this endpoint answers with is already the new one. The response is the
// same payload as GET. An invalid or missing body is a 400.
func (h *Handler) PostQuotaCacheRefund(c *gin.Context) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: expected {\"enabled\": true|false}"})
		return
	}
	if CacheRefundSetEnabled == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "cache refund is not available on this deployment"})
		return
	}
	cfg := h.cacheRefundConfig()
	if err := CacheRefundSetEnabled(cfg, *body.Enabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if cfg != nil {
		cfg.AccountDailyQuota.CacheRefundEnabled = *body.Enabled
	}
	if CacheRefundStatus != nil {
		c.JSON(http.StatusOK, CacheRefundStatus(cfg))
		return
	}
	factor, bucketSeconds := cacheRefundConstants()
	c.JSON(http.StatusOK, CacheRefundStatusView{
		Enabled:       *body.Enabled,
		BucketSeconds: bucketSeconds,
		Factor:        factor,
		RefundedToday: map[string]int64{},
	})
}

// cacheRefundConfig returns the live config, or nil when the handler was built
// without one (unit tests).
func (h *Handler) cacheRefundConfig() *config.Config {
	if h == nil {
		return nil
	}
	return h.cfg
}

// cacheRefundEnabledFromConfig reads the config default when the ledger is not
// wired in.
func cacheRefundEnabledFromConfig(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.AccountDailyQuota.CacheRefundEnabled
}

// cacheRefundConstants returns the factor and bucket length, falling back to
// the ledger's documented values when internal/api did not install them.
func cacheRefundConstants() (float64, int64) {
	if CacheRefundConstants != nil {
		return CacheRefundConstants()
	}
	return cacheRefundFactorFallback, cacheRefundBucketSecondsFallback
}

// The fallback values, mirroring the named constants in
// internal/api/cache_refund.go (cacheRefundFactor, cacheRefundBucket).
const (
	cacheRefundFactorFallback        = 0.8
	cacheRefundBucketSecondsFallback = 1800
)
