package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
)

// GetQuotaBans reports credentials currently held out of a model family after
// a quota/rate-limit 429 (independent Gemini/Claude windows).
func (h *Handler) GetQuotaBans(c *gin.Context) {
	c.JSON(http.StatusOK, executor.AntigravityQuotaBanStatus())
}
