package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	log "github.com/sirupsen/logrus"
)

// Sea cash (海钞) is the site's single game currency. Everything that used to be
// wagered in quota units is wagered in sea cash: the roulette and 即刻落槌 share
// one wallet, so a bet placed in one game is money the other cannot spend.
//
// Wallet:
//   - balance: coins the account owns. Unlike daily quota this is persistent —
//     it never resets at midnight.
//   - frozen:  coins withheld while a match runs. It is the wallet's version of
//     the quota freeze: the same coins cannot be staked twice, and a crashed
//     match cannot be settled twice. withdrawn = balance - frozen.
//   - stats:   cumulative wins/losses/net for the leaderboard.
//
// Exchange (兑换中心):
//   - mint (额度 -> 海钞): unlimited per day, priced at the family's rate. The
//     units are spent out of TODAY's remaining quota — the daily counter moves
//     up exactly as a call would move it — so minted coins are always backed by
//     quota the account really had left.
//   - redeem (海钞 -> 额度): capped per day (seaCashDailyRedeemCaps) and priced
//     at the same rate. The bought units are granted by LOWERING today's used
//     counter, i.e. extra calls today; the family's daily limit never moves.
//   - Deepseek is in neither direction: the family has no base allowance (it is
//     funded per live Freebuff credential) and is not exchangeable for now.
//
// The rates and caps live here rather than in the config file: they are part of
// the game's published pricing, they travel to the portal in every status
// response (so no UI hardcodes them), and the panel does not edit them.

// seaCashFileEnv optionally overrides where the wallet is persisted. Defaults to
// <log dir>/sea-cash.json.
const seaCashFileEnv = "CPA_SEA_CASH_FILE"

// seaCashRakeRate is the house cut on a settled match: winners share
// (1 - rake) of the coins the losers staked.
const seaCashRakeRate = 0.10

// seaCashMinBet is the lowest allowed stake per player, in sea cash.
const seaCashMinBet = 100

// seaCashFrozenTTL is how long a stake may stay frozen before it is treated as
// abandoned (match server restarted mid-game, aborted room that never settled)
// and auto-released. Matches last minutes, so this only ever frees real leaks.
const seaCashFrozenTTL = 30 * time.Minute

// seaLedgerKeep is how many ledger entries are kept per account. The ledger is
// the 海钞明细 the portal renders: every movement the wallet saw, newest at the
// top. 200 covers weeks of play for an active account while keeping the
// persisted file bounded.
const seaLedgerKeep = 200

// seaLedgerEntry is one wallet movement. Amount is the SIGNED balance delta
// (0 for freeze/release, which only move the frozen pot); FrozenDelta is the
// signed frozen delta (0 for everything else); Balance is the balance after
// the movement, so the portal can render a running total without replaying.
type seaLedgerEntry struct {
	TS          int64  `json:"ts"`
	Kind        string `json:"kind"` // freeze|release|win|loss|charge|award|mint|redeem
	Amount      int64  `json:"amount"`
	FrozenDelta int64  `json:"frozen_delta,omitempty"`
	Balance     int64  `json:"balance_after"`
	Note        string `json:"note,omitempty"`
}

// seaCashFlushInterval is how often dirty wallets are written to disk. It is a
// var (not a const) so the test binary can park the persist loop — production
// never changes it.
var seaCashFlushInterval = 15 * time.Second

// Exchange directions.
const (
	// seaCashMint spends quota units and credits coins (额度 -> 海钞).
	seaCashMint = "mint"
	// seaCashRedeem spends coins and grants quota units (海钞 -> 额度).
	seaCashRedeem = "redeem"
)

// seaCashRates prices one quota unit in sea cash, per model family. Both
// directions use the same rate: buying a unit back costs what it was worth when
// it was minted.
var seaCashRates = map[string]int64{
	config.QuotaFamilyClaude: 20000,
	config.QuotaFamilyGemini: 5000,
}

// seaCashDailyRedeemCaps bounds how many quota units one account may buy back
// per day and family. Minting has no cap; only the way back does.
var seaCashDailyRedeemCaps = map[string]int{
	config.QuotaFamilyClaude: 50,
	config.QuotaFamilyGemini: 100,
}

// seaUserStats is the cumulative record kept for the leaderboard.
type seaUserStats struct {
	Wins   int   `json:"wins"`
	Losses int   `json:"losses"`
	Net    int64 `json:"net"` // cumulative net coins gained/lost
}

// seaCashStore holds the wallet. balance/frozen/stats are permanent; credit and
// minted are day-scoped ledgers (credit is how much quota the reverse exchange
// granted today, minted is how many quota units the forward exchange SOLD
// today — units, not coins, so a quota reset can re-charge exactly what was
// converted) and are pruned the way the quota counters are.
type seaCashStore struct {
	mu       sync.Mutex
	path     string
	pathSet  bool
	balance  map[string]int64
	frozen   map[string]int64
	frozenAt map[string]int64
	credit   map[string]map[string]int // day -> "user|family" -> units bought today
	minted   map[string]map[string]int64
	stats    map[string]seaUserStats
	ledger   map[string][]seaLedgerEntry // user -> recent movements, oldest first
	dirty    bool
	flushed  bool
}

var seaCash = &seaCashStore{}

// seaCashFile is the on-disk shape.
type seaCashFile struct {
	Balance  map[string]int64            `json:"balance"`
	Frozen   map[string]int64            `json:"frozen"`
	FrozenAt map[string]int64            `json:"frozen_at"`
	Credit   map[string]map[string]int   `json:"credit"`
	Minted   map[string]map[string]int64 `json:"minted"`
	Stats    map[string]seaUserStats     `json:"stats"`
	Ledger   map[string][]seaLedgerEntry `json:"ledger,omitempty"`
}

// seaCashStatus is the wallet snapshot the portal renders: what the account
// owns, what is tied up in running matches, today's exchange activity, and the
// published rates and caps the UI prices from.
type seaCashStatus struct {
	UserID        string           `json:"user_id"`
	Day           string           `json:"day"`
	Balance       int64            `json:"balance"`
	Frozen        int64            `json:"frozen"`
	Available     int64            `json:"available"`
	MinBet        int64            `json:"min_bet"` // lowest allowed stake, for the UI's chip tiers
	Stats         seaUserStats     `json:"stats"`
	Rates         map[string]int64 `json:"rates"`
	RedeemCaps    map[string]int   `json:"redeem_caps"`
	TodayMinted   map[string]int64 `json:"today_minted"`   // quota units sold into coins today, per family
	TodayRedeemed map[string]int   `json:"today_redeemed"` // quota units bought with coins today, per family
}

func (st *seaCashStore) resolvePathLocked(cfg *config.Config) string {
	if st.pathSet {
		return st.path
	}
	st.pathSet = true
	if p := strings.TrimSpace(os.Getenv(seaCashFileEnv)); p != "" {
		st.path = p
	} else {
		st.path = filepath.Join(logging.ResolveLogDirectory(cfg), "sea-cash.json")
	}
	return st.path
}

func (st *seaCashStore) loadLocked(cfg *config.Config) {
	if st.balance != nil {
		return
	}
	st.balance = map[string]int64{}
	st.frozen = map[string]int64{}
	st.frozenAt = map[string]int64{}
	st.credit = map[string]map[string]int{}
	st.minted = map[string]map[string]int64{}
	st.stats = map[string]seaUserStats{}
	st.ledger = map[string][]seaLedgerEntry{}
	st.path = st.resolvePathLocked(cfg)
	raw, err := os.ReadFile(st.path)
	if err != nil {
		return
	}
	var f seaCashFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Warnf("sea cash: ignoring unreadable file %s: %v", st.path, err)
		return
	}
	if f.Balance != nil {
		st.balance = f.Balance
	}
	if f.Frozen != nil {
		st.frozen = f.Frozen
	}
	if f.FrozenAt != nil {
		st.frozenAt = f.FrozenAt
	}
	if f.Credit != nil {
		st.credit = f.Credit
	}
	if f.Minted != nil {
		st.minted = f.Minted
	}
	if f.Stats != nil {
		st.stats = f.Stats
	}
	if f.Ledger != nil {
		st.ledger = f.Ledger
	}
	// Stakes without a timestamp were written by a build that did not record one
	// and are almost certainly leaks: nobody keeps a stake frozen across a
	// restart. Mark them stale so the next sweep releases them.
	for id := range st.frozen {
		if st.frozenAt[id] == 0 {
			st.frozenAt[id] = 1
		}
	}
}

// recordLocked appends one movement to the account's ledger (oldest first) and
// trims to seaLedgerKeep. Callers hold st.mu and have already applied the
// movement to the maps, so the entry's balance_after is simply the live map.
func (st *seaCashStore) recordLocked(userID, kind string, amount, frozenDelta int64, note string) {
	if userID == "" {
		return
	}
	if st.ledger == nil {
		st.ledger = map[string][]seaLedgerEntry{}
	}
	st.ledger[userID] = append(st.ledger[userID], seaLedgerEntry{
		TS:          time.Now().Unix(),
		Kind:        kind,
		Amount:      amount,
		FrozenDelta: frozenDelta,
		Balance:     st.balance[userID],
		Note:        note,
	})
	if n := len(st.ledger[userID]); n > seaLedgerKeep {
		st.ledger[userID] = append([]seaLedgerEntry(nil), st.ledger[userID][n-seaLedgerKeep:]...)
	}
	st.dirty = true
}

func (st *seaCashStore) flushLocked(cfg *config.Config) {
	if !st.dirty || st.path == "" {
		return
	}
	today := quotaDayKey(time.Now())
	// Drop yesterday's ledgers and emptied wallets as we go: they can never be
	// read again, and a long-running proxy would otherwise keep every day it
	// ever saw in memory.
	for day := range st.credit {
		if day != today {
			delete(st.credit, day)
		}
	}
	for day := range st.minted {
		if day != today {
			delete(st.minted, day)
		}
	}
	for id, coins := range st.balance {
		if coins == 0 && st.frozen[id] == 0 && st.stats[id] == (seaUserStats{}) {
			delete(st.balance, id)
			delete(st.frozenAt, id)
		}
	}
	out := seaCashFile{
		Balance:  st.balance,
		Frozen:   st.frozen,
		FrozenAt: st.frozenAt,
		Credit:   map[string]map[string]int{},
		Minted:   map[string]map[string]int64{},
		Stats:    st.stats,
		Ledger:   map[string][]seaLedgerEntry{},
	}
	if len(st.credit[today]) > 0 {
		out.Credit[today] = st.credit[today]
	}
	if len(st.minted[today]) > 0 {
		out.Minted[today] = st.minted[today]
	}
	if len(st.ledger) > 0 {
		out.Ledger = st.ledger
	}
	if len(out.Balance) == 0 {
		out.Balance = map[string]int64{}
	}
	if len(out.Frozen) == 0 {
		out.Frozen = map[string]int64{}
	}
	if len(out.FrozenAt) == 0 {
		out.FrozenAt = map[string]int64{}
	}
	if len(out.Stats) == 0 {
		out.Stats = map[string]seaUserStats{}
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
		log.Warnf("sea cash: failed to write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, st.path); err != nil {
		log.Warnf("sea cash: failed to persist %s: %v", st.path, err)
		return
	}
	st.dirty = false
}

func (st *seaCashStore) ensureFlusherLocked(cfg *config.Config) {
	if st.flushed {
		return
	}
	st.flushed = true
	go func() {
		ticker := time.NewTicker(seaCashFlushInterval)
		defer ticker.Stop()
		for range ticker.C {
			st.mu.Lock()
			st.reapStaleFrozenLocked(cfg)
			st.flushLocked(cfg)
			st.mu.Unlock()
		}
	}()
}

// reapStaleFrozenLocked releases every stake whose freeze time is older than
// seaCashFrozenTTL, so an aborted match or a gateway restart can never keep a
// wallet tied up forever.
func (st *seaCashStore) reapStaleFrozenLocked(cfg *config.Config) {
	if st.balance == nil {
		st.loadLocked(cfg)
	}
	now := time.Now().Unix()
	for id := range st.frozen {
		t := st.frozenAt[id]
		if t == 0 || now-t >= int64(seaCashFrozenTTL.Seconds()) {
			log.Infof("sea cash: auto-released stale stake of %d for %s", st.frozen[id], id)
			st.recordLocked(id, "release", 0, -st.frozen[id], "冻结超时，自动解冻")
			delete(st.frozen, id)
			delete(st.frozenAt, id)
			st.dirty = true
		}
	}
}

// creditUnits returns how many quota units the account bought with sea cash
// today for one family. effectiveUsed subtracts it, which is what turns bought
// units into extra calls. Callers hold no lock.
func (st *seaCashStore) creditUnits(cfg *config.Config, userID, family string) int {
	if st == nil {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(cfg)
	}
	return st.credit[quotaDayKey(time.Now())][gameWagerKey(userID, family)]
}

// statusLocked builds the wallet snapshot. Callers hold st.mu.
func (st *seaCashStore) statusLocked(cfg *config.Config, userID string) seaCashStatus {
	if st.balance == nil {
		st.loadLocked(cfg)
	}
	day := quotaDayKey(time.Now())
	out := seaCashStatus{
		UserID:        userID,
		Day:           day,
		Balance:       st.balance[userID],
		Frozen:        st.frozen[userID],
		MinBet:        seaCashMinBet,
		Stats:         st.stats[userID],
		Rates:         map[string]int64{},
		RedeemCaps:    map[string]int{},
		TodayMinted:   map[string]int64{},
		TodayRedeemed: map[string]int{},
	}
	for family, rate := range seaCashRates {
		out.Rates[family] = rate
	}
	for family, capUnits := range seaCashDailyRedeemCaps {
		out.RedeemCaps[family] = capUnits
	}
	for key, units := range st.minted[day] {
		uid, family, ok := strings.Cut(key, "|")
		if !ok || uid != userID {
			continue
		}
		out.TodayMinted[family] += units
	}
	for key, units := range st.credit[day] {
		uid, family, ok := strings.Cut(key, "|")
		if !ok || uid != userID {
			continue
		}
		out.TodayRedeemed[family] = units
	}
	out.Available = out.Balance - out.Frozen
	return out
}

// seaCashStatusFor builds the wallet snapshot, releasing any stale stake first:
// reading a wallet must show money a crashed match would otherwise keep tied up.
func (s *Server) seaCashStatusFor(userID string) seaCashStatus {
	userID = strings.TrimSpace(userID)
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	st.reapStaleFrozenLocked(s.cfg)
	return st.statusLocked(s.cfg, userID)
}

// releaseStakeLocked returns `amount` of the user's withheld coins. Callers hold
// st.mu.
func releaseStakeLocked(st *seaCashStore, userID string, amount int64) {
	if amount <= 0 {
		return
	}
	st.frozen[userID] -= amount
	if st.frozen[userID] <= 0 {
		delete(st.frozen, userID)
		delete(st.frozenAt, userID)
	}
}

// seaVoidNote is the ledger note written when a game server voids every
// in-flight stake. It is the wallet-side half of the portal's "服务器当前维护"
// notice: the player sees the refund in 海钞明细, and the note says why.
const seaVoidNote = "服务器维护，对局作废，冻结已退回"

// releaseAllLocked returns every withheld stake at once, recording one ledger
// row per account. It is what a game gateway calls right after it starts: a
// restart destroys every room it was holding, so no stake frozen at that moment
// can still belong to a live match. Callers hold st.mu.
//
// Stats (wins/losses/net) are deliberately left alone — the matches these
// stakes belong to never finished, so they count as neither a win nor a loss,
// and the leaderboard must keep saying so.
func (st *seaCashStore) releaseAllLocked(cfg *config.Config, note string) (map[string]int64, int64) {
	if st.balance == nil {
		st.loadLocked(cfg)
	}
	if note == "" {
		note = seaVoidNote
	}
	released := make(map[string]int64, len(st.frozen))
	var total int64
	for id, amount := range st.frozen {
		if amount > 0 {
			st.recordLocked(id, "release", 0, -amount, note)
			released[id] = amount
			total += amount
		}
		delete(st.frozen, id)
		delete(st.frozenAt, id)
	}
	st.dirty = true
	return released, total
}

// seaReleaseAll voids every in-flight stake and answers with what each account
// got back. The gateway calls it on startup and on shutdown, so a stake cannot
// outlive the room it was placed in; seaCashFrozenTTL stays as the backstop for
// a gateway that dies without either hook running.
func (s *Server) seaReleaseAll(note string) (map[string]int64, int64) {
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	released, total := st.releaseAllLocked(s.cfg, note)
	if total == 0 {
		return released, 0
	}
	// Flush eagerly rather than waiting for the periodic flusher: the caller is
	// usually a gateway that is about to exit, and a pending write would let a
	// proxy restart resurrect stakes that were already given back.
	st.flushLocked(s.cfg)
	return released, total
}

// seaFreeze withholds coins for an in-flight match so the same money cannot be
// staked in two matches at once. A zero amount is a free-play (练习局) stake:
// nothing is withheld and the wallet is left alone.
func (s *Server) seaFreeze(userID string, amount int64) (int64, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, errGame("缺少用户标识")
	}
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	if amount == 0 {
		return st.frozen[userID], nil
	}
	if amount < seaCashMinBet {
		return 0, errGame("底注不能低于 %d 海钞", seaCashMinBet)
	}
	available := st.balance[userID] - st.frozen[userID]
	if amount > available {
		return 0, errGame("海钞不足：需要 %d，可用 %d", amount, available)
	}
	st.frozen[userID] += amount
	st.frozenAt[userID] = time.Now().Unix()
	st.recordLocked(userID, "freeze", 0, amount, "对局冻结")
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
	return st.frozen[userID], nil
}

// seaRelease returns a withheld stake (match cancelled, draw, or an aborted
// game). Never goes below zero.
func (s *Server) seaRelease(userID string, amount int64) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	if amount <= 0 {
		amount = st.frozen[userID]
	}
	// The ledger records what was ACTUALLY given back, which releaseStakeLocked
	// clamps at what is still held.
	rel := amount
	if held := st.frozen[userID]; rel > held {
		rel = held
	}
	releaseStakeLocked(st, userID, amount)
	if rel > 0 {
		st.recordLocked(userID, "release", 0, -rel, "对局解冻")
	}
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
}

// seaSettle applies a finished match to the wallets:
//   - every loser's staked coins are spent (their stake was withheld at join);
//   - winners get their own stake back plus a share of (1 - rake) of the lost
//     pool;
//   - every stake the match held is released, so nothing stays frozen.
//
// The balance is floored at zero: a stake that a TTL sweep already released
// could otherwise be settled twice and leave the wallet in debt. A negative
// wallet is not a debt to collect, it is a bug worth logging.
func (s *Server) seaSettle(winners, losers []string, bets map[string]int64) {
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	var totalLost int64
	for _, loser := range losers {
		amt := bets[loser]
		if amt <= 0 {
			continue
		}
		before := st.balance[loser]
		st.balance[loser] -= amt
		if st.balance[loser] < 0 {
			log.Warnf("sea cash: settle would have taken %s below zero (balance %d, stake %d); flooring at zero", loser, st.balance[loser]+amt, amt)
			st.balance[loser] = 0
		}
		releaseStakeLocked(st, loser, amt)
		totalLost += amt
		st.recordLocked(loser, "loss", st.balance[loser]-before, 0, "对局结算")
		stat := st.stats[loser]
		stat.Losses++
		stat.Net -= amt
		st.stats[loser] = stat
	}
	pool := int64(float64(totalLost) * (1 - seaCashRakeRate))
	if pool > 0 && len(winners) > 0 {
		share := pool / int64(len(winners))
		remainder := pool - share*int64(len(winners))
		for i, winner := range winners {
			// The stake comes back first: it was only withheld, never spent.
			releaseStakeLocked(st, winner, bets[winner])
			gain := share
			if i == 0 {
				gain += remainder
			}
			if gain <= 0 {
				continue
			}
			before := st.balance[winner]
			st.balance[winner] += gain
			st.recordLocked(winner, "win", st.balance[winner]-before, 0, "对局结算")
			stat := st.stats[winner]
			stat.Wins++
			stat.Net += gain
			st.stats[winner] = stat
		}
	} else {
		for _, winner := range winners {
			releaseStakeLocked(st, winner, bets[winner])
		}
	}
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
}

// seaApply applies one game's settled money movements in a single lock. It
// exists for games whose settlement is NOT winner-takes-pot — 即刻落槌 pays a
// warehouse value and a loser bonus that have no counterparty wallet, and
// burns entry fees, instrument costs and the winning bid:
//
//   - every charge first releases whatever stake the game still withholds for
//     that player (entry fee, instrument costs and the winning bid were each
//     frozen when they happened), then burns from the balance — releasing what
//     was held is what stops the same coins from being paid twice;
//   - every award mints onto the balance.
//
// The balance is floored at zero, same as settle: a charge that outran what
// the wallet actually holds is a bug worth logging, never a debt to collect.
func (s *Server) seaApply(charges, awards map[string]int64) (int, int) {
	return s.seaApplyWithNote(charges, awards, "对局结算")
}

// seaApplyWithNote is seaApply with a caller-supplied ledger note, so an
// administrative grant does not read as a match settle in the player's
// 海钞明细. An empty note falls back to the settle wording.
func (s *Server) seaApplyWithNote(charges, awards map[string]int64, note string) (int, int) {
	note = strings.TrimSpace(note)
	if note == "" {
		note = "对局结算"
	}
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	appliedCharges, appliedAwards := 0, 0
	for userID, amount := range charges {
		userID = strings.TrimSpace(userID)
		if userID == "" || amount <= 0 {
			continue
		}
		release := amount
		if held := st.frozen[userID]; held < release {
			release = held
		}
		releaseStakeLocked(st, userID, release)
		before := st.balance[userID]
		st.balance[userID] -= amount
		if st.balance[userID] < 0 {
			log.Warnf("sea cash: apply would have taken %s below zero (charge %d); flooring at zero", userID, amount)
			st.balance[userID] = 0
		}
		st.recordLocked(userID, "charge", st.balance[userID]-before, 0, note)
		appliedCharges++
	}
	for userID, amount := range awards {
		userID = strings.TrimSpace(userID)
		if userID == "" || amount <= 0 {
			continue
		}
		st.balance[userID] += amount
		st.recordLocked(userID, "award", amount, 0, note)
		appliedAwards++
	}
	if appliedCharges+appliedAwards > 0 {
		st.dirty = true
		st.ensureFlusherLocked(s.cfg)
	}
	return appliedCharges, appliedAwards
}

// seaExchange converts between an account's daily quota and its wallet.
//
//	direction "mint"   quota -> coins, no daily cap (seaCashMint)
//	direction "redeem" coins -> quota, capped per day (seaCashRedeem)
//
// See the header comment for the accounting of each direction.
func (s *Server) seaExchange(userID, direction, family string, units int) (seaCashStatus, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return seaCashStatus{}, errGame("缺少用户标识")
	}
	family = strings.ToLower(strings.TrimSpace(family))
	rate, ok := seaCashRates[family]
	if !ok {
		if family == config.QuotaFamilyDeepseek {
			return seaCashStatus{}, errGame("DeepSeek 额度暂不参与兑换")
		}
		return seaCashStatus{}, errGame("不支持的家族：%s", family)
	}
	if units <= 0 {
		return seaCashStatus{}, errGame("兑换数量必须大于 0")
	}
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case seaCashMint:
		return s.seaMint(userID, family, units, rate)
	case seaCashRedeem:
		return s.seaRedeem(userID, family, units, rate)
	default:
		return seaCashStatus{}, errGame("未知兑换方向：%s", direction)
	}
}

// seaMint spends `units` of today's remaining quota in exchange for coins.
func (s *Server) seaMint(userID, family string, units int, rate int64) (seaCashStatus, error) {
	var q config.AccountDailyQuotaConfig
	if s != nil && s.cfg != nil {
		q = s.cfg.AccountDailyQuota
	}
	if !q.Enabled {
		return seaCashStatus{}, errGame("当前配额未启用，无法兑换")
	}
	budget := s.accountQuotaBudget(userID, family, q)
	if budget <= 0 {
		// A zero budget grants no calls, so there is no allowance to convert:
		// minting from one would print coins out of nothing. Same guard the
		// betting path uses.
		return seaCashStatus{}, errGame("该家族今日没有可用额度，无法兑换成海钞")
	}
	remaining := int64(budget) - s.effectiveUsed(userID, family)
	if remaining <= 0 {
		return seaCashStatus{}, errGame("今日该家族额度已用完，无法兑换")
	}
	if int64(units) > remaining {
		return seaCashStatus{}, errGame("今日该家族剩余额度只有 %d，无法兑换 %d", remaining, units)
	}
	coins := int64(units) * rate
	// The units leave today's quota exactly like successful calls would: the
	// daily counter is the single source of truth for what was consumed.
	accountQuotaStore.countSuccessN(userID, family, int64(units))

	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	st.balance[userID] += coins
	st.recordLocked(userID, "mint", coins, 0, "额度兑换海钞")
	day := quotaDayKey(time.Now())
	if st.minted[day] == nil {
		st.minted[day] = map[string]int64{}
	}
	// The ledger keeps UNITS, not coins: resetAccountQuotaUsage re-charges them
	// after a quota reset, and rate-independent units cannot drift if the
	// published rates ever change.
	st.minted[day][gameWagerKey(userID, family)] += int64(units)
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
	log.Infof("sea cash: %s minted %d coins from %d %s units", userID, coins, units, family)
	return st.statusLocked(s.cfg, userID), nil
}

// todayMintedUnits returns the quota units the account sold into sea cash
// today, per family. A quota reset re-charges exactly these units: minting
// turned quota into coins, and coins are an asset the reset does not touch —
// so erasing the mint's cost as well would let mint -> reset print free coins.
func (st *seaCashStore) todayMintedUnits(cfg *config.Config, userID string) map[string]int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(cfg)
	}
	out := map[string]int64{}
	for key, units := range st.minted[quotaDayKey(time.Now())] {
		uid, family, ok := strings.Cut(key, "|")
		if ok && uid == userID && units > 0 {
			out[family] = units
		}
	}
	return out
}

// seaRedeem buys `units` of extra quota today with coins.
func (s *Server) seaRedeem(userID, family string, units int, rate int64) (seaCashStatus, error) {
	dailyCap, ok := seaCashDailyRedeemCaps[family]
	if !ok {
		return seaCashStatus{}, errGame("该家族不支持兑换额度")
	}
	st := seaCash
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	day := quotaDayKey(time.Now())
	key := gameWagerKey(userID, family)
	already := st.credit[day][key]
	if already+units > dailyCap {
		return st.statusLocked(s.cfg, userID), errGame("今日 %s 额度最多兑换 %d 单位（已兑换 %d）", family, dailyCap, already)
	}
	cost := int64(units) * rate
	if available := st.balance[userID] - st.frozen[userID]; cost > available {
		return st.statusLocked(s.cfg, userID), errGame("海钞不足：需要 %d，可用 %d", cost, available)
	}
	st.balance[userID] -= cost
	st.recordLocked(userID, "redeem", -cost, 0, "海钞兑换额度")
	if st.credit[day] == nil {
		st.credit[day] = map[string]int{}
	}
	st.credit[day][key] = already + units
	st.dirty = true
	st.ensureFlusherLocked(s.cfg)
	log.Infof("sea cash: %s redeemed %d %s units for %d coins (today %d/%d)", userID, units, family, cost, already+units, dailyCap)
	return st.statusLocked(s.cfg, userID), nil
}

// handleSeaStatus reports a wallet: balance, withheld stake, today's exchange
// activity, and the published rates and caps.
func (s *Server) handleSeaStatus(c *gin.Context) {
	userID := strings.TrimSpace(c.Query("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing user_id"})
		return
	}
	st := seaCash
	st.mu.Lock()
	// Reap first so opening the hall immediately shows money a crashed match
	// would otherwise keep tied up, then persist the release.
	st.reapStaleFrozenLocked(s.cfg)
	st.flushLocked(s.cfg)
	st.ensureFlusherLocked(s.cfg)
	status := st.statusLocked(s.cfg, userID)
	st.mu.Unlock()
	c.JSON(http.StatusOK, status)
}

// handleSeaHistory reports the account's 海钞明细: the most recent wallet
// movements, newest first, capped by `limit` (default 50, at most
// seaLedgerKeep — the ledger never keeps more than that per account anyway).
func (s *Server) handleSeaHistory(c *gin.Context) {
	userID := strings.TrimSpace(c.Query("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing user_id"})
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > seaLedgerKeep {
		limit = seaLedgerKeep
	}
	st := seaCash
	st.mu.Lock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	all := st.ledger[userID]
	out := make([]seaLedgerEntry, 0, limit)
	for i := len(all) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, all[i])
	}
	st.mu.Unlock()
	c.JSON(http.StatusOK, gin.H{"user_id": userID, "entries": out})
}

// handleSeaFreeze withholds a stake for an in-flight match.
func (s *Server) handleSeaFreeze(c *gin.Context) {
	var req struct {
		UserID string `json:"user_id"`
		Amount int64  `json:"amount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.UserID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	userID := strings.TrimSpace(req.UserID)
	frozen, err := s.seaFreeze(userID, req.Amount)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"user_id":   userID,
		"frozen":    frozen,
		"balance":   s.seaCashStatusFor(userID).Balance,
		"available": s.seaCashStatusFor(userID).Available,
	})
}

// handleSeaRelease returns a withheld stake (match cancelled / draw).
func (s *Server) handleSeaRelease(c *gin.Context) {
	var req struct {
		UserID string `json:"user_id"`
		Amount int64  `json:"amount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.UserID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	s.seaRelease(strings.TrimSpace(req.UserID), req.Amount)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleSeaReleaseAll voids every in-flight stake in one call. The game gateway
// hits it on startup (a restart always kills its rooms) and on shutdown, so
// players never wait out seaCashFrozenTTL for money a dead room was holding.
//
// The response carries the per-account amounts so the gateway can tell exactly
// those players what came back: {"released":{"1001":10000},"total":10000,
// "count":1}. It is idempotent — with nothing frozen it answers empty.
func (s *Server) handleSeaReleaseAll(c *gin.Context) {
	// The body is optional; a caller that sends one may say why the stakes were
	// voided, and that note lands in every affected account's 海钞明细.
	var req struct {
		Note string `json:"note"`
	}
	_ = c.ShouldBindJSON(&req)
	released, total := s.seaReleaseAll(strings.TrimSpace(req.Note))
	if len(released) > 0 {
		log.Infof("sea cash: maintenance void released %d coins for %d account(s)", total, len(released))
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "released": released, "total": total, "count": len(released)})
}

// handleSeaSettle applies a finished match to the wallets and rolls the
// registration-code drop. Bets are keyed by user id (there is one currency now,
// so there is no family to key on).
func (s *Server) handleSeaSettle(c *gin.Context) {
	var req struct {
		Winners []string         `json:"winners"`
		Losers  []string         `json:"losers"`
		Bets    map[string]int64 `json:"bets"` // user id -> staked coins
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if len(req.Bets) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing bets"})
		return
	}
	s.seaSettle(req.Winners, req.Losers, req.Bets)
	// The registration-code drop is not currency: it keeps its own ledger and
	// pity counters in the wager store, and it is still only free-play matches
	// that drop. Bets are integral there by construction (the portal only ever
	// stakes whole coins), so the conversion is lossless.
	intBets := make(map[string]int, len(req.Bets))
	for id, coins := range req.Bets {
		intBets[id] = int(coins)
	}
	gameWager.mu.Lock()
	drop := s.rollGameDropLocked(req.Winners, intBets)
	gameWager.mu.Unlock()
	c.JSON(http.StatusOK, gin.H{"ok": true, "drop": drop})
}

// handleSeaApply applies a settled batch that is not a winner-takes-pot
// settle (即刻落槌). Charges and awards are separate maps because one player
// can be on both sides in the same game (the winner is charged the price and
// awarded the warehouse value).
func (s *Server) handleSeaApply(c *gin.Context) {
	var req struct {
		Charges map[string]int64 `json:"charges"` // user id -> coins burned
		Awards  map[string]int64 `json:"awards"`  // user id -> coins minted
		Reason  string           `json:"reason"`  // ledger note; defaults to 对局结算
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if len(req.Charges) == 0 && len(req.Awards) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing charges and awards"})
		return
	}
	charges, awards := s.seaApplyWithNote(req.Charges, req.Awards, req.Reason)
	log.Infof("sea cash: apply charges=%d awards=%d reason=%q", charges, awards, req.Reason)
	c.JSON(http.StatusOK, gin.H{"ok": true, "charges": charges, "awards": awards})
}

// handleSeaExchange runs one exchange in either direction and answers with the
// resulting wallet, so the portal can re-render without a second round trip.
func (s *Server) handleSeaExchange(c *gin.Context) {
	var req struct {
		UserID    string `json:"user_id"`
		Direction string `json:"direction"`
		Family    string `json:"family"`
		Units     int    `json:"units"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.UserID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	status, err := s.seaExchange(req.UserID, req.Direction, req.Family, req.Units)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Both directions move the used counter, so the cached usage snapshot the
	// portal reads must be rebuilt instead of waiting out its TTL.
	accountUsageCache.invalidateUsageCache()
	c.JSON(http.StatusOK, status)
}

// handleSeaLeaderboard returns cumulative win/loss/net, most profitable first.
func (s *Server) handleSeaLeaderboard(c *gin.Context) {
	st := seaCash
	st.mu.Lock()
	if st.balance == nil {
		st.loadLocked(s.cfg)
	}
	type row struct {
		UserID  string `json:"user_id"`
		Name    string `json:"name"`
		Wins    int    `json:"wins"`
		Losses  int    `json:"losses"`
		Net     int64  `json:"net"`
		Balance int64  `json:"balance"`
	}
	nameByID := make(map[string]string)
	for _, acct := range logging.ListUserKeyIdentities() {
		nameByID[acct.UserID] = acct.Username
	}
	rows := make([]row, 0, len(st.stats))
	for id, stat := range st.stats {
		rows = append(rows, row{UserID: id, Name: nameByID[id], Wins: stat.Wins, Losses: stat.Losses, Net: stat.Net, Balance: st.balance[id]})
	}
	st.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Net != rows[j].Net {
			return rows[i].Net > rows[j].Net
		}
		return rows[i].Wins > rows[j].Wins
	})
	if len(rows) > 50 {
		rows = rows[:50]
	}
	c.JSON(http.StatusOK, gin.H{"leaderboard": rows})
}

// seaCashSummary formats one wallet for a log line (no secrets involved).
func seaCashSummary(st seaCashStatus) string {
	return fmt.Sprintf("balance=%d frozen=%d available=%d", st.Balance, st.Frozen, st.Available)
}
