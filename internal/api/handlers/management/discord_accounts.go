package management

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Discord-account integration: the discord-gateway (a separate process) keeps a
// per-user registry in user-keys.json ({"<discord user id>": {key, username,
// created_at}}) and a credential-ownership registry in user-creds.json
// ({"<credential file name>": {name, owner_id, owner_name, ...}}). These
// management endpoints expose the same data to the CPA control panel so an
// operator can see every Discord account and bind/unbind pool credentials to a
// specific user.
//
// Paths come from the environment (CPA_USER_KEYS_FILE / CPA_USER_CREDS_FILE).
// When unset the endpoints return empty data instead of failing, so a plain
// proxy install without the gateway keeps working.

const (
	envUserKeysFile  = "CPA_USER_KEYS_FILE"
	envUserCredsFile = "CPA_USER_CREDS_FILE"
)

// userKeysEntry mirrors the gateway's UserKeyEntry JSON shape. It carries the
// full round-trip surface so any CPA-side rewrite of user-keys.json (e.g. the
// purge sweeps) never drops state the gateway wrote.
type userKeysEntry struct {
	Key       string    `json:"key"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"created_at"`
	// GraceStartAt is the moment the account's retention grace window last
	// restarted: the last successful registration-code redemption, written by
	// the gateway portal. CreatedAt keeps the ORIGINAL registration time, so the
	// sweep measures the window as now - max(created_at, grace_start_at) (see
	// purgeUnusedGraceStart). Only a fresh redemption moves it; nothing renews it
	// automatically, and an account that never re-redeems keeps its created_at
	// window.
	GraceStartAt time.Time `json:"grace_start_at,omitempty"`
}

// userCredEntry mirrors the gateway's UserCred JSON shape. It carries the full
// round-trip surface (including liveness fields) so any CPA-side rewrite of
// user-creds.json never drops state the gateway wrote.
type userCredEntry struct {
	Name        string    `json:"name"`
	Filename    string    `json:"filename"`
	OwnerID     string    `json:"owner_id"`
	OwnerName   string    `json:"owner_name"`
	AccountType string    `json:"account_type"`
	CreatedAt   time.Time `json:"created_at"`
	Disabled    bool      `json:"disabled"`
	Liveness    string    `json:"liveness,omitempty"` // active / failed / pending
	CheckedAt   time.Time `json:"liveness_checked_at,omitempty"`
	LivenessErr string    `json:"liveness_error,omitempty"`
	// LivenessActiveAt is the portal's watermark of the last time this credential
	// was observed live. Unlike liveness/liveness_checked_at it is never cleared by
	// a later failed observation, so the sweep can tell that an account provided a
	// working credential inside the current retention cycle even though that
	// credential is already dead when the cycle's sweep runs.
	LivenessActiveAt time.Time `json:"liveness_active_at,omitempty"`
	Note             string    `json:"note,omitempty"`
}

func readDiscordUserKeys() (map[string]userKeysEntry, error) {
	path := strings.TrimSpace(os.Getenv(envUserKeysFile))
	if path == "" {
		return map[string]userKeysEntry{}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]userKeysEntry{}, nil
		}
		return nil, err
	}
	var m map[string]userKeysEntry
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]userKeysEntry{}
	}
	return m, nil
}

func readDiscordUserCreds() (map[string]userCredEntry, error) {
	path := strings.TrimSpace(os.Getenv(envUserCredsFile))
	if path == "" {
		return map[string]userCredEntry{}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]userCredEntry{}, nil
		}
		return nil, err
	}
	var m map[string]userCredEntry
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]userCredEntry{}
	}
	return m, nil
}

// writeDiscordUserKeys persists the discord account registry atomically
// (tmp file + rename). The gateway hot-reloads this file on mtime change, so
// removals made here (e.g. the purge-legacy sweep) are picked up without a
// gateway restart and are not clobbered by a stale gateway in-memory save.
func writeDiscordUserKeys(keys map[string]userKeysEntry) error {
	path := strings.TrimSpace(os.Getenv(envUserKeysFile))
	if path == "" {
		return fmt.Errorf("user keys file not configured (set %s)", envUserKeysFile)
	}
	if keys == nil {
		keys = map[string]userKeysEntry{}
	}
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeDiscordUserCreds persists the credential-ownership registry atomically
// (tmp file + rename), mirroring the gateway's own save strategy so a
// concurrent gateway write cannot leave a torn file.
func writeDiscordUserCreds(creds map[string]userCredEntry) error {
	path := strings.TrimSpace(os.Getenv(envUserCredsFile))
	if path == "" {
		return fmt.Errorf("user creds file not configured (set %s)", envUserCredsFile)
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (h *Handler) discordAuthDir() string {
	if h == nil || h.cfg == nil {
		return ""
	}
	return strings.TrimSpace(h.cfg.AuthDir)
}

// GetDiscordAccounts returns every Discord account registered with the gateway
// (user id, username, personal API key, creation time) plus the credentials
// each account owns.
func (h *Handler) GetDiscordAccounts(c *gin.Context) {
	keys, err := readDiscordUserKeys()
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read user keys: %v", err)})
		return
	}
	creds, err := readDiscordUserCreds()
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read user creds: %v", err)})
		return
	}

	type accountView struct {
		UserID      string          `json:"user_id"`
		Username    string          `json:"username"`
		APIKey      string          `json:"api_key"`
		CreatedAt   time.Time       `json:"created_at,omitempty"`
		Credentials []userCredEntry `json:"credentials"`
	}

	accounts := make([]accountView, 0, len(keys))
	userIDs := make([]string, 0, len(keys))
	for id := range keys {
		userIDs = append(userIDs, id)
	}
	sort.Strings(userIDs)
	for _, id := range userIDs {
		entry := keys[id]
		view := accountView{
			UserID:    id,
			Username:  entry.Username,
			APIKey:    entry.Key,
			CreatedAt: entry.CreatedAt,
		}
		owned := make([]userCredEntry, 0)
		for name, cred := range creds {
			if cred.OwnerID == id {
				cp := cred
				cp.Name = name
				if cp.Filename == "" {
					cp.Filename = name
				}
				owned = append(owned, cp)
			}
		}
		sort.Slice(owned, func(i, j int) bool { return owned[i].Name < owned[j].Name })
		view.Credentials = owned
		accounts = append(accounts, view)
	}

	c.JSON(200, gin.H{"accounts": accounts})
}

// GetDiscordCredentials returns the full credential-ownership registry plus the
// pool credentials that are not yet bound to any user (so the panel can offer
// them for binding).
func (h *Handler) GetDiscordCredentials(c *gin.Context) {
	creds, err := readDiscordUserCreds()
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read user creds: %v", err)})
		return
	}

	type credView struct {
		Name        string    `json:"name"`
		OwnerID     string    `json:"owner_id"`
		OwnerName   string    `json:"owner_name"`
		AccountType string    `json:"account_type"`
		CreatedAt   time.Time `json:"created_at,omitempty"`
		Disabled    bool      `json:"disabled"`
		Note        string    `json:"note,omitempty"`
		Bound       bool      `json:"bound"`
	}

	all := make([]credView, 0, len(creds))
	boundNames := make(map[string]bool, len(creds))
	for name, cred := range creds {
		cp := cred
		cp.Name = name
		view := credView{
			Name:        name,
			OwnerID:     cp.OwnerID,
			OwnerName:   cp.OwnerName,
			AccountType: cp.AccountType,
			CreatedAt:   cp.CreatedAt,
			Disabled:    cp.Disabled,
			Note:        cp.Note,
			Bound:       strings.TrimSpace(cp.OwnerID) != "",
		}
		if view.Bound {
			boundNames[name] = true
		}
		all = append(all, view)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })

	// Pool credentials (auth dir *.json) that are not yet owned by anyone.
	unbound := make([]string, 0)
	if dir := h.discordAuthDir(); dir != "" {
		if entries, errDir := os.ReadDir(dir); errDir == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if !strings.HasSuffix(strings.ToLower(name), ".json") {
					continue
				}
				if strings.HasPrefix(name, ".") {
					continue
				}
				if boundNames[name] {
					continue
				}
				if _, known := creds[name]; known && strings.TrimSpace(creds[name].OwnerID) != "" {
					continue
				}
				unbound = append(unbound, name)
			}
		}
	}
	sort.Strings(unbound)

	c.JSON(200, gin.H{"credentials": all, "unbound": unbound})
}

// PostDiscordBindCredential binds a pool credential to a Discord user by
// writing (or updating) its ownership record in user-creds.json. The user must
// exist in the gateway's user-keys.json; the credential must exist in the
// proxy auth dir.
func (h *Handler) PostDiscordBindCredential(c *gin.Context) {
	var body struct {
		Name   string `json:"name"`
		UserID string `json:"user_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": "invalid body"})
		return
	}
	name := strings.TrimSpace(body.Name)
	userID := strings.TrimSpace(body.UserID)
	if name == "" || userID == "" {
		c.JSON(400, gin.H{"error": "name and user_id are required"})
		return
	}
	if isUnsafeAuthFileName(name) {
		c.JSON(400, gin.H{"error": "invalid credential name"})
		return
	}

	keys, err := readDiscordUserKeys()
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read user keys: %v", err)})
		return
	}
	user, ok := keys[userID]
	if !ok {
		c.JSON(404, gin.H{"error": "discord user not found"})
		return
	}

	// The credential must exist in the pool (auth dir). Type check is lenient:
	// any *.json present counts, matching what the gateway portal accepts.
	if dir := h.discordAuthDir(); dir != "" {
		if _, errStat := os.Stat(filepath.Join(dir, name)); errStat != nil {
			c.JSON(404, gin.H{"error": "credential not found in auth dir"})
			return
		}
	}

	creds, err := readDiscordUserCreds()
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read user creds: %v", err)})
		return
	}

	existing := creds[name]
	accountType := existing.AccountType
	if accountType == "" {
		if dir := h.discordAuthDir(); dir != "" {
			if data, errRead := os.ReadFile(filepath.Join(dir, name)); errRead == nil {
				if tier := strings.TrimSpace(gjson.GetBytes(data, "tier").String()); tier != "" {
					accountType = tier
				}
			}
		}
	}
	createdAt := existing.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}

	creds[name] = userCredEntry{
		Name:        name,
		Filename:    name,
		OwnerID:     userID,
		OwnerName:   user.Username,
		AccountType: accountType,
		CreatedAt:   createdAt,
		Disabled:    existing.Disabled,
		Note:        existing.Note,
	}
	if err := writeDiscordUserCreds(creds); err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to save user creds: %v", err)})
		return
	}
	c.JSON(200, gin.H{"status": "ok", "name": name, "owner_id": userID, "owner_name": user.Username})
}

// PostDiscordUnbindCredential removes the ownership record of a credential
// from user-creds.json. The credential itself stays in the pool (unbound).
func (h *Handler) PostDiscordUnbindCredential(c *gin.Context) {
	var body struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": "invalid body"})
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		c.JSON(400, gin.H{"error": "name is required"})
		return
	}
	if isUnsafeAuthFileName(name) {
		c.JSON(400, gin.H{"error": "invalid credential name"})
		return
	}

	creds, err := readDiscordUserCreds()
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to read user creds: %v", err)})
		return
	}
	if _, ok := creds[name]; !ok {
		c.JSON(404, gin.H{"error": "credential not found"})
		return
	}
	delete(creds, name)
	if err := writeDiscordUserCreds(creds); err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("failed to save user creds: %v", err)})
		return
	}
	c.JSON(200, gin.H{"status": "ok", "name": name})
}
