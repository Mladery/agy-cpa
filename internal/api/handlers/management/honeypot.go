package management

import (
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

// Honeypot (trap mode) management endpoints.
//
// The discord-gateway enforces the honeypot at the registration page: when the
// switch is armed, a registration-code submission that still carries Discord
// spoiler bars (||…||) is treated as a scripted grab and the account + source
// IP get banned on the spot. This file exposes the operator-side management
// endpoints: read the switch + ban list, toggle the switch, unban. The data
// lives in two JSON files shared with the discord-gateway process:
//
//	gateway reads  HONEYPOT_FILE   (default honeypot.json)  + BANS_FILE (default bans.json)
//	panel writes  CPA_HONEYPOT_FILE / CPA_BANS_FILE        (default unset -> empty/disabled)
//
// The gateway re-reads both files periodically and before each registration
// attempt, so changes made here apply immediately. When the env vars are unset
// the endpoints behave as a disabled feature (empty list), mirroring the
// regcodes/discord-account endpoints, so a plain proxy install without the
// gateway keeps working.

const (
	envHoneypotFile = "CPA_HONEYPOT_FILE"
	envBansFile     = "CPA_BANS_FILE"
)

var honeypotFileMu sync.Mutex

// honeypotSwitch mirrors the gateway's HoneypotFile JSON shape.
type honeypotSwitch struct {
	Enabled bool `json:"enabled"`
}

// honeypotBanRecord mirrors the gateway's BanRecord JSON shape.
type honeypotBanRecord struct {
	Reason   string    `json:"reason,omitempty"`
	Username string    `json:"username,omitempty"`
	IP       string    `json:"ip,omitempty"`
	Code     string    `json:"code,omitempty"`
	BannedAt time.Time `json:"banned_at,omitempty"`
}

// honeypotBanFile mirrors the gateway's BanFile JSON shape (two keyed maps).
type honeypotBanFile struct {
	Users map[string]honeypotBanRecord `json:"users"`
	IPs   map[string]honeypotBanRecord `json:"ips"`
}

// honeypotBanView is the panel-facing view of one ban entry with its key.
type honeypotBanView struct {
	Key      string    `json:"key"`
	Kind     string    `json:"kind"` // "user" | "ip"
	Reason   string    `json:"reason"`
	Username string    `json:"username"`
	IP       string    `json:"ip"`
	Code     string    `json:"code"`
	BannedAt time.Time `json:"banned_at"`
}

func readHoneypotSwitch() (honeypotSwitch, error) {
	path := strings.TrimSpace(os.Getenv(envHoneypotFile))
	if path == "" {
		return honeypotSwitch{Enabled: false}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return honeypotSwitch{Enabled: false}, nil
		}
		return honeypotSwitch{}, err
	}
	var s honeypotSwitch
	if err := json.Unmarshal(raw, &s); err != nil {
		return honeypotSwitch{}, err
	}
	return s, nil
}

func writeHoneypotSwitch(s honeypotSwitch) error {
	path := strings.TrimSpace(os.Getenv(envHoneypotFile))
	if path == "" {
		return fmt.Errorf("honeypot switch file not configured (set %s)", envHoneypotFile)
	}
	data, err := json.MarshalIndent(s, "", "  ")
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

func readHoneypotBans() (honeypotBanFile, error) {
	path := strings.TrimSpace(os.Getenv(envBansFile))
	if path == "" {
		return honeypotBanFile{Users: map[string]honeypotBanRecord{}, IPs: map[string]honeypotBanRecord{}}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return honeypotBanFile{Users: map[string]honeypotBanRecord{}, IPs: map[string]honeypotBanRecord{}}, nil
		}
		return honeypotBanFile{}, err
	}
	var f honeypotBanFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return honeypotBanFile{}, err
	}
	if f.Users == nil {
		f.Users = map[string]honeypotBanRecord{}
	}
	if f.IPs == nil {
		f.IPs = map[string]honeypotBanRecord{}
	}
	return f, nil
}

func writeHoneypotBans(f honeypotBanFile) error {
	path := strings.TrimSpace(os.Getenv(envBansFile))
	if path == "" {
		return fmt.Errorf("ban list file not configured (set %s)", envBansFile)
	}
	if f.Users == nil {
		f.Users = map[string]honeypotBanRecord{}
	}
	if f.IPs == nil {
		f.IPs = map[string]honeypotBanRecord{}
	}
	data, err := json.MarshalIndent(f, "", "  ")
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

// GetHoneypot returns the trap switch state plus the full ban list (banned
// Discord accounts + banned IPs), newest-first.
func (h *Handler) GetHoneypot(c *gin.Context) {
	honeypotFileMu.Lock()
	defer honeypotFileMu.Unlock()

	sw, err := readHoneypotSwitch()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read honeypot switch: %v", err)})
		return
	}
	bans, err := readHoneypotBans()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read ban list: %v", err)})
		return
	}

	views := make([]honeypotBanView, 0, len(bans.Users)+len(bans.IPs))
	for key, rec := range bans.Users {
		views = append(views, honeypotBanView{Key: key, Kind: "user", Reason: rec.Reason, Username: rec.Username, IP: rec.IP, Code: rec.Code, BannedAt: rec.BannedAt})
	}
	for key, rec := range bans.IPs {
		views = append(views, honeypotBanView{Key: key, Kind: "ip", Reason: rec.Reason, Username: rec.Username, IP: rec.IP, Code: rec.Code, BannedAt: rec.BannedAt})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].BannedAt.After(views[j].BannedAt) })

	c.JSON(http.StatusOK, gin.H{
		"enabled": sw.Enabled,
		"stats": gin.H{
			"users": len(bans.Users),
			"ips":   len(bans.IPs),
		},
		"bans": views,
	})
}

// PostHoneypotEnabled toggles the whole trap. While disarmed no new hits are
// banned, but the existing ban list still blocks those accounts/IPs. The
// gateway re-reads the switch file before every registration attempt.
func (h *Handler) PostHoneypotEnabled(c *gin.Context) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}

	honeypotFileMu.Lock()
	defer honeypotFileMu.Unlock()
	if path := strings.TrimSpace(os.Getenv(envHoneypotFile)); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	sw, err := readHoneypotSwitch()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read honeypot switch: %v", err)})
		return
	}
	sw.Enabled = body.Enabled
	if err := writeHoneypotSwitch(sw); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save honeypot switch: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "enabled": sw.Enabled})
}

// PostHoneypotUnban removes one entry (Discord account or IP) from the ban
// list. kind is "user" or "ip"; key is the Discord user ID or the IP itself.
func (h *Handler) PostHoneypotUnban(c *gin.Context) {
	var body struct {
		Kind string `json:"kind"`
		Key  string `json:"key"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	kind := strings.ToLower(strings.TrimSpace(body.Kind))
	key := strings.TrimSpace(body.Key)
	if (kind != "user" && kind != "ip") || key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be user|ip and key is required"})
		return
	}

	honeypotFileMu.Lock()
	defer honeypotFileMu.Unlock()
	if path := strings.TrimSpace(os.Getenv(envBansFile)); path != "" {
		fl, errLock := acquireFileLock(path + ".lock")
		if errLock == nil {
			defer fl.release()
		}
	}
	bans, err := readHoneypotBans()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read ban list: %v", err)})
		return
	}
	if kind == "user" {
		delete(bans.Users, key)
	} else {
		delete(bans.IPs, key)
	}
	if err := writeHoneypotBans(bans); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save ban list: %v", err)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
