package api

import (
	"encoding/json"
	"fmt"
	"math/rand"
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
	log "github.com/sirupsen/logrus"
)

// gameWagerFileEnv optionally overrides where per-account game wager state
// (frozen bets + daily used-count adjustments + cumulative stats) is
// persisted. Defaults to <log dir>/game-wager.json.
const gameWagerFileEnv = "CPA_GAME_WAGER_FILE"

// gameWagerRakeRate is the house cut applied to the loser's bet when a match
// settles: winners share (1 - rake) of the total lost pool.
const gameWagerRakeRate = 0.10

// gameWagerMinBet is the lowest allowed bet per player.
const gameWagerMinBet = 10

// gameWagerKey joins a user id + quota family into one storage key, so
// Gemini and Claude bets stay independent exactly like the daily quotas.
func gameWagerKey(userID, family string) string { return userID + "|" + family }

// gameWagerStore tracks:
//   - frozen: per user+family amounts withheld while a match is running, so
//     the same remaining quota cannot be bet twice.
//   - adjust: per-day net adjustment of the *used* counter. Winning reduces
//     today's used count (more calls left), losing increases it (fewer calls
//     left). The daily quota *limit* never moves — only usage does, which is
//     exactly what "投注用配额、不是上限转移" means.
//   - stats: cumulative wins/losses/net for the leaderboard.
type gameWagerStore struct {
	mu       sync.Mutex
	path     string
	pathSet  bool
	frozen   map[string]int            // "user|family" -> amount withheld
	frozenAt map[string]int64          // "user|family" -> unix seconds when frozen (for TTL)
	adjust   map[string]map[string]int // day -> "user|family" -> net used-count adjustment
	stats    map[string]gameUserStats
	dropCfg  gameDropConfig // registration-code drop knobs (panel-configurable)
	dropSt   gameDropState  // persisted pity ledger so restarts keep counters
	dirty    bool
	flushed  bool
}

// gameWagerFrozenTTL is how long a frozen bet can exist before it is treated
// as abandoned (e.g. the match server restarted mid-game or an aborted room
// never settled) and auto-released. Matches last at most a few minutes, so a
// much larger deadline safely only frees true leaks. This keeps a crash from
// permanently eating a user's bettable quota.
const gameWagerFrozenTTL = 30 * time.Minute

type gameUserStats struct {
	Wins   int `json:"wins"`
	Losses int `json:"losses"`
	Net    int `json:"net"` // cumulative net quota gained/lost
}

var gameWager = &gameWagerStore{}

func (st *gameWagerStore) resolvePathLocked(cfg *config.Config) string {
	if st.pathSet {
		return st.path
	}
	st.pathSet = true
	if p := strings.TrimSpace(os.Getenv(gameWagerFileEnv)); p != "" {
		st.path = p
	} else {
		st.path = filepath.Join(logging.ResolveLogDirectory(cfg), "game-wager.json")
	}
	return st.path
}

type gameWagerFile struct {
	Frozen   map[string]int            `json:"frozen"`
	FrozenAt map[string]int64          `json:"frozen_at"`
	Adjust   map[string]map[string]int `json:"adjust"`
	Stats    map[string]gameUserStats  `json:"stats"`
	DropCfg  gameDropConfig            `json:"drop_config,omitempty"`
	Drop     gameDropState             `json:"drop_state,omitempty"`
}

// gameDropConfig is the operator-facing configuration for the roulette
// registration-code drop (managed via /v0/management/game/drop-config):
//   - Probability: base chance per settled free-play match (percent).
//   - TotalLimit: how many people in total may come in through this channel
//     (一码一人, one code mints one slot); the operator can raise/lower it
//     anytime (可补充), drops pause once Drops reaches the limit and resume
//     when the limit is raised.
//   - Boost: optional pity system — after each free-play win without a drop the
//     winner's chance rises by BoostPerMiss percent, capped at BoostCap, and
//     resets on their next successful drop.
type gameDropConfig struct {
	Enabled      bool `json:"enabled"`
	Probability  int  `json:"probability_percent"`
	TotalLimit   int  `json:"total_limit"`
	BoostEnabled bool `json:"boost_enabled"`
	BoostPerMiss int  `json:"boost_per_miss_percent"`
	BoostCap     int  `json:"boost_cap_percent"`
}

// gameDropState persists the drop ledger so a restart does not reset pity.
type gameDropState struct {
	Misses map[string]int `json:"misses,omitempty"`  // winner userID -> consecutive staked wins without a drop
	Drops  int            `json:"drops"`             // total successful drops
	LastAt int64          `json:"last_at,omitempty"` // unix seconds of the last drop
}

// normalizeDropConfig clamps every knob to its valid range and ensures the
// pity cap never sits below the base probability while boosting is enabled.
func normalizeDropConfig(c gameDropConfig) gameDropConfig {
	if c.Probability < 0 {
		c.Probability = 0
	}
	if c.Probability > 100 {
		c.Probability = 100
	}
	if c.TotalLimit <= 0 {
		c.TotalLimit = 20
	}
	if c.TotalLimit > 1000 {
		c.TotalLimit = 1000
	}
	if c.BoostPerMiss < 0 {
		c.BoostPerMiss = 0
	}
	if c.BoostCap < 0 {
		c.BoostCap = 0
	}
	if c.BoostCap > 100 {
		c.BoostCap = 100
	}
	if c.BoostEnabled && c.BoostCap < c.Probability {
		c.BoostCap = c.Probability
	}
	return c
}

func (st *gameWagerStore) loadLocked(cfg *config.Config) {
	if st.frozen != nil {
		return
	}
	st.frozen = map[string]int{}
	st.frozenAt = map[string]int64{}
	st.adjust = map[string]map[string]int{}
	st.stats = map[string]gameUserStats{}
	st.dropCfg = normalizeDropConfig(gameDropConfig{Probability: 5, TotalLimit: 20})
	st.dropSt = gameDropState{Misses: map[string]int{}}
	st.path = st.resolvePathLocked(cfg)
	raw, err := os.ReadFile(st.path)
	if err != nil {
		return
	}
	var f gameWagerFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Warnf("game wager: ignoring unreadable file %s: %v", st.path, err)
		return
	}
	if f.Frozen != nil {
		st.frozen = f.Frozen
	}
	if f.FrozenAt != nil {
		st.frozenAt = f.FrozenAt
	}
	if f.Adjust != nil {
		st.adjust = f.Adjust
	}
	if f.Stats != nil {
		st.stats = f.Stats
	}
	st.dropCfg = normalizeDropConfig(f.DropCfg)
	st.dropSt = f.Drop
	if st.dropSt.Misses == nil {
		st.dropSt.Misses = map[string]int{}
	}
	// Frozen entries missing a timestamp were written by an older build and are
	// almost certainly leaks (nobody keeps a bet frozen across a restart). Mark
	// them as already-stale so the next sweep frees them immediately.
	for k := range st.frozen {
		if st.frozenAt[k] == 0 {
			st.frozenAt[k] = 1 // ancient -> reaped on next sweep
		}
	}
}

func (st *gameWagerStore) flushLocked(cfg *config.Config) {
	if !st.dirty || st.path == "" {
		return
	}
	today := quotaDayKey(time.Now())
	out := gameWagerFile{
		Frozen:   st.frozen,
		FrozenAt: st.frozenAt,
		Adjust:   map[string]map[string]int{today: st.adjust[today]},
		Stats:    st.stats,
		DropCfg:  st.dropCfg,
		Drop:     st.dropSt,
	}
	if len(out.Frozen) == 0 {
		out.Frozen = map[string]int{}
	}
	if len(out.FrozenAt) == 0 {
		out.FrozenAt = map[string]int64{}
	}
	if len(out.Adjust[today]) == 0 {
		out.Adjust = map[string]map[string]int{}
	}
	if len(out.Stats) == 0 {
		out.Stats = map[string]gameUserStats{}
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
		log.Warnf("game wager: failed to write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, st.path); err != nil {
		log.Warnf("game wager: failed to persist %s: %v", st.path, err)
		return
	}
	st.dirty = false
}

// gameWagerFlushInterval is how often dirty wager state is written to disk. It
// is a var (not a const) so the test binary can park the persist loop;
// production never changes it.
var gameWagerFlushInterval = 15 * time.Second

func (st *gameWagerStore) ensureFlusherLocked(cfg *config.Config) {
	if st.flushed {
		return
	}
	st.flushed = true
	go func() {
		ticker := time.NewTicker(gameWagerFlushInterval)
		defer ticker.Stop()
		for range ticker.C {
			st.mu.Lock()
			st.reapStaleFrozenLocked(cfg)
			st.flushLocked(cfg)
			st.mu.Unlock()
		}
	}()
}

// reapStaleFrozenLocked releases any frozen bet whose freeze time is older than
// gameWagerFrozenTTL. This guarantees an aborted match or a gateway restart can
// never permanently tie up a user's bettable quota.
func (st *gameWagerStore) reapStaleFrozenLocked(cfg *config.Config) {
	if st.frozen == nil {
		st.loadLocked(cfg)
	}
	now := time.Now().Unix()
	for k := range st.frozen {
		t := st.frozenAt[k]
		if t == 0 || now-t >= int64(gameWagerFrozenTTL.Seconds()) {
			delete(st.frozen, k)
			delete(st.frozenAt, k)
			st.dirty = true
			log.Infof("game wager: auto-released stale frozen bet %s", k)
		}
	}
}

// usedAdjust returns today's net used-counter adjustment for one user+family
// (negative = won, so fewer calls counted; positive = lost, so more calls
// counted). Callers hold no lock.
func (st *gameWagerStore) usedAdjust(cfg *config.Config, userID, family string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(cfg)
	}
	day := quotaDayKey(time.Now())
	return st.adjust[day][gameWagerKey(userID, family)]
}

// effectiveUsed computes the used count for quota checks including the sea-cash
// exchange credit, the game wager ledger and the cache refund: real successful
// calls + wager adjustment - units bought with sea cash - cache refund. The
// cache refund only ever applies to the Claude family (the Gemini backend does
// not prefix-cache), so other families are unaffected.
// Can be negative when bought units, winnings and refunds exceed today's usage
// (granting extra calls above the base budget).
func (s *Server) effectiveUsed(userID, family string) int64 {
	used := accountQuotaStore.used(userID, family)
	adj := int64(gameWager.usedAdjust(s.cfg, userID, family))
	used += adj
	used -= int64(seaCash.creditUnits(s.cfg, userID, family))
	if family == "claude" {
		used -= cacheRefund.refundUnits(s.cfg, userID)
	}
	return used
}

// frozenAmount returns the amount currently withheld for an in-flight match.
func (st *gameWagerStore) frozenAmount(cfg *config.Config, userID, family string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(cfg)
	}
	return st.frozen[gameWagerKey(userID, family)]
}

// resetLostUsage clears today's POSITIVE wager adjustment for one account across
// every family and persists the change. A positive adjustment is quota the
// account consumed by losing a bet, so clearing it is what a quota reset is
// supposed to free. A negative adjustment (quota won at roulette) is left
// alone: a reset frees capacity and must never take winnings back. Frozen
// in-flight bets are untouched too - they belong to a match that is still
// running.
//
// It returns the families whose adjustment actually moved, sorted.
func (st *gameWagerStore) resetLostUsage(cfg *config.Config, userID string) []string {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}
	day := quotaDayKey(time.Now())
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(cfg)
	}
	if st.adjust == nil {
		st.adjust = map[string]map[string]int{}
	}
	dayAdjust := st.adjust[day]
	if len(dayAdjust) == 0 {
		return nil
	}
	families := make([]string, 0, len(config.QuotaFamilies))
	for _, family := range config.QuotaFamilies {
		key := gameWagerKey(userID, family)
		if dayAdjust[key] <= 0 {
			continue
		}
		delete(dayAdjust, key)
		families = append(families, family)
	}
	if len(families) == 0 {
		return nil
	}
	if len(dayAdjust) == 0 {
		delete(st.adjust, day)
	}
	st.dirty = true
	st.ensureFlusherLocked(cfg)
	st.flushLocked(cfg)
	sort.Strings(families)
	return families
}

// remainingForBet computes how much a user can still bet right now in one
// family: the family's remaining quota (limit - effective used - frozen),
// never below zero.
func (s *Server) gameRemainingForBet(userID, family string) int {
	var q config.AccountDailyQuotaConfig
	if s != nil && s.cfg != nil {
		q = s.cfg.AccountDailyQuota
	}
	if !q.Enabled {
		return 0
	}
	if family != "gemini" && family != "claude" {
		return 0
	}
	budget := s.accountQuotaBudget(userID, family, q)
	if budget <= 0 {
		return 0 // unlimited budget -> betting disabled for safety
	}
	left := budget - int(s.effectiveUsed(userID, family)) - gameWager.frozenAmount(s.cfg, userID, family)
	if left < 0 {
		left = 0
	}
	return left
}

// freezeBet withholds `amount` from the user's remaining quota for an
// in-flight match. Returns the total frozen for that user+family (or 0 +
// error). A zero amount is a free-play (练习局) bet: nothing is withheld,
// quota checks are skipped, and the ledger is untouched.
func (s *Server) freezeBet(userID, family string, amount int) (int, error) {
	st := gameWager
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(s.cfg)
	}
	if amount == 0 {
		return 0, nil // free play, no stake
	}
	if amount < gameWagerMinBet {
		return 0, errGame("投注金额不能低于 %d", gameWagerMinBet)
	}
	used := accountQuotaStore.snapshot()
	var q config.AccountDailyQuotaConfig
	if s != nil && s.cfg != nil {
		q = s.cfg.AccountDailyQuota
	}
	if !q.Enabled || (family != "gemini" && family != "claude") {
		return 0, errGame("当前配额未启用，无法投注")
	}
	budget := s.accountQuotaBudget(userID, family, q)
	if budget <= 0 {
		return 0, errGame("当前配额为无限，无法投注")
	}
	usedCount := used[userID+"|"+family]
	day := quotaDayKey(time.Now())
	adj := st.adjust[day][gameWagerKey(userID, family)]
	rem := budget - int(usedCount) - adj - st.frozen[gameWagerKey(userID, family)]
	if rem < 0 {
		rem = 0
	}
	if amount > rem {
		return 0, errGame("投注金额超过可用额度（剩余 %d）", rem)
	}
	key := gameWagerKey(userID, family)
	st.frozen[key] += amount
	st.frozenAt[key] = time.Now().Unix()
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
	return st.frozen[key], nil
}

// releaseBet returns a frozen bet (match cancelled / draw / refund). Never
// goes below zero.
func (s *Server) releaseBet(userID, family string, amount int) {
	st := gameWager
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(s.cfg)
	}
	key := gameWagerKey(userID, family)
	st.frozen[key] -= amount
	if st.frozen[key] <= 0 {
		delete(st.frozen, key)
		delete(st.frozenAt, key)
	}
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
}

// gameDropRoll returns 0..99 and decides whether a drop hits (roll < chance).
// Overridable in tests.
var gameDropRoll = func() int { return rand.Intn(100) }

// gameDropResult carries the freshly minted registration codes handed to the
// match winner by the gateway ("drop" field of the settle response).
type gameDropResult struct {
	Codes []string `json:"codes"`
}

// settleMatch applies a finished match's outcome to the used-count ledger:
//   - every loser's used count rises by their bet (fewer calls left today);
//   - winners share (1 - rake) of the total lost pool as a *negative* used
//     adjustment (more calls left today) and get their own bet back (it was
//     only frozen, never charged);
//   - all frozen bets for the involved users are released.
//
// The daily quota limit never moves — only today's usage does. When the drop
// feature is enabled and the match was a zero-bet free-play match, the winner
// may also win registration codes (returned for the gateway to display).
func (s *Server) settleMatch(winners, losers []string, bets map[string]int) *gameDropResult {
	st := gameWager
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(s.cfg)
	}
	day := quotaDayKey(time.Now())
	if st.adjust[day] == nil {
		st.adjust[day] = map[string]int{}
	}

	totalLost := 0
	for _, loser := range losers {
		amt := bets[loser]
		if amt <= 0 {
			continue
		}
		st.adjust[day][loser] += amt // loser: used count rises by the bet
		st.frozen[loser] -= amt
		if st.frozen[loser] <= 0 {
			delete(st.frozen, loser)
			delete(st.frozenAt, loser)
		}
		totalLost += amt
		uid, _, _ := strings.Cut(loser, "|")
		stat := st.stats[uid]
		stat.Losses++
		stat.Net -= amt
		st.stats[uid] = stat
	}
	pool := int(float64(totalLost) * (1 - gameWagerRakeRate))
	if pool > 0 && len(winners) > 0 {
		share := pool / len(winners)
		remainder := pool - share*len(winners)
		for i, winner := range winners {
			gain := share
			if i == 0 {
				gain += remainder
			}
			if gain <= 0 {
				continue
			}
			st.adjust[day][winner] -= gain // winner: used count drops
			st.frozen[winner] -= bets[winner]
			if st.frozen[winner] <= 0 {
				delete(st.frozen, winner)
				delete(st.frozenAt, winner)
			}
			uid, _, _ := strings.Cut(winner, "|")
			stat := st.stats[uid]
			stat.Wins++
			stat.Net += gain
			st.stats[uid] = stat
		}
	} else {
		// Nobody to pay: refund every winner's own bet.
		for _, winner := range winners {
			st.frozen[winner] -= bets[winner]
			if st.frozen[winner] <= 0 {
				delete(st.frozen, winner)
				delete(st.frozenAt, winner)
			}
		}
	}
	_ = losers
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)

	return s.rollGameDropLocked(winners, bets)
}

// rollGameDropLocked decides whether a settled match mints registration codes
// for the winner. ONLY zero-bet (free-play) matches drop — that is the
// recruiting channel: players without quota (usually brand-new members with no
// credential yet) play free matches and can win a registration code to 转正.
// Staked matches never drop, so the reward stays a newcomer perk. With the
// optional pity boost enabled, each free-play win without a drop raises that
// winner's chance until their next hit. Callers hold st.mu.
func (s *Server) rollGameDropLocked(winners []string, bets map[string]int) *gameDropResult {
	st := gameWager
	cfg := s.dropConfigLocked()
	if !cfg.Enabled || len(winners) == 0 {
		return nil
	}
	totalBet := 0
	for _, amt := range bets {
		totalBet += amt
	}
	if totalBet > 0 {
		return nil // staked matches never drop codes
	}
	winnerUID, _, _ := strings.Cut(winners[0], "|")
	if winnerUID == "" {
		return nil
	}
	if st.dropSt.Misses == nil {
		st.dropSt.Misses = map[string]int{}
	}
	miss := func() {
		if cfg.BoostEnabled {
			st.dropSt.Misses[winnerUID]++
			st.dirty = true
		}
	}
	chance := cfg.Probability
	if cfg.BoostEnabled {
		chance += st.dropSt.Misses[winnerUID] * cfg.BoostPerMiss
		if chance > cfg.BoostCap {
			chance = cfg.BoostCap
		}
	}
	if gameDropRoll() >= chance {
		miss()
		return nil
	}
	// Channel quota: only so many people may come in through this channel
	// (可补充). Once Drops reaches TotalLimit no more codes mint — and misses
	// are not counted either, so raising the limit later resumes drops with
	// the pity ledger intact.
	if st.dropSt.Drops >= cfg.TotalLimit {
		return nil
	}
	codes, err := management.GameDropRegcodes(1)
	if err != nil || len(codes) == 0 {
		// Minting failed (e.g. no regcode file configured): count as a miss so
		// pity keeps climbing instead of silently swallowing the drop.
		log.Warnf("game wager: regcode drop mint failed: %v", err)
		miss()
		return nil
	}
	delete(st.dropSt.Misses, winnerUID)
	st.dropSt.Drops++
	st.dropSt.LastAt = time.Now().Unix()
	st.dirty = true
	return &gameDropResult{Codes: codes}
}

// dropConfigLocked returns the normalized drop configuration. Callers hold
// st.mu (or the store is guaranteed loaded).
func (s *Server) dropConfigLocked() gameDropConfig {
	st := gameWager
	if st.dropSt.Misses == nil {
		st.dropSt.Misses = map[string]int{}
	}
	return normalizeDropConfig(st.dropCfg)
}

// handleGameStatus reports a user's frozen amount and remaining bettable
// quota per family.
func (s *Server) handleGameStatus(c *gin.Context) {
	userID := strings.TrimSpace(c.Query("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing user_id"})
		return
	}
	// Reap any stale frozen bets so a user's opening the game panel immediately
	// reflects quota that a crashed match would otherwise keep tied up, then
	// start the flusher so the purge is persisted.
	gameWager.mu.Lock()
	gameWager.reapStaleFrozenLocked(s.cfg)
	gameWager.flushLocked(s.cfg)
	gameWager.ensureFlusherLocked(s.cfg)
	gameWager.mu.Unlock()
	c.JSON(http.StatusOK, gin.H{
		"user_id": userID, "frozen": gameWager.frozenAmount(s.cfg, userID, "gemini") + gameWager.frozenAmount(s.cfg, userID, "claude"),
		"remaining": map[string]int{
			"gemini": s.gameRemainingForBet(userID, "gemini"),
			"claude": s.gameRemainingForBet(userID, "claude"),
		},
	})
}

// handleGameFreeze withholds a bet for an in-flight match.
func (s *Server) handleGameFreeze(c *gin.Context) {
	var req struct {
		UserID string `json:"user_id"`
		Family string `json:"family"`
		Amount int    `json:"amount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.UserID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	userID := strings.TrimSpace(req.UserID)
	family := strings.ToLower(strings.TrimSpace(req.Family))
	if family != "gemini" && family != "claude" {
		family = "gemini"
	}
	frozen, err := s.freezeBet(userID, family, req.Amount)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"user_id": userID, "family": family, "frozen": frozen})
}

// handleGameRelease returns a frozen bet (match cancelled / draw).
func (s *Server) handleGameRelease(c *gin.Context) {
	var req struct {
		UserID string `json:"user_id"`
		Family string `json:"family"`
		Amount int    `json:"amount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.UserID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	userID := strings.TrimSpace(req.UserID)
	family := strings.ToLower(strings.TrimSpace(req.Family))
	if family != "gemini" && family != "claude" {
		family = "gemini"
	}
	s.releaseBet(userID, family, req.Amount)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleGameSettle applies a finished match's outcome to the quota ledger.
func (s *Server) handleGameSettle(c *gin.Context) {
	var req struct {
		Winners []string       `json:"winners"`
		Losers  []string       `json:"losers"`
		Bets    map[string]int `json:"bets"` // key: "user|family" -> amount
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if len(req.Losers) == 0 || len(req.Bets) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing losers or bets"})
		return
	}
	drop := s.settleMatch(req.Winners, req.Losers, req.Bets)
	c.JSON(http.StatusOK, gin.H{"ok": true, "drop": drop})
}

// handleGameDropConfigGet reports the current drop configuration plus drop
// ledger state for the panel.
func (s *Server) handleGameDropConfigGet(c *gin.Context) {
	st := gameWager
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(s.cfg)
	}
	cfg := normalizeDropConfig(st.dropCfg)
	c.JSON(http.StatusOK, gin.H{
		"config": cfg,
		"state": gin.H{
			"drops":   st.dropSt.Drops,
			"last_at": st.dropSt.LastAt,
			"misses":  len(st.dropSt.Misses),
		},
	})
}

// handleGameDropConfigSet updates the drop configuration from the panel.
// Knobs are clamped to valid ranges; enabling the pity boost with a cap below
// the base probability raises the cap to the base.
func (s *Server) handleGameDropConfigSet(c *gin.Context) {
	var req gameDropConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	cfg := normalizeDropConfig(req)
	st := gameWager
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen == nil {
		st.loadLocked(s.cfg)
	}
	st.dropCfg = cfg
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
	st.flushLocked(s.cfg)
	log.Infof("game wager: drop config updated: enabled=%v probability=%d%% total_limit=%d boost=%v/%d%%/%d%%",
		cfg.Enabled, cfg.Probability, cfg.TotalLimit, cfg.BoostEnabled, cfg.BoostPerMiss, cfg.BoostCap)
	c.JSON(http.StatusOK, gin.H{"ok": true, "config": st.dropCfg})
}

// handleGameLeaderboard returns cumulative win/loss/net stats, most profitable
// accounts first.
func (s *Server) handleGameLeaderboard(c *gin.Context) {
	st := gameWager
	st.mu.Lock()
	if st.frozen == nil {
		st.loadLocked(s.cfg)
	}
	type row struct {
		UserID string `json:"user_id"`
		Name   string `json:"name"`
		Wins   int    `json:"wins"`
		Losses int    `json:"losses"`
		Net    int    `json:"net"`
	}
	nameByID := make(map[string]string)
	for _, acct := range logging.ListUserKeyIdentities() {
		nameByID[acct.UserID] = acct.Username
	}
	rows := make([]row, 0, len(st.stats))
	for id, stat := range st.stats {
		rows = append(rows, row{UserID: id, Name: nameByID[id], Wins: stat.Wins, Losses: stat.Losses, Net: stat.Net})
	}
	st.mu.Unlock()
	// stable sort by net desc, then wins desc
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0; j-- {
			a, b := rows[j], rows[j-1]
			if a.Net > b.Net || (a.Net == b.Net && a.Wins > b.Wins) {
				rows[j], rows[j-1] = rows[j-1], rows[j]
			} else {
				break
			}
		}
	}
	if len(rows) > 50 {
		rows = rows[:50]
	}
	c.JSON(http.StatusOK, gin.H{"leaderboard": rows})
}

func errGame(format string, args ...any) error {
	return &gameWagerError{msg: fmt.Sprintf(format, args...)}
}

type gameWagerError struct{ msg string }

func (e *gameWagerError) Error() string { return e.msg }
