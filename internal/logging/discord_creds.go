package logging

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

// The gateway (discord-gateway) also persists a credential-ownership registry
// as user-creds.json: { "<credential file name>": { owner_id, owner_name,
// account_type, created_at, ... } }. CPA_USER_CREDS_FILE points the proxy at
// it. The account daily quota feature uses it to compute each account's daily
// budget from its bound credentials (free-tier vs pro-tier bonuses).
const userCredsFileEnv = "CPA_USER_CREDS_FILE"

type userCredEntry struct {
	OwnerID     string `json:"owner_id"`
	OwnerName   string `json:"owner_name"`
	AccountType string `json:"account_type"`
	// Gemini4 is the portal's record of the account's own catalog answer: at
	// least one usable gemini-4 id was listed for it. The scheduler requires it,
	// so an unmeasured credential cannot serve the family.
	Gemini4   bool   `json:"gemini4"`
	Disabled  bool   `json:"disabled"`
	Available bool   `json:"available"`
	Status    string `json:"status"`
	Liveness  string `json:"liveness"`
}

type userCredsResolver struct {
	mu      sync.Mutex
	path    string
	byOwner map[string][]userCredEntry // owner user ID -> bound credentials
	byFile  map[string]userCredEntry   // credential file name -> entry (routing)
	// all holds every registry entry, including the ones without an owner, so
	// audits can count what the registry actually contains.
	all     []userCredEntry
	modTime time.Time
	checked bool
}

var userCredsStore = &userCredsResolver{}

// ConfigureUserCredsFile enables the credential-ownership registry used for
// per-account daily quota budgets. Pass an empty path to disable. Called once
// at server startup.
func ConfigureUserCredsFile(path string) {
	userCredsStore.mu.Lock()
	userCredsStore.path = strings.TrimSpace(path)
	userCredsStore.byOwner = nil
	userCredsStore.all = nil
	userCredsStore.checked = false
	userCredsStore.mu.Unlock()
}

// UserCredsFileEnv returns the environment variable name used to configure the
// user-creds.json path.
func UserCredsFileEnv() string { return userCredsFileEnv }

func (r *userCredsResolver) refreshIfChangedLocked() {
	fi, err := os.Stat(r.path)
	if err != nil {
		return
	}
	if r.checked && fi.ModTime().Equal(r.modTime) {
		return
	}
	r.checked = true
	r.modTime = fi.ModTime()
	r.byOwner, r.byFile, r.all = r.loadLocked()
}

func (r *userCredsResolver) loadLocked() (map[string][]userCredEntry, map[string]userCredEntry, []userCredEntry) {
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return map[string][]userCredEntry{}, map[string]userCredEntry{}, nil
	}
	var m map[string]userCredEntry
	if err := json.Unmarshal(raw, &m); err != nil {
		return map[string][]userCredEntry{}, map[string]userCredEntry{}, nil
	}
	out := make(map[string][]userCredEntry, len(m))
	byFile := make(map[string]userCredEntry, len(m))
	all := make([]userCredEntry, 0, len(m))
	for name, entry := range m {
		cp := entry
		cp.AccountType = strings.ToLower(strings.TrimSpace(entry.AccountType))
		all = append(all, cp)
		// byFile is the routing index, so it carries every entry: a credential
		// uploaded outside the portal has no owner_id and still has a tier, and
		// leaving those out made the subscription gate blind to them.
		byFile[strings.TrimSpace(name)] = cp
		// byOwner feeds the per-holder daily quota budget, which is keyed by
		// Discord account: an entry owned by nobody belongs in no budget.
		if strings.TrimSpace(entry.OwnerID) == "" {
			continue
		}
		out[entry.OwnerID] = append(out[entry.OwnerID], cp)
	}
	return out, byFile, all
}

// AccountTypeForCredential returns the account_type (free-tier / pro / elite /
// ...) the gateway recorded for the given credential file name, or "" when the
// registry is not configured or the credential is unknown. Request routing
// uses it to keep subscription-gated models off credentials below the tier the
// model needs.
func AccountTypeForCredential(fileName string) string {
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		return ""
	}
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return ""
	}
	userCredsStore.refreshIfChangedLocked()
	return userCredsStore.byFile[fileName].AccountType
}

// UserCredentialSummary describes the credentials bound to one Discord account,
// as recorded by the gateway registry. AccountTypes keeps the raw account_type
// of every bound credential (empty when unknown) so callers can apply their own
// tier mapping and audit it.
type UserCredentialSummary struct {
	OwnerID      string
	AccountTypes []string
}

// ListUserCredentialSummaries returns one summary per holder with bound
// credentials, plus the raw account_type histogram over every credential in the
// registry (including entries without an owner, which cannot be attributed to a
// holder). Returns nothing when the registry is not configured.
func ListUserCredentialSummaries() ([]UserCredentialSummary, map[string]int) {
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return nil, map[string]int{}
	}
	userCredsStore.refreshIfChangedLocked()
	out := make([]UserCredentialSummary, 0, len(userCredsStore.byOwner))
	for owner, creds := range userCredsStore.byOwner {
		types := make([]string, 0, len(creds))
		for _, cred := range creds {
			types = append(types, cred.AccountType)
		}
		out = append(out, UserCredentialSummary{OwnerID: owner, AccountTypes: types})
	}
	tiers := map[string]int{}
	for _, cred := range userCredsStore.all {
		tiers[cred.AccountType]++
	}
	return out, tiers
}

// CountAvailableBoundCredsByTier returns only bound credentials that are not
// disabled and whose existing health check marks them available.
func CountAvailableBoundCredsByTier(userID string) (freeCount, proCount int) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, 0
	}
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return 0, 0
	}
	userCredsStore.refreshIfChangedLocked()
	for _, cred := range userCredsStore.byOwner[userID] {
		// Only credentials with an explicit successful liveness result count.
		// Legacy records are accepted through the old health fields so existing
		// installations can migrate without silently losing quota bonuses.
		if cred.Disabled || !credentialIsAlive(cred) {
			continue
		}
		if isFreeTier(cred.AccountType) {
			freeCount++
		} else {
			proCount++
		}
	}
	return freeCount, proCount
}

// CountAvailableBoundFreebuffCreds returns how many of the user's bound
// credentials belong to the Freebuff provider and are live: not disabled, and
// their liveness/health markers say active (the same rule
// CountAvailableBoundCredsByTier applies).
//
// It exists because the shared free/pro counts cannot express this.
// isFreeTier treats a Freebuff credential (account_type "freebuff") exactly like
// an Antigravity one, so a bonus keyed on the tier alone would also reward an
// AGY contribution. The Deepseek family is served by Freebuff alone, which is
// why its contribution bonus is keyed on the provider instead of the tier.
func CountAvailableBoundFreebuffCreds(userID string) int {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0
	}
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return 0
	}
	userCredsStore.refreshIfChangedLocked()
	count := 0
	for _, cred := range userCredsStore.byOwner[userID] {
		if cred.Disabled || !credentialIsAlive(cred) {
			continue
		}
		if isFreebuffCred(cred.AccountType) {
			count++
		}
	}
	return count
}

// CountBoundCredsByTier returns how many free-tier and how many pro-tier
// credentials are currently bound to the given Discord user. Non-free tiers
// (pro / elite / ...) count as pro. Returns (0, 0) when the registry is not
// configured or the user owns nothing.
func CountBoundCredsByTier(userID string) (freeCount, proCount int) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, 0
	}
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return 0, 0
	}
	userCredsStore.refreshIfChangedLocked()
	for _, cred := range userCredsStore.byOwner[userID] {
		if isFreeTier(cred.AccountType) {
			freeCount++
		} else {
			proCount++
		}
	}
	return freeCount, proCount
}

// credentialIsAlive reports whether a bound credential counts toward the daily
// budget. An explicit active liveness (or the legacy status/available markers)
// counts; an explicit failure (liveness set to anything but active, status set
// but not active) does not. A resolved account_type is itself a success marker:
// the gateway only persists account_type after a liveness check passes, so a
// non-empty account_type with no negative marker means the credential is verifiably
// healthy and should be counted.
func credentialIsAlive(cred userCredEntry) bool {
	if strings.EqualFold(strings.TrimSpace(cred.Liveness), "active") {
		return true
	}
	if cred.Liveness != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(cred.Status), "active") {
		return true
	}
	if cred.Status != "" {
		return false
	}
	if cred.Available {
		return true
	}
	return strings.TrimSpace(cred.AccountType) != ""
}

// CredentialHasGemini4 reports whether the portal recorded that this credential's
// own catalog serves the gemini-4 family.
//
// It is a per-credential capability, separate from account_type on purpose: the
// label answers "which plan, and does it reach paid-only models" while gemini-4
// is a catalog fact that cuts across every plan. The scheduler requires this
// flag, so an unmeasured credential — no entry, or an entry written before the
// portal started reading the flag — cannot serve the family.
func CredentialHasGemini4(fileName string) bool {
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		return false
	}
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return false
	}
	userCredsStore.refreshIfChangedLocked()
	return userCredsStore.byFile[fileName].Gemini4
}

// UserHoldsGemini4Credential reports whether the Discord account holds at least
// one live credential whose own catalog serves gemini-4. This is the caller-side
// half of the gate: the scheduler already keeps the family off unmeasured
// credentials, and this keeps a caller with no such credential from riding
// someone else's supply.
//
// Liveness is the same rule the daily budget uses — not disabled, and the
// liveness markers say active — because a flag on a credential the pool has
// disabled must not admit its owner to a gated model.
func UserHoldsGemini4Credential(userID string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false
	}
	userCredsStore.mu.Lock()
	defer userCredsStore.mu.Unlock()
	if userCredsStore.path == "" {
		return false
	}
	userCredsStore.refreshIfChangedLocked()
	for _, cred := range userCredsStore.byOwner[userID] {
		if cred.Disabled || !credentialIsAlive(cred) {
			continue
		}
		if cred.Gemini4 {
			return true
		}
	}
	return false
}

func isFreeTier(accountType string) bool {
	// The daily budget follows the plan the operator prices for, which is only
	// free and pro: plus is counted with free by operator decision, and so is
	// free-beta (a free account holding a beta grant to the paid-only models —
	// a capability, not an upgrade). Only the pro-grade plans earn the paid
	// bonus.
	//
	// The match is on the plan word rather than an exact label so the paid
	// suffix rides along with its plan, and so an unmapped upstream id that
	// still names its plan ("g1-ultra-tier") lands in the right bucket. An
	// unrecognised label falls through to free on purpose: a label nobody can
	// read must never be paid for.
	label := strings.ToLower(strings.TrimSpace(accountType))
	switch {
	case strings.Contains(label, "ultra"), strings.Contains(label, "elite"), strings.Contains(label, "pro"):
		return false
	}
	return true
}

// isFreebuffCred reports whether an account_type value marks a Freebuff
// credential. The gateway records exactly "freebuff" for the Freebuff OAuth flow
// (see oauthProviderFreebuff); the contains check keeps it robust to a future
// tier suffix such as "freebuff-pro".
func isFreebuffCred(accountType string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(accountType)), "freebuff")
}
