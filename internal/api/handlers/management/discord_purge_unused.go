package management

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// The usage ledger is the authoritative record of who actually called a model:
// every served request (successful or failed) appends one JSON line carrying the
// caller's api_key. An account whose personal key never appears there registered
// but never used the service.
const (
	// defaultPurgeUnusedMinAgeHours keeps a fresh account safe: a key registered
	// minutes ago has not had a real chance to be used yet. The station runs the
	// sweep with 168 (accounts younger than seven days are never swept).
	defaultPurgeUnusedMinAgeHours = 24

	// purgeUnusedScanBuffer bounds a single ledger line. Rotation can leave very
	// long lines, so the scanner is given room beyond bufio's 64 KiB default.
	purgeUnusedScanBuffer = 8 * 1024 * 1024

	// envRetentionFile overrides where the retention registry is written.
	envRetentionFile = "CPA_RETENTION_FILE"

	// defaultRetentionFileName is the registry file created next to the discord
	// gateway's own data (user-keys.json / user-creds.json / regcodes.json).
	defaultRetentionFileName = "retention.json"

	// defaultRetentionDir is the station's discord gateway data directory, used
	// only when no sibling of user-keys.json is configured.
	defaultRetentionDir = "/opt/discord-gateway"

	// retentionSweepInterval matches the operator's weekly schedule: the registry
	// reports when the next sweep is due so the portal can render a countdown.
	retentionSweepInterval = 7 * 24 * time.Hour
)

// Retention reason labels describing the sweep decision. "used", "new" and
// "credential_live" mean the account is retained; "unused" is swept, and
// "unknown" is swept only when include_unknown is set.
const (
	retentionReasonUsed           = "used"
	retentionReasonNew            = "new"
	retentionReasonCredentialLive = "credential_live"
	retentionReasonUnknown        = "unknown"
	retentionReasonUnused         = "unused"
)

// purgeUnusedNow overrides the clock in tests. It is nil in production, where
// the handler uses time.Now directly.
var purgeUnusedNow func() time.Time

// purgeUnusedLedger holds what the scan learned about the request ledger.
type purgeUnusedLedger struct {
	keys    map[string]time.Time // last usage timestamp seen per api_key
	rows    int                  // parsed ledger lines
	start   time.Time            // earliest ts across the scanned files
	unknown int                  // scanned files skipped (missing or unreadable)
	partial bool                 // at least one scanned file was skipped
}

// purgeUnusedTarget is one account listed in the response. The API key is part
// of the operator-facing payload (the panel already shows it), but it is never
// written to the log.
type purgeUnusedTarget struct {
	UserID    string `json:"user_id"`
	Username  string `json:"username"`
	APIKey    string `json:"api_key,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// sweptCredentialRef names one pool credential owned by a swept account. The
// user-creds.json record key IS the pool file's name.
type sweptCredentialRef struct {
	name string
	id   string
}

// retentionAccount is the per-account verdict the Discord portal renders. The
// reason describes the sweep decision only; ownership and liveness facts are
// reported next to it as information.
type retentionAccount struct {
	Retained        bool   `json:"retained"`
	Reason          string `json:"reason"`
	Swept           bool   `json:"swept"`
	GraceUntil      string `json:"grace_until"`
	GraceStartAt    string `json:"grace_start_at,omitempty"`
	DecidedAt       string `json:"decided_at"`
	OwnsCredentials bool   `json:"owns_credentials"`
	RedeemedCode    bool   `json:"redeemed_code"`
	LiveCredentials int    `json:"live_credentials"`
	// CycleLiveCredentials counts owned credentials observed live at some point
	// inside the current retention cycle, including ones that are already dead by
	// the time the sweep runs. Any value above zero is what retains the account.
	CycleLiveCredentials int `json:"cycle_live_credentials"`
}

// retentionDocument is the retention registry persisted for the portal.
type retentionDocument struct {
	GeneratedAt    string                      `json:"generated_at"`
	CoverageStart  string                      `json:"coverage_start,omitempty"`
	MinAgeHours    int                         `json:"min_age_hours"`
	IncludeUnknown bool                        `json:"include_unknown"`
	NextSweepAt    string                      `json:"next_sweep_at"`
	ReasonCounts   map[string]int              `json:"reason_counts"`
	Accounts       map[string]retentionAccount `json:"accounts"`
}

// retentionPriorAccount is the slice of a previously written retention registry
// the sweep needs before overwriting it: the swept markers of a recent run, so a
// later recomputation inside the same cycle cannot erase them.
type retentionPriorAccount struct {
	Reason string `json:"reason"`
	Swept  bool   `json:"swept"`
}

// readPriorSweptMarkers reads the retention registry and returns the accounts a
// previous sweep cut (swept=true). A missing or unreadable registry yields nil:
// carrying markers forward is best-effort and must never abort a sweep.
func readPriorSweptMarkers() map[string]bool {
	raw, err := os.ReadFile(resolveRetentionFilePath())
	if err != nil {
		return nil
	}
	var doc struct {
		Accounts map[string]retentionPriorAccount `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		log.WithError(err).Warn("purge-unused: ignoring unreadable prior retention registry")
		return nil
	}
	out := make(map[string]bool)
	for id, acc := range doc.Accounts {
		if acc.Swept {
			out[id] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PostDiscordPurgeUnused sweeps Discord accounts that registered but never made
// a single model call. The commit path mirrors the legacy sweep and then removes
// the swept accounts' pool credentials:
//
//  1. their personal API key is revoked from the proxy config and their
//     per-account rate limit is dropped, then the config is saved;
//  2. their entry is removed from user-keys.json (the gateway regenerates a
//     fresh key if the user returns);
//  3. the pool credential files they owned are deleted through the management
//     panel's own auth-file delete path, so each credential is unloaded from the
//     running pool and the token store stays consistent;
//  4. their credential-ownership records are cleared from user-creds.json;
//  5. their registration-code redemptions are detached (the seat stays consumed
//     but names nobody), so a returning account is a newcomer again and must
//     obtain a fresh registration code instead of being let straight back in.
//
// Eligibility is proven, never assumed. The checks run in this order:
//   - the account's exact key string served a request inside the current cycle ->
//     retained (`used`). Matching is exact and file-wide: the ledger's short
//     discord field is NOT the snowflake and is never used. A call from an earlier
//     cycle no longer retains, because retention is decided once per cycle;
//   - the account is inside its own grace window, measured per account from
//     max(created_at, grace_start_at) plus min_age_hours (default 24; the weekly
//     station job passes 168, so an account younger than seven days is never
//     swept) -> retained (`new`). Two accounts registered on different days
//     therefore become eligible on different dates, and an account that was
//     swept and came back with a fresh registration code gets a full window
//     again, because the portal stamps grace_start_at on every successful
//     redemption (it never overwrites created_at, and nothing renews the stamp
//     on its own);
//   - the account owned a live credential at some point inside the current
//     retention cycle -> retained (`credential_live`), and its credentials stay
//     in the pool. A credential is live when its file exists in the auth
//     directory and it is not marked disabled or broken; the cycle also counts a
//     credential whose liveness watermark shows it worked earlier in the cycle
//     even though it has since stopped working. The verdict is re-decided every
//     cycle, so an account kept this round must qualify again next round;
//   - the account was registered before the oldest ledger coverage -> `unknown`,
//     kept unless include_unknown is set. Coverage is the earliest timestamp
//     across every ledger file that was read;
//   - otherwise -> `unused`, swept.
//
// Otherwise the criterion is usage-based: a swept account loses its non-live
// credential files. Having redeemed a registration code does not retain an
// account by itself, but a redemption INSIDE the current grace window does,
// through the `new` rule above. Ownership, liveness and code redemption are
// reported per account in the retention registry, and as `reason_counts` in the
// response.
//
// A committing run (no-op runs included) rewrites the retention registry so the
// portal can render each account's state; a dry run is strictly read-only and
// leaves the registry byte-identical, because a verification dry run rewriting it
// used to erase the markers of the sweep that had just run. When the registry is
// rewritten, the swept markers of the previous run are carried forward (the swept
// accounts are no longer in user-keys.json, so a recomputation cannot rediscover
// them). A failure to write the registry never aborts a commit: it is logged and
// reported in `retention_error`.
//
// POST body (all optional): {"dry_run": bool, "min_age_hours": int,
// "include_unknown": bool}.
func (h *Handler) PostDiscordPurgeUnused(c *gin.Context) {
	body := struct {
		DryRun         bool `json:"dry_run"`
		MinAgeHours    *int `json:"min_age_hours"`
		IncludeUnknown bool `json:"include_unknown"`
	}{}
	if c.Request != nil && c.Request.Body != nil {
		if err := c.ShouldBindJSON(&body); err != nil {
			// A malformed body must never fall through to a real sweep.
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid body: %v", err)})
			return
		}
	}
	minAgeHours := defaultPurgeUnusedMinAgeHours
	if body.MinAgeHours != nil {
		minAgeHours = *body.MinAgeHours
	}
	if minAgeHours < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "min_age_hours must not be negative"})
		return
	}

	keys, err := readDiscordUserKeys()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read user keys: %v", err)})
		return
	}
	creds, err := readDiscordUserCreds()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read user creds: %v", err)})
		return
	}
	regs, err := readRegcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read regcodes: %v", err)})
		return
	}

	ledgerPath := logging.ResolveUsageJSONLPath(h.cfg)
	ledger, errLedger := scanPurgeUnusedLedger(ledgerPath)
	if errLedger != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read usage ledger: %v", errLedger)})
		return
	}
	// Sanity guard: a truncated or empty read must never be read as "nobody ever
	// called a model". Without a meaningful ledger the sweep is refused outright.
	if ledger.rows == 0 || len(ledger.keys) == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": fmt.Sprintf("usage ledger %s yielded %d rows and %d api keys; refusing to sweep (a truncated read would mass-revoke every account)",
				ledgerPath, ledger.rows, len(ledger.keys)),
		})
		return
	}

	now := time.Now().UTC()
	if purgeUnusedNow != nil {
		// Tests pin "now" so grace-window and coverage boundaries stay stable.
		now = purgeUnusedNow().UTC()
	}
	coverageStart := ledger.start.UTC()
	includeUnknown := body.IncludeUnknown
	unknown := make([]purgeUnusedTarget, 0)

	// Ownership is reported per account, and a credential observed live inside the
	// current cycle is what retains an owner. The auth directory is read once up
	// front, so the station's ~581 credential files cost a single pass rather than
	// one pass per account.
	owners := make(map[string][]sweptCredentialRef, len(creds))
	for name, cred := range creds {
		id := strings.TrimSpace(cred.OwnerID)
		if id == "" {
			continue
		}
		owners[id] = append(owners[id], sweptCredentialRef{name: name, id: id})
	}
	isLiveCredential := h.authFileLiveCache()
	redeemed := redeemedUserIDs(regs)
	// The swept markers of the previous run, so a rewritten registry keeps
	// naming the accounts an earlier sweep cut. A swept account is gone from
	// user-keys.json, so without this the marker would vanish the next time the
	// registry is recomputed (and the portal badge would silently fall back to
	// its default state for people who were already 清退). The current run's own
	// verdicts overwrite these entries below.
	priorSwept := readPriorSweptMarkers()

	remaining := make(map[string]userKeysEntry, len(keys))
	decisions := make(map[string]retentionAccount, len(keys))
	// Swept accounts of the previous run are carried into the registry BEFORE the
	// current verdicts, which then win for any account the sweep decides again.
	for id := range priorSwept {
		decisions[id] = retentionAccount{
			Retained:  false,
			Reason:    retentionReasonUnused,
			Swept:     true,
			DecidedAt: now.Format(time.RFC3339),
		}
	}
	reasonCounts := map[string]int{
		retentionReasonUsed:           0,
		retentionReasonNew:            0,
		retentionReasonCredentialLive: 0,
		retentionReasonUnknown:        0,
		retentionReasonUnused:         0,
	}
	kept := 0
	// Credential files the live-credential rule keeps out of this sweep.
	credFilesProtected := 0
	purged := make([]purgeUnusedTarget, 0)
	for userID, entry := range keys {
		owned := owners[userID]
		liveOwned := 0
		cycleOwned := 0
		for _, ref := range owned {
			if isLiveCredential(ref.name) {
				liveOwned++
				cycleOwned++
				continue
			}
			if credentialLiveWithinCycle(creds[ref.name], now) {
				cycleOwned++
			}
		}
		reason, sweepable := purgeUnusedVerdict(entry, ledger, cycleOwned, now, minAgeHours, coverageStart, includeUnknown)
		reasonCounts[reason]++
		target := purgeUnusedTarget{UserID: userID, Username: entry.Username, APIKey: entry.Key}
		if reason == retentionReasonUnknown && !entry.CreatedAt.IsZero() {
			target.CreatedAt = entry.CreatedAt.UTC().Format(time.RFC3339)
		}
		account := retentionAccount{
			Retained:             !sweepable,
			Reason:               reason,
			Swept:                sweepable,
			DecidedAt:            now.Format(time.RFC3339),
			OwnsCredentials:      len(owned) > 0,
			RedeemedCode:         redeemed[userID],
			LiveCredentials:      liveOwned,
			CycleLiveCredentials: cycleOwned,
		}
		if sweepable {
			purged = append(purged, target)
			decisions[userID] = account
			if reason == retentionReasonUnknown {
				// Swept on request despite resting on missing coverage: still
				// reported, so the operator sees how much of the sweep does.
				unknown = append(unknown, target)
			}
			continue
		}
		if reason == retentionReasonCredentialLive {
			credFilesProtected += cycleOwned
		}
		remaining[userID] = entry
		kept++
		if reason == retentionReasonNew {
			// The window is measured from max(created_at, grace_start_at), so a
			// re-redeemed account reports the end of its RESTARTED window.
			start := purgeUnusedGraceStart(entry)
			if !start.IsZero() {
				account.GraceUntil = start.Add(time.Duration(minAgeHours) * time.Hour).Format(time.RFC3339)
			}
			if !entry.GraceStartAt.IsZero() {
				account.GraceStartAt = entry.GraceStartAt.UTC().Format(time.RFC3339)
			}
		}
		decisions[userID] = account
		if reason == retentionReasonUnknown {
			unknown = append(unknown, target)
		}
	}
	sort.Slice(purged, func(i, j int) bool { return purged[i].UserID < purged[j].UserID })
	sort.Slice(unknown, func(i, j int) bool { return unknown[i].UserID < unknown[j].UserID })

	coverage := ""
	if !coverageStart.IsZero() {
		// Nanosecond precision: the archived ledger starts mid-second, and a
		// truncated timestamp could otherwise make an account registered in that
		// same second look like it predates coverage.
		coverage = coverageStart.Format(time.RFC3339Nano)
	}

	// The pool credential files this sweep removes: only records owned by a swept
	// account. A kept account's credential, an unowned record and every live
	// credential are never candidates.
	sweptIDs := make(map[string]bool, len(purged))
	for _, p := range purged {
		sweptIDs[p.UserID] = true
	}
	credentialFiles := purgeUnusedCredentialFileNames(creds, sweptIDs)

	doc := retentionDocument{
		GeneratedAt:    now.Format(time.RFC3339),
		CoverageStart:  coverage,
		MinAgeHours:    minAgeHours,
		IncludeUnknown: includeUnknown,
		NextSweepAt:    now.Add(retentionSweepInterval).Format(time.RFC3339),
		ReasonCounts:   reasonCounts,
		Accounts:       decisions,
	}
	retentionPath := resolveRetentionFilePath()
	var errRetention error
	if body.DryRun {
		// A dry run is READ-ONLY: it must never touch the registry the portal
		// reads. Writing it here is how a verification dry run used to erase the
		// markers of the sweep that had just run (the swept accounts are gone from
		// user-keys.json, so a recomputed registry cannot rediscover them). Only a
		// commit writes.
		log.Infof("purge-unused: dry run, leaving the retention registry at %s untouched", retentionPath)
	} else {
		// Written on every committing run, no-op runs included, so the portal
		// marker stays current after each real sweep.
		retentionPath, errRetention = writeRetentionDocument(doc)
		if errRetention != nil {
			log.WithError(errRetention).Warn("purge-unused: failed to write the retention registry")
		}
	}

	base := func(status string) gin.H {
		resp := purgeUnusedPayload(status, kept, purged, unknown, coverage, minAgeHours, retentionPath, errRetention)
		if body.DryRun {
			// The registry was deliberately not written: report that explicitly so
			// the panel does not read a false "retention registry written" from a
			// dry run.
			resp["retention_written"] = false
			resp["retention_untouched"] = true
		}
		resp["reason_counts"] = reasonCounts
		resp["credential_files"] = credentialFiles
		resp["credential_files_protected"] = credFilesProtected
		return resp
	}

	// Both dry-run and no-op answers share the committing shape so a caller can
	// parse every answer with one struct. A dry run stops here: nothing below is
	// reachable without a real sweep, so it mutates nothing.
	if body.DryRun || len(purged) == 0 {
		resp := base("")
		resp["credential_records_cleared"] = 0
		resp["credential_files_deleted"] = 0
		resp["credential_files_missing"] = 0
		if body.DryRun {
			resp["dry_run"] = true
		}
		c.JSON(http.StatusOK, resp)
		return
	}

	// 1) Revoke each swept key from the proxy config and drop the per-account
	//    rate limit, then persist once. Same order as the legacy sweep.
	removeKey := func(list []string, target string) []string {
		out := make([]string, 0, len(list))
		for _, k := range list {
			if strings.TrimSpace(k) != target {
				out = append(out, k)
			}
		}
		return out
	}
	h.mu.Lock()
	// 复制后替换：请求路径上的限流中间件正读着这份 map，原地 delete 会撞出
	// concurrent map read/write。
	rateLimits := make(map[string]int, len(h.cfg.AccountRateLimits))
	for userID, rpm := range h.cfg.AccountRateLimits {
		rateLimits[userID] = rpm
	}
	for _, p := range purged {
		if p.APIKey != "" {
			h.cfg.APIKeys = removeKey(h.cfg.APIKeys, p.APIKey)
		}
		delete(rateLimits, p.UserID)
	}
	h.cfg.AccountRateLimits = rateLimits
	snapshot, ok := h.saveConfigAndSnapshotLocked(c)
	h.mu.Unlock()
	if !ok {
		// saveConfigAndSnapshotLocked already wrote the error response.
		return
	}
	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), snapshot)

	// 2) Drop the swept accounts from user-keys.json.
	if err := writeDiscordUserKeys(remaining); err != nil {
		log.WithError(err).Errorf("purge-unused: failed to write user keys (%d accounts kept)", len(remaining))
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("keys revoked but user registry failed to update: %v", err)})
		return
	}

	// 3) Remove the pool credential files of the swept accounts through the
	//    management panel's own auth-file delete path (deleteAuthFileByName), so
	//    each credential is unloaded from the running pool and the token store
	//    stays consistent instead of a bare os.Remove. A missing or unremovable
	//    file is counted, logged and tolerated: the revocation above is what
	//    matters most, so nothing here aborts the sweep.
	candidates := make([]sweptCredentialRef, 0, len(credentialFiles))
	for _, name := range credentialFiles {
		ref := sweptCredentialRef{name: name}
		if rec, okName := creds[name]; okName {
			ref.id = strings.TrimSpace(rec.OwnerID)
		} else {
			for _, rec := range creds {
				if strings.EqualFold(strings.TrimSpace(rec.Name), name) || strings.EqualFold(strings.TrimSpace(rec.Filename), name) {
					ref.id = strings.TrimSpace(rec.OwnerID)
					break
				}
			}
		}
		candidates = append(candidates, ref)
	}
	credFilesDeleted, credFilesMissing, errCredFiles := h.deleteSweptCredentialFiles(c.Request.Context(), candidates)

	// 4) Clear the credential-ownership records of the swept users (the legacy
	//    sweep's final step). Their pool files are gone, so the records would
	//    otherwise dangle.
	credRemoved := 0
	for name, cred := range creds {
		id := strings.TrimSpace(cred.OwnerID)
		if id != "" && sweptIDs[id] {
			delete(creds, name)
			credRemoved++
		}
	}
	if credRemoved > 0 {
		if err := writeDiscordUserCreds(creds); err != nil {
			log.WithError(err).Error("purge-unused: failed to clear credential ownership records")
		}
	}

	// 5) Detach the swept accounts' registration-code redemptions. A swept account
	//    comes back as a newcomer: the gateway decides membership from a live
	//    credential, a credential record, or a redeemed code, and all three are
	//    gone by now, so returning requires obtaining a fresh registration code.
	//    The seat stays consumed - only the Discord id is replaced - so the code
	//    the old account redeemed cannot be entered again by the same person.
	seatsDetached, errSeats := detachSweptRegcodeSeats(sweptIDs)
	if errSeats != nil {
		log.WithError(errSeats).Error("purge-unused: failed to detach registration-code redemptions")
	}

	log.Infof("purge-unused: purged %d accounts (kept %d, unknown %d, coverage_start %s, min_age_hours %d, credential records cleared %d, credential files deleted %d, missing %d, regcode seats detached %d)",
		len(purged), kept, len(unknown), coverage, minAgeHours, credRemoved, credFilesDeleted, credFilesMissing, seatsDetached)

	resp := base("ok")
	resp["credential_records_cleared"] = credRemoved
	resp["credential_files_deleted"] = credFilesDeleted
	resp["credential_files_missing"] = credFilesMissing
	resp["regcode_seats_detached"] = seatsDetached
	if len(errCredFiles) > 0 {
		resp["credential_files_error"] = strings.Join(errCredFiles, "; ")
	}
	if errSeats != nil {
		resp["regcode_seats_error"] = errSeats.Error()
	}
	c.JSON(http.StatusOK, resp)
}

// purgeUnusedSeatDetachedID replaces the Discord id of a redemption whose
// account was swept. It is deliberately not a snowflake: the seat reads as taken
// (so the code cannot be redeemed again) while naming nobody, which is exactly
// what keeps a returning swept account from being treated as a member.
const (
	purgeUnusedSeatDetachedID   = "0"
	purgeUnusedSeatDetachedName = "已清退（需重新获取注册码）"
)

// detachSweptRegcodeSeats consumes the registration-code seats held by swept
// accounts without releasing them, and reports how many seats it detached. It
// returns (0, nil) when the regcode store is not configured or nothing matched,
// so a proxy without the gateway keeps sweeping normally.
func detachSweptRegcodeSeats(sweptIDs map[string]bool) (int, error) {
	if len(sweptIDs) == 0 {
		return 0, nil
	}
	path := strings.TrimSpace(os.Getenv(envRegcodesFile))
	if path == "" {
		return 0, nil
	}
	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	if fl, errLock := acquireFileLock(path + ".lock"); errLock == nil {
		defer fl.release()
	}
	d, err := readRegcodes()
	if err != nil {
		return 0, fmt.Errorf("read regcodes: %w", err)
	}
	detached := 0
	changed := false
	for normalized, entry := range d.Codes {
		dirty := false
		for i := range entry.Uses {
			if sweptIDs[strings.TrimSpace(entry.Uses[i].UsedByID)] {
				entry.Uses[i].UsedByID = purgeUnusedSeatDetachedID
				entry.Uses[i].UsedByName = purgeUnusedSeatDetachedName
				detached++
				dirty = true
			}
		}
		if id := strings.TrimSpace(entry.UsedByID); id != "" && sweptIDs[id] {
			entry.UsedByID = purgeUnusedSeatDetachedID
			entry.UsedByName = purgeUnusedSeatDetachedName
			detached++
			dirty = true
		}
		if dirty {
			d.Codes[normalized] = entry
			changed = true
		}
	}
	if !changed {
		return 0, nil
	}
	if err := writeRegcodes(d); err != nil {
		return detached, fmt.Errorf("write regcodes: %w", err)
	}
	return detached, nil
}

// GetDiscordRetention returns the retention registry written by the last sweep
// run, so the management panel can render the same state as the portal without
// reading the gateway's files. It reports missing=true (not an error) when no
// run has written the registry yet.
func (h *Handler) GetDiscordRetention(c *gin.Context) {
	path := resolveRetentionFilePath()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(http.StatusOK, gin.H{"missing": true, "path": path, "accounts": gin.H{}})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read retention registry: %v", err)})
		return
	}
	doc := make(map[string]any, 8)
	if err := json.Unmarshal(raw, &doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("retention registry %s is not valid JSON: %v", path, err)})
		return
	}
	doc["missing"] = false
	doc["path"] = path
	c.JSON(http.StatusOK, doc)
}

// purgeUnusedGraceStart returns the instant one account's retention grace window
// is measured from: the later of its original registration time (created_at) and
// the last successful registration-code redemption (grace_start_at, written by
// the gateway portal). Both zero means the account has no measurable age, which
// the caller treats as "no grace window" and the sweep decides on the remaining
// evidence.
//
// The two fields are deliberately separate: created_at always keeps the original
// registration time (the portal never overwrites it), while grace_start_at only
// ever moves on a fresh redemption. Nothing renews it automatically, so an
// account that re-redeems nothing keeps today's behaviour.
func purgeUnusedGraceStart(entry userKeysEntry) time.Time {
	created := entry.CreatedAt.UTC()
	grace := entry.GraceStartAt.UTC()
	switch {
	case grace.IsZero():
		return created
	case created.IsZero():
		return grace
	case grace.After(created):
		return grace
	default:
		return created
	}
}

// purgeUnusedVerdict classifies one registered account and reports whether this
// run sweeps it, applying the checks in the operator's order: used -> new ->
// credential_live -> unknown -> unused. The grace window is per account: it is
// derived from this account's own created_at and the shared min_age_hours, so
// two accounts registered on different days become eligible on different dates.
func purgeUnusedVerdict(entry userKeysEntry, ledger purgeUnusedLedger, cycleCredentials int, now time.Time, minAgeHours int, coverageStart time.Time, includeUnknown bool) (string, bool) {
	if key := strings.TrimSpace(entry.Key); key != "" {
		if lastSeen, seen := ledger.keys[key]; seen {
			// Retention runs in cycles, so a call only counts inside the cycle it
			// happened in: a key last seen before this cycle started no longer
			// retains the account, and the account has to qualify again (another
			// call this cycle, or a usable credential this cycle).
			if lastSeen.IsZero() || !lastSeen.Before(now.Add(-retentionSweepInterval)) {
				return retentionReasonUsed, false
			}
		}
	}
	if start := purgeUnusedGraceStart(entry); !start.IsZero() {
		if start.Add(time.Duration(minAgeHours) * time.Hour).After(now) {
			// Inside this account's own grace window: it may still be about to use
			// its key. The window starts at max(created_at, grace_start_at), so a
			// newcomer is protected from its registration while an account that
			// redeemed a fresh registration code (after being swept) gets the full
			// window again from that redemption. Only a fresh redemption moves the
			// stamp, which is why an account that never re-redeems keeps exactly
			// the behaviour it had before the field existed.
			return retentionReasonNew, false
		}
	}
	if cycleCredentials > 0 {
		// The account provided a credential the proxy could route to at some point
		// inside this cycle: it is a member, and it is re-decided next cycle.
		return retentionReasonCredentialLive, false
	}
	if entry.CreatedAt.IsZero() || ledger.partial || entry.CreatedAt.UTC().Before(coverageStart) {
		// Registered before the oldest ledger coverage: unusedness is unproven.
		// A missing created_at cannot establish age either, so it lands here too.
		if !includeUnknown {
			return retentionReasonUnknown, false
		}
		// Swept on request: still reported as unknown (the account also lands in
		// the response's unknown list) so the operator sees how much of the
		// sweep rests on missing coverage.
		return retentionReasonUnknown, true
	}
	return retentionReasonUnused, true
}

// credentialLiveWithinCycle reports whether a credential was observed live at
// some point inside the current retention cycle (one sweep interval). The portal
// stamps the liveness watermark every time it sees the credential work and never
// clears it, so an owner who supplied a credential early in the cycle keeps the
// account for the rest of the cycle even if that credential has since stopped
// working; the next cycle re-decides on its own evidence. Records written before
// the watermark existed carry only the last observation, which is accepted when
// it is an active one that falls inside the cycle.
func credentialLiveWithinCycle(cred userCredEntry, now time.Time) bool {
	since := now.Add(-retentionSweepInterval)
	if at := cred.LivenessActiveAt; !at.IsZero() {
		if at = at.UTC(); at.After(since) && !at.After(now) {
			return true
		}
	}
	if !strings.EqualFold(strings.TrimSpace(cred.Liveness), "active") {
		return false
	}
	at := cred.CheckedAt.UTC()
	return !at.IsZero() && at.After(since) && !at.After(now)
}

// deleteSweptCredentialFiles removes the pool credential files owned by swept
// accounts through the management panel's own auth-file delete path. A missing
// file is counted and tolerated; any other failure is collected as an error
// string. Neither aborts the sweep.
func (h *Handler) deleteSweptCredentialFiles(ctx context.Context, candidates []sweptCredentialRef) (deleted int, missing int, failures []string) {
	for _, cand := range candidates {
		name := strings.TrimSpace(cand.name)
		if name == "" {
			// A nameless record cannot identify a pool file; clearing the record
			// is all that is possible.
			continue
		}
		if isUnsafeAuthFileName(name) {
			// Never resolve a traversal-shaped name to a path outside the pool.
			failures = append(failures, fmt.Sprintf("%s: refused unsafe credential name", name))
			log.Warnf("purge-unused: refusing credential file %q for swept account %s (unsafe name)", name, cand.id)
			continue
		}
		if h == nil || h.authManager == nil || h.cfg == nil {
			// No running pool to unload from: leave the file alone rather than
			// deleting it behind the auth manager's back.
			failures = append(failures, fmt.Sprintf("%s: auth manager unavailable", name))
			log.Warnf("purge-unused: auth manager unavailable, keeping credential file %q", name)
			continue
		}
		_, status, errDelete := h.deleteAuthFileByName(ctx, name)
		switch {
		case errDelete == nil:
			deleted++
		case status == http.StatusNotFound || errors.Is(errDelete, errAuthFileNotFound) || os.IsNotExist(errDelete):
			// Already gone: the ownership record still has to be cleared, so count
			// it and keep going.
			missing++
			log.Warnf("purge-unused: credential file %q for swept account %s was already missing", name, cand.id)
		default:
			failures = append(failures, fmt.Sprintf("%s: %v", name, errDelete))
			log.WithError(errDelete).Warnf("purge-unused: failed to remove credential file %q for swept account %s", name, cand.id)
		}
	}
	return deleted, missing, failures
}

// purgeUnusedCredentialFileNames lists, sorted and de-duplicated, the pool
// credential files owned by swept accounts. It is what a dry run reports and
// what the commit path deletes.
func purgeUnusedCredentialFileNames(creds map[string]userCredEntry, sweptIDs map[string]bool) []string {
	names := make([]string, 0, len(creds))
	seen := make(map[string]bool, len(creds))
	for name, cred := range creds {
		id := strings.TrimSpace(cred.OwnerID)
		if id == "" || !sweptIDs[id] || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// authFileLiveCache returns a predicate reporting whether a pool credential is
// live. Every auth file is read exactly once, up front, so the station's ~581
// credential files cost one pass rather than one pass per account.
//
// "Live" means what the proxy itself would still route to: the file exists in
// the configured auth directory and it is not marked disabled or broken. The
// disabled flag is the proxy's own auto-disable signal (403 / exhausted-and-
// banned style states) and is read from the auth files, never from the quota
// cache.
func (h *Handler) authFileLiveCache() func(name string) bool {
	dir := ""
	if h != nil && h.cfg != nil {
		dir = strings.TrimSpace(h.cfg.AuthDir)
	}
	live := make(map[string]bool)
	if dir != "" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			// Without the auth directory no credential can be shown to be live, so
			// nothing extra is retained on that account.
			log.WithError(err).Warnf("purge-unused: cannot list auth dir %s; no credential will count as live", dir)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				continue
			}
			data, errRead := os.ReadFile(filepath.Join(dir, entry.Name()))
			if errRead != nil {
				continue
			}
			live[entry.Name()] = authFileLooksLive(data)
		}
	}
	return func(name string) bool {
		name = strings.TrimSpace(name)
		if name == "" {
			return false
		}
		if isLive, ok := live[name]; ok {
			return isLive
		}
		// Case-insensitive fallback: the registry key should match the file name
		// exactly, but a case difference must not silently protect nothing.
		for key, isLive := range live {
			if strings.EqualFold(key, name) {
				return isLive
			}
		}
		return false
	}
}

// authFileLooksLive reports whether a credential file describes a credential the
// proxy would still route to. Unparsable or empty content is treated as live:
// such a file is not proof that the credential is dead, and this check only ever
// withholds a sweep.
func authFileLooksLive(data []byte) bool {
	if len(strings.TrimSpace(string(data))) == 0 {
		return true
	}
	if !gjson.ValidBytes(data) {
		return true
	}
	for _, path := range []string{"disabled", "metadata.disabled"} {
		result := gjson.GetBytes(data, path)
		if !result.Exists() {
			continue
		}
		if result.Type == gjson.True {
			return false
		}
		if result.Type == gjson.String && strings.EqualFold(strings.TrimSpace(result.String()), "true") {
			return false
		}
	}
	switch status := strings.ToLower(strings.TrimSpace(gjson.GetBytes(data, "status").String())); status {
	case "disabled", "error":
		// Terminal states the proxy has already parked.
		return false
	}
	return true
}

// redeemedUserIDs returns every user id that redeemed a registration code,
// using the same shape the legacy sweep reads (single-use field plus every
// recorded use).
func redeemedUserIDs(regs regcodeFileData) map[string]bool {
	out := make(map[string]bool, len(regs.Codes))
	for _, e := range regs.Codes {
		if id := strings.TrimSpace(e.UsedByID); id != "" {
			out[id] = true
		}
		for _, u := range e.Uses {
			if id := strings.TrimSpace(u.UsedByID); id != "" {
				out[id] = true
			}
		}
	}
	return out
}

// resolveRetentionFilePath returns where the retention registry lives: the
// CPA_RETENTION_FILE override, otherwise retention.json next to the discord
// gateway's user-keys.json, otherwise the station's gateway data directory.
// The gateway's own files are located through their environment variables, so
// this follows the same convention.
func resolveRetentionFilePath() string {
	if path := strings.TrimSpace(os.Getenv(envRetentionFile)); path != "" {
		return path
	}
	if keysPath := strings.TrimSpace(os.Getenv(envUserKeysFile)); keysPath != "" {
		if dir := filepath.Dir(keysPath); dir != "" && dir != "." {
			return filepath.Join(dir, defaultRetentionFileName)
		}
	}
	return filepath.Join(defaultRetentionDir, defaultRetentionFileName)
}

// writeRetentionDocument persists the registry atomically (temp file + rename),
// mirroring the gateway's own save strategy. It returns the path it wrote.
func writeRetentionDocument(doc retentionDocument) (string, error) {
	path := resolveRetentionFilePath()
	if doc.Accounts == nil {
		doc.Accounts = map[string]retentionAccount{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return path, err
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return path, err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return path, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return path, err
	}
	return path, nil
}

// purgeUnusedPayload builds the sweep response. status is empty for the dry-run
// and no-op answers, which the legacy sweep answers without a status field.
func purgeUnusedPayload(status string, kept int, purged, unknown []purgeUnusedTarget, coverage string, minAgeHours int, retentionPath string, retentionErr error) gin.H {
	resp := gin.H{
		"purged_count":      len(purged),
		"kept":              kept,
		"purged":            purged,
		"unknown":           unknown,
		"coverage_start":    coverage,
		"min_age_hours":     minAgeHours,
		"retention_file":    retentionPath,
		"retention_written": retentionErr == nil,
	}
	if status != "" {
		resp["status"] = status
	}
	if retentionErr != nil {
		// Non-fatal: the registry is a portal convenience, the revocation matters.
		resp["retention_error"] = retentionErr.Error()
	}
	return resp
}

// scanPurgeUnusedLedger streams every usage-ledger file next to path and returns
// the set of API keys that appear in it plus the earliest timestamp seen. It
// returns an error when no ledger file could be read at all, so the caller can
// refuse to sweep instead of answering "nobody is unused".
func scanPurgeUnusedLedger(path string) (purgeUnusedLedger, error) {
	files := purgeUnusedLedgerFiles(path)
	if len(files) == 0 {
		return purgeUnusedLedger{}, fmt.Errorf("no usage ledger found at %s", path)
	}
	ledger := purgeUnusedLedger{keys: make(map[string]time.Time)}
	for _, file := range files {
		if err := scanPurgeUnusedLedgerFile(file, &ledger); err != nil {
			ledger.unknown++
			ledger.partial = true
			log.WithError(err).Warnf("purge-unused: skipping unreadable ledger %s", file)
		}
	}
	if ledger.unknown == len(files) {
		return purgeUnusedLedger{}, fmt.Errorf("no usage ledger file was readable (%d candidates near %s)", len(files), path)
	}
	if ledger.partial {
		log.Warnf("purge-unused: %d of %d ledger files could not be read; accounts registered before the oldest coverage stay unproven", ledger.unknown, len(files))
	}
	return ledger, nil
}

// scanPurgeUnusedLedgerFile appends one ledger file (plain or gzip) to ledger.
func scanPurgeUnusedLedgerFile(path string, ledger *purgeUnusedLedger) error {
	handle, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() {
		if err := handle.Close(); err != nil {
			log.WithError(err).Warnf("purge-unused: failed to close ledger %s", path)
		}
	}()

	var reader *bufio.Reader
	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		gz, errGzip := gzip.NewReader(handle)
		if errGzip != nil {
			return errGzip
		}
		defer func() {
			if err := gz.Close(); err != nil {
				log.WithError(err).Warnf("purge-unused: failed to close gzip ledger %s", path)
			}
		}()
		reader = bufio.NewReaderSize(gz, 64*1024)
	} else {
		reader = bufio.NewReaderSize(handle, 64*1024)
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), purgeUnusedScanBuffer)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		key := strings.TrimSpace(gjson.Get(line, "api_key").String())
		if key == "" {
			// Not a usage row (or no caller key): nothing to learn from it.
			continue
		}
		at, hasAt := ledgerTimestamp(gjson.Get(line, "ts"))
		if hasAt {
			// Keep the newest usage per key: retention is decided per cycle, so the
			// verdict needs WHEN the key last served a request, not just whether it
			// ever did. A row without a parsable ts still registers the key, with a
			// zero time that the verdict reads as "recent" so a malformed row can
			// never cost an account its membership.
			if prev, seen := ledger.keys[key]; !seen || at.After(prev) {
				ledger.keys[key] = at.UTC()
			}
			if ledger.start.IsZero() || at.Before(ledger.start) {
				ledger.start = at.UTC()
			}
		} else if _, seen := ledger.keys[key]; !seen {
			ledger.keys[key] = time.Time{}
		}
		ledger.rows++
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}

// ledgerTimestamp parses the ledger ts field. The column carries an RFC3339
// timestamp (the station's format) or epoch seconds encoded as a JSON number or
// a numeric string, so all three spellings are accepted.
func ledgerTimestamp(value gjson.Result) (time.Time, bool) {
	if !value.Exists() {
		return time.Time{}, false
	}
	if value.Type == gjson.Number {
		if secs := value.Float(); secs > 0 {
			return time.Unix(int64(secs), 0), true
		}
		return time.Time{}, false
	}
	text := strings.TrimSpace(value.String())
	if text == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return parsed, true
	}
	if secs := gjson.Parse(text).Float(); secs > 0 {
		return time.Unix(int64(secs), 0), true
	}
	return time.Time{}, false
}

// purgeUnusedLedgerFiles lists the ledger files to scan: the resolved path plus
// every rotated/compressed sibling (usage*.jsonl, usage*.jsonl.gz, ...) in the
// same directory. Order does not matter for the result; the list is sorted only
// to keep the scan deterministic.
func purgeUnusedLedgerFiles(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	base := strings.ToLower(filepath.Base(path))
	// The ledger stem groups the active file with its rotated/compressed
	// siblings: usage.jsonl -> usage, usage.jsonl.bak-20260908.gz -> usage.
	stem := strings.TrimSuffix(base, ".gz")
	if idx := strings.Index(stem, ".jsonl"); idx > 0 {
		stem = stem[:idx]
	}
	stem = strings.TrimSuffix(stem, ".")

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool, 4)
	files := make([]string, 0, 4)
	add := func(candidate string) {
		if candidate == "" || seen[candidate] {
			return
		}
		info, errStat := os.Stat(candidate)
		if errStat != nil || info.IsDir() {
			return
		}
		seen[candidate] = true
		files = append(files, candidate)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := strings.ToLower(entry.Name())
		if !strings.HasPrefix(name, stem) {
			continue
		}
		if !strings.Contains(name, ".jsonl") {
			continue
		}
		add(filepath.Join(dir, entry.Name()))
	}
	add(path)
	if len(files) == 0 {
		return nil
	}
	sort.Strings(files)
	return files
}
