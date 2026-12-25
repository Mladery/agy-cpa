package management

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// ResetAccountQuota is the capacity-changing half of a reset code redemption:
// it zeroes one account's used-quota for the current day across every model
// family it uses and returns the families whose counter moved. The internal/api
// package owns the per-account quota and game-wager stores and installs its
// implementation here at startup (see installResetAccountQuotaHook), because
// internal/api imports this package for the game-wager endpoints and a direct
// call would be an import cycle.
//
// A nil hook means "no reset was performed": this package is also used by a
// plain proxy install without the daily-quota feature, and by unit tests.
var ResetAccountQuota func(cfg *config.Config, userID string) []string

// PostResetcodesRedeem performs the reset a code grants and reports what it
// freed. Both the gateway portal (redeeming a 神秘兑换码) and the panel call this
// endpoint; the code registry itself lives on the gateway side, so this handler
// only performs the capacity change.
func (h *Handler) PostResetcodesRedeem(c *gin.Context) {
	var body struct {
		UserID string `json:"user_id"`
		Code   string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	userID := strings.TrimSpace(body.UserID)
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id is required"})
		return
	}
	var cfg *config.Config
	if h != nil {
		cfg = h.cfg
	}
	// The families list is reported as a JSON array even when nothing was freed.
	// A nil slice would serialise as null, and the gateway decodes this field to
	// decide what to tell the user; "nothing to free" and "the field is missing"
	// must not look the same to it.
	families := []string{}
	if ResetAccountQuota != nil {
		if moved := ResetAccountQuota(cfg, userID); len(moved) > 0 {
			families = append(families, moved...)
		}
	}
	appendResetcodeLedger(resetcodeLedgerEntry{
		At:     time.Now().UTC(),
		Kind:   "redeem",
		Code:   formatResetcodeCode(body.Code),
		UserID: userID,
		Source: "resetcodes/redeem",
		Result: "ok",
		Detail: strings.Join(families, ","),
	})
	c.JSON(http.StatusOK, gin.H{
		"status":           "ok",
		"user_id":          userID,
		"reset_families":   families,
		"cleared_families": len(families),
	})
}

// Reset codes (重置额度机会) are a code family of their own, kept strictly apart
// from the registration codes in regcodes.go:
//
//	gateway reads/writes  RESETCODES_FILE              (default resetcodes.json)
//	gateway ledger        RESETCODES_LEDGER_FILE       (default resetcodes-ledger.json)
//	panel reads/writes    CPA_RESETCODES_FILE          (default unset -> disabled)
//	panel ledger          CPA_RESETCODES_LEDGER_FILE   (default: sibling of the registry)
//
// A reset code frees capacity: redeeming one zeroes that account's used-quota
// for the current day across every model family it uses (see
// api.ResetAccountQuotaUsage). Two distribution modes share the one store:
//
//	public   - MaxUses seats, first-come-first-served, each account at most once
//	           (for posting on a forum);
//	targeted - bound to one Discord user id, single use, only that account may
//	           redeem it (this is what the roulette drop issues).
//
// When CPA_RESETCODES_FILE is unset these endpoints behave as a disabled feature
// (empty list), mirroring the regcode and discord-account endpoints, so a plain
// proxy install without the gateway keeps working.
const (
	envResetcodesFile       = "CPA_RESETCODES_FILE"
	envResetcodesLedgerFile = "CPA_RESETCODES_LEDGER_FILE"

	resetcodeLedgerFileName = "resetcodes-ledger.json"

	resetcodeModePublic   = "public"
	resetcodeModeTargeted = "targeted"
	resetcodeMaxUses      = 200

	// resetcodeViewLedgerLimit caps the history returned by the panel endpoint.
	resetcodeViewLedgerLimit = 500
)

var resetcodesFileMu sync.Mutex

// resetcodeUse mirrors the gateway's ResetUse JSON shape (one redemption).
type resetcodeUse struct {
	UsedByID   string    `json:"used_by_id"`
	UsedByName string    `json:"used_by_name,omitempty"`
	UsedAt     time.Time `json:"used_at,omitempty"`
}

// resetcodeEntry mirrors the gateway's ResetEntry JSON shape, so a registry
// written by either side round-trips through the other without losing state.
type resetcodeEntry struct {
	Code      string         `json:"code"`
	Mode      string         `json:"mode"`
	Note      string         `json:"note,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	CreatedBy string         `json:"created_by,omitempty"`
	MaxUses   int            `json:"max_uses,omitempty"`
	UserID    string         `json:"user_id,omitempty"`
	Revoked   bool           `json:"revoked"`
	RevokedAt time.Time      `json:"revoked_at,omitempty"`
	Uses      []resetcodeUse `json:"uses,omitempty"`
}

// resetcodeFileData is the on-disk registry shape.
type resetcodeFileData struct {
	Codes map[string]resetcodeEntry `json:"codes"`
}

// resetcodeLedgerEntry is one reset-history line (who redeemed what, when).
type resetcodeLedgerEntry struct {
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Code     string    `json:"code,omitempty"`
	Mode     string    `json:"mode,omitempty"`
	UserID   string    `json:"user_id,omitempty"`
	Username string    `json:"username,omitempty"`
	Source   string    `json:"source,omitempty"`
	Result   string    `json:"result,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}

// resetcodeLedgerFileData is the on-disk history shape.
type resetcodeLedgerFileData struct {
	Entries []resetcodeLedgerEntry `json:"entries"`
}

func resolveResetcodesPath() string {
	return strings.TrimSpace(os.Getenv(envResetcodesFile))
}

// resolveResetcodeLedgerPath returns the reset-history file: the explicit
// override, otherwise resetcodes-ledger.json next to the registry.
func resolveResetcodeLedgerPath() string {
	if path := strings.TrimSpace(os.Getenv(envResetcodesLedgerFile)); path != "" {
		return path
	}
	if reg := resolveResetcodesPath(); reg != "" {
		if dir := filepath.Dir(reg); dir != "" && dir != "." {
			return filepath.Join(dir, resetcodeLedgerFileName)
		}
	}
	return ""
}

func readResetcodes() (resetcodeFileData, error) {
	path := resolveResetcodesPath()
	if path == "" {
		return resetcodeFileData{Codes: map[string]resetcodeEntry{}}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return resetcodeFileData{Codes: map[string]resetcodeEntry{}}, nil
		}
		return resetcodeFileData{}, err
	}
	var d resetcodeFileData
	if err := json.Unmarshal(raw, &d); err != nil {
		return resetcodeFileData{}, err
	}
	if d.Codes == nil {
		d.Codes = map[string]resetcodeEntry{}
	}
	for normalized, e := range d.Codes {
		normalizeResetcodeEntryData(&e)
		d.Codes[normalized] = e
	}
	return d, nil
}

// writeResetcodes persists the registry atomically (tmp + rename), mirroring the
// gateway's own save strategy so a concurrent gateway write cannot tear the file.
func writeResetcodes(d resetcodeFileData) error {
	path := resolveResetcodesPath()
	if path == "" {
		return fmt.Errorf("reset codes file not configured (set %s)", envResetcodesFile)
	}
	if d.Codes == nil {
		d.Codes = map[string]resetcodeEntry{}
	}
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func readResetcodeLedger() []resetcodeLedgerEntry {
	path := resolveResetcodeLedgerPath()
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f resetcodeLedgerFileData
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil
	}
	return f.Entries
}

// appendResetcodeLedger records one redemption attempt (accepted or rejected) in
// the shared history file, keeping the newest resetcodeLedgerMax entries. A
// ledger failure is logged and tolerated: the reset itself already happened.
func appendResetcodeLedger(e resetcodeLedgerEntry) {
	path := resolveResetcodeLedgerPath()
	if path == "" {
		return
	}
	entries := readResetcodeLedger()
	entries = append(entries, e)
	if len(entries) > resetcodeLedgerMax {
		entries = entries[len(entries)-resetcodeLedgerMax:]
	}
	data, err := json.MarshalIndent(resetcodeLedgerFileData{Entries: entries}, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	tmp := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

// resetcodeLedgerMax bounds the shared history file.
const resetcodeLedgerMax = 4000

// normalizeResetcodeEntryData fills in the mode-dependent defaults, mirroring
// the gateway's normalizeResetEntry.
func normalizeResetcodeEntryData(e *resetcodeEntry) {
	if e == nil {
		return
	}
	if e.Mode != resetcodeModeTargeted {
		e.Mode = resetcodeModePublic
	}
	if e.Mode == resetcodeModeTargeted {
		e.MaxUses = 1
	} else if e.MaxUses <= 0 {
		e.MaxUses = 1
	}
	if e.MaxUses > resetcodeMaxUses {
		e.MaxUses = resetcodeMaxUses
	}
}

// resetcodeView is the panel-facing view of one code: used_count / remaining let
// the panel render 已用 3/20 without recomputing anything.
type resetcodeView struct {
	Code      string         `json:"code"`
	Mode      string         `json:"mode"`
	Note      string         `json:"note"`
	CreatedAt time.Time      `json:"created_at"`
	CreatedBy string         `json:"created_by"`
	MaxUses   int            `json:"max_uses"`
	UsedCount int            `json:"used_count"`
	Remaining int            `json:"remaining"`
	UserID    string         `json:"user_id"`
	Revoked   bool           `json:"revoked"`
	RevokedAt time.Time      `json:"revoked_at,omitempty"`
	Uses      []resetcodeUse `json:"uses"`
}

// resetcodeStats summarizes the registry for the panel header.
type resetcodeStats struct {
	Total    int `json:"total"`
	Unused   int `json:"unused"`
	Used     int `json:"used"`
	Revoked  int `json:"revoked"`
	Public   int `json:"public"`
	Targeted int `json:"targeted"`
}

// GetResetcodes returns every reset code with its usage, newest-first, plus the
// registry stats. enabled is false when CPA_RESETCODES_FILE is unset.
func (h *Handler) GetResetcodes(c *gin.Context) {
	resetcodesFileMu.Lock()
	defer resetcodesFileMu.Unlock()
	d, err := readResetcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read reset codes: %v", err)})
		return
	}
	views := make([]resetcodeView, 0, len(d.Codes))
	stats := resetcodeStats{Total: len(d.Codes)}
	for _, e := range d.Codes {
		normalizeResetcodeEntryData(&e)
		used := len(e.Uses)
		remaining := e.MaxUses - used
		if remaining < 0 {
			remaining = 0
		}
		if e.Revoked {
			stats.Revoked++
		} else if used > 0 {
			stats.Used++
		} else {
			stats.Unused++
		}
		if e.Mode == resetcodeModeTargeted {
			stats.Targeted++
		} else {
			stats.Public++
		}
		views = append(views, resetcodeView{
			Code:      formatResetcodeCode(e.Code),
			Mode:      e.Mode,
			Note:      e.Note,
			CreatedAt: e.CreatedAt,
			CreatedBy: e.CreatedBy,
			MaxUses:   e.MaxUses,
			UsedCount: used,
			Remaining: remaining,
			UserID:    e.UserID,
			Revoked:   e.Revoked,
			RevokedAt: e.RevokedAt,
			Uses:      e.Uses,
		})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].CreatedAt.After(views[j].CreatedAt) })
	c.JSON(http.StatusOK, gin.H{
		"enabled": resolveResetcodesPath() != "",
		"stats":   stats,
		"codes":   views,
	})
}

// PostResetcodesGenerate mints ONE reset code. mode=public (default) mints a
// code with up to max_uses seats (1..200, first-come-first-served); mode=targeted
// mints a single-use code bound to user_id that only that Discord account may
// redeem. code is optional: the operator may supply their own.
func (h *Handler) PostResetcodesGenerate(c *gin.Context) {
	var body struct {
		Mode    string `json:"mode"`
		MaxUses int    `json:"max_uses"`
		UserID  string `json:"user_id"`
		Note    string `json:"note"`
		Code    string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = resetcodeModePublic
	}
	if mode != resetcodeModePublic && mode != resetcodeModeTargeted {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mode must be public or targeted"})
		return
	}
	userID := strings.TrimSpace(body.UserID)
	if mode == resetcodeModeTargeted && userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id is required for a targeted code"})
		return
	}
	maxUses := body.MaxUses
	if mode == resetcodeModeTargeted {
		maxUses = 1
	} else {
		if maxUses <= 0 {
			maxUses = 1
		}
		if maxUses > resetcodeMaxUses {
			maxUses = resetcodeMaxUses
		}
	}
	note := strings.TrimSpace(body.Note)
	if len(note) > 120 {
		note = note[:120]
	}
	supplied := normalizeResetcodeCode(body.Code)

	resetcodesFileMu.Lock()
	defer resetcodesFileMu.Unlock()
	if path := resolveResetcodesPath(); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readResetcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read reset codes: %v", err)})
		return
	}
	if d.Codes == nil {
		d.Codes = map[string]resetcodeEntry{}
	}
	now := time.Now()
	code := ""
	for attempts := 0; attempts < 20 && code == ""; attempts++ {
		candidate := supplied
		if candidate == "" {
			candidate = normalizeResetcodeCode(generateResetcodeCode())
		}
		if _, exists := d.Codes[candidate]; exists {
			if supplied != "" {
				c.JSON(http.StatusConflict, gin.H{"error": "code already exists"})
				return
			}
			continue
		}
		d.Codes[candidate] = resetcodeEntry{
			Code:      formatResetcodeCode(candidate),
			Mode:      mode,
			Note:      note,
			CreatedAt: now,
			CreatedBy: "panel",
			MaxUses:   maxUses,
			UserID:    userID,
		}
		code = formatResetcodeCode(candidate)
	}
	if code == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate a unique reset code"})
		return
	}
	if err := writeResetcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save reset codes: %v", err)})
		return
	}
	appendResetcodeLedger(resetcodeLedgerEntry{
		At:     now.UTC(),
		Kind:   "issue",
		Code:   code,
		Mode:   mode,
		UserID: userID,
		Source: "panel",
		Result: "ok",
	})
	c.JSON(http.StatusOK, gin.H{"status": "ok", "code": code, "mode": mode, "max_uses": maxUses, "user_id": userID})
}

// PostResetcodesRevoke marks a code revoked so it can no longer be redeemed.
// The record and its usage stay visible in the panel.
func (h *Handler) PostResetcodesRevoke(c *gin.Context) {
	var body struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	normalized := normalizeResetcodeCode(body.Code)
	if normalized == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code is required"})
		return
	}

	resetcodesFileMu.Lock()
	defer resetcodesFileMu.Unlock()
	if path := resolveResetcodesPath(); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readResetcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read reset codes: %v", err)})
		return
	}
	entry, ok := d.Codes[normalized]
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "code not found"})
		return
	}
	entry.Revoked = true
	entry.RevokedAt = time.Now()
	d.Codes[normalized] = entry
	if err := writeResetcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save reset codes: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "code": formatResetcodeCode(entry.Code)})
}

// PostResetcodesDelete permanently removes a code record from the registry.
// Already-redeemed capacity is not taken back.
func (h *Handler) PostResetcodesDelete(c *gin.Context) {
	var body struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	normalized := normalizeResetcodeCode(body.Code)
	if normalized == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code is required"})
		return
	}

	resetcodesFileMu.Lock()
	defer resetcodesFileMu.Unlock()
	if path := resolveResetcodesPath(); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readResetcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read reset codes: %v", err)})
		return
	}
	if _, ok := d.Codes[normalized]; !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "code not found"})
		return
	}
	delete(d.Codes, normalized)
	if err := writeResetcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save reset codes: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// GetResetcodesHistory returns the reset history (newest first), the ledger the
// panel renders as its own section.
func (h *Handler) GetResetcodesHistory(c *gin.Context) {
	entries := readResetcodeLedger()
	out := make([]resetcodeLedgerEntry, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		out = append(out, entries[i])
		if len(out) >= resetcodeViewLedgerLimit {
			break
		}
	}
	c.JSON(http.StatusOK, gin.H{"enabled": resolveResetcodesPath() != "", "entries": out})
}

// --- code helpers (registration-code style, distinct head alphabet) ---

// resetcodeHeadAlphabet restricts a reset code's first character so the two code
// families stay visually distinct; the gateway uses the same rule.
const resetcodeHeadAlphabet = "RSTUVWXYZ23456789"

// normalizeResetcodeCode strips separators/whitespace and uppercases, so codes
// typed in any case or shape match.
func normalizeResetcodeCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if r == '-' || r == ' ' || r == '_' || r == '.' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// formatResetcodeCode renders a code with dash separators (XXXX-XXXX-XXXX). It is
// idempotent: existing separators are dropped before re-grouping.
func formatResetcodeCode(code string) string {
	var chars []rune
	for _, r := range strings.ToUpper(strings.TrimSpace(code)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			chars = append(chars, r)
		}
	}
	if len(chars) == 0 {
		return ""
	}
	var b strings.Builder
	for i, r := range chars {
		if i > 0 && i%regcodeGroupLen == 0 {
			b.WriteByte('-')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// generateResetcodeCode mints one reset code, first character from the head
// alphabet.
func generateResetcodeCode() string {
	total := regcodeGroups * regcodeGroupLen
	raw := make([]byte, total)
	if _, err := rand.Read(raw); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	out := make([]byte, 0, total+regcodeGroups-1)
	for i, v := range raw {
		if i > 0 && i%regcodeGroupLen == 0 {
			out = append(out, '-')
		}
		if i == 0 {
			out = append(out, resetcodeHeadAlphabet[int(v)%len(resetcodeHeadAlphabet)])
			continue
		}
		out = append(out, regcodeAlphabet[int(v)%len(regcodeAlphabet)])
	}
	return string(out)
}
