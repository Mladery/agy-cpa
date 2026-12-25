package nebula

// Admin surface: plain functions that answer (status, payload) so both the
// management panel and the portal settings page can render and edit the pool
// without talking to the data plane.

import (
	"context"
	"strings"
	"time"
)

// EndpointView is one channel as the panel shows it. The key is masked: the
// panel never needs to read it back, only to know which one is set.
type EndpointView struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	BaseURL      string            `json:"base_url"`
	APIKeyMasked string            `json:"api_key_masked"`
	HasKey       bool              `json:"has_key"`
	KeyCount     int               `json:"key_count,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	// Wire is "chat" or "responses". Several free gateways answer
	// chat_completions_disabled, so this is a per-channel fact.
	Wire string `json:"wire"`
	// Client is the coding-client identity sent upstream; "off" means none.
	Client string `json:"client"`
	// RPM / MaxConcurrency are the configured caps (0 = unlimited) and the
	// live counters behind them.
	RPM            int        `json:"rpm"`
	MaxConcurrency int        `json:"max_concurrency"`
	Used           int        `json:"rpm_used"`
	Inflight       int        `json:"inflight"`
	Enabled        bool       `json:"enabled"`
	CreatedAt      int64      `json:"created_at"`
	Models         []string   `json:"models"`
	Health         HealthView `json:"health"`
}

// RouteView is one channel's membership in a canonical model.
type RouteView struct {
	EndpointID   string `json:"endpoint_id"`
	EndpointName string `json:"endpoint_name"`
	Upstream     string `json:"upstream"`
	Weight       int    `json:"weight"`
	Enabled      bool   `json:"enabled"`
	Live         bool   `json:"live"`
	Cooldown     int    `json:"cooldown"`
}

// ModelView is one canonical model plus its routing table, which is what the
// panel edits.
type ModelView struct {
	ID      string `json:"id"`
	Public  string `json:"public"`
	Enabled bool   `json:"enabled"`
	Note    string `json:"note,omitempty"`
	// Weight is the sum of the live route weights (what "how much traffic this
	// model can take" means). PickWeight is its chance in the all-model draw.
	Weight     int         `json:"weight"`
	PickWeight int         `json:"pick_weight"`
	Live       bool        `json:"live"`
	Routes     []RouteView `json:"routes"`
	CreatedAt  int64       `json:"created_at"`
}

// AdminState is the whole page in one call.
func AdminState() map[string]any {
	channels := LoadEndpoints()
	byID := make(map[string]Endpoint, len(channels))
	views := make([]EndpointView, 0, len(channels))
	liveChannels := 0
	for _, e := range channels {
		byID[e.ID] = e
		st := statsOf(e, time.Now())
		views = append(views, EndpointView{
			ID:             e.ID,
			Name:           e.Name,
			BaseURL:        e.BaseURL,
			APIKeyMasked:   maskKey(primaryKey(e)),
			HasKey:         len(effectiveKeys(e)) > 0,
			KeyCount:       len(effectiveKeys(e)),
			Headers:        e.Headers,
			Wire:           e.Wire(),
			Client:         identityFor(e.Client).Key,
			RPM:            e.RPM,
			MaxConcurrency: e.MaxConcurrency,
			Used:           st.Used,
			Inflight:       st.Inflight,
			Enabled:        e.Enabled,
			CreatedAt:      e.CreatedAt,
			Health:         healthView(e.ID),
		})
		if e.Enabled {
			liveChannels++
		}
	}
	// A channel's model list is not stored on the channel (routes live on the
	// model), so it is derived here: the panel shows what a channel actually
	// feeds.
	feeds := map[string][]string{}
	models := LoadModels()
	mviews := make([]ModelView, 0, len(models))
	liveModels := 0
	for _, m := range models {
		v := ModelView{
			ID:         m.ID,
			Public:     ModelPrefix + m.ID,
			Enabled:    m.Enabled,
			Note:       m.Note,
			PickWeight: m.Weight,
			CreatedAt:  m.CreatedAt,
			Routes:     make([]RouteView, 0, len(m.Routes)),
		}
		anyLive := false
		for _, r := range m.Routes {
			ep, ok := byID[r.EndpointID]
			name := r.EndpointID
			channelLive := ok && ep.Enabled
			if ok {
				name = ep.Name
				feeds[ep.ID] = appendUnique(feeds[ep.ID], r.Upstream)
			}
			live := m.Enabled && routeLive(r) && channelLive
			if live {
				anyLive = true
				v.Weight += r.Weight
			}
			v.Routes = append(v.Routes, RouteView{
				EndpointID:   r.EndpointID,
				EndpointName: name,
				Upstream:     r.Upstream,
				Weight:       r.Weight,
				Enabled:      r.Enabled,
				Live:         live,
				Cooldown:     int(health.cooling(r.EndpointID).Seconds()),
			})
		}
		if anyLive {
			liveModels++
		}
		v.Live = anyLive
		mviews = append(mviews, v)
	}
	for i := range views {
		list := feeds[views[i].ID]
		sortModelsByID(list)
		if list == nil {
			list = []string{}
		}
		views[i].Models = list
	}

	s := loadSettings()
	return map[string]any{
		"settings": SettingsView{
			Enabled:       s.Enabled,
			ModeModel:     s.Enabled && s.HasMode(ModeModel),
			ModeAllModel:  s.Enabled && s.HasMode(ModeAllModel),
			DailyLimit:    s.DailyLimit,
			AliasPrefixes: s.AliasPrefixes,
			ProxyURL:      s.ProxyURL,
			Unlimited:     s.Unlimited,
			Home:          Home(),
			Now:           time.Now().Format("2006-01-02 15:04:05"),
		},
		"quota":       QuotaFor(""),
		"users":       UserCount(),
		"endpoints":   views,
		"models":      mviews,
		"clients":     ClientIdentities(),
		"exposed":     Catalogue(),
		"live":        liveChannels,
		"live_models": liveModels,
		"retry_after": RetryAfterHint(),
	}
}

// AdminSettings writes the switch and the package size.
func AdminSettings(enabled bool, dailyLimit int) (int, map[string]any) {
	s, err := SaveSettings(enabled, dailyLimit)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "settings": viewOf(s)}
}

// AdminToggle is the portal's one-click switch. It keeps the package size as-is.
func AdminToggle(enabled bool) (int, map[string]any) {
	return AdminSettings(enabled, loadSettings().DailyLimit)
}

// AdminModes opens or closes the two entry points.
func AdminModes(modelMode, allModelMode bool) (int, map[string]any) {
	s, err := SaveModes(modelMode, allModelMode)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "settings": viewOf(s)}
}

// AdminProxyURL stores (or clears) the upstream proxy.
func AdminProxyURL(proxyURL string) (int, map[string]any) {
	s, err := SaveProxyURL(proxyURL)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "settings": viewOf(s)}
}

// AdminAliasRules replaces the vendor prefix list used when grouping models.
func AdminAliasRules(prefixes []string) (int, map[string]any) {
	s, err := SaveAliasRules(prefixes)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "settings": viewOf(s)}
}

// AdminUnlimited replaces the list of callers exempt from the daily package.
// It writes the whole list: the operator names the people, not the delta.
func AdminUnlimited(ids []string) (int, map[string]any) {
	s, err := SaveUnlimited(ids)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "settings": viewOf(s)}
}

func viewOf(s Settings) SettingsView {
	return SettingsView{
		Enabled:       s.Enabled,
		ModeModel:     s.Enabled && s.HasMode(ModeModel),
		ModeAllModel:  s.Enabled && s.HasMode(ModeAllModel),
		DailyLimit:    s.DailyLimit,
		AliasPrefixes: s.AliasPrefixes,
		ProxyURL:      s.ProxyURL,
		Unlimited:     s.Unlimited,
		Home:          Home(),
		Now:           time.Now().Format("2006-01-02 15:04:05"),
	}
}

// AdminUpsert adds or edits one channel.
func AdminUpsert(in Endpoint) (int, map[string]any) {
	saved, err := UpsertEndpoint(in)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{
		"ok": true,
		"endpoint": EndpointView{
			ID:             saved.ID,
			Name:           saved.Name,
			BaseURL:        saved.BaseURL,
			APIKeyMasked:   maskKey(primaryKey(saved)),
			HasKey:         len(effectiveKeys(saved)) > 0,
			KeyCount:       len(effectiveKeys(saved)),
			Headers:        saved.Headers,
			Wire:           saved.Wire(),
			Client:         identityFor(saved.Client).Key,
			RPM:            saved.RPM,
			MaxConcurrency: saved.MaxConcurrency,
			Enabled:        saved.Enabled,
			CreatedAt:      saved.CreatedAt,
			Models:         []string{},
			Health:         healthView(saved.ID),
		},
	}
}

// AdminDelete removes one channel and every route that pointed at it.
func AdminDelete(id string) (int, map[string]any) {
	if err := DeleteEndpoint(id); err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "deleted": id}
}

// AdminProbe sends one GET /models to the channel.
func AdminProbe(ctx context.Context, id string) (int, map[string]any) {
	res := Probe(ctx, id)
	if res.Error != "" && res.Status == 0 {
		return 502, map[string]any{"error": res.Error, "probe": res}
	}
	return 200, map[string]any{"probe": res}
}

// AdminDiscoverModels asks a channel which models it really serves. The panel
// uses it to fill the batch-import list; nothing is stored by this call.
func AdminDiscoverModels(ctx context.Context, id string) (int, map[string]any) {
	ids, res := DiscoverModels(ctx, id)
	if res.Error != "" && res.Status == 0 {
		return 502, map[string]any{"error": res.Error, "probe": res}
	}
	suggestions := make(map[string]string, len(ids))
	for _, up := range ids {
		suggestions[up] = SuggestCanonical(up)
	}
	return 200, map[string]any{"probe": res, "models": ids, "suggested": suggestions}
}

// GroupRequest is the batch import payload: one channel, the upstream ids to
// file, an optional per-id canonical override and one weight for the batch.
type GroupRequest struct {
	EndpointID string            `json:"endpoint_id"`
	Models     []string          `json:"models"`
	Overrides  map[string]string `json:"overrides,omitempty"`
	Weight     int               `json:"weight"`
}

// AdminGroup files a batch of upstream ids into canonical models.
func AdminGroup(in GroupRequest) (int, map[string]any) {
	res, err := GroupModels(in.EndpointID, in.Models, in.Weight, in.Overrides)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{
		"ok":      true,
		"created": res.Created,
		"merged":  res.Merged,
		"skipped": res.Skipped,
	}
}

// AdminUpsertModel adds or edits a canonical model, including its routes.
func AdminUpsertModel(in Model) (int, map[string]any) {
	in.ID = cleanCanonical(in.ID)
	if in.ID == "" {
		return 400, map[string]any{"error": "nebula: model id is required"}
	}
	saved, err := UpsertModel(in)
	if err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "model": ModelView{
		ID:         saved.ID,
		Public:     ModelPrefix + saved.ID,
		Enabled:    saved.Enabled,
		Note:       saved.Note,
		PickWeight: saved.Weight,
		CreatedAt:  saved.CreatedAt,
		Routes:     []RouteView{},
	}}
}

// AdminDeleteModel removes a canonical model.
func AdminDeleteModel(id string) (int, map[string]any) {
	if err := DeleteModel(id); err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "deleted": cleanCanonical(id)}
}

// AdminModelWeight sets one model's draw weight for nebula-allmodel.
func AdminModelWeight(modelID string, weight int) (int, map[string]any) {
	if err := SetModelWeight(modelID, weight); err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true}
}

// AdminRouteWeight sets one route's weight.
func AdminRouteWeight(modelID, endpointID string, weight int) (int, map[string]any) {
	if err := SetRouteWeight(modelID, endpointID, weight); err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true}
}

// AdminDeleteRoute drops one channel from one model.
func AdminDeleteRoute(modelID, endpointID string) (int, map[string]any) {
	if err := DeleteRoute(modelID, endpointID); err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true}
}

// AdminResetQuota zeroes today's counter. Useful right after a deployment when
// a dead pool burned the package.
//
// The lock is released before the view is built: CurrentQuota takes the same
// mutex, so holding it here would block the caller forever. That is not a
// theoretical slip — the first deployment of this endpoint wedged the whole
// nebula management API, and the data plane with it, because every later
// takeQuota waited on the same mutex.
func AdminResetQuota() (int, map[string]any) {
	resetQuota()
	return 200, map[string]any{"ok": true, "quota": QuotaFor("")}
}

// AdminUser is one caller's switch and usage. The portal renders its settings
// page from this; the management panel can inspect a single account.
func AdminUser(owner string) (int, map[string]any) {
	return 200, UserToggle(strings.TrimSpace(owner))
}

// AdminSetUser flips one caller's personal switch.
func AdminSetUser(owner string, enabled bool) (int, map[string]any) {
	if err := SaveUserEnabled(owner, enabled); err != nil {
		return 400, map[string]any{"error": err.Error()}
	}
	return 200, map[string]any{"ok": true, "user": UserToggle(owner)}
}

// maskKey keeps the shape of a key visible without leaking it: the panel only
// needs to tell "set" from "not set" and to recognise which key it is.
func maskKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return strings.Repeat("•", len(key))
	}
	return key[:4] + strings.Repeat("•", 6) + key[len(key)-4:]
}

func sortModelsByID(list []string) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j] < list[j-1]; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}
