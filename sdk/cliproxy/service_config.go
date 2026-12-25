package cliproxy

import (
	"context"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	log "github.com/sirupsen/logrus"
)

func (s *Service) applyConfigUpdate(newCfg *config.Config) {
	s.applyConfigUpdateWithAuthSynthesis(context.Background(), newCfg, true)
}

func (s *Service) applyWatcherConfigUpdate(newCfg *config.Config) {
	s.applyConfigUpdateWithAuthSynthesis(context.Background(), newCfg, false)
}

type configCommit struct {
	cfg      *config.Config
	sequence uint64
}

type routingRuntimeState struct {
	strategy                   string
	sessionAffinity            bool
	sessionAffinityTTL         time.Duration
	sessionAffinityPersistPath string
	sessionMaxPerCredential    int
}

// defaultSessionMaxPerCredential caps how many live conversations one credential
// may hold. Antigravity starts evicting older conversations above roughly three or
// four, so four is the highest value that stays under the observed limit.
const defaultSessionMaxPerCredential = 4

func normalizedRoutingRuntimeState(cfg *config.Config) routingRuntimeState {
	state := routingRuntimeState{
		strategy:                "round-robin",
		sessionAffinityTTL:      time.Hour,
		sessionMaxPerCredential: defaultSessionMaxPerCredential,
	}
	if cfg == nil {
		return state
	}

	switch strings.ToLower(strings.TrimSpace(cfg.Routing.Strategy)) {
	case "weighted-round-robin", "weightedroundrobin", "wrr":
		state.strategy = "weighted-round-robin"
	case "fill-first", "fillfirst", "ff":
		state.strategy = "fill-first"
	}
	state.sessionAffinity = cfg.Routing.SessionAffinity
	if ttl := strings.TrimSpace(cfg.Routing.SessionAffinityTTL); ttl != "" {
		if parsed, errParse := time.ParseDuration(ttl); errParse == nil && parsed > 0 {
			state.sessionAffinityTTL = parsed
		}
	}
	// An empty path keeps the legacy in-memory binding table.
	state.sessionAffinityPersistPath = strings.TrimSpace(cfg.Routing.SessionAffinityPersistPath)
	if cfg.Routing.SessionMaxPerCredential != nil {
		limit := *cfg.Routing.SessionMaxPerCredential
		if limit < 0 {
			limit = 0
		}
		state.sessionMaxPerCredential = limit
	}
	return state
}

// newRoutingSelector builds the load-balancing selector for the configured
// strategy. Session affinity is NOT wrapped around it anymore: the credential
// scheduler owns the session binding, because the scheduler is the routing path
// for built-in selection and a selector-level binding table would never be
// consulted there. The scheduler applies the same session-affinity settings
// through SetSchedulerSessionAffinity, next to the quota floor and quota weights,
// so one decision sees stickiness, family quota and availability together.
func newRoutingSelector(state routingRuntimeState) coreauth.Selector {
	switch state.strategy {
	case "weighted-round-robin":
		return &coreauth.WeightedRoundRobinSelector{}
	case "fill-first":
		return &coreauth.FillFirstSelector{}
	default:
		return &coreauth.RoundRobinSelector{}
	}
}

func (s *Service) applyConfigUpdateWithAuthSynthesis(ctx context.Context, newCfg *config.Config, synthesizeConfigAuths bool) bool {
	commit := s.commitConfigUpdate(newCfg)
	if commit.cfg == nil {
		return false
	}
	return s.applyConfigRuntime(ctx, commit, synthesizeConfigAuths)
}

// commitConfigUpdate applies only in-memory configuration state. Runtime work that
// may block on plugins, models, storage, or networking is deliberately deferred.
func (s *Service) commitConfigUpdate(newCfg *config.Config) configCommit {
	if s == nil {
		return configCommit{}
	}

	s.configUpdateMu.Lock()
	defer s.configUpdateMu.Unlock()

	if newCfg == nil {
		s.cfgMu.RLock()
		newCfg = s.cfg
		s.cfgMu.RUnlock()
	}
	if newCfg == nil {
		return configCommit{}
	}
	if errValidate := newCfg.ValidateCredentialWeights(); errValidate != nil {
		log.WithError(errValidate).Warn("rejected config update with invalid credential weights")
		return configCommit{}
	}

	s.cfgMu.Lock()
	s.cfg = newCfg
	s.cfgMu.Unlock()
	s.configSequence++
	return configCommit{cfg: newCfg, sequence: s.configSequence}
}

func (s *Service) configCommitCurrent(commit configCommit) bool {
	if s == nil || commit.sequence == 0 {
		return false
	}
	s.configUpdateMu.Lock()
	current := s.configSequence == commit.sequence
	s.configUpdateMu.Unlock()
	return current
}

func (s *Service) applyConfigRuntime(ctx context.Context, commit configCommit, synthesizeConfigAuths bool) bool {
	cfg := commit.cfg
	if s == nil || cfg == nil {
		return false
	}
	s.configRuntimeMu.Lock()
	defer s.configRuntimeMu.Unlock()
	if !s.configCommitCurrent(commit) {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}

	if !s.applyManagerConfig(ctx, commit) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	if !s.applyPprofConfigContext(ctx, cfg) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	if !s.updateServerClientsContext(ctx, cfg) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}

	registrationCtx := coreauth.WithSkipPersist(ctx)
	s.syncPluginRuntimeConfigForConfig(registrationCtx, cfg)
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	var auths []*coreauth.Auth
	if s.coreManager != nil {
		auths = s.coreManager.List()
	}
	s.registerAvailableExecutors(registrationCtx, executorRegistrationOptions{
		includeBaseline:   cfg.Home.Enabled,
		forceReplaceAuths: true,
		auths:             auths,
	})
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	if synthesizeConfigAuths {
		s.registerConfigAPIKeyAuths(registrationCtx, cfg)
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	// Runtime config updates (management API writes, file watcher reloads) run
	// with synthesizeConfigAuths=false so that every configured API key is not
	// re-synthesised on each edit. That also skipped openai-compatibility
	// providers: a provider created at runtime landed in the config, counted in
	// the client list, and still answered 400 "unknown provider for model"
	// because its model ids were never registered. Register just these — a
	// handful of entries — so a portal-created credential is routable without
	// restarting the process.
	s.syncOpenAICompatProviderModels(registrationCtx, cfg)
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	// Registering the model ids is only half of it: without an auth the router
	// answers "auth_not_found: no auth available". Startup covers this through
	// registerConfigAPIKeyAuths; runtime updates skipped it, so a provider added
	// from the management API stayed unusable until restart.
	if !synthesizeConfigAuths {
		s.ensureMissingOpenAICompatAuths(registrationCtx, cfg)
		if errContext := ctx.Err(); errContext != nil {
			return false
		}
	}
	if s.coreManager != nil && !cfg.Home.Enabled && cfg.SaveCooldownStatus {
		if errRestoreCooldown := s.coreManager.RestoreCooldownStates(registrationCtx); errRestoreCooldown != nil && ctx.Err() == nil {
			log.Warnf("failed to restore cooldown state after config update: %v", errRestoreCooldown)
		}
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	s.syncPluginModelRuntime(registrationCtx)
	return ctx.Err() == nil
}

func (s *Service) applyManagerConfig(ctx context.Context, commit configCommit) bool {
	if s == nil || s.coreManager == nil || commit.cfg == nil {
		return s != nil && commit.cfg != nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	routingState := normalizedRoutingRuntimeState(commit.cfg)
	if s.appliedRoutingState == nil || *s.appliedRoutingState != routingState {
		s.coreManager.SetSelector(newRoutingSelector(routingState))
		s.coreManager.SetSchedulerSessionAffinity(routingState.sessionAffinity, routingState.sessionAffinityTTL, routingState.sessionAffinityPersistPath)
		s.coreManager.SetSchedulerSessionLimit(routingState.sessionMaxPerCredential)
		s.appliedRoutingState = &routingState
	}
	s.applyRetryConfig(commit.cfg)
	store := s.resolveCooldownStateStore(commit.cfg)
	if !s.coreManager.ApplyConfigWithCooldownStateStore(ctx, commit.cfg, store) {
		return false
	}
	s.coreManager.SetOAuthModelAlias(commit.cfg.OAuthModelAlias)
	return true
}

func (s *Service) updateServerClientsContext(ctx context.Context, cfg *config.Config) bool {
	if s == nil || cfg == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	if s.updateServerClientsContextFn != nil {
		return s.updateServerClientsContextFn(ctx, cfg)
	}
	if s.server == nil {
		return true
	}
	return s.server.UpdateClientsContext(ctx, cfg)
}

func (s *Service) reloadConfigFromWatcher() bool {
	if s == nil || s.watcher == nil {
		return false
	}
	return s.watcher.ReloadConfigIfChanged()
}

func (s *Service) registerConfigAPIKeyAuths(ctx context.Context, cfg *config.Config) {
	s.registerConfigAPIKeyAuthsFiltered(ctx, cfg, nil)
}

// applyOpenAICompatIncremental 只把 openai-compatibility 的变更应用到运行时。
//
// 全量 reload 的顺序是「重新读一遍配置文件 → 重建所有上游客户端」。对「又多了
// 一条 provider」这种变更，前一半是纯浪费（配置已经在 snapshot 里了），后一半
// 会为 800 多份无关凭证重建客户端。这里只做全量 reload 里真正跟 compat 有关的
// 两步，和它做的事完全一样：
//
//	syncOpenAICompatProviderModels —— 注册/更新模型 id，顺带清掉已经删掉的 provider
//	ensureMissingOpenAICompatAuths —— 给还没有 auth 的 provider 合成凭证
//
// 两步都是幂等的，并且都只看「当前配置」和「当前运行时」的差集，所以重复调用
// 不会产生重复条目。
func (s *Service) applyOpenAICompatIncremental(ctx context.Context, cfg *config.Config, names []string) {
	if s == nil || cfg == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	registrationCtx := coreauth.WithSkipPersist(ctx)

	// 单条写入不走大 reload，所以运行时那张「从配置推导」的表还停在写入之前。
	// 其中 api-key 模型别名表（alias → 上游模型名）是兼容渠道把请求真正发出去
	// 时用的：缺了新渠道那几行，网关会把门户别名原样当模型名发给上游。2026-11-29
	// 实测：新绑定的 windfarbet 渠道第一次调用被上游回 403
	// key_model_access_denied（"The requested model 'wf-…' is not available…"），
	// 要等下一次整份 reload 才恢复。先换快照，后面 RefreshAPIKeyModelAlias
	// 读到的就是这份新配置。
	if s.coreManager != nil {
		s.coreManager.SetConfigSnapshot(cfg)
	}

	// 模型注册表全量对齐：syncOpenAICompatProviderModels 会重建每一条 compat
	// provider 的模型 id，顺带把已经从配置里删掉的 provider 的模型摘掉。
	// 它只遍历配置、不碰 core manager，是整个增量路径里最便宜的一段。
	s.syncOpenAICompatProviderModels(registrationCtx, cfg)
	if registrationCtx.Err() != nil {
		return
	}

	only := make(map[string]struct{}, len(names))
	for _, name := range names {
		if key := util.OpenAICompatibleProviderKey(strings.TrimSpace(name)); key != "" {
			only[key] = struct{}{}
		}
	}
	if len(only) == 0 {
		return
	}
	// 强制为这几条 provider 重新注册 auth —— 不走 ensureMissingOpenAICompatAuths。
	//
	// 那个函数只处理「完全没有 auth 的 provider」，而运行时新增的 provider 恰恰
	// 已经有 auth 了（只是它的 supportedModelSet 还是模型注册之前算出来的那一份），
	// 于是被跳过，请求稳定报 503
	//
	//	auth_not_found: no auth available (providers=openai-compatible-XXXX, model=YYYY)
	//
	// 2026-10-25 实测：模型注册成功、写入耗时正常，但凭证一条都调不通。
	// registerConfigAPIKeyAuthsFiltered 干的是同一件事但不过滤已有 auth：
	// 它合成 → prepareCoreAuthForModelRegistration → 注册模型并 RefreshSchedulerEntry
	// 重建 supportedModelSet，两条路径在这里合流。
	s.registerConfigAPIKeyAuthsFiltered(registrationCtx, cfg, only)
}

// registerConfigAPIKeyAuthsFiltered is registerConfigAPIKeyAuths limited to the
// providers named in only (nil means every configured provider). It exists so a
// provider added at runtime can get its credential registered without
// re-synthesising every API key in the config.
func (s *Service) registerConfigAPIKeyAuthsFiltered(ctx context.Context, cfg *config.Config, only map[string]struct{}) {
	if s == nil || s.coreManager == nil || cfg == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	configSynth := synthesizer.NewConfigSynthesizer()
	auths, errSynthesize := configSynth.Synthesize(&synthesizer.SynthesisContext{
		Config:      cfg,
		Now:         time.Now(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if errSynthesize != nil {
		log.Warnf("failed to synthesize config API key auths: %v", errSynthesize)
		return
	}

	registrationCtx := coreauth.WithDeferredAPIKeyModelAliasRebuild(ctx)
	tasks := make([]modelRegistrationTask, 0, len(auths))
	needsAliasRebuild := false
	for _, auth := range auths {
		if !coreauth.IsConfigAPIKeyAuth(auth) {
			continue
		}
		if only != nil {
			if _, wanted := only[auth.Provider]; !wanted {
				continue
			}
		}
		prepared := s.prepareCoreAuthForModelRegistration(registrationCtx, auth)
		if prepared == nil {
			continue
		}
		needsAliasRebuild = true
		authForRegistration := prepared
		tasks = append(tasks, modelRegistrationTask{
			phase:    modelRegistrationPhaseConfigAPIKey,
			category: modelRegistrationCategory(authForRegistration),
			run: func(compatCache *openAICompatibilityRegistrationCache) {
				s.completeModelRegistrationForAuthWithCache(registrationCtx, authForRegistration, compatCache)
			},
		})
	}
	if needsAliasRebuild {
		s.coreManager.RefreshAPIKeyModelAlias()
	}
	// 传入 cfg：compat 模型必须按这份配置解析，不能读 s.cfg（它只在大 reload
	// 时被替换，可能比这次写入落后一到几版）。
	s.runModelRegistrationTasksWithConfig(registrationCtx, tasks, cfg)
}

// ensureMissingOpenAICompatAuths registers the credential of every
// openai-compatibility provider that has none yet.
//
// Runtime config updates skip auth synthesis (synthesizeConfigAuths=false), which
// leaves a provider created through the management API with its model ids in the
// registry but no auth to route to. Requests then fail with
// "auth_not_found: no auth available" until the process restarts. The Discord
// portal creates one provider per uploaded AIS credential, so this has to be
// handled at runtime.
func (s *Service) ensureMissingOpenAICompatAuths(ctx context.Context, cfg *config.Config) {
	if s == nil || s.coreManager == nil || cfg == nil || len(cfg.OpenAICompatibility) == 0 {
		return
	}
	have := make(map[string]struct{})
	for _, auth := range s.coreManager.List() {
		if auth == nil {
			continue
		}
		have[auth.Provider] = struct{}{}
	}
	missing := make(map[string]struct{})
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		name := strings.TrimSpace(compat.Name)
		if name == "" {
			continue
		}
		providerKey := util.OpenAICompatibleProviderKey(name)
		if _, ok := have[providerKey]; ok {
			continue
		}
		missing[providerKey] = struct{}{}
	}
	if len(missing) == 0 {
		return
	}
	log.Infof("registering %d openai-compatibility provider(s) added at runtime", len(missing))
	s.registerConfigAPIKeyAuthsFiltered(ctx, cfg, missing)
}

func forceHomeRuntimeConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	cfg.APIKeys = nil
	cfg.UsageStatisticsEnabled = true
	cfg.DisableCooling = true
	cfg.SaveCooldownStatus = false
	cfg.WebsocketAuth = false
	cfg.RemoteManagement.AllowRemote = false
	cfg.RemoteManagement.DisableControlPanel = true
	cfg.Plugins.StoreAuth = nil
}
