package api

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/managementasset"
	log "github.com/sirupsen/logrus"
)

func (s *Server) registerManagementRoutes() {
	if s == nil || s.engine == nil || s.mgmt == nil {
		return
	}
	if !s.managementRoutesRegistered.CompareAndSwap(false, true) {
		return
	}

	log.Info("management routes registered after secret key configuration")

	s.engine.POST("/v0/management/oauth-callback", s.managementAvailabilityMiddleware(), s.mgmt.PostOAuthCallback)
	s.engine.GET("/v0/management/oauth-callback", s.managementAvailabilityMiddleware(), s.mgmt.GetOAuthCallback)

	mgmt := s.engine.Group("/v0/management")
	mgmt.Use(s.managementAvailabilityMiddleware(), s.mgmt.Middleware())
	{
		mgmt.GET("/config", s.mgmt.GetConfig)
		mgmt.GET("/config.yaml", s.mgmt.GetConfigYAML)
		mgmt.PUT("/config.yaml", s.mgmt.PutConfigYAML)
		mgmt.GET("/latest-version", s.mgmt.GetLatestVersion)
		mgmt.GET("/plugins", s.mgmt.ListPlugins)
		mgmt.GET("/plugin-store", s.mgmt.ListPluginStore)
		mgmt.POST("/plugin-store/:id/install", s.mgmt.InstallPluginFromStore)
		mgmt.DELETE("/plugins/:id", s.mgmt.DeletePlugin)
		mgmt.PATCH("/plugins/:id/enabled", s.mgmt.PatchPluginEnabled)
		mgmt.GET("/plugins/:id/config", s.mgmt.GetPluginConfig)
		mgmt.PUT("/plugins/:id/config", s.mgmt.PutPluginConfig)
		mgmt.PATCH("/plugins/:id/config", s.mgmt.PatchPluginConfig)

		mgmt.GET("/debug", s.mgmt.GetDebug)
		mgmt.PUT("/debug", s.mgmt.PutDebug)
		mgmt.PATCH("/debug", s.mgmt.PutDebug)

		mgmt.GET("/logging-to-file", s.mgmt.GetLoggingToFile)
		mgmt.PUT("/logging-to-file", s.mgmt.PutLoggingToFile)
		mgmt.PATCH("/logging-to-file", s.mgmt.PutLoggingToFile)

		mgmt.GET("/logs-max-total-size-mb", s.mgmt.GetLogsMaxTotalSizeMB)
		mgmt.PUT("/logs-max-total-size-mb", s.mgmt.PutLogsMaxTotalSizeMB)
		mgmt.PATCH("/logs-max-total-size-mb", s.mgmt.PutLogsMaxTotalSizeMB)

		mgmt.GET("/error-logs-max-files", s.mgmt.GetErrorLogsMaxFiles)
		mgmt.PUT("/error-logs-max-files", s.mgmt.PutErrorLogsMaxFiles)
		mgmt.PATCH("/error-logs-max-files", s.mgmt.PutErrorLogsMaxFiles)

		mgmt.GET("/usage-statistics-enabled", s.mgmt.GetUsageStatisticsEnabled)
		mgmt.PUT("/usage-statistics-enabled", s.mgmt.PutUsageStatisticsEnabled)
		mgmt.PATCH("/usage-statistics-enabled", s.mgmt.PutUsageStatisticsEnabled)

		mgmt.GET("/proxy-url", s.mgmt.GetProxyURL)
		mgmt.PUT("/proxy-url", s.mgmt.PutProxyURL)
		mgmt.PATCH("/proxy-url", s.mgmt.PutProxyURL)
		mgmt.DELETE("/proxy-url", s.mgmt.DeleteProxyURL)

		mgmt.GET("/upstream-concurrency-limit", s.mgmt.GetUpstreamConcurrencyLimit)
		mgmt.PUT("/upstream-concurrency-limit", s.mgmt.PutUpstreamConcurrencyLimit)
		mgmt.PATCH("/upstream-concurrency-limit", s.mgmt.PatchUpstreamConcurrencyLimit)
		mgmt.DELETE("/upstream-concurrency-limit", s.mgmt.DeleteUpstreamConcurrencyLimit)

		mgmt.GET("/free-concurrency-limit", s.mgmt.GetFreeConcurrencyLimit)
		mgmt.PUT("/free-concurrency-limit", s.mgmt.PutFreeConcurrencyLimit)
		mgmt.PATCH("/free-concurrency-limit", s.mgmt.PatchFreeConcurrencyLimit)
		mgmt.DELETE("/free-concurrency-limit", s.mgmt.DeleteFreeConcurrencyLimit)

		// free 通道（ocfree）的模型清单：GET 看现状，POST 强制对齐上游。
		// 后台本来每 10 分钟自动刷一次，这两个接口是给运维当场验证用的。
		mgmt.GET("/free-models", s.handleFreeModelsStatus)
		mgmt.POST("/free-models/refresh", s.handleFreeModelsRefresh)

		mgmt.GET("/pool/status", s.mgmt.GetPoolStatus)
		mgmt.POST("/pool/kick", s.mgmt.PostPoolKick)
		mgmt.POST("/pool/reset-kicks", s.mgmt.PostPoolResetKicks)
		mgmt.POST("/pool/refresh", s.mgmt.PostPoolRefresh)
		mgmt.POST("/pool/health-check", s.mgmt.PostPoolHealth)


		// nebula 随机路由：渠道 / 规范模型 / 每渠道权重 / 别名规则 / 白名单。
		mgmt.GET("/nebula/state", s.mgmt.GetNebulaState)
		mgmt.PUT("/nebula/settings", s.mgmt.PutNebulaSettings)
		mgmt.PUT("/nebula/alias-rules", s.mgmt.PutNebulaAliasRules)
		mgmt.PUT("/nebula/unlimited", s.mgmt.PutNebulaUnlimited)
		mgmt.POST("/nebula/endpoints", s.mgmt.UpsertNebulaEndpoint)
		mgmt.DELETE("/nebula/endpoints", s.mgmt.DeleteNebulaEndpoint)
		mgmt.POST("/nebula/probe", s.mgmt.ProbeNebulaEndpoint)
		mgmt.POST("/nebula/discover", s.mgmt.DiscoverNebulaModels)
		mgmt.POST("/nebula/group", s.mgmt.GroupNebulaModels)
		mgmt.POST("/nebula/models", s.mgmt.UpsertNebulaModel)
		mgmt.DELETE("/nebula/models", s.mgmt.DeleteNebulaModel)
		mgmt.PUT("/nebula/routes", s.mgmt.PutNebulaRouteWeight)
		mgmt.PUT("/nebula/models/weight", s.mgmt.PutNebulaModelWeight)
		mgmt.DELETE("/nebula/routes", s.mgmt.DeleteNebulaRoute)
		mgmt.POST("/nebula/quota/reset", s.mgmt.ResetNebulaQuota)
		// 每人的开关与额度：门户设置页用当前会话的 Discord id 读写自己的那一条。
		mgmt.GET("/nebula/user", s.mgmt.GetNebulaUser)
		mgmt.PUT("/nebula/user", s.mgmt.PutNebulaUser)
		// 一键把所有已有门户账户打开：个人开关默认关，部署当天需要一次批量放行。
		mgmt.POST("/nebula/users/enable-all", s.mgmt.PostNebulaUsersEnableAll)

		mgmt.GET("/quota-bans", s.mgmt.GetQuotaBans)
		mgmt.GET("/cloudflare-worker-analytics", s.handleCloudflareWorkerAnalytics)

		mgmt.GET("/account-daily-quota", s.mgmt.GetAccountDailyQuota)
		mgmt.PUT("/account-daily-quota", s.mgmt.PutAccountDailyQuota)
		mgmt.PATCH("/account-daily-quota", s.mgmt.PatchAccountDailyQuota)
		mgmt.DELETE("/account-daily-quota", s.mgmt.DeleteAccountDailyQuota)
		mgmt.GET("/account-daily-quota/usage", s.handleAccountDailyQuotaUsage)

		// Cache refund (缓存返还): read the switch + today's refunded units,
		// flip the switch at runtime without a restart.
		mgmt.GET("/quota/cache-refund", s.mgmt.GetQuotaCacheRefund)
		mgmt.POST("/quota/cache-refund", s.mgmt.PostQuotaCacheRefund)

		mgmt.GET("/probes", s.handleProbes)
		mgmt.POST("/probes/reset", s.handleProbesReset)
		// Live per-account model-call activity: the gateway's retention card reads
		// it so a call made today shows up immediately instead of at the next sweep.
		mgmt.GET("/probe-retention-activity", s.GetProbeRetentionActivity)
		// Starts the quota calibration ticker once; it pairs observed upstream
		// quota drops with the tokens the credential served in between.
		s.startProbeCalibrationSampler()
		// Replays the usage ledger once, so the per-user profile shows the days
		// already on disk instead of waiting for observed days to accumulate.
		s.startProbeUserProfileBackfill()

		mgmt.GET("/game/status", s.handleGameStatus)
		mgmt.POST("/game/freeze", s.handleGameFreeze)
		mgmt.POST("/game/release", s.handleGameRelease)
		mgmt.POST("/game/settle", s.handleGameSettle)
		mgmt.GET("/game/leaderboard", s.handleGameLeaderboard)
		mgmt.GET("/game/drop-config", s.handleGameDropConfigGet)
		mgmt.POST("/game/drop-config", s.handleGameDropConfigSet)
		// Sea cash (海钞): the single game currency every wager is denominated
		// in, plus the quota exchange either way around.
		mgmt.GET("/sea/status", s.handleSeaStatus)
		mgmt.GET("/sea/history", s.handleSeaHistory)
		mgmt.POST("/sea/freeze", s.handleSeaFreeze)
		mgmt.POST("/sea/release", s.handleSeaRelease)
		// Maintenance void: the game gateway calls this whenever it (re)starts,
		// because its rooms live in memory and a restart voids every match that
		// was running. Releases the whole frozen pot in one call.
		mgmt.POST("/sea/release_all", s.handleSeaReleaseAll)
		mgmt.POST("/sea/settle", s.handleSeaSettle)
		mgmt.POST("/sea/apply", s.handleSeaApply)
		mgmt.POST("/sea/exchange", s.handleSeaExchange)
		mgmt.GET("/sea/leaderboard", s.handleSeaLeaderboard)

		mgmt.GET("/credential-breaker", s.mgmt.GetCredentialBreaker)
		mgmt.PUT("/credential-breaker", s.mgmt.PutCredentialBreaker)
		mgmt.GET("/pool-credential-limit", s.mgmt.GetPoolCredentialLimit)
		mgmt.PUT("/pool-credential-limit", s.mgmt.PutPoolCredentialLimit)
		mgmt.PATCH("/credential-breaker", s.mgmt.PatchCredentialBreaker)
		mgmt.DELETE("/credential-breaker", s.mgmt.DeleteCredentialBreaker)

		// Model gate ("convoy"): open/close is the button the panel exposes, and
		// the state is what the portal card renders. The handlers live on Server
		// (not on s.mgmt) because the convoy store sits in package api — same
		// arrangement as /account-daily-quota/usage above.
		mgmt.GET("/model-gate", s.handleModelGateGet)
		mgmt.PUT("/model-gate", s.handleModelGatePut)
		mgmt.PUT("/model-gate/config", s.handleModelGatePutConfig)
		// 临时授权通道（推车开放期间给未注册访客发 key）。签发是 POST，
		// 统一销毁是 DELETE —— 语义上"删掉这一组临时凭据"比再塞一个 action 清楚。
		mgmt.POST("/model-gate/temp-key", s.handleModelGateIssueTempKey)
		mgmt.DELETE("/model-gate/temp-keys", s.handleModelGateRevokeTempKeys)

		mgmt.GET("/account-rate-limits", s.mgmt.GetAccountRateLimits)
		mgmt.PUT("/account-rate-limits", s.mgmt.PutAccountRateLimits)
		mgmt.PATCH("/account-rate-limits", s.mgmt.PatchAccountRateLimits)
		mgmt.DELETE("/account-rate-limits", s.mgmt.DeleteAccountRateLimits)

		mgmt.GET("/discord/accounts", s.mgmt.GetDiscordAccounts)
		mgmt.GET("/discord/credentials", s.mgmt.GetDiscordCredentials)
		mgmt.POST("/discord/credentials/bind", s.mgmt.PostDiscordBindCredential)
		mgmt.POST("/discord/credentials/unbind", s.mgmt.PostDiscordUnbindCredential)
		mgmt.POST("/discord/purge-legacy", s.mgmt.PostDiscordPurgeLegacy)
		mgmt.POST("/discord/purge-unused", s.mgmt.PostDiscordPurgeUnused)
		mgmt.GET("/discord/retention", s.mgmt.GetDiscordRetention)

		mgmt.GET("/regcodes", s.mgmt.GetRegcodes)
		mgmt.POST("/regcodes/generate", s.mgmt.PostRegcodesGenerate)
		mgmt.POST("/regcodes/revoke", s.mgmt.PostRegcodesRevoke)
		mgmt.POST("/regcodes/delete", s.mgmt.PostRegcodesDelete)
		mgmt.POST("/regcodes/enabled", s.mgmt.PostRegcodesEnabled)

		// Reset codes (重置额度机会) are a separate code family with their own
		// registry, ledger and history, independent of the registration codes
		// above. Redeeming one zeroes the account's used-quota for today.
		mgmt.GET("/resetcodes", s.mgmt.GetResetcodes)
		mgmt.POST("/resetcodes/generate", s.mgmt.PostResetcodesGenerate)
		mgmt.POST("/resetcodes/revoke", s.mgmt.PostResetcodesRevoke)
		mgmt.POST("/resetcodes/delete", s.mgmt.PostResetcodesDelete)
		mgmt.GET("/resetcodes/history", s.mgmt.GetResetcodesHistory)
		mgmt.POST("/resetcodes/redeem", s.mgmt.PostResetcodesRedeem)

		mgmt.GET("/honeypot", s.mgmt.GetHoneypot)
		mgmt.POST("/honeypot/enabled", s.mgmt.PostHoneypotEnabled)
		mgmt.POST("/honeypot/unban", s.mgmt.PostHoneypotUnban)

		mgmt.POST("/api-call", s.mgmt.APICall)

		mgmt.GET("/quota-exceeded/switch-project", s.mgmt.GetSwitchProject)
		mgmt.PUT("/quota-exceeded/switch-project", s.mgmt.PutSwitchProject)
		mgmt.PATCH("/quota-exceeded/switch-project", s.mgmt.PutSwitchProject)

		mgmt.GET("/quota-exceeded/switch-preview-model", s.mgmt.GetSwitchPreviewModel)
		mgmt.PUT("/quota-exceeded/switch-preview-model", s.mgmt.PutSwitchPreviewModel)
		mgmt.PATCH("/quota-exceeded/switch-preview-model", s.mgmt.PutSwitchPreviewModel)
		mgmt.POST("/reset-quota", s.mgmt.ResetQuota)

		mgmt.GET("/api-keys", s.mgmt.GetAPIKeys)
		mgmt.PUT("/api-keys", s.mgmt.PutAPIKeys)
		mgmt.PATCH("/api-keys", s.mgmt.PatchAPIKeys)
		mgmt.DELETE("/api-keys", s.mgmt.DeleteAPIKeys)
		mgmt.GET("/api-key-breaker-exempt", s.mgmt.GetAPIKeyBreakerExempt)
		mgmt.PUT("/api-key-breaker-exempt", s.mgmt.PutAPIKeyBreakerExempt)
		mgmt.PATCH("/api-key-breaker-exempt", s.mgmt.PatchAPIKeyBreakerExempt)
		mgmt.DELETE("/api-key-breaker-exempt", s.mgmt.DeleteAPIKeyBreakerExempt)
		mgmt.GET("/api-key-usage", s.mgmt.GetAPIKeyUsage)
		mgmt.GET("/usage-queue", s.mgmt.GetUsageQueue)

		mgmt.GET("/gemini-api-key", s.mgmt.GetGeminiKeys)
		mgmt.PUT("/gemini-api-key", s.mgmt.PutGeminiKeys)
		mgmt.PATCH("/gemini-api-key", s.mgmt.PatchGeminiKey)
		mgmt.DELETE("/gemini-api-key", s.mgmt.DeleteGeminiKey)

		mgmt.GET("/interactions-api-key", s.mgmt.GetInteractionsKeys)
		mgmt.PUT("/interactions-api-key", s.mgmt.PutInteractionsKeys)
		mgmt.PATCH("/interactions-api-key", s.mgmt.PatchInteractionsKey)
		mgmt.DELETE("/interactions-api-key", s.mgmt.DeleteInteractionsKey)

		mgmt.GET("/logs", s.mgmt.GetLogs)
		mgmt.DELETE("/logs", s.mgmt.DeleteLogs)
		mgmt.GET("/request-error-logs", s.mgmt.GetRequestErrorLogs)
		mgmt.GET("/request-error-logs/:name", s.mgmt.DownloadRequestErrorLog)
		mgmt.GET("/request-log-by-id/:id", s.mgmt.GetRequestLogByID)
		mgmt.GET("/request-log", s.mgmt.GetRequestLog)
		mgmt.PUT("/request-log", s.mgmt.PutRequestLog)
		mgmt.PATCH("/request-log", s.mgmt.PutRequestLog)
		mgmt.GET("/ws-auth", s.mgmt.GetWebsocketAuth)
		mgmt.PUT("/ws-auth", s.mgmt.PutWebsocketAuth)
		mgmt.PATCH("/ws-auth", s.mgmt.PutWebsocketAuth)

		mgmt.GET("/request-retry", s.mgmt.GetRequestRetry)
		mgmt.PUT("/request-retry", s.mgmt.PutRequestRetry)
		mgmt.PATCH("/request-retry", s.mgmt.PutRequestRetry)
		mgmt.GET("/max-retry-credentials", s.mgmt.GetMaxRetryCredentials)
		mgmt.PUT("/max-retry-credentials", s.mgmt.PutMaxRetryCredentials)
		mgmt.PATCH("/max-retry-credentials", s.mgmt.PutMaxRetryCredentials)
		mgmt.GET("/max-retry-interval", s.mgmt.GetMaxRetryInterval)
		mgmt.PUT("/max-retry-interval", s.mgmt.PutMaxRetryInterval)
		mgmt.PATCH("/max-retry-interval", s.mgmt.PutMaxRetryInterval)

		mgmt.GET("/force-model-prefix", s.mgmt.GetForceModelPrefix)
		mgmt.PUT("/force-model-prefix", s.mgmt.PutForceModelPrefix)
		mgmt.PATCH("/force-model-prefix", s.mgmt.PutForceModelPrefix)

		mgmt.GET("/routing/strategy", s.mgmt.GetRoutingStrategy)
		mgmt.PUT("/routing/strategy", s.mgmt.PutRoutingStrategy)
		mgmt.PATCH("/routing/strategy", s.mgmt.PutRoutingStrategy)

		mgmt.GET("/claude-api-key", s.mgmt.GetClaudeKeys)
		mgmt.PUT("/claude-api-key", s.mgmt.PutClaudeKeys)
		mgmt.PATCH("/claude-api-key", s.mgmt.PatchClaudeKey)
		mgmt.DELETE("/claude-api-key", s.mgmt.DeleteClaudeKey)

		mgmt.GET("/codex-api-key", s.mgmt.GetCodexKeys)
		mgmt.PUT("/codex-api-key", s.mgmt.PutCodexKeys)
		mgmt.PATCH("/codex-api-key", s.mgmt.PatchCodexKey)
		mgmt.DELETE("/codex-api-key", s.mgmt.DeleteCodexKey)

		mgmt.GET("/xai-api-key", s.mgmt.GetXAIKeys)
		mgmt.PUT("/xai-api-key", s.mgmt.PutXAIKeys)
		mgmt.PATCH("/xai-api-key", s.mgmt.PatchXAIKey)
		mgmt.DELETE("/xai-api-key", s.mgmt.DeleteXAIKey)

		mgmt.GET("/openai-compatibility", s.mgmt.GetOpenAICompat)
		mgmt.PUT("/openai-compatibility", s.mgmt.PutOpenAICompat)
		mgmt.PATCH("/openai-compatibility", s.mgmt.PatchOpenAICompat)
		mgmt.DELETE("/openai-compatibility", s.mgmt.DeleteOpenAICompat)
		// 单条增删：只重写 config.yaml 里那一条，不重排整份文件，也不重建
		// 上游客户端。门户每上传一份凭证就会调一次，整份重写在 1 核机上
		// 要 899 ms（实测），放量时这是排队的主因。
		mgmt.PUT("/openai-compatibility/item", s.mgmt.PutOpenAICompatItem)
		mgmt.DELETE("/openai-compatibility/item", s.mgmt.DeleteOpenAICompatItem)

		mgmt.GET("/vertex-api-key", s.mgmt.GetVertexCompatKeys)
		mgmt.PUT("/vertex-api-key", s.mgmt.PutVertexCompatKeys)
		mgmt.PATCH("/vertex-api-key", s.mgmt.PatchVertexCompatKey)
		mgmt.DELETE("/vertex-api-key", s.mgmt.DeleteVertexCompatKey)

		mgmt.GET("/oauth-excluded-models", s.mgmt.GetOAuthExcludedModels)
		mgmt.PUT("/oauth-excluded-models", s.mgmt.PutOAuthExcludedModels)
		mgmt.PATCH("/oauth-excluded-models", s.mgmt.PatchOAuthExcludedModels)
		mgmt.DELETE("/oauth-excluded-models", s.mgmt.DeleteOAuthExcludedModels)

		mgmt.GET("/oauth-model-alias", s.mgmt.GetOAuthModelAlias)
		mgmt.PUT("/oauth-model-alias", s.mgmt.PutOAuthModelAlias)
		mgmt.PATCH("/oauth-model-alias", s.mgmt.PatchOAuthModelAlias)
		mgmt.DELETE("/oauth-model-alias", s.mgmt.DeleteOAuthModelAlias)

		mgmt.GET("/oauth-request-scoped-errors", s.mgmt.GetOAuthRequestScopedErrors)
		mgmt.PUT("/oauth-request-scoped-errors", s.mgmt.PutOAuthRequestScopedErrors)
		mgmt.PATCH("/oauth-request-scoped-errors", s.mgmt.PatchOAuthRequestScopedErrors)
		mgmt.DELETE("/oauth-request-scoped-errors", s.mgmt.DeleteOAuthRequestScopedErrors)

		mgmt.GET("/auth-files", s.mgmt.ListAuthFiles)
		mgmt.GET("/auth-files/models", s.mgmt.GetAuthFileModels)
		mgmt.GET("/model-definitions/:channel", s.mgmt.GetStaticModelDefinitions)
		mgmt.GET("/auth-files/download", s.mgmt.DownloadAuthFile)
		mgmt.POST("/auth-files", s.mgmt.UploadAuthFile)
		mgmt.DELETE("/auth-files", s.mgmt.DeleteAuthFile)
		mgmt.PATCH("/auth-files/status", s.mgmt.PatchAuthFileStatus)
		mgmt.PATCH("/auth-files/fields", s.mgmt.PatchAuthFileFields)
		mgmt.POST("/vertex/import", s.mgmt.ImportVertexCredential)

		mgmt.GET("/anthropic-auth-url", s.mgmt.RequestAnthropicToken)
		mgmt.GET("/codex-auth-url", s.mgmt.RequestCodexToken)
		mgmt.GET("/antigravity-auth-url", s.mgmt.RequestAntigravityToken)
		mgmt.GET("/antigravity-oauth-result", s.mgmt.AntigravityOAuthResult)
		mgmt.GET("/kimi-auth-url", s.mgmt.RequestKimiToken)
		mgmt.GET("/xai-auth-url", s.mgmt.RequestXAIToken)
		mgmt.GET("/get-auth-status", s.mgmt.GetAuthStatus)
		mgmt.DELETE("/oauth-session", s.mgmt.CancelAuthSession)
	}
}

func (s *Server) managementAvailabilityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.managementAvailable(c) {
			return
		}
		c.Next()
	}
}

func (s *Server) managementAvailable(c *gin.Context) bool {
	if s == nil || s.cfg == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	if s.cfg.Home.Enabled {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	if !s.managementRoutesEnabled.Load() {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	return true
}

func (s *Server) refreshPluginManagementRoutes() {
	if s == nil || s.pluginHost == nil || s.engine == nil {
		return
	}
	s.pluginHost.RegisterManagementRoutes(context.Background(), s.registeredManagementRouteKeys())
}

// RefreshPluginManagementRoutes rebuilds plugin-owned Management API routes.
func (s *Server) RefreshPluginManagementRoutes() {
	s.refreshPluginManagementRoutes()
}

func (s *Server) registeredManagementRouteKeys() map[string]struct{} {
	out := make(map[string]struct{})
	if s == nil || s.engine == nil {
		return out
	}
	for _, route := range s.engine.Routes() {
		if strings.HasPrefix(route.Path, "/v0/management/") || route.Path == "/v0/management" {
			out[strings.ToUpper(strings.TrimSpace(route.Method))+" "+route.Path] = struct{}{}
		}
	}
	return out
}

func (s *Server) pluginManagementNoRoute(c *gin.Context) {
	if s == nil || c == nil || c.Request == nil || c.Request.URL == nil {
		if c != nil {
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}
	path := c.Request.URL.Path
	if strings.HasPrefix(path, "/v0/resource/plugins/") {
		s.pluginResourceNoRoute(c)
		return
	}
	if path != "/v0/management" && !strings.HasPrefix(path, "/v0/management/") {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if s.pluginHost == nil || s.mgmt == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if !s.managementAvailable(c) {
		return
	}
	s.mgmt.Middleware()(c)
	if c.IsAborted() {
		return
	}
	if s.mgmt.ServePluginAuthURL(c) {
		c.Abort()
		return
	}
	if s.pluginHost.ServeManagementHTTP(c.Writer, c.Request) {
		c.Abort()
		return
	}
	c.AbortWithStatus(http.StatusNotFound)
}

func (s *Server) pluginResourceNoRoute(c *gin.Context) {
	if s == nil || c == nil || c.Request == nil || c.Request.URL == nil {
		if c != nil {
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}
	if s.cfg == nil || s.cfg.Home.Enabled || s.pluginHost == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if s.pluginHost.ServeResourceHTTP(c.Writer, c.Request) {
		c.Abort()
		return
	}
	c.AbortWithStatus(http.StatusNotFound)
}

func (s *Server) serveManagementControlPanel(c *gin.Context) {
	cfg := s.cfg
	if cfg == nil || cfg.Home.Enabled || cfg.RemoteManagement.DisableControlPanel {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	filePath := managementasset.FilePath(s.configFilePath)
	if strings.TrimSpace(filePath) == "" {
		// The asset path is derived from the config file path. When that resolves
		// to nothing the panel 404s without leaving a single log line, which is
		// indistinguishable from a missing asset and sends the search in the
		// wrong direction. Name the actual cause instead.
		log.Warn("management control panel unavailable: cannot resolve management asset path (empty config file path)")
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	if _, err := os.Stat(filePath); err != nil {
		if os.IsNotExist(err) {
			// Synchronously ensure management.html is available with a detached context.
			// Control panel bootstrap should not be canceled by client disconnects.
			if !managementasset.EnsureLatestManagementHTML(context.Background(), managementasset.StaticDir(s.configFilePath), cfg.ProxyURL, cfg.RemoteManagement.PanelGitHubRepository) {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
		} else {
			log.WithError(err).Error("failed to stat management control panel asset")
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
	}

	c.File(filePath)
}
