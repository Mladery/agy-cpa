package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// pool-credential-limit: 公益站设置 · 池容量 — caps how many credentials the
// shared pool may hold (uploads + OAuth). Zero config resolves to the legacy
// default (enabled, 50); max-creds <= 0 disables enforcement.

func (h *Handler) GetPoolCredentialLimit(c *gin.Context) {
	if h == nil || h.cfg == nil {
		c.JSON(http.StatusOK, gin.H{"pool-credential-limit": config.PoolCredentialLimitConfig{}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"pool-credential-limit": h.cfg.PoolCredentialLimit})
}

func (h *Handler) PutPoolCredentialLimit(c *gin.Context) {
	var body struct {
		Value config.PoolCredentialLimitConfig `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	// Negative values are meaningless; clamp to "disabled" semantics.
	if body.Value.MaxCreds < 0 {
		body.Value.MaxCreds = 0
	}
	h.cfg.PoolCredentialLimit = body.Value
	h.persist(c)
}
