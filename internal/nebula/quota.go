package nebula

// Daily allowance, counted per person.
//
// The pool is shared infrastructure but the allowance is not: 50 calls a day
// means 50 calls for each caller, so the ledger is keyed by whoever the gateway
// authenticated. A single global counter would let the first heavy caller
// exhaust the pool for everyone else — that is what this file used to do, and
// what the "50 次是每个用户 50 次" correction is about.
//
// The key is the Discord user id when the gateway could resolve one, and the
// API key otherwise (see Owner). Requests with no identity at all — the
// loopback bridge, a management probe — share one bucket named "" so an
// operator cannot silently spend a user's allowance, and are not subject to the
// per-user on/off switch.

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// defaultDailyLimit is the allowance handed to one person when nothing has been
// configured. 50 is a plain round number, so an operator reading both pages does
// not have to remember two conventions.
const defaultDailyLimit = 50

const (
	defaultWeight = 10
	maxCooldown   = 30 * time.Minute
	// attemptCap bounds how many upstreams one request may try. Three is enough
	// to survive a dead key and a rate-limited channel; more just multiplies the
	// latency of a genuinely broken model.
	attemptCap = 3
)

// quotaFile is today's ledger: one counter per caller.
type quotaFile struct {
	Day   string         `json:"day"`
	Users map[string]int `json:"users"`
	// Used is the pre-per-user layout. It is read once (crediting the anonymous
	// bucket) so an upgrade does not lose the day's count, and never written.
	Used int `json:"used,omitempty"`
}

// QuotaView is the panel and portal view. Remaining is computed so neither
// front-end has to re-derive it.
type QuotaView struct {
	Day       string `json:"day"`
	Owner     string `json:"owner,omitempty"`
	Used      int    `json:"used"`
	Limit     int    `json:"limit"`
	Remaining int    `json:"remaining"`
	Enabled   bool   `json:"enabled"`
	// Callers and Calls are the pool-wide totals the management panel shows.
	// Used above is always this caller's own count.
	Callers int `json:"callers"`
	Calls   int `json:"calls"`
	// Unlimited marks a caller exempt from the package. Limit is reported as 0
	// for such a caller, which is how every renderer already spells "no cap"
	// instead of inventing a second number to interpret.
	Unlimited bool `json:"unlimited,omitempty"`
}

var (
	quotaMu   sync.Mutex
	quotaMemo *quotaFile
)

func today() string { return time.Now().UTC().Format("2006-01-02") }

func loadQuotaLocked() quotaFile {
	day := today()
	if quotaMemo != nil && quotaMemo.Day == day {
		return *quotaMemo
	}
	q := quotaFile{Day: day, Users: map[string]int{}}
	if raw, err := os.ReadFile(quotaPath()); err == nil {
		var f quotaFile
		if json.Unmarshal(raw, &f) == nil && f.Day == day {
			if f.Users == nil {
				f.Users = map[string]int{}
			}
			q.Users = f.Users
			if f.Used > 0 {
				q.Users[""] += f.Used
			}
		}
	}
	quotaMemo = &q
	return q
}

func saveQuotaLocked(q quotaFile) {
	// A failed write only costs one counter; the request itself must not fail
	// because of it.
	_ = writeJSONAtomic(quotaPath(), struct {
		Day   string         `json:"day"`
		Users map[string]int `json:"users"`
	}{Day: q.Day, Users: q.Users})
	quotaMemo = &q
}

func viewOfQuota(q quotaFile, owner string) QuotaView {
	// One settings read serves all three answers: the limit, the switch and the
	// privilege. Reading it three times was three file stats per render.
	s := loadSettings()
	limit := s.DailyLimit
	unlimited := containsCaller(s.Unlimited, owner)
	used := q.Users[owner]
	v := QuotaView{
		Day:       q.Day,
		Owner:     owner,
		Used:      used,
		Limit:     limit,
		Enabled:   s.Enabled,
		Callers:   len(q.Users),
		Unlimited: unlimited,
	}
	for _, n := range q.Users {
		v.Calls += n
	}
	if unlimited {
		// "No cap" is Limit 0 everywhere else in the system, so an unlimited
		// caller reports 0 rather than a number that happens to be large.
		v.Limit = 0
		return v
	}
	if limit > 0 {
		v.Remaining = limit - used
		if v.Remaining < 0 {
			v.Remaining = 0
		}
	}
	return v
}

// QuotaFor returns one caller's usage and the configured allowance.
func QuotaFor(owner string) QuotaView {
	quotaMu.Lock()
	defer quotaMu.Unlock()
	return viewOfQuota(loadQuotaLocked(), owner)
}

// CurrentQuota is the pool-wide overview: totals plus the anonymous bucket.
// The panel renders it; the portal always asks for a specific caller.
func CurrentQuota() QuotaView {
	return QuotaFor("")
}

// ErrDisabled is the switch being off. The data plane returns it instead of
// pretending the model does not exist, so a caller can tell "paused" from
// "never configured".
var ErrDisabled = fmt.Errorf("nebula: router is disabled")

// ErrNoModel is a model no live entry advertises.
var ErrNoModel = fmt.Errorf("nebula: no live upstream serves this model")

// ErrQuotaSpent is the caller's allowance being gone.
var ErrQuotaSpent = fmt.Errorf("nebula: daily quota spent")

// ErrUserDisabled is this caller's own switch being off.
var ErrUserDisabled = fmt.Errorf("nebula: this account has the router turned off")

// takeQuota reserves one call for this caller. The caller refunds it when no
// upstream answered, so a broken pool does not silently drain the allowance.
func takeQuota(owner string) (QuotaView, error) {
	// Read settings outside the lock: loadSettings touches the filesystem, and a
	// file read inside quotaMu is how a slow disk becomes a stalled data plane.
	unlimited := callerUnlimited(owner)
	quotaMu.Lock()
	defer quotaMu.Unlock()
	q := loadQuotaLocked()
	// An unlimited caller is neither refused nor counted: incrementing a counter
	// that no limit applies to would still render a shrinking quota tile, which
	// reads to the user as a limit that is merely far away.
	if unlimited {
		return viewOfQuota(q, owner), nil
	}
	limit := DailyLimit()
	if limit > 0 && q.Users[owner] >= limit {
		return viewOfQuota(q, owner), ErrQuotaSpent
	}
	q.Users[owner]++
	saveQuotaLocked(q)
	return viewOfQuota(q, owner), nil
}

func refundQuota(owner string) {
	quotaMu.Lock()
	defer quotaMu.Unlock()
	q := loadQuotaLocked()
	if q.Users[owner] > 0 {
		q.Users[owner]--
		if q.Users[owner] == 0 {
			delete(q.Users, owner)
		}
		saveQuotaLocked(q)
	}
}

// resetQuota zeroes every caller's counter for today.
func resetQuota() {
	quotaMu.Lock()
	saveQuotaLocked(quotaFile{Day: today(), Users: map[string]int{}})
	quotaMu.Unlock()
}
