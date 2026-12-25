package management

// openai-compatibility 的单条增删。
//
// 和已有的 PutOpenAICompat（整份替换）比，区别只在「怎么落盘、怎么应用」：
//   - 落盘走 config 的文本级增量，只拼进/替换这一条，不重写整份 config.yaml；
//   - 应用只注册这一条的模型和凭证，不重新读配置、不重建上游客户端。
//
// 为什么值得单开一条路径：门户是「一份凭证一个 provider」，而整份写盘在线上
// 那台 1 核机上实测 899 ms/次（78 MB 分配），reload 还要再读一遍配置（789 ms）。
// 一次放量上百份凭证，就是上百次这个量级 —— 那是「土豆」的全部来源。
//
// 两条快路径都能退：写盘遇到不认识的 YAML 写法就整份重写，没有增量 reload
// 钩子就整份重载。宁可慢，不能写坏。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	log "github.com/sirupsen/logrus"
)

// PutOpenAICompatItem 新增或替换一条 provider（按 name 判定）。
func (h *Handler) PutOpenAICompatItem(c *gin.Context) {
	data, err := c.GetRawData()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}
	var entry config.OpenAICompatibility
	if errUnmarshal := json.Unmarshal(data, &entry); errUnmarshal != nil {
		var wrapped struct {
			Item config.OpenAICompatibility `json:"item"`
		}
		if errWrapped := json.Unmarshal(data, &wrapped); errWrapped != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: expected one openai-compatibility provider"})
			return
		}
		entry = wrapped.Item
	}
	normalizeOpenAICompatibilityEntry(&entry)
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if strings.TrimSpace(entry.BaseURL) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "base-url is required"})
		return
	}
	for i := range entry.APIKeyEntries {
		if rejectInvalidCredentialWeight(c, fmt.Sprintf("api-key-entries[%d].weight", i), entry.APIKeyEntries[i].Weight) {
			return
		}
	}

	h.mu.Lock()
	replaced := false
	for i := range h.cfg.OpenAICompatibility {
		if strings.TrimSpace(h.cfg.OpenAICompatibility[i].Name) == name {
			h.cfg.OpenAICompatibility[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		h.cfg.OpenAICompatibility = append(h.cfg.OpenAICompatibility, entry)
	}
	h.cfg.SanitizeOpenAICompatibility()

	// 落盘要用 sanitize 之后的那一份：normalizeOpenAICompatibilityEntry 不处理
	// prefix 之类的字段，两者不一致时文件里的写法会和内存里的运行时视图分叉。
	var stored *config.OpenAICompatibility
	for i := range h.cfg.OpenAICompatibility {
		if strings.TrimSpace(h.cfg.OpenAICompatibility[i].Name) == name {
			stored = &h.cfg.OpenAICompatibility[i]
			break
		}
	}
	if stored == nil {
		// sanitize 直接把它丢了（base-url 为空），没有可写的目标。
		h.mu.Unlock()
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider was rejected by normalization"})
		return
	}
	name = strings.TrimSpace(stored.Name)

	var persistErr error
	if replaced {
		persistErr = config.ReplaceOpenAICompatibilityEntry(h.configFilePath, stored)
	} else {
		persistErr = config.AppendOpenAICompatibilityEntry(h.configFilePath, stored)
	}
	if persistErr != nil {
		// 增量写不进去（这份 YAML 的写法不认识 / 磁盘错）就整份重写。
		// 这条路慢，但和改动前的行为完全一致。
		log.WithError(persistErr).Warn("incremental openai-compatibility write failed, falling back to full rewrite")
		h.persistLocked(c)
		h.mu.Unlock()
		return
	}
	snapshot := h.reloadSnapshotConfigLocked()
	hook := h.incrementalProviderReload
	h.mu.Unlock()

	if hook != nil {
		hook(c.Request.Context(), snapshot.cfg, []string{name})
	} else {
		h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), snapshot)
	}
	c.JSON(http.StatusOK, gin.H{
		"status":      "ok",
		"incremental": hook != nil,
		"replaced":    replaced,
	})
}

// DeleteOpenAICompatItem 按 name 摘掉一条 provider。
//
// 写盘走增量（这一步没有语义风险），但运行时仍然整份重载：删掉 provider 还要
// 把它那条 auth 从 core manager 里摘掉，增量钩子没有覆盖这段，而删错 auth 会
// 让别人的凭证失效。解绑是低频操作（每人最多 5 份），慢一点换「删干净」划算。
func (h *Handler) DeleteOpenAICompatItem(c *gin.Context) {
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}

	h.mu.Lock()
	kept := make([]config.OpenAICompatibility, 0, len(h.cfg.OpenAICompatibility))
	found := false
	for _, item := range h.cfg.OpenAICompatibility {
		if strings.TrimSpace(item.Name) == name {
			found = true
			continue
		}
		kept = append(kept, item)
	}
	if !found {
		h.mu.Unlock()
		c.JSON(http.StatusNotFound, gin.H{"error": "provider not found"})
		return
	}
	h.cfg.OpenAICompatibility = kept
	h.cfg.SanitizeOpenAICompatibility()

	if err := config.RemoveOpenAICompatibilityEntry(h.configFilePath, name); err != nil {
		log.WithError(err).Warn("incremental openai-compatibility removal failed, falling back to full rewrite")
		h.persistLocked(c)
		h.mu.Unlock()
		return
	}
	snapshot := h.reloadSnapshotConfigLocked()
	h.mu.Unlock()
	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), snapshot)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "removed": name})
}
