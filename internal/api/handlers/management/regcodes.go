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
)

// Registration codes gate brand-new Discord accounts (the gateway enforces the
// gate at login time). This file exposes the operator-side management
// endpoints: generate codes, toggle the gate, revoke/delete, list. The data
// lives in a JSON file shared with the discord-gateway process:
//
//	gateway reads  REGCODES_FILE       (default regcodes.json)
//	panel writes  CPA_REGCODES_FILE    (default unset -> empty/disabled)
//
// The gateway re-reads the file on every login decision, so changes made here
// apply immediately. When CPA_REGCODES_FILE is unset the endpoints behave as
// a disabled feature (empty list), mirroring the discord-account endpoints, so
// a plain proxy install without the gateway keeps working.

const (
	// regcodeAlphabet excludes easily-confused characters (0/O, 1/I).
	regcodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	regcodeGroups   = 3
	regcodeGroupLen = 4
	envRegcodesFile = "CPA_REGCODES_FILE"
)

var regcodesFileMu sync.Mutex

// regcodeUse mirrors the gateway's RegcodeUse JSON shape (one redemption).
type regcodeUse struct {
	UsedByID   string    `json:"used_by_id"`
	UsedByName string    `json:"used_by_name,omitempty"`
	UsedAt     time.Time `json:"used_at,omitempty"`
}

// regcodeEntry mirrors the gateway's RegcodeEntry JSON shape. Codes are
// reusable up to MaxUses distinct users; every redemption is recorded in Uses.
// The legacy single-use fields are kept so pre-multi-use files still load, and
// normalizeRegcodeEntry migrates them into Uses.
type regcodeEntry struct {
	Code       string       `json:"code"`
	Note       string       `json:"note,omitempty"`
	CreatedAt  time.Time    `json:"created_at"`
	CreatedBy  string       `json:"created_by,omitempty"`
	MaxUses    int          `json:"max_uses,omitempty"`
	Revoked    bool         `json:"revoked"`
	Uses       []regcodeUse `json:"uses,omitempty"`
	UsedByID   string       `json:"used_by_id,omitempty"`
	UsedByName string       `json:"used_by_name,omitempty"`
	UsedAt     time.Time    `json:"used_at,omitempty"`
}

type regcodeFileData struct {
	Enabled bool                    `json:"enabled"`
	Codes   map[string]regcodeEntry `json:"codes"`
}

func readRegcodes() (regcodeFileData, error) {
	path := strings.TrimSpace(os.Getenv(envRegcodesFile))
	if path == "" {
		return regcodeFileData{Enabled: false, Codes: map[string]regcodeEntry{}}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return regcodeFileData{Enabled: false, Codes: map[string]regcodeEntry{}}, nil
		}
		return regcodeFileData{}, err
	}
	var d regcodeFileData
	if err := json.Unmarshal(raw, &d); err != nil {
		return regcodeFileData{}, err
	}
	if d.Codes == nil {
		d.Codes = map[string]regcodeEntry{}
	}
	for normalized, e := range d.Codes {
		normalizeRegcodeEntryData(&e)
		d.Codes[normalized] = e
	}
	return d, nil
}

// normalizeRegcodeEntryData migrates a legacy single-use record into the Uses
// shape (mirrors the gateway's normalizeRegcodeEntry) so both sides agree on
// the persisted format.
func normalizeRegcodeEntryData(e *regcodeEntry) {
	if e == nil {
		return
	}
	if len(e.Uses) == 0 && e.UsedByID != "" {
		e.Uses = []regcodeUse{{UsedByID: e.UsedByID, UsedByName: e.UsedByName, UsedAt: e.UsedAt}}
		e.UsedByID = ""
		e.UsedByName = ""
		e.UsedAt = time.Time{}
	}
	if e.MaxUses < 0 {
		e.MaxUses = 0
	}
}

// regcodeUsedCountData returns how many distinct users redeemed this code.
func regcodeUsedCountData(e *regcodeEntry) int {
	if e == nil {
		return 0
	}
	if len(e.Uses) > 0 {
		return len(e.Uses)
	}
	if e.UsedByID != "" { // legacy single-use record
		return 1
	}
	return 0
}

// regcodeMaxUsesData returns the redemption seat limit (>=1; legacy default 1).
func regcodeMaxUsesData(e *regcodeEntry) int {
	if e == nil || e.MaxUses <= 0 {
		return 1
	}
	return e.MaxUses
}

func writeRegcodes(d regcodeFileData) error {
	path := strings.TrimSpace(os.Getenv(envRegcodesFile))
	if path == "" {
		return fmt.Errorf("regcodes file not configured (set %s)", envRegcodesFile)
	}
	if d.Codes == nil {
		d.Codes = map[string]regcodeEntry{}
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

// regcodeView is the panel-facing view of one code (a superset of the entry):
// used_count / max_uses let the panel render 剩余/进度 (e.g. 已用 3/20).
type regcodeView struct {
	Code       string       `json:"code"`
	Note       string       `json:"note"`
	CreatedAt  time.Time    `json:"created_at"`
	CreatedBy  string       `json:"created_by"`
	MaxUses    int          `json:"max_uses"`
	UsedCount  int          `json:"used_count"`
	Remaining  int          `json:"remaining"`
	Uses       []regcodeUse `json:"uses"`
	Revoked    bool         `json:"revoked"`
	Used       bool         `json:"used"`
	UsedByID   string       `json:"used_by_id"`
	UsedByName string       `json:"used_by_name"`
	UsedAt     time.Time    `json:"used_at"`
}

// regcodeStats summarizes the registry for the panel header.
type regcodeStats struct {
	Total   int `json:"total"`
	Unused  int `json:"unused"`
	Used    int `json:"used"`
	Revoked int `json:"revoked"`
}

// normalizeRegcodeCode strips separators/whitespace and uppercases so codes
// typed in any case/format match.
func normalizeRegcodeCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if r == '-' || r == ' ' || r == '_' || r == '.' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// formatRegcodeCode renders a code with dash separators for display. It is
// idempotent: alphanumerics are kept and grouped, any existing separators are
// dropped first, so formatting an already-formatted code is a no-op.
func formatRegcodeCode(code string) string {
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

func generateRegcodeCode() string {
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
		out = append(out, regcodeAlphabet[int(v)%len(regcodeAlphabet)])
	}
	return string(out)
}

// GetRegcodes returns the gate state plus every registration code with usage
// information, sorted newest-first.
func (h *Handler) GetRegcodes(c *gin.Context) {
	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	d, err := readRegcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read regcodes: %v", err)})
		return
	}
	views := make([]regcodeView, 0, len(d.Codes))
	stats := regcodeStats{Total: len(d.Codes)}
	for _, e := range d.Codes {
		usedCount := regcodeUsedCountData(&e)
		maxUses := regcodeMaxUsesData(&e)
		remaining := maxUses - usedCount
		if remaining < 0 {
			remaining = 0
		}
		used := usedCount > 0 && !e.Revoked
		if e.Revoked {
			stats.Revoked++
		} else if usedCount > 0 {
			stats.Used++
		} else {
			stats.Unused++
		}
		last := regcodeUse{}
		if len(e.Uses) > 0 {
			last = e.Uses[len(e.Uses)-1]
		}
		views = append(views, regcodeView{
			Code:       formatRegcodeCode(e.Code),
			Note:       e.Note,
			CreatedAt:  e.CreatedAt,
			CreatedBy:  e.CreatedBy,
			MaxUses:    maxUses,
			UsedCount:  usedCount,
			Remaining:  remaining,
			Uses:       e.Uses,
			Revoked:    e.Revoked,
			Used:       used,
			UsedByID:   last.UsedByID,
			UsedByName: last.UsedByName,
			UsedAt:     last.UsedAt,
		})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].CreatedAt.After(views[j].CreatedAt) })
	c.JSON(http.StatusOK, gin.H{"enabled": d.Enabled, "stats": stats, "codes": views})
}

// PostRegcodesGenerate mints ONE reusable code whose redemption seat limit is
// count (1..200, default 1) — the operator picks how many distinct users may
// redeem the code, instead of minting one code per user. A note is optional
// for the operator's own bookkeeping.
func (h *Handler) PostRegcodesGenerate(c *gin.Context) {
	var body struct {
		Count int    `json:"count"`
		Note  string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if body.Count <= 0 {
		body.Count = 1
	}
	if body.Count > 200 {
		body.Count = 200
	}
	note := strings.TrimSpace(body.Note)
	if len(note) > 120 {
		note = note[:120]
	}

	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	if path := strings.TrimSpace(os.Getenv(envRegcodesFile)); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readRegcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read regcodes: %v", err)})
		return
	}
	if d.Codes == nil {
		d.Codes = map[string]regcodeEntry{}
	}
	now := time.Now()
	var generated []string
	// Retry on the astronomically unlikely normalized-key collision.
	for attempts := 0; attempts < 10; attempts++ {
		code := generateRegcodeCode()
		normalized := normalizeRegcodeCode(code)
		if _, exists := d.Codes[normalized]; exists {
			continue
		}
		d.Codes[normalized] = regcodeEntry{
			Code:      formatRegcodeCode(code),
			Note:      note,
			CreatedAt: now,
			CreatedBy: "panel",
			MaxUses:   body.Count,
		}
		generated = append(generated, formatRegcodeCode(code))
		break
	}
	if len(generated) == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate a unique registration code"})
		return
	}
	if err := writeRegcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save regcodes: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "count": 1, "max_uses": body.Count, "codes": generated})
}

// PostRegcodesRevoke marks a code revoked so it can no longer be redeemed (the
// record and any existing usage stay visible in the panel).
func (h *Handler) PostRegcodesRevoke(c *gin.Context) {
	var body struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	normalized := normalizeRegcodeCode(body.Code)
	if normalized == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code is required"})
		return
	}

	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	if path := strings.TrimSpace(os.Getenv(envRegcodesFile)); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readRegcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read regcodes: %v", err)})
		return
	}
	entry, ok := d.Codes[normalized]
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "code not found"})
		return
	}
	entry.Revoked = true
	d.Codes[normalized] = entry
	if err := writeRegcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save regcodes: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "code": formatRegcodeCode(entry.Code)})
}

// PostRegcodesDelete permanently removes a code record from the registry.
func (h *Handler) PostRegcodesDelete(c *gin.Context) {
	var body struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	normalized := normalizeRegcodeCode(body.Code)
	if normalized == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code is required"})
		return
	}

	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	if path := strings.TrimSpace(os.Getenv(envRegcodesFile)); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readRegcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read regcodes: %v", err)})
		return
	}
	if _, ok := d.Codes[normalized]; !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "code not found"})
		return
	}
	delete(d.Codes, normalized)
	if err := writeRegcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save regcodes: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// GameDropRegcodes mints `count` fresh single-use registration codes (一码一
// 人) marked as roulette game drops. Called by the wager ledger after a
// winning match settles; the codes are returned so the gateway can hand them
// to the winner. When CPA_REGCODES_FILE is unset this is a no-op (nil, nil)
// so a proxy without the regcode file keeps working.
func GameDropRegcodes(count int) ([]string, error) {
	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	path := strings.TrimSpace(os.Getenv(envRegcodesFile))
	if path == "" {
		return nil, nil
	}
	fl, errLock := acquireFileLock(path + ".lock")
	if errLock == nil {
		defer fl.release()
	}
	d, err := readRegcodes()
	if err != nil {
		return nil, err
	}
	if d.Codes == nil {
		d.Codes = map[string]regcodeEntry{}
	}
	if count <= 0 {
		count = 1
	}
	if count > 50 {
		count = 50
	}
	now := time.Now()
	codes := make([]string, 0, count)
	for attempts := 0; len(codes) < count && attempts < 100; attempts++ {
		code := generateRegcodeCode()
		normalized := normalizeRegcodeCode(code)
		if _, exists := d.Codes[normalized]; exists {
			continue
		}
		d.Codes[normalized] = regcodeEntry{
			Code:      formatRegcodeCode(code),
			Note:      "轮盘赌掉落",
			CreatedAt: now,
			CreatedBy: "game-drop",
			MaxUses:   1, // 一码一人
		}
		codes = append(codes, formatRegcodeCode(code))
	}
	if len(codes) == 0 {
		return nil, fmt.Errorf("failed to generate a unique registration code")
	}
	if err := writeRegcodes(d); err != nil {
		return nil, err
	}
	return codes, nil
}

// PostRegcodesEnabled toggles the whole login gate. While disabled (the
// default) nobody is affected; the gateway re-reads this on every login.
func (h *Handler) PostRegcodesEnabled(c *gin.Context) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}

	regcodesFileMu.Lock()
	defer regcodesFileMu.Unlock()
	if path := strings.TrimSpace(os.Getenv(envRegcodesFile)); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	d, err := readRegcodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read regcodes: %v", err)})
		return
	}
	d.Enabled = body.Enabled
	if err := writeRegcodes(d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save regcodes: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "enabled": d.Enabled})
}
