package management

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
)

// GetPoolStatus reports rotation pool state: members, allowed, kicked, last pinned.
func (h *Handler) GetPoolStatus(c *gin.Context) {
	c.JSON(http.StatusOK, executor.PoolStatus(h.cfg))
}

// PostPoolKick removes one pool node from the rotation.
// Body: {"node": "node-001", "reason": "manual"} (reason optional).
func (h *Handler) PostPoolKick(c *gin.Context) {
	var body struct {
		Node   string `json:"node"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	if strings.TrimSpace(body.Node) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node is required"})
		return
	}
	if err := executor.PoolKick(h.cfg, body.Node, body.Reason); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, executor.PoolStatus(h.cfg))
}

// PostPoolResetKicks clears the persisted kick list.
func (h *Handler) PostPoolResetKicks(c *gin.Context) {
	if err := executor.PoolResetKicks(h.cfg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, executor.PoolStatus(h.cfg))
}

// PostPoolRefresh re-reads group membership from the controller.
func (h *Handler) PostPoolRefresh(c *gin.Context) {
	if err := executor.PoolRefresh(c.Request.Context(), h.cfg); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, executor.PoolStatus(h.cfg))
}

// PostPoolHealth runs an immediate delay-test pass and auto-kicks dead nodes.
func (h *Handler) PostPoolHealth(c *gin.Context) {
	checked, kicked, err := executor.PoolHealthNow(c.Request.Context(), h.cfg)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"checked_alive": checked,
		"newly_kicked":  kicked,
		"pool":          executor.PoolStatus(h.cfg),
	})
}
