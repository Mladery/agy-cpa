package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// credential-breaker: 公益站设置 · 凭证限制 — per-credential Antigravity quota
// breaker. Disabled by default; see config.CredentialBreakerConfig.

func (h *Handler) GetCredentialBreaker(c *gin.Context) {
	if h == nil || h.cfg == nil {
		c.JSON(http.StatusOK, gin.H{"credential-breaker": config.CredentialBreakerConfig{}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"credential-breaker": h.cfg.CredentialBreaker})
}

func (h *Handler) PutCredentialBreaker(c *gin.Context) {
	var body struct {
		Value config.CredentialBreakerConfig `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if body.Value.FiveHourPercent < 0 || body.Value.WeeklyPercent < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "five-hour-percent and weekly-percent must be >= 0"})
		return
	}
	if body.Value.FiveHourPercent > 100 || body.Value.WeeklyPercent > 100 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "five-hour-percent and weekly-percent must be <= 100"})
		return
	}
	h.cfg.CredentialBreaker = body.Value
	h.persist(c)
}

// PatchCredentialBreaker supports partial updates: fields present in the
// "value" object are applied, absent fields keep their current value.
func (h *Handler) PatchCredentialBreaker(c *gin.Context) {
	var body struct {
		Enabled         *bool    `json:"enabled"`
		FiveHourPercent *float64 `json:"five-hour-percent"`
		WeeklyPercent   *float64 `json:"weekly-percent"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	cur := h.cfg.CredentialBreaker
	if body.Enabled != nil {
		cur.Enabled = *body.Enabled
	}
	if body.FiveHourPercent != nil {
		if *body.FiveHourPercent < 0 || *body.FiveHourPercent > 100 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "five-hour-percent must be within [0, 100]"})
			return
		}
		cur.FiveHourPercent = *body.FiveHourPercent
	}
	if body.WeeklyPercent != nil {
		if *body.WeeklyPercent < 0 || *body.WeeklyPercent > 100 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "weekly-percent must be within [0, 100]"})
			return
		}
		cur.WeeklyPercent = *body.WeeklyPercent
	}
	h.cfg.CredentialBreaker = cur
	h.persist(c)
}

func (h *Handler) DeleteCredentialBreaker(c *gin.Context) {
	h.cfg.CredentialBreaker = config.CredentialBreakerConfig{}
	h.persist(c)
}
