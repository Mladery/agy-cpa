package management

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// PostDiscordPurgeLegacy implements the operator's "清退不符合资格的老用户"
// sweep: every Discord account registered in user-keys.json whose holder is
// NOT entitled to keep access is removed — their personal API key is revoked
// from the proxy, their account entry is dropped from user-keys.json, and
// their credential-ownership records are cleared (the pool credential files
// themselves stay, so an admin can re-bind any that are still usable).
//
// "Entitled" mirrors the gateway's conversion gate exactly:
//   - the account redeemed a registration code (抢先码), or
//   - the account owns a credential record (uploaded or OAuth-bound).
//     Ownership itself establishes membership; a currently-disabled credential
//     (e.g. a 403 auto-disable) does NOT make the account sweepable.
//
// A plain personal key is NOT a qualification — the site is relaunching, so
// legacy members without a credential or a code are swept too.
//
// POST body (optional): {"dry_run": true} returns the list that WOULD be
// purged without touching anything, so the panel can show a confirm dialog
// with exact numbers before the operator commits.
func (h *Handler) PostDiscordPurgeLegacy(c *gin.Context) {
	var body struct {
		DryRun bool `json:"dry_run"`
	}
	_ = c.ShouldBindJSON(&body) // body optional; malformed JSON just means dry_run=false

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

	// entitled: redeemed a code (any code, incl. multi-user uses), or owns any
	// credential record. owner_id keys are the discord user id (the same keys
	// user-keys.json is indexed by).
	entitled := make(map[string]bool, len(keys))
	for _, e := range regs.Codes {
		if id := strings.TrimSpace(e.UsedByID); id != "" {
			entitled[id] = true
		}
		for _, u := range e.Uses {
			if id := strings.TrimSpace(u.UsedByID); id != "" {
				entitled[id] = true
			}
		}
	}
	for _, cred := range creds {
		if id := strings.TrimSpace(cred.OwnerID); id != "" {
			// Any ownership record counts, regardless of disabled / liveness:
			// parallel to the gateway's hasCredentialRecord. Swept users lose
			// their records anyway, so a dead credential here just means the
			// account stays but the credential remains non-functional.
			entitled[id] = true
		}
	}

	type purgeTarget struct {
		UserID   string `json:"user_id"`
		Username string `json:"username"`
		APIKey   string `json:"api_key,omitempty"`
	}
	remaining := make(map[string]userKeysEntry, len(keys))
	kept := 0
	var purged []purgeTarget
	for userID, entry := range keys {
		if entitled[userID] {
			remaining[userID] = entry
			kept++
			continue
		}
		purged = append(purged, purgeTarget{UserID: userID, Username: entry.Username, APIKey: entry.Key})
	}
	sort.Slice(purged, func(i, j int) bool { return purged[i].UserID < purged[j].UserID })

	if body.DryRun {
		c.JSON(http.StatusOK, gin.H{
			"dry_run":     true,
			"purge_count": len(purged),
			"kept":        kept,
			"purged":      purged,
		})
		return
	}

	if len(purged) == 0 {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "purged_count": 0, "kept": kept, "purged": purged})
		return
	}

	// 1) Revoke each swept key from the proxy config and drop the per-account
	//    rate limit, then persist once.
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
	// 同上：复制后替换，避免与请求路径上的限流中间件并发读写同一份 map。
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
	// Save the config without writing an HTTP response (the sweep responds with
	// its own summary body). saveConfigAndSnapshotLocked reports failure via
	// c.JSON itself when the save fails.
	snapshot, ok := h.saveConfigAndSnapshotLocked(c)
	h.mu.Unlock()
	if !ok {
		return
	}
	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), snapshot)

	// 2) Drop the swept accounts from user-keys.json.
	if err := writeDiscordUserKeys(remaining); err != nil {
		log.WithError(err).Errorf("purge-legacy: failed to write user keys (%d accounts kept)", len(remaining))
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("keys revoked but user registry failed to update: %v", err)})
		return
	}

	// 3) Clear credential-ownership records of swept users so their (invalid)
	//    credentials no longer surface as bound. The pool files are untouched.
	credRemoved := 0
	for name, cred := range creds {
		id := strings.TrimSpace(cred.OwnerID)
		if id != "" && !entitled[id] {
			delete(creds, name)
			credRemoved++
		}
	}
	if credRemoved > 0 {
		if err := writeDiscordUserCreds(creds); err != nil {
			log.WithError(err).Error("purge-legacy: failed to clear credential ownership records")
		}
	}

	log.Printf("purge-legacy: purged %d accounts, kept %d, credential records cleared %d", len(purged), kept, credRemoved)
	c.JSON(http.StatusOK, gin.H{
		"status":                     "ok",
		"purged_count":               len(purged),
		"kept":                       kept,
		"purged":                     purged,
		"credential_records_cleared": credRemoved,
	})
}
