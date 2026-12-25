// Package nebula is the weighted random router for third-party free-tier APIs.
//
// It is self-contained infrastructure: the gateway mounts it under
// /_nebula/v1 and, on its own API routes, intercepts models that carry the
// nebula- prefix. Nothing here knows about OAuth credentials or the provider
// registry — an upstream is a base URL plus a key plus a model list.
//
// Storage lives in one directory (NEBULA_HOME, default /opt/nebula):
//
//	endpoints.json  channels (base URL + key + headers)
//	models.json     canonical models and their per-channel routes (the whitelist)
//	settings.json   the on/off switch, the daily package, the alias rules
//	quota.json      today's ledger
//
// Every write is atomic (temp file + rename) because the management panel and
// the portal edit the same files from different goroutines.
package nebula

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ModelPrefix namespaces every routed model. A request for nebula-<x> is served
// from the channel routes declared for the canonical model <x>.
const ModelPrefix = "nebula-"

// The pool exposes two entry points, and an operator picks which of them are
// on. They answer different questions:
//
//	model    nebula-<canonical>  which channel serves this model (random channel
//	                             inside one model)
//	allmodel nebula-allmodel     which model, then which channel (random model,
//	                             random channel inside it)
const (
	ModeModel    = "model"
	ModeAllModel = "allmodel"
)

// AllModelID is the reserved canonical name behind nebula-allmodel. It can
// never be used as a real model id, otherwise the two entry points would
// collide.
const AllModelID = "allmodel"

// AllModelName is the public name of the random-model entry point.
const AllModelName = ModelPrefix + AllModelID

// Home is the storage directory. NEBULA_HOME wins so the same binary can run
// against a throwaway directory in tests and against /opt/nebula in production.
func Home() string {
	if v := strings.TrimSpace(os.Getenv("NEBULA_HOME")); v != "" {
		return v
	}
	return "/opt/nebula"
}

func settingsPath() string { return join(Home(), "settings.json") }
func quotaPath() string    { return join(Home(), "quota.json") }

// Settings is everything an operator toggles.
type Settings struct {
	// Enabled is the master switch. Both the portal settings page and the
	// management panel write it; the data plane refuses everything while it is
	// false, so turning it off is a real stop, not a label.
	Enabled bool `json:"enabled"`
	// DailyLimit is the package size handed to callers, in calls per UTC day.
	// 0 means unlimited.
	DailyLimit int `json:"daily_limit"`
	// Modes is the set of entry points that are open while Enabled is true.
	// It is stored as an explicit list so "both entry points off" is a value,
	// not an absence: an older settings file without the field keeps the
	// original per-model entry and leaves the all-model one off.
	Modes []string `json:"modes"`
	// AliasPrefixes are vendor prefixes stripped when a channel model is
	// grouped into a canonical name: with "kiro-" configured,
	// kiro-claude-opus-5.5 becomes claude-opus-5.5 automatically.
	AliasPrefixes []string `json:"alias_prefixes,omitempty"`
	// ProxyURL routes upstream traffic through an HTTP proxy. Empty means
	// direct: Go's transport would otherwise pick up the process-wide
	// HTTPS_PROXY by accident, and a free-tier API reached through the wrong
	// egress is a 403 nobody can explain.
	ProxyURL string `json:"proxy_url,omitempty"`
	// Unlimited lists caller IDs that are never charged against DailyLimit and
	// never refused for spending it. It is the nebula half of the gateway's
	// account-unlimited list: the operator's own account should not be the only
	// one that meets a 50-call wall on a pool it pays for.
	Unlimited []string `json:"unlimited,omitempty"`
}

// SettingsView is what the panel renders: the stored values plus the runtime
// numbers that explain them.
type SettingsView struct {
	Enabled       bool     `json:"enabled"`
	ModeModel     bool     `json:"mode_model"`
	ModeAllModel  bool     `json:"mode_allmodel"`
	DailyLimit    int      `json:"daily_limit"`
	AliasPrefixes []string `json:"alias_prefixes"`
	ProxyURL      string   `json:"proxy_url"`
	Unlimited     []string `json:"unlimited,omitempty"`
	Home          string   `json:"home"`
	Now           string   `json:"now"`
}

// ModelInfo is one public model advertised by the pool.
type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
	// Sources is how many live channel routes serve it; Weight is their sum.
	Sources   int      `json:"sources"`
	Weight    int      `json:"weight"`
	Upstreams []string `json:"upstreams,omitempty"`
}

var storeMu sync.Mutex

// defaultAliasPrefixes groups vendor-prefixed upstream ids without an operator
// having to add a rule for every vendor. "kiro-" is the case this was built for.
var defaultAliasPrefixes = []string{"kiro-"}

// Enabled reports the master switch. A missing or unreadable settings file is
// treated as off: an unconfigured deployment must not start serving traffic
// from an empty pool.
func Enabled() bool {
	return loadSettings().Enabled
}

// ModelModeEnabled reports whether nebula-<canonical> is open. Both the master
// switch and the mode have to be on; a mode is a choice, the switch is a stop.
func ModelModeEnabled() bool {
	s := loadSettings()
	return s.Enabled && s.HasMode(ModeModel)
}

// AllModelEnabled reports whether nebula-allmodel is open.
func AllModelEnabled() bool {
	s := loadSettings()
	return s.Enabled && s.HasMode(ModeAllModel)
}

// HasMode reports whether one entry point is in the stored set.
func (s Settings) HasMode(mode string) bool {
	for _, m := range s.Modes {
		if m == mode {
			return true
		}
	}
	return false
}

// StoredModes returns the stored choices without folding in the master switch.
// The panel edits one mode at a time and must not read the other one back from
// a view that already collapsed it to false while the router is off.
func StoredModes() (modelMode, allModelMode bool) {
	s := loadSettings()
	return s.HasMode(ModeModel), s.HasMode(ModeAllModel)
}

// DailyLimit returns the configured package size (0 = unlimited).
func DailyLimit() int {
	return loadSettings().DailyLimit
}

func loadSettings() Settings {
	s := Settings{Enabled: false, DailyLimit: defaultDailyLimit, Modes: []string{ModeModel}, AliasPrefixes: defaultAliasPrefixes}
	raw, err := readFile(settingsPath())
	if err != nil {
		return s
	}
	// Modes is read through a pointer: an absent field keeps the legacy default
	// (per-model only), while an explicit empty array means "both closed".
	var f struct {
		Enabled       bool      `json:"enabled"`
		DailyLimit    int       `json:"daily_limit"`
		Modes         *[]string `json:"modes"`
		AliasPrefixes []string  `json:"alias_prefixes"`
		ProxyURL      string    `json:"proxy_url"`
		Unlimited     []string  `json:"unlimited"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return s
	}
	s.Enabled = f.Enabled
	if f.DailyLimit >= 0 {
		s.DailyLimit = f.DailyLimit
	}
	if f.Modes != nil {
		s.Modes = normalizeModes(*f.Modes)
	}
	if len(f.AliasPrefixes) > 0 {
		s.AliasPrefixes = normalizeRules(f.AliasPrefixes)
	}
	s.ProxyURL = strings.TrimSpace(f.ProxyURL)
	s.Unlimited = normalizeCallers(f.Unlimited)
	return s
}

// normalizeCallers trims the operator's unlimited-caller list and drops empty
// entries; an empty string is the anonymous bucket and must never be privileged.
func normalizeCallers(in []string) []string {
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if v := strings.TrimSpace(raw); v != "" {
			out = appendUnique(out, v)
		}
	}
	return out
}

// callerUnlimited reports whether this owner is exempt from DailyLimit. The
// anonymous bucket ("") is never exempt: it is shared by every caller the
// gateway could not identify, so privileging it would hand out a free pass to
// all of them.
func callerUnlimited(owner string) bool {
	if strings.TrimSpace(owner) == "" {
		return false
	}
	return containsCaller(loadSettings().Unlimited, owner)
}

// containsCaller is the pure predicate behind callerUnlimited, usable from code
// that already holds a Settings value (and therefore must not re-read the file).
func containsCaller(list []string, owner string) bool {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return false
	}
	for _, id := range list {
		if id == owner {
			return true
		}
	}
	return false
}

func normalizeModes(in []string) []string {
	out := make([]string, 0, 2)
	for _, raw := range in {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case ModeModel:
			out = appendUnique(out, ModeModel)
		case ModeAllModel:
			out = appendUnique(out, ModeAllModel)
		}
	}
	return out
}

// SaveSettings writes the switch and the package size atomically and returns
// the value that is now in force.
func SaveSettings(enabled bool, dailyLimit int) (Settings, error) {
	if dailyLimit < 0 {
		return Settings{}, fmt.Errorf("nebula: daily limit must be >= 0")
	}
	return saveSettingsFull(Settings{Enabled: enabled, DailyLimit: dailyLimit})
}

// SaveModes opens or closes the two entry points, keeping the master switch and
// everything else.
func SaveModes(modelMode, allModelMode bool) (Settings, error) {
	cur := loadSettings()
	modes := make([]string, 0, 2)
	if modelMode {
		modes = append(modes, ModeModel)
	}
	if allModelMode {
		modes = append(modes, ModeAllModel)
	}
	cur.Modes = modes
	return saveSettingsFull(cur)
}

// SaveProxyURL stores the optional upstream proxy, keeping everything else.
func SaveProxyURL(proxyURL string) (Settings, error) {
	cur := loadSettings()
	return saveSettingsFull(Settings{
		Enabled:       cur.Enabled,
		DailyLimit:    cur.DailyLimit,
		AliasPrefixes: cur.AliasPrefixes,
		ProxyURL:      strings.TrimSpace(proxyURL),
	})
}

// SaveAliasRules replaces the vendor prefix list, keeping the switch and the
// package size untouched.
func SaveAliasRules(prefixes []string) (Settings, error) {
	cur := loadSettings()
	return saveSettingsFull(Settings{
		Enabled:       cur.Enabled,
		DailyLimit:    cur.DailyLimit,
		AliasPrefixes: normalizeRules(prefixes),
		ProxyURL:      cur.ProxyURL,
	})
}

// SaveUnlimited replaces the list of callers exempt from the daily package.
// An empty list is a real value (nobody is exempt), so it is written as an
// empty non-nil slice rather than left nil.
func SaveUnlimited(ids []string) (Settings, error) {
	cur := loadSettings()
	if ids == nil {
		ids = []string{}
	}
	return saveSettingsFull(Settings{
		Enabled:       cur.Enabled,
		DailyLimit:    cur.DailyLimit,
		AliasPrefixes: cur.AliasPrefixes,
		ProxyURL:      cur.ProxyURL,
		Unlimited:     normalizeCallers(ids),
	})
}

func saveSettingsFull(next Settings) (Settings, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	current := loadSettings()
	if next.DailyLimit < 0 {
		return Settings{}, fmt.Errorf("nebula: daily limit must be >= 0")
	}
	if next.DailyLimit == 0 {
		// 0 is a legitimate "unlimited" but almost always an unset form field;
		// keep the previous size instead of silently removing the cap.
		next.DailyLimit = current.DailyLimit
	}
	if len(next.AliasPrefixes) == 0 {
		next.AliasPrefixes = current.AliasPrefixes
	}
	// A nil Modes means "the caller did not touch them" (the plain switch and
	// package-size writes). An empty non-nil slice is a real choice and is kept.
	if next.Modes == nil {
		next.Modes = current.Modes
	}
	next.Modes = normalizeModes(next.Modes)
	// Same contract as Modes: nil means "the caller did not touch this field", so
	// the partial writers above (SaveSettings / SaveProxyURL / SaveAliasRules)
	// cannot erase the privileged list just because their literal omits it. An
	// empty non-nil slice clears it on purpose.
	if next.Unlimited == nil {
		next.Unlimited = current.Unlimited
	}
	next.Unlimited = normalizeCallers(next.Unlimited)
	next.ProxyURL = strings.TrimSpace(next.ProxyURL)
	if err := writeJSONAtomic(settingsPath(), next); err != nil {
		return Settings{}, err
	}
	return next, nil
}

// IsModelName reports whether a requested model belongs to this router. The
// check is a strict prefix test, so unrelated models that merely contain
// "nebula" are never captured.
func IsModelName(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), ModelPrefix)
}

// PublicName strips the namespace from a requested model.
func PublicName(model string) string {
	m := strings.TrimSpace(model)
	if len(m) >= len(ModelPrefix) && strings.EqualFold(m[:len(ModelPrefix)], ModelPrefix) {
		return m[len(ModelPrefix):]
	}
	return m
}

// Models lists every canonical model the pool can currently serve, with a count
// of how many live channel routes feed it. Only enabled models with at least
// one enabled route on an enabled channel are advertised, so a paused upstream
// cannot make a model look available.
func Models() []ModelInfo {
	channels := channelsByID()
	agg := map[string]*ModelInfo{}
	for _, m := range LoadModels() {
		if !m.Enabled {
			continue
		}
		for _, r := range m.Routes {
			if !routeLive(r) {
				continue
			}
			ep, ok := channels[r.EndpointID]
			if !ok || !ep.Enabled {
				continue
			}
			id := ModelPrefix + m.ID
			info := agg[id]
			if info == nil {
				info = &ModelInfo{ID: id, Object: "model", OwnedBy: "nebula"}
				agg[id] = info
			}
			info.Sources++
			info.Weight += r.Weight
			info.Upstreams = appendUnique(info.Upstreams, ep.Name)
		}
	}
	out := make([]ModelInfo, 0, len(agg))
	for _, m := range agg {
		out = append(out, *m)
	}
	sortModels(out)
	return out
}

// routeTarget is one candidate for one request: a channel, the upstream model
// id that channel expects, and the route's own weight. Canonical names the
// model this route belongs to, which is what the all-model entry reports back.
type routeTarget struct {
	endpoint      Endpoint
	upstreamModel string
	weight        int
	canonical     string
}

// Catalogue is what the gateway advertises, and it follows the two switches
// exactly: with only the per-model entry open the list has nebula-<name> and
// nothing else, with only the all-model entry open it has nebula-allmodel
// alone. Advertising a name whose switch is closed is a lie the client only
// discovers on the first request.
//
// It is separate from Models() because the virtual entry is not a model the
// panel edits — writing it into models.json would make it look like a routing
// table.
func Catalogue() []ModelInfo {
	served := Models()
	out := make([]ModelInfo, 0, len(served)+1)
	if ModelModeEnabled() {
		out = append(out, served...)
	}
	if AllModelEnabled() {
		total := 0
		for _, m := range served {
			total += m.Weight
		}
		out = append(out, ModelInfo{
			ID:      AllModelName,
			Object:  "model",
			OwnedBy: "nebula",
			Sources: len(served),
			Weight:  total,
		})
	}
	return out
}

// AllRoutes builds the retry chain for nebula-allmodel. Models are drawn by
// their own weight without replacement, and each one contributes its channel
// routes in weighted order. So a request picks a model at random, then a
// channel inside it — and if every channel of that model is down, the next
// model in the draw is tried instead of failing outright.
func AllRoutes() []routeTarget {
	channels := channelsByID()
	type modelCand struct {
		model  Model
		routes []routeTarget
	}
	cands := make([]modelCand, 0, 8)
	for _, m := range LoadModels() {
		if !m.Enabled {
			continue
		}
		routes := make([]routeTarget, 0, len(m.Routes))
		for _, r := range m.Routes {
			if !routeLive(r) {
				continue
			}
			ep, ok := channels[r.EndpointID]
			if !ok || !ep.Enabled {
				continue
			}
			routes = append(routes, routeTarget{
				endpoint:      ep,
				upstreamModel: r.Upstream,
				weight:        r.Weight,
				canonical:     m.ID,
			})
		}
		if len(routes) > 0 {
			cands = append(cands, modelCand{model: m, routes: routes})
		}
	}

	out := make([]routeTarget, 0, len(cands)*2)
	remaining := cands
	for len(remaining) > 0 {
		total := 0
		for _, c := range remaining {
			total += modelWeight(c.model)
		}
		idx := 0
		if total > 0 {
			pick := draw(total)
			for i, c := range remaining {
				pick -= modelWeight(c.model)
				if pick < 0 {
					idx = i
					break
				}
			}
		}
		out = append(out, weightedOrder(remaining[idx].routes)...)
		remaining = append(remaining[:idx], remaining[idx+1:]...)
	}
	return out
}

// modelWeight is the probability an all-model request lands on this model. An
// unset weight means 1, so a pool that was never tuned draws models evenly.
func modelWeight(m Model) int {
	if m.Weight > 0 {
		return m.Weight
	}
	return 1
}

// Routes resolves a canonical model name to the channel routes that can serve
// it, ordered by a weighted random draw. The order is the retry order: the
// caller walks it until one channel answers.
func Routes(public string) []routeTarget {
	public = cleanCanonical(public)
	if public == "" {
		return nil
	}
	channels := channelsByID()
	var targets []routeTarget
	for _, m := range LoadModels() {
		if !m.Enabled || m.ID != public {
			continue
		}
		for _, r := range m.Routes {
			if !routeLive(r) {
				continue
			}
			ep, ok := channels[r.EndpointID]
			if !ok || !ep.Enabled {
				continue
			}
			targets = append(targets, routeTarget{
				endpoint:      ep,
				upstreamModel: r.Upstream,
				weight:        r.Weight,
				canonical:     m.ID,
			})
		}
	}
	return weightedOrder(targets)
}

// routeLive reports whether a route may take traffic. Weight 0 is how the panel
// pauses one channel for one model without deleting the pairing.
func routeLive(r ModelRoute) bool {
	return r.Enabled && r.Weight > 0
}

func channelsByID() map[string]Endpoint {
	list := LoadEndpoints()
	out := make(map[string]Endpoint, len(list))
	for _, e := range list {
		out[e.ID] = e
	}
	return out
}

// SuggestCanonical derives the public model name for an upstream id by applying
// the configured vendor prefixes and dropping pricing tags such as "[0.1元]".
// It is only a suggestion: the panel shows it in an editable field.
func SuggestCanonical(upstream string) string {
	name := strings.TrimSpace(upstream)
	// Drop a leading bracketed tag ("[0.1元]claude-opus-5.5").
	for {
		if !strings.HasPrefix(name, "[") {
			break
		}
		if i := strings.IndexByte(name, ']'); i > 0 {
			name = strings.TrimSpace(name[i+1:])
			continue
		}
		break
	}
	for _, raw := range loadSettings().AliasPrefixes {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		if hasFoldPrefix(name, rule) {
			name = strings.TrimSpace(name[len(rule):])
			break
		}
	}
	return strings.TrimSpace(name)
}

func hasFoldPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func normalizeRules(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v != "" {
			out = appendUnique(out, v)
		}
	}
	return out
}

// ---- small shared helpers ----

func join(dir, name string) string { return filepath.Join(dir, name) }

func readFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, err
	}
	return raw, nil
}

func unmarshal(raw []byte, v any) error { return json.Unmarshal(raw, v) }

func writeJSONAtomic(path string, payload any) error {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writeFileAtomic(path, raw)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	// Keys live in this directory, so keep every file owner-only.
	if err = os.Chmod(name, 0o600); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func newID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ep-%d", time.Now().UnixNano())
	}
	return "ep-" + hex.EncodeToString(b[:])
}

func hostOf(raw string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "upstream"
	}
	return s
}

func trimList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v != "" {
			out = appendUnique(out, v)
		}
	}
	return out
}

func appendUnique(list []string, v string) []string {
	for _, existing := range list {
		if existing == v {
			return list
		}
	}
	return append(list, v)
}

func sortModels(list []ModelInfo) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].ID < list[j-1].ID; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}
