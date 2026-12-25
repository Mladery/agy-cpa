package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// accountQuotaFileEnv optionally overrides where per-account daily success
// counters are persisted. Defaults to <log dir>/account-daily-quota.json.
const accountQuotaFileEnv = "CPA_ACCOUNT_QUOTA_FILE"

// accountQuotaFlushInterval controls how often dirty counters are flushed to
// disk. A crash may lose at most one interval of counts; quota is best-effort.
// It is a var (not a const) so the test binary can park the persist loop —
// production never changes it.
var accountQuotaFlushInterval = 15 * time.Second

// accountDailyQuotaStore tracks how many successful upstream requests each
// Discord account completed today per model family, keyed by
// "yyyy-mm-dd|userID|family". Gemini and Claude are counted independently so
// one family can never consume the other's budget. Counts are persisted as a
// JSON map so a restart does not reset the daily budget.
var accountQuotaStore = &accountDailyQuotaStore{}

type accountDailyQuotaStore struct {
	mu      sync.Mutex
	path    string
	pathSet bool
	counts  map[string]int64
	dirty   bool
	flushed bool // whether the background flusher goroutine has been started
}

// resolvePath returns the persistence file path, honouring CPA_ACCOUNT_QUOTA_FILE
// and falling back to <log dir>/account-daily-quota.json.
func (st *accountDailyQuotaStore) resolvePath(cfg *config.Config) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pathSet {
		return st.path
	}
	st.pathSet = true
	if p := strings.TrimSpace(os.Getenv(accountQuotaFileEnv)); p != "" {
		st.path = p
	} else {
		st.path = filepath.Join(logging.ResolveLogDirectory(cfg), "account-daily-quota.json")
	}
	return st.path
}

// beijingLocation resolves the Asia/Shanghai zone used for the daily quota
// day boundary, so usage refreshes at Beijing midnight (UTC+8) regardless of
// the server's local timezone. Falls back to a fixed +08:00 offset when the
// host has no tzdata (Beijing has no DST, so the offset is exact).
var beijingLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*60*60)
}()

func quotaDayKey(now time.Time) string { return now.In(beijingLocation).Format("2006-01-02") }

func quotaCountKey(day, userID, family string) string {
	return day + "|" + userID + "|" + family
}

// parseQuotaCountKey splits a persisted counter key back into (day, userID,
// family). Returns ok=false for malformed or legacy (2-part) keys.
func parseQuotaCountKey(k string) (day, userID, family string, ok bool) {
	day, rest, ok := strings.Cut(k, "|")
	if !ok {
		return "", "", "", false
	}
	userID, family, ok = strings.Cut(rest, "|")
	if !ok {
		return "", "", "", false
	}
	return day, userID, family, true
}

// aisAliasChannels are the three per-credential namespaces the portal mints for
// an uploaded AIS (AI Studio) credential: Playground, Build and the Gemini app.
// Each one is billed against the uploader's own Google allowance.
var aisAliasChannels = []string{"pg-", "bd-", "ap-"}

// aisAliasShortLen is the length of a credential id's short form. The AIS
// gateway mints "cred_" + randomHex(5) — ten lowercase hex digits — and the
// portal uses the part after "cred_" verbatim as the middle segment of the
// alias, so a real alias is <channel>-<10 hex>-<model>.
const aisAliasShortLen = 10

// isAISModelAlias reports whether model is a per-credential AIS alias rather
// than one of our own model ids.
//
// The exact shape is what keeps this safe: no bare model id starts with a
// channel prefix followed by exactly ten hex digits and a hyphen, so the
// shorthand "pg-gemini-3.8-flash" and every real upstream name stay foreign.
func isAISModelAlias(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, channel := range aisAliasChannels {
		if !strings.HasPrefix(m, channel) {
			continue
		}
		rest := m[len(channel):]
		// Ten hex digits, a hyphen, then a non-empty model name.
		if len(rest) < aisAliasShortLen+2 || rest[aisAliasShortLen] != '-' {
			continue
		}
		hex := true
		for i := 0; i < aisAliasShortLen; i++ {
			c := rest[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				hex = false
				break
			}
		}
		if hex {
			return true
		}
	}
	return false
}

// isFreeTierModel reports whether model is served by upstream free quota.
//
// The pool advertises the free tier in exactly two shapes: every id with a
// "-free" suffix, and big-pickle. Both are documented as not counting against
// the daily budget, so they must not be filed into a family.
func isFreeTierModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return m == "big-pickle" || strings.HasSuffix(m, "-free")
}

// requestModelFamily groups a request's model into the independent daily quota
// families. Gemini, Claude and Deepseek are each tracked with their own budget;
// any other model returns "" and is neither counted nor rate-limited.
//
// Two kinds of model are deliberately outside every family:
//   - AIS aliases (pg-/bd-/ap-) spend the uploader's own Google quota.
//   - The free tier (big-pickle, *-free) spends upstream free quota.
//   - Gemini App models (robin-) run on the caller's own browser session, so the
//     quota they spend belongs to that Google account, not to the site.
//
// Both exemptions have to run before the substring switch, because their names
// contain "gemini" / "claude" / "deepseek" and would otherwise be charged for a
// call we never paid for.
//
// The Deepseek family matches the Freebuff V4.1 Flash tier, so both the exposed
// name and the upstream id land in the same family.
// servedByLocalBridge reports whether the model is exposed by a provider whose
// base-url points back at this gateway's in-process bridge (for example
// http://127.0.0.1:8317/_nebula). Those channels run their own quota ledger and
// must not be charged to — or refused by — an AGY credential budget.
//
// The rule is derived from the provider list rather than a hard-coded model
// prefix: adding a channel means adding a provider block, and it is picked up
// here automatically. Only the exposed name (alias when set, otherwise name) is
// matched, so an upstream model name shared with another provider cannot leak
// the exemption onto that provider.
func (s *Server) servedByLocalBridge(model string) bool {
	if s == nil || s.cfg == nil {
		return false
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	covers := func(name, alias, baseURL string) bool {
		if !isInProcessBridgeURL(baseURL) {
			return false
		}
		exposed := strings.ToLower(strings.TrimSpace(alias))
		if exposed == "" {
			exposed = strings.ToLower(strings.TrimSpace(name))
		}
		return exposed != "" && exposed == m
	}
	for _, k := range s.cfg.ClaudeKey {
		for _, mm := range k.Models {
			if covers(mm.Name, mm.Alias, k.BaseURL) {
				return true
			}
		}
	}
	for _, k := range s.cfg.OpenAICompatibility {
		for _, mm := range k.Models {
			if covers(mm.Name, mm.Alias, k.BaseURL) {
				return true
			}
		}
	}
	return false
}

// isInProcessBridgeURL is true for a provider that points at this gateway's own
// bridge routes: loopback host plus a /_<name> path.
func isInProcessBridgeURL(baseURL string) bool {
	u := strings.ToLower(strings.TrimSpace(baseURL))
	if u == "" {
		return false
	}
	if !strings.Contains(u, "127.0.0.1") && !strings.Contains(u, "localhost") && !strings.Contains(u, "[::1]") {
		return false
	}
	return strings.Contains(u, "/_")
}

func requestModelFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	// An AIS alias spends the uploader's own Google quota, not ours: counting it
	// here would charge our daily budget for a call we never paid for. The check
	// has to run before the substring match, because an alias like
	// "pg-5d5c04c7aa-gemini-4-hydrogen" contains "gemini" and would otherwise be
	// filed as a Gemini-family call.
	if isAISModelAlias(m) {
		return ""
	}
	// A Gemini App model is served through the caller's own browser, on the
	// caller's own Google account: the site pays nothing for it, so it must not
	// be filed into a family either. "robin-gemini-3.8-flash" hits the same
	// substring trap as an AIS alias and needs the same early exit.
	if executor.IsGemAppModel(m) {
		return ""
	}
	// The free tier costs us nothing, and its Deepseek variant is the one that
	// bites: "deepseek-v4.1-flash-free" contains "deepseek", that family's base
	// budget is 0 by design, and a zero budget for Deepseek means "no calls" —
	// so without this exemption a free model is refused permanently.
	if isFreeTierModel(m) {
		return ""
	}
	switch {
	case strings.Contains(m, "claude"):
		return config.QuotaFamilyClaude
	case strings.Contains(m, "gemini"):
		return config.QuotaFamilyGemini
	case strings.Contains(m, "deepseek"):
		return config.QuotaFamilyDeepseek
	default:
		return ""
	}
}

// requestModelWeight returns how many quota units one successful call of the
// given model consumes. Opus-class Claude models (claude-opus-*) are the
// expensive tier and cost 5 units per call; everything else costs 1.
func requestModelWeight(model string) int {
	m := strings.ToLower(strings.TrimSpace(model))
	if requestModelFamily(m) == "claude" && strings.Contains(m, "opus") {
		return 5
	}
	return 1
}

// load reads persisted counters for today. Callers must hold st.mu.
func (st *accountDailyQuotaStore) loadLocked() {
	if st.counts != nil {
		return
	}
	st.counts = map[string]int64{}
	if st.path == "" {
		return
	}
	raw, err := os.ReadFile(st.path)
	if err != nil {
		return // first run or missing file
	}
	var m map[string]int64
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Warnf("account daily quota: ignoring unreadable counter file %s: %v", st.path, err)
		return
	}
	today := quotaDayKey(time.Now())
	for k, v := range m {
		day, _, _, ok := parseQuotaCountKey(k)
		if !ok || day != today || v <= 0 {
			continue
		}
		st.counts[k] = v
	}
}

// flush persists today's counters atomically (tmp + rename).
//
// It also drops every counter whose day is already over. loadLocked reads the
// whole file into memory, and a long-running proxy therefore carried every day it
// had ever written: they can never be read again (used/snapshot/resetUser all key
// on today) and they were never written back, so they were pure lock-protected
// memory that grew with traffic. Pruning here keeps memory proportional to one
// day, and it costs nothing because this walk already filters by day.
func (st *accountDailyQuotaStore) flushLocked() {
	if !st.dirty || st.path == "" {
		return
	}
	today := quotaDayKey(time.Now())
	out := make(map[string]int64, len(st.counts))
	for k, v := range st.counts {
		day, _, _, ok := parseQuotaCountKey(k)
		if !ok || day != today || v <= 0 {
			delete(st.counts, k)
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		st.dirty = false
		return
	}
	data, err := json.Marshal(out)
	if err != nil {
		return
	}
	if dir := filepath.Dir(st.path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Warnf("account daily quota: failed to write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, st.path); err != nil {
		log.Warnf("account daily quota: failed to persist %s: %v", st.path, err)
		return
	}
	st.dirty = false
}

// ensureFlusherLocked starts the background persist loop once. Callers must
// hold st.mu (countSuccess already does), so no lock is taken here.
func (st *accountDailyQuotaStore) ensureFlusherLocked() {
	if st.flushed {
		return
	}
	st.flushed = true
	go func() {
		ticker := time.NewTicker(accountQuotaFlushInterval)
		defer ticker.Stop()
		for range ticker.C {
			st.mu.Lock()
			st.flushLocked()
			st.mu.Unlock()
		}
	}()
}

// used returns how many successful calls the account completed today for a
// model family.
func (st *accountDailyQuotaStore) used(userID, family string) int64 {
	key := quotaCountKey(quotaDayKey(time.Now()), userID, family)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts == nil {
		st.loadLocked()
	}
	return st.counts[key]
}

// countSuccess increments the account's successful-call counter for a model
// family by one and schedules a persistence flush.
func (st *accountDailyQuotaStore) countSuccess(userID, family string) {
	st.countSuccessN(userID, family, 1)
}

// countSuccessN increments the account's successful-call counter for a model
// family by n units (heavy models like Opus consume multiple units) and
// schedules a persistence flush.
func (st *accountDailyQuotaStore) countSuccessN(userID, family string, n int64) {
	if n <= 0 {
		return
	}
	key := quotaCountKey(quotaDayKey(time.Now()), userID, family)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts == nil {
		st.loadLocked()
	}
	st.counts[key] += n
	st.dirty = true
	st.ensureFlusherLocked()
}

// snapshot returns today's counters keyed by "userID|family" (for the usage
// endpoint).
func (st *accountDailyQuotaStore) snapshot() map[string]int64 {
	today := quotaDayKey(time.Now())
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts == nil {
		st.loadLocked()
	}
	out := make(map[string]int64)
	for k, v := range st.counts {
		day, userID, family, ok := parseQuotaCountKey(k)
		if !ok || day != today || v <= 0 {
			continue
		}
		out[userID+"|"+family] = v
	}
	return out
}

// resetUser zeroes one account's successful-call counters for the current day
// and persists the change immediately, so a quota reset survives a restart and
// the daily usage endpoint reports zero right away. Only today's counters for
// this account are touched: every other account keeps its usage. It returns the
// families whose counter it actually cleared, so the caller can report what the
// reset freed.
func (st *accountDailyQuotaStore) resetUser(userID string) []string {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}
	day := quotaDayKey(time.Now())

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts == nil {
		st.loadLocked()
	}
	families := make([]string, 0, 2)
	for k, v := range st.counts {
		if v <= 0 {
			continue
		}
		keyDay, keyUser, family, ok := parseQuotaCountKey(k)
		if !ok || keyDay != day || keyUser != userID {
			continue
		}
		delete(st.counts, k)
		families = append(families, family)
	}
	// Persist immediately: the reset must survive whatever holds the counters,
	// and the usage endpoint must report zero right away. flushLocked skips an
	// empty map, so the dirty flag is set with no counters left on purpose.
	st.dirty = true
	st.ensureFlusherLocked()
	st.flushLocked()
	sort.Strings(families)
	return families
}

// accountQuotaBudget computes an account's daily budget for a single model
// family from the config: the family-appropriate Initial, plus FreeBonus per
// bound free-tier credential and ProBonus per bound pro-tier credential. Claude
// and Deepseek each use their own values; Gemini uses the general values.
//
// The Deepseek family adds one more, provider-specific term: each live bound
// *Freebuff* credential contributes DeepseekFreebuffBonus. The tier bonuses
// cannot express it (isFreeTier counts a Freebuff credential and an Antigravity
// one alike), and the family is served by Freebuff alone, so contributing an AGY
// credential must not raise it while a Freebuff contribution must. See
// logging.CountAvailableBoundFreebuffCreds.
//
// The Deepseek base is config.DefaultDeepseekDailyBudget (0) with both tier
// bonuses 0, so the family is earned entirely through Freebuff contributions —
// and its zero base is a real zero (see quotaZeroBudgetIsUnlimited).
//
// The budget is a hard daily limit and is NEVER changed by the game wager
// ledger: wagers only shift the *used* counter (see effectiveUsed), so the
// limit shown to users stays stable while their remaining calls move.
func (s *Server) accountQuotaBudget(userID, family string, q config.AccountDailyQuotaConfig) int {
	initial, freeBonus, proBonus := q.Initial, q.FreeBonus, q.ProBonus
	switch family {
	case config.QuotaFamilyClaude:
		initial, freeBonus, proBonus = q.ClaudeInitial, q.ClaudeFreeBonus, q.ClaudeProBonus
	case config.QuotaFamilyDeepseek:
		initial, freeBonus, proBonus = q.DeepseekInitial, q.DeepseekFreeBonus, q.DeepseekProBonus
	}
	budget := initial
	free, pro := logging.CountAvailableBoundCredsByTier(userID)
	budget += free * freeBonus
	budget += pro * proBonus
	if family == config.QuotaFamilyDeepseek {
		budget += logging.CountAvailableBoundFreebuffCreds(userID) * q.DeepseekFreebuffBonus
	}
	return budget
}

// readRequestBodyModel extracts the model a request targets, used by the daily
// quota middleware to pick the quota family, and restores the body so downstream
// handlers still see it.
//
// The model lives in one of two places depending on the protocol: OpenAI-style
// endpoints and the Interactions endpoint carry it in the JSON body, while the
// native Gemini API carries it in the URL path
// (/v1beta/models/<model>:generateContent). Reading only the body silently
// mis-grouped every native Gemini call as "no family", which skipped both the
// limit and the counting — the "quota sometimes does not move" report.
func readRequestBodyModel(c *gin.Context) string {
	body := readRequestBodyRaw(c)
	// The URL path wins only when the body has no model, so a body that names a
	// model explicitly (the OpenAI-shaped routes) is never overridden.
	if model := modelFromRequestBody(body); model != "" {
		return model
	}
	// Only a request that carries a payload can be a generation call, so this also
	// keeps the path lookup away from GET requests such as /v1beta/models/<model>,
	// which is a metadata read rather than a call.
	if len(body) > 0 && c != nil && c.Request != nil {
		return modelFromRequestPath(c.Request.URL.Path)
	}
	return ""
}

// readRequestBodyRaw returns the request body, restoring it for the rest of the
// handler chain so a later reader still sees the full payload.
func readRequestBodyRaw(c *gin.Context) []byte {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	return raw
}

// modelFromRequestBody pulls the "model" field out of a request payload.
func modelFromRequestBody(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	return strings.TrimSpace(gjson.GetBytes(raw, "model").String())
}

// modelFromRequestPath extracts a model name carried by the request path. Only
// the native Gemini form is recognised: /<version>/models/<model>[:method], for
// example /v1beta/models/gemini-2.5-pro:generateContent.
func modelFromRequestPath(path string) string {
	const marker = "/models/"
	idx := strings.Index(path, marker)
	if idx < 0 {
		return ""
	}
	// The marker must follow a version segment ("/v1beta/models/…"), so an
	// unrelated path that merely contains "/models/" is not read as a model.
	prefix := path[:idx]
	version := prefix[strings.LastIndex(prefix, "/")+1:]
	if len(version) < 2 || version[0] != 'v' || version[1] < '0' || version[1] > '9' {
		return ""
	}
	rest := path[idx+len(marker):]
	if cut := strings.IndexAny(rest, ":?"); cut >= 0 {
		rest = rest[:cut]
	}
	// A model segment never contains a further slash; the native API carries the
	// method after ':' instead.
	if strings.Contains(rest, "/") {
		return ""
	}
	return strings.TrimSpace(rest)
}

// quotaZeroBudgetIsUnlimited reports whether a non-positive budget for a family
// means "no limit" instead of "no calls".
//
// It is always false: a cleared initial is a hard zero for every family, so an
// account with no allowance is refused instead of silently receiving an
// unbounded quota. Deepseek always worked this way (its base is zero on purpose
// and the family is earned through credentials); Gemini and Claude used to read
// zero as "the check is suspended", which made the portal's 「0 / 不限」 row
// promise calls the operator never granted. The rule is shared with the panel's
// aggregation (buildProbeStationQuota) so the numbers it reports and the numbers
// a request is actually held to agree.
func quotaZeroBudgetIsUnlimited(string) bool {
	return false
}

// quotaLimitReached reports whether a request must be refused for a family: the
// budget is exhausted, or the family grants no calls at all.
func (s *Server) quotaLimitReached(userID, family string, budget int) bool {
	if budget > 0 {
		return s.effectiveUsed(userID, family) >= int64(budget)
	}
	return !quotaZeroBudgetIsUnlimited(family)
}

// quotaLimitMessage explains a refusal. The zero-budget wording says what the
// number means instead of reporting "0 calls allowed", which reads like a bug.
func quotaLimitMessage(family string, budget int, q config.AccountDailyQuotaConfig) string {
	if budget > 0 {
		return fmt.Sprintf("account daily call limit reached for %s (%d successful calls allowed today); quota resets at midnight UTC+8", family, budget)
	}
	hint := ""
	if q.DeepseekFreebuffBonus > 0 {
		hint = fmt.Sprintf(" (each live Freebuff credential you bind adds %d calls per day)", q.DeepseekFreebuffBonus)
	}
	return fmt.Sprintf("account has no daily call quota for %s%s; quota resets at midnight UTC+8", family, hint)
}

// accountDailyQuotaMiddleware enforces the per-account daily budget,
// independently for the Gemini/other, Claude and Deepseek model families.
// Failures (non-2xx responses) never consume quota: the check runs before the
// request, and the counter only advances after a 2xx response completes. When
// the feature is disabled (or the account cannot be resolved) it is a
// pass-through.
func (s *Server) accountDailyQuotaMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		var q config.AccountDailyQuotaConfig
		if s != nil && s.cfg != nil {
			q = s.cfg.AccountDailyQuota
		}
		if !q.Enabled {
			c.Next()
			return
		}
		if c.GetHeader("Authorization") == "" {
			c.Next()
			return
		}
		userID := logging.DiscordUserIDForHeader(c.GetHeader("Authorization"))
		if userID == "" {
			// Not a gateway account (plain proxy key / management key) — unlimited.
			c.Next()
			return
		}
		// Privileged accounts are never counted and never refused: counting them
		// would still surface as a shrinking "remaining" row in the portal, which
		// is the same lie as refusing the call.
		if s.accountUnlimited(userID) {
			c.Next()
			return
		}
		model := readRequestBodyModel(c)
		// Some channels are not AGY credentials: they are separate providers with
		// their own ledger (a bridge may meter its own daily allowance). They are
		// recognised by pointing base-url at an in-process bridge on this gateway,
		// so a new channel is a config entry, not a code branch — and it never
		// consumes or is refused by an AGY daily budget it does not have.
		if s.servedByLocalBridge(model) {
			c.Next()
			return
		}
		family := requestModelFamily(model)
		weight := requestModelWeight(model)
		// Non-Gemini/Claude/Deepseek models are not tracked at all (no counting,
		// no limit).
		if family != "" {
			// The game wager ledger moves the used counter (wins reduce it,
			// losses increase it), so the limit itself never changes.
			budget := s.accountQuotaBudget(userID, family, q)
			if s.quotaLimitReached(userID, family, budget) {
				c.JSON(http.StatusTooManyRequests, gin.H{
					"error":       quotaLimitMessage(family, budget, q),
					"retry_after": 3600,
				})
				c.Abort()
				return
			}
		}
		c.Next()
		// Failures do not count: only a completed 2xx response consumes quota.
		// Opus-class models consume 5 units per successful call, others 1.
		if family != "" && c.Writer.Status() >= http.StatusOK && c.Writer.Status() < http.StatusMultipleChoices {
			accountQuotaStore.countSuccessN(userID, family, int64(weight))
		}
	}
}

// accountQuotaUsageTTL bounds how often the usage endpoint re-scans the full
// gateway account registry. The data only changes when a successful upstream
// call lands or a game wager settles, so serving a couple-seconds-stale
// snapshot is fine and saves re-walking every registered account per request
// (the portal polls this endpoint on every page render).
const accountQuotaUsageTTL = 2 * time.Second

// accountQuotaUsageCache is the package-level short-TTL cache for the usage
// endpoint response body.
type accountQuotaUsageCache struct {
	mu      sync.Mutex
	enabled bool
	date    string
	at      time.Time
	body    []byte
}

var accountUsageCache = &accountQuotaUsageCache{}

// serveCachedUsage returns the cached JSON body when it is fresh for the
// current (enabled, date) state, or nil when the cache must be rebuilt.
func (uc *accountQuotaUsageCache) serveCachedUsage(c *gin.Context, enabled bool, date string) bool {
	uc.mu.Lock()
	defer uc.mu.Unlock()
	if uc.body == nil || uc.enabled != enabled || uc.date != date || time.Since(uc.at) > accountQuotaUsageTTL {
		return false
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", uc.body)
	return true
}

// storeUsage caches a freshly built response body for the current state.
func (uc *accountQuotaUsageCache) storeUsage(enabled bool, date string, body []byte) {
	uc.mu.Lock()
	uc.enabled = enabled
	uc.date = date
	uc.at = time.Now()
	uc.body = body
	uc.mu.Unlock()
}

// handleAccountDailyQuotaUsage reports today's successful-call usage and the
// computed budget for every gateway account per model family, so the control
// panel can show how close each account is to its Gemini and Claude daily
// limits independently.
func (s *Server) handleAccountDailyQuotaUsage(c *gin.Context) {
	var q config.AccountDailyQuotaConfig
	enabled := false
	if s != nil && s.cfg != nil {
		q = s.cfg.AccountDailyQuota
		enabled = q.Enabled
	}
	date := quotaDayKey(time.Now())
	if accountUsageCache.serveCachedUsage(c, enabled, date) {
		return
	}
	used := accountQuotaStore.snapshot()
	type row struct {
		UserID string `json:"user_id"`
		Family string `json:"family"`
		Used   int64  `json:"used"`
		Budget int    `json:"budget"`
	}
	rows := make([]row, 0)
	// Every registered gateway account gets a row per family (used may be 0) so
	// the panel shows the assigned daily budget even before any traffic.
	// Used is the effective counter (real calls + game wager adjustment), so a
	// user who won quota sees fewer calls consumed; the budget never moves.
	// When the game is active, frozen in-flight bets are also counted as used so
	// the portal's implied remaining (budget - used) exactly matches the game
	// panel's remaining bettable quota (budget - used - frozen).
	identities := logging.ListUserKeyIdentities()
	known := make(map[string]bool, len(identities))
	for _, acct := range identities {
		known[acct.UserID] = true
	}
	for _, family := range config.QuotaFamilies {
		for _, acct := range identities {
			budget := 0
			effUsed := used[acct.UserID+"|"+family]
			if enabled {
				budget = s.accountQuotaBudget(acct.UserID, family, q)
				effUsed = s.effectiveUsed(acct.UserID, family)
				effUsed += int64(gameWager.frozenAmount(s.cfg, acct.UserID, family))
			}
			rows = append(rows, row{UserID: acct.UserID, Family: family, Used: effUsed, Budget: budget})
		}
	}
	// Accounts that accumulated usage today but are no longer in the registry
	// (deleted user keys) still appear so the data is not silently dropped.
	for key, n := range used {
		userID, family, ok := strings.Cut(key, "|")
		if !ok {
			continue
		}
		if !known[userID] {
			budget := 0
			effUsed := n
			if enabled {
				budget = s.accountQuotaBudget(userID, family, q)
				effUsed = s.effectiveUsed(userID, family)
				effUsed += int64(gameWager.frozenAmount(s.cfg, userID, family))
			}
			rows = append(rows, row{UserID: userID, Family: family, Used: effUsed, Budget: budget})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].UserID != rows[j].UserID {
			return rows[i].UserID < rows[j].UserID
		}
		return rows[i].Family < rows[j].Family
	})
	payload := gin.H{
		"enabled": enabled,
		"date":    date,
		"usage":   rows,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to encode usage"})
		return
	}
	accountUsageCache.storeUsage(enabled, date, body)
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

// invalidateUsageCache drops the cached usage response body so the next read of
// /v0/management/account-daily-quota/usage is rebuilt from live counters. A
// quota reset must be visible there immediately, and the 2-second TTL would
// otherwise hide it.
func (uc *accountQuotaUsageCache) invalidateUsageCache() {
	uc.mu.Lock()
	uc.body = nil
	uc.at = time.Time{}
	uc.mu.Unlock()
}

// resetAccountQuotaUsage zeroes one Discord account's used-quota for the current
// day, across every model family it uses, so the capacity is genuinely freed
// rather than only displayed as zero.
//
// Two stores hold "usage" for an account and both have to move:
//   - accountQuotaStore: the real per-family successful-call counter, persisted
//     to <log dir>/account-daily-quota.json, zeroed and flushed to disk;
//   - gameWager.adjust: the day's net wager adjustment on top of that counter.
//     Only a POSITIVE adjustment (quota lost to a losing bet) is cleared: that
//     is consumed quota, so a reset legitimately takes it away. A NEGATIVE
//     adjustment is quota the account WON at roulette; it is deliberately left
//     alone, because a reset frees capacity and must never claw back winnings.
//
// In-flight frozen bets are untouched as well: they belong to a match that is
// still running and are returned to the account when that match settles. The
// usage endpoint counts a frozen bet as used, so a user in a live match may
// briefly still see a non-zero "used" after a reset; that is the withheld bet,
// not leftover usage.
//
// The cache refund is cleared too: the capacity it handed back belongs to the
// same day's used counter, so a reset must take it away as well (see
// cacheRefund.resetUser).
//
// One thing is deliberately NOT cleared: quota that was converted instead of
// consumed. The units the account sold into sea cash today are re-charged
// right after the counters are zeroed (see seaCash.todayMintedUnits), because
// the coins they bought survive the reset — without the re-charge,
// mint -> reset would print coins out of nothing. And quota the account BOUGHT
// with coins (the reverse exchange's credit) is left alone: it is capacity the
// account paid for, so a reset frees capacity on top of it, exactly like wager
// winnings.
//
// The returned list names the families whose counter actually moved, sorted;
// empty means the account had nothing to reset (which is still a successful
// reset). cfg only locates the game-wager store's persistence file (nil is
// accepted and falls back to the default location).
func resetAccountQuotaUsage(cfg *config.Config, userID string) []string {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}
	cleared := accountQuotaStore.resetUser(userID)
	touched := make(map[string]bool, len(cleared)+2)
	for _, family := range cleared {
		touched[family] = true
	}
	// Re-charge the units sold into sea cash today (see the note above). The
	// re-charge is flushed immediately, exactly like resetUser: a crash in
	// between must not leave the mint's cost erased while the coins remain.
	if minted := seaCash.todayMintedUnits(cfg, userID); len(minted) > 0 {
		for family, units := range minted {
			accountQuotaStore.countSuccessN(userID, family, units)
			touched[family] = true
		}
		accountQuotaStore.mu.Lock()
		accountQuotaStore.flushLocked()
		accountQuotaStore.mu.Unlock()
	}
	for _, family := range gameWager.resetLostUsage(cfg, userID) {
		touched[family] = true
	}
	if cacheRefund.resetUser(cfg, userID) {
		touched["claude"] = true
	}
	accountUsageCache.invalidateUsageCache()
	out := make([]string, 0, len(touched))
	for family := range touched {
		out = append(out, family)
	}
	sort.Strings(out)
	log.Infof("account daily quota: reset today's usage for user %s (families %v)", userID, out)
	return out
}

// installResetAccountQuotaHook publishes the reset implementation to the
// management package, which serves POST /v0/management/resetcodes/redeem (the
// endpoint the gateway portal calls when a 神秘兑换码 is redeemed). The hook is an
// indirection because this package already imports the management package for
// the game-wager endpoints, so a direct dependency would be an import cycle.
func installResetAccountQuotaHook() {
	management.ResetAccountQuota = resetAccountQuotaUsage
}
