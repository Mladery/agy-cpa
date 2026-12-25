package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// handleProbes reports the station probe ledger: per-day request volume, token
// consumption, prompt-cache hit rate and the free/pro quota conversion. The
// optional ?days= parameter selects the window (1..probesRetentionDays,
// defaulting to probesDefaultWindowDays).
func (s *Server) handleProbes(c *gin.Context) {
	c.JSON(http.StatusOK, buildProbesSnapshot(s, probesWindowDays(c.Query("days"))))
}

// handleProbesReset clears the probe ledger, both in memory and on disk, so an
// operator can start a fresh measurement window.
func (s *Server) handleProbesReset(c *gin.Context) {
	stationProbes.reset()
	c.JSON(http.StatusOK, gin.H{"status": "ok", "day_key": quotaDayKey(time.Now())})
}

// probesWindowDays parses the ?days= query parameter, clamping it to the
// retention window and falling back to the default on invalid input.
func probesWindowDays(raw string) int {
	value := strings.TrimSpace(raw)
	if value == "" {
		return probesDefaultWindowDays
	}
	days, err := strconv.Atoi(value)
	if err != nil || days <= 0 {
		return probesDefaultWindowDays
	}
	if days > probesRetentionDays {
		return probesRetentionDays
	}
	return days
}
