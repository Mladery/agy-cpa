package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// validateDailyQuotaCredentials reuses the gateway ownership/health registry.
// Enabling is rejected unless at least one owned credential is active and
// available; no upstream request is made here.
func (h *Handler) validateDailyQuotaCredentials() error {
	path := strings.TrimSpace(os.Getenv("CPA_USER_CREDS_FILE"))
	if path == "" {
		return fmt.Errorf("无法启用：未配置凭证健康状态文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("无法读取凭证健康状态：%v", err)
	}
	var creds map[string]struct {
		Disabled  bool   `json:"disabled"`
		Status    string `json:"status"`
		Liveness  string `json:"liveness"`
		Available bool   `json:"available"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil {
		return fmt.Errorf("凭证健康状态文件格式错误")
	}
	for _, cred := range creds {
		if cred.Disabled {
			continue
		}
		// The portal writes the health verdict under "liveness"; "status" is the
		// name the gateway side uses. Reading only one of them left every entry
		// with status=="" and available absent, so a pool with hundreds of live
		// credentials looked empty and the quota could never be enabled.
		state := cred.Status
		if state == "" {
			state = cred.Liveness
		}
		if strings.EqualFold(state, "active") || (state == "" && cred.Available) {
			return nil
		}
	}
	return fmt.Errorf("无法启用：没有处于活动且可用状态的凭证")
}

// account-daily-quota: per-Discord-account daily successful-call budget.
// Disabled by default; see config.AccountDailyQuotaConfig for semantics.

func (h *Handler) GetAccountDailyQuota(c *gin.Context) {
	if h == nil || h.cfg == nil {
		c.JSON(http.StatusOK, gin.H{"account-daily-quota": config.AccountDailyQuotaConfig{}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"account-daily-quota": h.cfg.AccountDailyQuota})
}

func (h *Handler) PutAccountDailyQuota(c *gin.Context) {
	var body struct {
		Value config.AccountDailyQuotaConfig `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if body.Value.Initial < 0 || body.Value.FreeBonus < 0 || body.Value.ProBonus < 0 ||
		body.Value.ClaudeInitial < 0 || body.Value.ClaudeFreeBonus < 0 || body.Value.ClaudeProBonus < 0 ||
		body.Value.DeepseekInitial < 0 || body.Value.DeepseekFreeBonus < 0 || body.Value.DeepseekProBonus < 0 ||
		body.Value.DeepseekFreebuffBonus < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "initial/free-bonus/pro-bonus (and claude/deepseek counterparts) must be >= 0"})
		return
	}
	if body.Value.Enabled {
		if err := h.validateDailyQuotaCredentials(); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	h.cfg.AccountDailyQuota = body.Value
	h.persist(c)
}

// PatchAccountDailyQuota supports partial updates: fields present in the
// "value" object are applied, absent fields keep their current value.
func (h *Handler) PatchAccountDailyQuota(c *gin.Context) {
	var body struct {
		Enabled               *bool `json:"enabled"`
		Initial               *int  `json:"initial"`
		FreeBonus             *int  `json:"free-bonus"`
		ProBonus              *int  `json:"pro-bonus"`
		ClaudeInitial         *int  `json:"claude-initial"`
		ClaudeFreeBonus       *int  `json:"claude-free-bonus"`
		ClaudeProBonus        *int  `json:"claude-pro-bonus"`
		DeepseekInitial       *int  `json:"deepseek-initial"`
		DeepseekFreeBonus     *int  `json:"deepseek-free-bonus"`
		DeepseekProBonus      *int  `json:"deepseek-pro-bonus"`
		DeepseekFreebuffBonus *int  `json:"deepseek-freebuff-bonus"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	cur := h.cfg.AccountDailyQuota
	if body.Enabled != nil {
		if *body.Enabled {
			if err := h.validateDailyQuotaCredentials(); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
		}
		cur.Enabled = *body.Enabled
	}
	if body.Initial != nil {
		if *body.Initial < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "initial must be >= 0"})
			return
		}
		cur.Initial = *body.Initial
	}
	if body.FreeBonus != nil {
		if *body.FreeBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "free-bonus must be >= 0"})
			return
		}
		cur.FreeBonus = *body.FreeBonus
	}
	if body.ProBonus != nil {
		if *body.ProBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "pro-bonus must be >= 0"})
			return
		}
		cur.ProBonus = *body.ProBonus
	}
	if body.ClaudeInitial != nil {
		if *body.ClaudeInitial < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "claude-initial must be >= 0"})
			return
		}
		cur.ClaudeInitial = *body.ClaudeInitial
	}
	if body.ClaudeFreeBonus != nil {
		if *body.ClaudeFreeBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "claude-free-bonus must be >= 0"})
			return
		}
		cur.ClaudeFreeBonus = *body.ClaudeFreeBonus
	}
	if body.ClaudeProBonus != nil {
		if *body.ClaudeProBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "claude-pro-bonus must be >= 0"})
			return
		}
		cur.ClaudeProBonus = *body.ClaudeProBonus
	}
	if body.DeepseekInitial != nil {
		if *body.DeepseekInitial < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "deepseek-initial must be >= 0"})
			return
		}
		cur.DeepseekInitial = *body.DeepseekInitial
	}
	if body.DeepseekFreeBonus != nil {
		if *body.DeepseekFreeBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "deepseek-free-bonus must be >= 0"})
			return
		}
		cur.DeepseekFreeBonus = *body.DeepseekFreeBonus
	}
	if body.DeepseekProBonus != nil {
		if *body.DeepseekProBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "deepseek-pro-bonus must be >= 0"})
			return
		}
		cur.DeepseekProBonus = *body.DeepseekProBonus
	}
	if body.DeepseekFreebuffBonus != nil {
		if *body.DeepseekFreebuffBonus < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "deepseek-freebuff-bonus must be >= 0"})
			return
		}
		cur.DeepseekFreebuffBonus = *body.DeepseekFreebuffBonus
	}
	h.cfg.AccountDailyQuota = cur
	h.persist(c)
}

func (h *Handler) DeleteAccountDailyQuota(c *gin.Context) {
	h.cfg.AccountDailyQuota = config.AccountDailyQuotaConfig{}
	h.persist(c)
}
