package management

import (
	"encoding/json"

	"github.com/gin-gonic/gin"
)

// account-rate-limits: map[string]int — per-Discord-account per-minute request
// limit (RPM), keyed by the gateway user ID (see CPA_USER_KEYS_FILE). Accounts
// absent from the map are unlimited; a value <= 0 disables limiting for that
// account. Read live by the rate-limit middleware on every request, so changes
// take effect without a restart. The limit follows the account across key
// rotation.

func (h *Handler) GetAccountRateLimits(c *gin.Context) {
	limits := h.cfg.AccountRateLimits
	if limits == nil {
		limits = map[string]int{}
	}
	c.JSON(200, gin.H{"account-rate-limits": limits})
}

func (h *Handler) PutAccountRateLimits(c *gin.Context) {
	data, err := c.GetRawData()
	if err != nil {
		c.JSON(400, gin.H{"error": "failed to read body"})
		return
	}
	var entries map[string]int
	if err = json.Unmarshal(data, &entries); err != nil {
		var wrapper struct {
			Items map[string]int `json:"items"`
		}
		if err2 := json.Unmarshal(data, &wrapper); err2 != nil {
			c.JSON(400, gin.H{"error": "invalid body: expected map[string]int"})
			return
		}
		entries = wrapper.Items
	}
	if entries == nil {
		entries = map[string]int{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfg.AccountRateLimits = entries
	h.persistLocked(c)
}

// PatchAccountRateLimits sets (or removes) the limit for a single account.
// Body: {"user_id": "...", "rpm": 3}. An rpm <= 0 removes the account from the
// map (unlimited).
func (h *Handler) PatchAccountRateLimits(c *gin.Context) {
	var body struct {
		UserID string `json:"user_id"`
		RPM    *int   `json:"rpm"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.UserID == "" {
		c.JSON(400, gin.H{"error": "invalid body: user_id is required"})
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// 复制后替换，绝不原地改这份 map：请求路径上的限流中间件正拿着同一个
	// map 读，原地写会撞出 concurrent map read/write（进程直接 fatal）。
	next := make(map[string]int, len(h.cfg.AccountRateLimits)+1)
	for userID, rpm := range h.cfg.AccountRateLimits {
		next[userID] = rpm
	}
	if body.RPM == nil || *body.RPM <= 0 {
		delete(next, body.UserID)
	} else {
		next[body.UserID] = *body.RPM
	}
	h.cfg.AccountRateLimits = next
	h.persistLocked(c)
}

func (h *Handler) DeleteAccountRateLimits(c *gin.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfg.AccountRateLimits = map[string]int{}
	h.persistLocked(c)
}
