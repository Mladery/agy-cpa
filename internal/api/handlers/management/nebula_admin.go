package management

// Nebula weighted random router: the panel's editing surface.
//
// Everything here is a thin wrapper over internal/nebula. The same functions
// back the portal settings page, which talks to the gateway through its own
// door; this file exists so the panel can authenticate with the management key
// instead of the portal token.

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/nebula"
)

// nebulaProbeTimeout bounds one GET /models on a channel. It is a panel action
// with a visible spinner, so it may not hang.
const nebulaProbeTimeout = 30 * time.Second

// GetNebulaState returns the pool: settings, quota, channels, models and routes.
func (h *Handler) GetNebulaState(c *gin.Context) {
	c.JSON(http.StatusOK, nebula.AdminState())
}

// PutNebulaSettings writes the switch and the daily package.
func (h *Handler) PutNebulaSettings(c *gin.Context) {
	var body struct {
		Enabled    *bool `json:"enabled"`
		DailyLimit *int  `json:"daily_limit"`
		// mode_model / mode_allmodel pick which entry points are open while the
		// router itself is on. Absent means "leave as is".
		ModeModel    *bool `json:"mode_model"`
		ModeAllModel *bool `json:"mode_allmodel"`
		// alias_prefixes is optional; when present the rules are replaced.
		AliasPrefixes []string `json:"alias_prefixes"`
		// proxy_url is optional; an explicit empty string clears it.
		ProxyURL *string `json:"proxy_url"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	cur := nebula.AdminState()["settings"].(nebula.SettingsView)
	enabled := cur.Enabled
	limit := cur.DailyLimit
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	if body.DailyLimit != nil {
		limit = *body.DailyLimit
	}
	status, payload := nebula.AdminSettings(enabled, limit)
	if status == http.StatusOK && (body.ModeModel != nil || body.ModeAllModel != nil) {
		// 从存储值出发，而不是从上面那个把「总开关关着」折叠成 false 的视图：
		// 关着总开关时切一个模式，不能顺手把另一个模式抹掉。
		modelMode, allMode := nebula.StoredModes()
		if body.ModeModel != nil {
			modelMode = *body.ModeModel
		}
		if body.ModeAllModel != nil {
			allMode = *body.ModeAllModel
		}
		status, payload = nebula.AdminModes(modelMode, allMode)
	}
	if status == http.StatusOK && body.AliasPrefixes != nil {
		status, payload = nebula.AdminAliasRules(body.AliasPrefixes)
	}
	if status == http.StatusOK && body.ProxyURL != nil {
		status, payload = nebula.AdminProxyURL(*body.ProxyURL)
	}
	c.JSON(status, payload)
}

// PutNebulaAliasRules replaces the vendor prefix list used when grouping models.
func (h *Handler) PutNebulaAliasRules(c *gin.Context) {
	var body struct {
		Prefixes []string `json:"prefixes"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	status, payload := nebula.AdminAliasRules(body.Prefixes)
	c.JSON(status, payload)
}

// PutNebulaUnlimited replaces the list of callers exempt from the daily package.
func (h *Handler) PutNebulaUnlimited(c *gin.Context) {
	var body struct {
		Unlimited []string `json:"unlimited"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	status, payload := nebula.AdminUnlimited(body.Unlimited)
	c.JSON(status, payload)
}

// UpsertNebulaEndpoint adds or edits one channel.
func (h *Handler) UpsertNebulaEndpoint(c *gin.Context) {
	var body nebula.Endpoint
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	status, payload := nebula.AdminUpsert(body)
	c.JSON(status, payload)
}

// DeleteNebulaEndpoint removes one channel and every route pointing at it.
func (h *Handler) DeleteNebulaEndpoint(c *gin.Context) {
	status, payload := nebula.AdminDelete(endpointParam(c))
	c.JSON(status, payload)
}

// ProbeNebulaEndpoint asks one channel for its catalogue.
func (h *Handler) ProbeNebulaEndpoint(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), nebulaProbeTimeout)
	defer cancel()
	status, payload := nebula.AdminProbe(ctx, endpointParamFromBody(c))
	c.JSON(status, payload)
}

// endpointParam reads the channel id from the query string, the path or — for
// the panel's POST forms — the JSON body. The body case is not optional: the
// panel posts {"endpoint_id": "..."}, and a query-only reader answered
// "endpoint not found" for a channel it had just created.
func endpointParamFromBody(c *gin.Context) string {
	if id := endpointParam(c); id != "" {
		return id
	}
	if c.Request.Method != http.MethodPost {
		return ""
	}
	var body struct {
		EndpointID string `json:"endpoint_id"`
		Endpoint   string `json:"endpoint"`
		ID         string `json:"id"`
	}
	// Read the body once and restore it: ShouldBindJSON consumes it, and the
	// same request is not re-read here, but restoring keeps the helper safe to
	// compose.
	if err := c.ShouldBindJSON(&body); err != nil {
		return ""
	}
	for _, v := range []string{body.EndpointID, body.Endpoint, body.ID} {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// DiscoverNebulaModels returns the upstream model ids a channel advertises and
// the canonical name suggested for each. Nothing is stored.
func (h *Handler) DiscoverNebulaModels(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), nebulaProbeTimeout)
	defer cancel()
	status, payload := nebula.AdminDiscoverModels(ctx, endpointParamFromBody(c))
	c.JSON(status, payload)
}

// GroupNebulaModels files a batch of upstream ids into canonical models.
func (h *Handler) GroupNebulaModels(c *gin.Context) {
	var body nebula.GroupRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	status, payload := nebula.AdminGroup(body)
	c.JSON(status, payload)
}

// UpsertNebulaModel adds or edits a canonical model, including its routes.
func (h *Handler) UpsertNebulaModel(c *gin.Context) {
	var body nebula.Model
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	status, payload := nebula.AdminUpsertModel(body)
	c.JSON(status, payload)
}

// DeleteNebulaModel removes a canonical model. ?model= carries the public or
// canonical name.
func (h *Handler) DeleteNebulaModel(c *gin.Context) {
	status, payload := nebula.AdminDeleteModel(modelParam(c))
	c.JSON(status, payload)
}

// PutNebulaModelWeight sets one canonical model's draw weight for the
// nebula-allmodel entry point.
func (h *Handler) PutNebulaModelWeight(c *gin.Context) {
	var body struct {
		Model  string `json:"model"`
		ID     string `json:"id"`
		Weight int    `json:"weight"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	id := strings.TrimSpace(body.Model)
	if id == "" {
		id = body.ID
	}
	status, payload := nebula.AdminModelWeight(id, body.Weight)
	c.JSON(status, payload)
}

// PutNebulaRouteWeight sets one route's weight; 0 pauses that channel for that
// model without deleting the pairing.
func (h *Handler) PutNebulaRouteWeight(c *gin.Context) {
	var body struct {
		Model      string `json:"model"`
		EndpointID string `json:"endpoint_id"`
		Weight     int    `json:"weight"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	status, payload := nebula.AdminRouteWeight(body.Model, body.EndpointID, body.Weight)
	c.JSON(status, payload)
}

// DeleteNebulaRoute drops one channel from one model.
func (h *Handler) DeleteNebulaRoute(c *gin.Context) {
	model := modelParam(c)
	endpointID := strings.TrimSpace(c.Query("endpoint_id"))
	if endpointID == "" {
		endpointID = strings.TrimSpace(c.Query("endpoint"))
	}
	status, payload := nebula.AdminDeleteRoute(model, endpointID)
	c.JSON(status, payload)
}

// GetNebulaUser returns one caller's personal switch and allowance. ?owner=
// carries the Discord user id; the portal passes its session's user.
func (h *Handler) GetNebulaUser(c *gin.Context) {
	status, payload := nebula.AdminUser(c.Query("owner"))
	c.JSON(status, payload)
}

// PutNebulaUser flips one caller's personal switch.
func (h *Handler) PutNebulaUser(c *gin.Context) {
	var body struct {
		Owner   string `json:"owner"`
		Enabled *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	owner := strings.TrimSpace(body.Owner)
	if owner == "" {
		owner = strings.TrimSpace(c.Query("owner"))
	}
	if owner == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "nebula: owner is required"})
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	status, payload := nebula.AdminSetUser(owner, enabled)
	c.JSON(status, payload)
}

// PostNebulaUsersEnableAll opens the router for every existing portal account.
//
// The personal switch defaults to off, which is right in the long run but
// leaves every existing user refused on the day it ships. This writes the same
// per-person rows in one atomic file rewrite, after which each user can still
// close their own.
func (h *Handler) PostNebulaUsersEnableAll(c *gin.Context) {
	registry, err := readDiscordUserKeys()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ids := make([]string, 0, len(registry))
	for id := range registry {
		ids = append(ids, id)
	}
	n, errSet := nebula.SetUsersEnabled(ids, true)
	if errSet != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errSet.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "accounts": len(ids), "enabled": n})
}

// ResetNebulaQuota zeroes today's counter.
func (h *Handler) ResetNebulaQuota(c *gin.Context) {
	status, payload := nebula.AdminResetQuota()
	c.JSON(status, payload)
}

func endpointParam(c *gin.Context) string {
	for _, key := range []string{"endpoint_id", "endpoint", "id"} {
		if v := strings.TrimSpace(c.Query(key)); v != "" {
			return v
		}
	}
	return strings.TrimSpace(c.Param("id"))
}

func modelParam(c *gin.Context) string {
	for _, key := range []string{"model", "id"} {
		if v := strings.TrimSpace(c.Query(key)); v != "" {
			return v
		}
	}
	return strings.TrimSpace(c.Param("model"))
}
