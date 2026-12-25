package management

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// purgeUnusedClock pins "now" for the sweep tests: the grace window and the
// ledger-coverage boundary are both relative to it.
var purgeUnusedClock = time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

const (
	purgeUnusedCoverageTS = 1767225600 // 2026-01-01T00:00:00Z: oldest plain-ledger row
	purgeUnusedGZTS       = 1735689600 // 2025-01-01T00:00:00Z: oldest compressed-sibling row
)

// purgeUnusedFixture describes the temporary world a case runs against.
type purgeUnusedFixture struct {
	// accounts maps a discord user id to its registration age in hours. A
	// negative age marks an account created before the ledger coverage begins.
	// Hours (not days) keep the grace-window boundary unambiguous.
	accounts map[string]int
	// graceStartHours maps a discord user id to the age in hours of its last
	// successful registration-code redemption (user-keys.json grace_start_at).
	// Absent ids get no grace stamp, i.e. the pre-existing behaviour where the
	// window is measured from created_at alone.
	graceStartHours map[string]int
	// ownedCredentials lists the user ids that own a credential record in
	// user-creds.json, under the name "antigravity-<id>@example.com.json".
	ownedCredentials []string
	// authFiles maps a pool credential file name to its raw JSON content, written
	// into the auth directory. It decides both liveness and removal.
	authFiles map[string]string
	// missingAuthDir points cfg.AuthDir at a directory that does not exist, so no
	// credential can be live and every removal attempt reports the file missing.
	missingAuthDir bool
	// readOnlyAuthDir makes the seeded auth directory unwritable, so a removal
	// fails with a permission error instead of succeeding.
	readOnlyAuthDir bool
	// plainLedgerRows are the JSONL lines written to usage.jsonl.
	plainLedgerRows []string
	// gzLedgerRows are the JSONL lines written to the compressed sibling
	// usage.jsonl.bak.gz. When nil the sibling is not created.
	gzLedgerRows []string
	// corruptGZ writes a gzip sibling whose stream cannot be decompressed.
	corruptGZ bool
	// ledgerDirOverride points CPA_USAGE_FILE outside the fixture directory.
	ledgerDirOverride string
	// emptyLedger writes usage.jsonl with no parsable record (zero rows).
	emptyLedger bool
}

type purgeUnusedFixtureState struct {
	keysPath    string
	credsPath   string
	retention   string
	ledgerPath  string
	authDir     string
	keysBefore  []byte
	credsBefore []byte
	// authFilesBefore holds each seeded credential file's bytes, keyed by name.
	authFilesBefore map[string][]byte
	// authFilesExist holds the credential file names that existed at seed time,
	// so a test can spot a file that was removed.
	authFilesExist map[string]bool
}

// seedPurgeUnusedEnv writes user-keys.json, user-creds.json, regcodes.json and
// the ledger files, and points the environment at them.
func seedPurgeUnusedEnv(t *testing.T, dir string, fx purgeUnusedFixture) purgeUnusedFixtureState {
	t.Helper()

	ids := make([]string, 0, len(fx.accounts))
	for id := range fx.accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	keys := make(map[string]userKeysEntry, len(ids))
	for _, id := range ids {
		hours := fx.accounts[id]
		created := purgeUnusedClock.Add(-time.Duration(hours) * time.Hour)
		if hours < 0 {
			// Before the oldest ledger row: registration predates coverage.
			created = time.Date(2024, 7, 3, 0, 0, 0, 0, time.UTC)
		}
		keys[id] = userKeysEntry{Key: "sk-" + id, Username: "user" + id, CreatedAt: created}
	}
	// grace_start_at is written by the gateway portal on a successful
	// registration-code redemption; seeding it here is how a re-redeemed account
	// enters the sweep.
	for id, hours := range fx.graceStartHours {
		entry, ok := keys[id]
		if !ok {
			t.Fatalf("graceStartHours names unseeded account %s", id)
		}
		entry.GraceStartAt = purgeUnusedClock.Add(-time.Duration(hours) * time.Hour)
		keys[id] = entry
	}
	keysRaw, errMarshal := json.MarshalIndent(keys, "", "  ")
	if errMarshal != nil {
		t.Fatalf("marshal keys: %v", errMarshal)
	}
	keysPath := filepath.Join(dir, "user-keys.json")
	if err := os.WriteFile(keysPath, keysRaw, 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}

	creds := map[string]userCredEntry{}
	for _, id := range fx.ownedCredentials {
		name := "antigravity-" + id + "@example.com.json"
		creds[name] = userCredEntry{
			Name:      name,
			Filename:  name,
			OwnerID:   id,
			OwnerName: "user" + id,
			CreatedAt: purgeUnusedClock.AddDate(0, 0, -30),
		}
	}
	credsRaw, errCreds := json.MarshalIndent(creds, "", "  ")
	if errCreds != nil {
		t.Fatalf("marshal creds: %v", errCreds)
	}
	credsPath := filepath.Join(dir, "user-creds.json")
	if err := os.WriteFile(credsPath, credsRaw, 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}

	// One redeemed registration code, so the "code" fact is reported for 1003.
	regsPath := filepath.Join(dir, "regcodes.json")
	regsRaw := `{"enabled":true,"codes":{"K7QX-3MTP-9ZDF":{"code":"K7QX-3MTP-9ZDF","used_by_id":"1003","used_by_name":"user1003"}}}`
	if err := os.WriteFile(regsPath, []byte(regsRaw), 0o600); err != nil {
		t.Fatalf("write regcodes: %v", err)
	}

	ledgerPath := filepath.Join(dir, "usage.jsonl")
	if fx.ledgerDirOverride != "" {
		ledgerPath = filepath.Join(dir, fx.ledgerDirOverride, "usage.jsonl")
		if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o700); err != nil {
			t.Fatalf("mkdir ledger dir: %v", err)
		}
	}
	if fx.emptyLedger {
		if err := os.WriteFile(ledgerPath, []byte("not json at all\n"), 0o600); err != nil {
			t.Fatalf("write empty ledger: %v", err)
		}
	} else {
		var buf bytes.Buffer
		for _, row := range fx.plainLedgerRows {
			buf.WriteString(row)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(ledgerPath, buf.Bytes(), 0o600); err != nil {
			t.Fatalf("write ledger: %v", err)
		}
	}

	gzPath := ledgerPath + ".bak.gz"
	if fx.gzLedgerRows != nil {
		var raw bytes.Buffer
		zw := gzip.NewWriter(&raw)
		for _, row := range fx.gzLedgerRows {
			if _, err := zw.Write([]byte(row + "\n")); err != nil {
				t.Fatalf("gzip write: %v", err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		if err := os.WriteFile(gzPath, raw.Bytes(), 0o600); err != nil {
			t.Fatalf("write gz ledger: %v", err)
		}
	} else if fx.corruptGZ {
		if err := os.WriteFile(gzPath, []byte("not a gzip stream"), 0o600); err != nil {
			t.Fatalf("write corrupt gz: %v", err)
		}
	}

	// Pool credential files: user-creds.json only holds ownership, so every
	// record needs its file in the auth dir for the liveness check to see it.
	authDir := filepath.Join(dir, "auths")
	authFilesBefore := map[string][]byte{}
	authFilesExist := map[string]bool{}
	if !fx.missingAuthDir {
		if err := os.MkdirAll(authDir, 0o700); err != nil {
			t.Fatalf("mkdir auth dir: %v", err)
		}
		for name, content := range fx.authFiles {
			path := filepath.Join(authDir, name)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatalf("write auth file %s: %v", name, err)
			}
			authFilesBefore[name] = []byte(content)
			authFilesExist[name] = true
		}
	} else {
		authDir = filepath.Join(dir, "absent-auths")
	}

	setTestEnv(t, envUserKeysFile, keysPath)
	setTestEnv(t, envUserCredsFile, credsPath)
	setTestEnv(t, envRegcodesFile, regsPath)
	setTestEnv(t, logging.UsageJSONLFileEnv, ledgerPath)
	setTestEnv(t, envRetentionFile, filepath.Join(dir, "retention.json"))

	keysBefore, errReadKeys := os.ReadFile(keysPath)
	if errReadKeys != nil {
		t.Fatalf("read keys: %v", errReadKeys)
	}
	credsBefore, errReadCreds := os.ReadFile(credsPath)
	if errReadCreds != nil {
		t.Fatalf("read creds: %v", errReadCreds)
	}
	return purgeUnusedFixtureState{
		keysPath:        keysPath,
		credsPath:       credsPath,
		retention:       filepath.Join(dir, "retention.json"),
		ledgerPath:      ledgerPath,
		authDir:         authDir,
		keysBefore:      keysBefore,
		credsBefore:     credsBefore,
		authFilesBefore: authFilesBefore,
		authFilesExist:  authFilesExist,
	}
}

// liveCredentialFile is the JSON of a credential the proxy still routes to.
func liveCredentialFile(email string) string {
	return fmt.Sprintf(`{"type":"antigravity","email":%q,"disabled":false,"refresh_token":"rt","access_token":"at"}`, email)
}

// deadCredentialFile is the JSON of a credential the proxy has auto-disabled.
func deadCredentialFile(email string) string {
	return fmt.Sprintf(`{"type":"antigravity","email":%q,"disabled":true,"note":"403 auto-disable"}`, email)
}

// credentialFileName is the pool file / user-creds.json record key for an account.
func credentialFileName(userID string) string {
	return "antigravity-" + userID + "@example.com.json"
}

// ledgerRow renders one usage row. Only api_key and ts matter to the sweep; the
// short discord field is present on purpose so a handler that (wrongly) joined on
// it instead of the raw key would fail these tests.
func ledgerRow(apiKey string, at time.Time, discord string) string {
	return fmt.Sprintf(`{"ts":%d,"api_key":%q,"discord":%q,"model":"gpt-5","failed":false}`, at.Unix(), apiKey, discord)
}

// sweepFixture is the shared world: 1001 used its key, 1002 registered long ago,
// never called and owns a DEAD credential (so it is swept and its file goes),
// 1003 predates the ledger coverage, 1004 is fresh and owns a live credential.
// usedRow builds the ledger rows of an account that called a model inside the
// current cycle. Retention is cycle-scoped, so a fresh row is what keeps the
// account; the old coverage row stays alongside it so the fixtures keep pinning
// the coverage start (which is what makes a pre-coverage account "unknown").
func usedRow(key string) []string {
	return []string{
		ledgerRow(key, time.Unix(purgeUnusedCoverageTS, 0), "1"),
		ledgerRow(key, purgeUnusedClock.Add(-2*time.Hour), "1"),
	}
}

func sweepFixture() purgeUnusedFixture {
	return purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960, "1003": -1, "1004": 12},
		ownedCredentials: []string{"1002", "1004"},
		authFiles: map[string]string{
			credentialFileName("1002"): deadCredentialFile("user1002"),
			credentialFileName("1004"): liveCredentialFile("user1004"),
		},
		plainLedgerRows: usedRow("sk-1001"),
	}
}

type sweepResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	DryRun bool   `json:"dry_run"`
	Purged []struct {
		UserID string `json:"user_id"`
	} `json:"purged"`
	Unknown []struct {
		UserID string `json:"user_id"`
	} `json:"unknown"`
	PurgedCnt     int            `json:"purged_count"`
	Kept          int            `json:"kept"`
	Coverage      string         `json:"coverage_start"`
	MinAge        int            `json:"min_age_hours"`
	CredRecords   int            `json:"credential_records_cleared"`
	CredFiles     []string       `json:"credential_files"`
	CredDeleted   int            `json:"credential_files_deleted"`
	CredMissing   int            `json:"credential_files_missing"`
	CredProtected int            `json:"credential_files_protected"`
	CredErr       string         `json:"credential_files_error"`
	RegSeats      int            `json:"regcode_seats_detached"`
	ReasonCounts  map[string]int `json:"reason_counts"`
	RetentionFile string         `json:"retention_file"`
	RetentionOK   bool           `json:"retention_written"`
	RetentionErr  string         `json:"retention_error"`
}

func purgeUnusedIDs(t *testing.T, items []struct {
	UserID string `json:"user_id"`
}) []string {
	t.Helper()
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.UserID)
	}
	return ids
}

// equalIDs compares two user id lists independent of order.
func equalIDs(got, want []string) bool {
	g, w := append([]string(nil), got...), append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	if len(g) != len(w) {
		return false
	}
	for i := range g {
		if g[i] != w[i] {
			return false
		}
	}
	return true
}

// newPurgeUnusedHandler wires a handler whose config holds one key per fixture
// account plus a rate limit for each, with the auth directory and manager the
// credential-file removal path needs.
func newPurgeUnusedHandler(t *testing.T, state purgeUnusedFixtureState) *Handler {
	t.Helper()
	h := &Handler{cfg: &config.Config{
		AuthDir: state.authDir,
		SDKConfig: config.SDKConfig{
			APIKeys:           []string{"sk-1001", "sk-1002", "sk-1003", "sk-1004"},
			AccountRateLimits: map[string]int{"1001": 3, "1002": 3, "1003": 3, "1004": 3},
		},
	}}
	h.configFilePath = writeTestConfigFile(t)
	// The panel's own auth-file delete path unloads the credential from this
	// manager and persists the removal through this store.
	h.authManager = coreauth.NewManager(nil, nil, nil)
	h.tokenStore = &memoryAuthStore{}
	return h
}

// credentialFilesForAccounts lists the pool file names owned by the given
// accounts, which is exactly what the dry run must report and a commit delete.
func credentialFilesForAccounts(ids ...string) []string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, credentialFileName(id))
	}
	sort.Strings(names)
	return names
}

// purgeUnusedAssertAuthFiles checks that the given credential files were removed
// and that every other seeded file is byte-identical.
func purgeUnusedAssertAuthFiles(t *testing.T, state purgeUnusedFixtureState, wantDeleted []string) {
	t.Helper()
	deleted := make(map[string]bool, len(wantDeleted))
	for _, name := range wantDeleted {
		deleted[name] = true
	}
	for name, before := range state.authFilesBefore {
		path := filepath.Join(state.authDir, name)
		after, err := os.ReadFile(path)
		if deleted[name] {
			if err == nil {
				t.Fatalf("credential file %s must have been removed, still present with %s", name, after)
			}
			continue
		}
		if err != nil {
			t.Fatalf("credential file %s must be untouched: %v", name, err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("credential file %s changed:\nbefore=%s\nafter=%s", name, before, after)
		}
	}
	for _, name := range wantDeleted {
		if !state.authFilesExist[name] {
			t.Fatalf("test asked to delete %s, which was never seeded", name)
		}
	}
}

func postPurgeUnused(t *testing.T, h *Handler, body string) (*httptest.ResponseRecorder, sweepResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/discord/purge-unused", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PostDiscordPurgeUnused(c)
	var resp sweepResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, rec.Body.String())
	}
	return rec, resp
}

// TestPurgeUnusedHandler covers the sweep end to end against a temporary ledger
// and a temporary user-keys.json.
func TestPurgeUnusedHandler(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	cases := []struct {
		name          string
		fixture       purgeUnusedFixture
		body          string
		wantStatus    int
		wantError     bool
		wantPurged    []string
		wantUnknwn    []string
		wantKept      int
		wantCreds     int
		wantCredFiles []string
		wantDeleted   int
		wantMissing   int
		wantCredErr   bool
		// wantFilesSurvive means the reported credential files must be byte-identical
		// afterwards (a failed removal), instead of being gone.
		wantFilesSurvive bool
		// noCommit means user-keys.json and user-creds.json must be byte-identical
		// afterwards, every credential file must survive and no key may be revoked.
		noCommit bool
	}{
		{
			name: "used key kept, old unused swept with its dead credential",
			// 1002 owns a DEAD credential, so the usage criterion sweeps it and
			// its pool file goes. 1004 owns a live one and is fresh anyway.
			fixture:       sweepFixture(),
			body:          `{}`,
			wantStatus:    http.StatusOK,
			wantPurged:    []string{"1002"},
			wantUnknwn:    []string{"1003"},
			wantKept:      3,
			wantCreds:     1, // 1002's ownership record is cleared
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   1,
		},
		{
			name:          "include_unknown sweeps the pre-coverage account",
			fixture:       sweepFixture(),
			body:          `{"include_unknown":true}`,
			wantStatus:    http.StatusOK,
			wantPurged:    []string{"1002", "1003"},
			wantUnknwn:    []string{"1003"},
			wantKept:      2,
			wantCreds:     1,
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   1,
		},
		{
			name: "min_age_hours zero sweeps a fresh account",
			fixture: purgeUnusedFixture{
				accounts:        map[string]int{"1001": 960, "1003": -1, "1004": 12},
				plainLedgerRows: usedRow("sk-1001"),
			},
			body:        `{"min_age_hours":0}`,
			wantStatus:  http.StatusOK,
			wantPurged:  []string{"1004"},
			wantUnknwn:  []string{"1003"},
			wantKept:    2,
			wantCreds:   0,
			wantDeleted: 0,
		},
		{
			name: "weekly grace window of 168 hours keeps everyone untouched",
			fixture: purgeUnusedFixture{
				// 1001 used its key; 1002 is 3 days old and 1003 is 6 days old, so
				// both are inside a 7-day window and not yet eligible.
				accounts:        map[string]int{"1001": 960, "1002": 72, "1003": 144},
				plainLedgerRows: usedRow("sk-1001"),
			},
			body:       `{"min_age_hours":168}`,
			wantStatus: http.StatusOK,
			wantPurged: []string{},
			wantUnknwn: []string{},
			wantKept:   3,
			wantCreds:  0,
			noCommit:   true,
		},
		{
			name: "compressed sibling ledger is read",
			fixture: purgeUnusedFixture{
				accounts: map[string]int{"1001": 960, "1002": 960, "1003": -1, "1004": 960},
				// sk-1004 appears only in the gzip sibling.
				plainLedgerRows: usedRow("sk-1001"),
				gzLedgerRows: []string{
					ledgerRow("sk-1004", time.Unix(purgeUnusedGZTS, 0), "4"),
					// Retention is cycle-scoped, so the sibling only retains 1004 if it
					// also carries a call from inside the current cycle.
					ledgerRow("sk-1004", purgeUnusedClock.Add(-3*time.Hour), "4"),
				},
			},
			body:        `{}`,
			wantStatus:  http.StatusOK,
			wantPurged:  []string{"1002"},
			wantUnknwn:  []string{"1003"},
			wantKept:    3,
			wantCreds:   0,
			wantDeleted: 0,
		},
		{
			name:          "dry run mutates nothing and writes no registry",
			fixture:       sweepFixture(),
			body:          `{"dry_run":true}`,
			wantStatus:    http.StatusOK,
			wantPurged:    []string{"1002"},
			wantUnknwn:    []string{"1003"},
			wantKept:      3,
			wantCreds:     0, // nothing cleared
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   0,
			noCommit:      true,
		},
		{
			name: "empty ledger refuses instead of sweeping everyone",
			fixture: purgeUnusedFixture{
				accounts:         map[string]int{"1001": 960, "1002": 960},
				ownedCredentials: []string{"1002"},
				authFiles:        map[string]string{credentialFileName("1002"): deadCredentialFile("user1002")},
				emptyLedger:      true,
			},
			body:       `{}`,
			wantStatus: http.StatusInternalServerError,
			wantError:  true,
			noCommit:   true,
		},
		{
			name: "missing ledger refuses instead of sweeping everyone",
			fixture: purgeUnusedFixture{
				accounts:          map[string]int{"1001": 960, "1002": 960},
				ledgerDirOverride: filepath.Join("absent", "logs"),
			},
			body:       `{}`,
			wantStatus: http.StatusInternalServerError,
			wantError:  true,
			noCommit:   true,
		},
		{
			name: "unreadable compressed sibling widens the unproven set",
			fixture: purgeUnusedFixture{
				accounts:        map[string]int{"1001": 960, "1002": 960},
				plainLedgerRows: usedRow("sk-1001"),
				corruptGZ:       true,
			},
			body:       `{}`,
			wantStatus: http.StatusOK,
			wantPurged: []string{},
			wantUnknwn: []string{"1002"},
			wantKept:   2,
			wantCreds:  0,
			noCommit:   true,
		},
		{
			name:       "malformed body does not sweep and is rejected",
			fixture:    sweepFixture(),
			body:       `{"dry_run":`,
			wantStatus: http.StatusBadRequest,
			wantError:  true,
			noCommit:   true,
		},
		{
			name: "already missing credential file is counted but not fatal",
			fixture: purgeUnusedFixture{
				accounts:         map[string]int{"1001": 960, "1002": 960},
				ownedCredentials: []string{"1002"},
				// No auth directory at all: the credential cannot be live, the
				// removal reports it as already gone, and the sweep still commits.
				missingAuthDir:  true,
				plainLedgerRows: usedRow("sk-1001"),
			},
			body:          `{}`,
			wantStatus:    http.StatusOK,
			wantPurged:    []string{"1002"},
			wantKept:      1,
			wantCreds:     1,
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   0,
			wantMissing:   1,
			// The file was never seeded, so there is nothing to compare on disk;
			// a missing file is not an error.
			wantFilesSurvive: true,
		},
		{
			name: "removal failure neither aborts the sweep nor blocks the revocation",
			fixture: purgeUnusedFixture{
				accounts:         map[string]int{"1001": 960, "1002": 960},
				ownedCredentials: []string{"1002"},
				authFiles:        map[string]string{credentialFileName("1002"): deadCredentialFile("user1002")},
				plainLedgerRows:  usedRow("sk-1001"),
				// The auth dir is made read-only below, so removal fails with a
				// permission error rather than "already gone".
				readOnlyAuthDir: true,
			},
			body:          `{}`,
			wantStatus:    http.StatusOK,
			wantPurged:    []string{"1002"},
			wantKept:      1,
			wantCreds:     1,
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   0,
			wantCredErr:   true,
			// The failed removal leaves the file in place.
			wantFilesSurvive: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.fixture.readOnlyAuthDir && runtime.GOOS == "windows" {
				t.Skip("directory write permissions are not enforced on Windows")
			}
			dir := t.TempDir()
			state := seedPurgeUnusedEnv(t, dir, tc.fixture)
			if tc.fixture.readOnlyAuthDir {
				if err := os.Chmod(state.authDir, 0o500); err != nil {
					t.Fatalf("chmod auth dir: %v", err)
				}
				defer func() {
					if err := os.Chmod(state.authDir, 0o700); err != nil {
						t.Logf("restore auth dir permissions: %v", err)
					}
				}()
			}
			h := newPurgeUnusedHandler(t, state)

			rec, resp := postPurgeUnused(t, h, tc.body)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantError {
				if resp.Error == "" {
					t.Fatalf("expected an error message, got %s", rec.Body.String())
				}
			} else {
				if resp.Error != "" {
					t.Fatalf("unexpected error: %s", resp.Error)
				}
				if got := purgeUnusedIDs(t, resp.Purged); !equalIDs(got, tc.wantPurged) {
					t.Fatalf("purged = %v, want %v", got, tc.wantPurged)
				}
				if got := purgeUnusedIDs(t, resp.Unknown); !equalIDs(got, tc.wantUnknwn) {
					t.Fatalf("unknown = %v, want %v", got, tc.wantUnknwn)
				}
				if resp.PurgedCnt != len(tc.wantPurged) {
					t.Fatalf("purged_count = %d, want %d", resp.PurgedCnt, len(tc.wantPurged))
				}
				if resp.Kept != tc.wantKept {
					t.Fatalf("kept = %d, want %d; body=%s", resp.Kept, tc.wantKept, rec.Body.String())
				}
				if resp.DryRun || tc.wantError {
					// A dry run (and a refused run) must not create or rewrite the
					// registry: it is strictly read-only. A committing run that had
					// nothing to purge still refreshes it.
					if resp.RetentionOK {
						t.Fatalf("a read-only run must not write the retention registry: body=%s", rec.Body.String())
					}
				} else if !resp.RetentionOK || resp.RetentionErr != "" {
					t.Fatalf("retention registry must be written: written=%t err=%s", resp.RetentionOK, resp.RetentionErr)
				}
				if resp.CredRecords != tc.wantCreds {
					t.Fatalf("credential_records_cleared = %d, want %d", resp.CredRecords, tc.wantCreds)
				}
				if resp.Coverage == "" {
					t.Fatal("coverage_start must be reported")
				}
				// credential_files is the audit list: exactly the files owned by
				// swept accounts, on both the dry-run and the commit path.
				if got := append([]string(nil), resp.CredFiles...); !equalIDs(got, tc.wantCredFiles) {
					t.Fatalf("credential_files = %v, want %v", got, tc.wantCredFiles)
				}
				if resp.CredDeleted != tc.wantDeleted {
					t.Fatalf("credential_files_deleted = %d, want %d; body=%s", resp.CredDeleted, tc.wantDeleted, rec.Body.String())
				}
				if resp.CredMissing != tc.wantMissing {
					t.Fatalf("credential_files_missing = %d, want %d", resp.CredMissing, tc.wantMissing)
				}
				if tc.wantCredErr && resp.CredErr == "" {
					t.Fatalf("expected a non-fatal credential_files_error, body=%s", rec.Body.String())
				}
				if !tc.wantCredErr && resp.CredErr != "" {
					t.Fatalf("unexpected credential_files_error: %s", resp.CredErr)
				}
				// A committing run also rewrote the registry; a dry run did not, and
				// the registry-content assertion only applies when one exists.
				if !resp.DryRun && !tc.wantError {
					purgeUnusedAssertRetention(t, state.retention, tc.wantPurged, tc.wantUnknwn)
				}
			}

			keysAfter, errKeys := os.ReadFile(state.keysPath)
			if errKeys != nil {
				t.Fatalf("read keys after: %v", errKeys)
			}
			credsAfter, errCreds := os.ReadFile(state.credsPath)
			if errCreds != nil {
				t.Fatalf("read creds after: %v", errCreds)
			}
			if tc.noCommit {
				if !bytes.Equal(state.keysBefore, keysAfter) {
					t.Fatalf("user-keys.json changed without a commit:\nbefore=%s\nafter=%s", state.keysBefore, keysAfter)
				}
				if !bytes.Equal(state.credsBefore, credsAfter) {
					t.Fatalf("user-creds.json changed without a commit:\nbefore=%s\nafter=%s", state.credsBefore, credsAfter)
				}
				if len(h.cfg.APIKeys) != 4 {
					t.Fatalf("api keys must be untouched, got %v", h.cfg.APIKeys)
				}
				// A dry run (or a refusal) must not touch a single credential file.
				purgeUnusedAssertAuthFiles(t, state, nil)
				if !tc.wantError && len(resp.CredFiles) > 0 {
					// The names are still reported so the operator can audit them.
					for _, name := range resp.CredFiles {
						if !state.authFilesExist[name] {
							t.Fatalf("dry run reported %s, which does not exist", name)
						}
					}
				}
				return
			}
			if tc.wantFilesSurvive {
				purgeUnusedAssertAuthFiles(t, state, nil)
			} else if !tc.wantCredErr {
				purgeUnusedAssertAuthFiles(t, state, tc.wantCredFiles)
			}
			for _, id := range tc.wantPurged {
				if bytes.Contains(keysAfter, []byte(`"`+id+`"`)) {
					t.Fatalf("swept account %s still present in user-keys.json: %s", id, keysAfter)
				}
				if !bytes.Contains(state.credsBefore, []byte(credentialFileName(id))) {
					continue
				}
				// The swept account owned credentials: the ownership record is
				// cleared, exactly like the legacy sweep.
				if bytes.Contains(credsAfter, []byte(credentialFileName(id))) {
					t.Fatalf("credential ownership record of swept account %s must be cleared: %s", id, credsAfter)
				}
			}
			for _, id := range tc.wantUnknwn {
				swept := false
				for _, pid := range tc.wantPurged {
					if pid == id {
						swept = true
					}
				}
				if swept {
					// include_unknown swept it: the entry must be gone too, and it
					// is still reported in the unknown list.
					if bytes.Contains(keysAfter, []byte(`"`+id+`"`)) {
						t.Fatalf("unknown-swept account %s must be removed from user-keys.json: %s", id, keysAfter)
					}
					continue
				}
				if !bytes.Contains(keysAfter, []byte(`"`+id+`"`)) {
					t.Fatalf("unknown account %s must stay in user-keys.json: %s", id, keysAfter)
				}
			}
		})
	}
}

// TestPurgeUnusedCredentialLiveness pins the live-credential retention rule: the
// credential state in the auth directory, not the ownership record, decides
// whether an account that never called a model survives - and a dead credential
// does not protect its owner or its file.
func TestPurgeUnusedCredentialLiveness(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	cases := []struct {
		name          string
		authFiles     map[string]string
		wantPurged    []string
		wantKept      int
		wantCredFiles []string
		wantDeleted   int
		wantProtected int
	}{
		{
			name: "live credential retains its owner and its file",
			authFiles: map[string]string{
				credentialFileName("1002"): liveCredentialFile("user1002"),
			},
			wantPurged:    []string{},
			wantKept:      2,
			wantCredFiles: []string{},
			wantDeleted:   0,
			wantProtected: 1,
		},
		{
			name: "disabled credential retains nothing",
			authFiles: map[string]string{
				credentialFileName("1002"): deadCredentialFile("user1002"),
			},
			wantPurged:    []string{"1002"},
			wantKept:      1,
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   1,
		},
		{
			name: "terminal error status is not live",
			authFiles: map[string]string{
				credentialFileName("1002"): `{"type":"antigravity","disabled":false,"status":"error","error":"invalid_grant"}`,
			},
			wantPurged:    []string{"1002"},
			wantKept:      1,
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   1,
		},
		{
			name:          "missing credential file is not live",
			authFiles:     map[string]string{},
			wantPurged:    []string{"1002"},
			wantKept:      1,
			wantCredFiles: credentialFilesForAccounts("1002"),
			wantDeleted:   0,
		},
		{
			name: "unparsable credential file withholds the sweep",
			authFiles: map[string]string{
				credentialFileName("1002"): `{not json`,
			},
			wantPurged:    []string{},
			wantKept:      2,
			wantCredFiles: []string{},
			wantProtected: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
				accounts:         map[string]int{"1001": 960, "1002": 960},
				ownedCredentials: []string{"1002"},
				authFiles:        tc.authFiles,
				plainLedgerRows:  usedRow("sk-1001"),
			})
			h := newPurgeUnusedHandler(t, state)

			_, resp := postPurgeUnused(t, h, `{}`)

			if got := purgeUnusedIDs(t, resp.Purged); !equalIDs(got, tc.wantPurged) {
				t.Fatalf("purged = %v, want %v; body=%s", got, tc.wantPurged, resp.CredErr)
			}
			if resp.Kept != tc.wantKept {
				t.Fatalf("kept = %d, want %d", resp.Kept, tc.wantKept)
			}
			if got := append([]string(nil), resp.CredFiles...); !equalIDs(got, tc.wantCredFiles) {
				t.Fatalf("credential_files = %v, want %v", got, tc.wantCredFiles)
			}
			// The file is only physically deleted when the fixture seeded it; a
			// sweepable account without a file reports it as already missing.
			wantMissing := 0
			if len(tc.wantCredFiles) > 0 && !state.authFilesExist[tc.wantCredFiles[0]] {
				wantMissing = 1
			}
			if resp.CredDeleted != tc.wantDeleted {
				t.Fatalf("credential_files_deleted = %d, want %d", resp.CredDeleted, tc.wantDeleted)
			}
			if resp.CredMissing != wantMissing {
				t.Fatalf("credential_files_missing = %d, want %d", resp.CredMissing, wantMissing)
			}
			if resp.CredProtected != tc.wantProtected {
				t.Fatalf("credential_files_protected = %d, want %d", resp.CredProtected, tc.wantProtected)
			}
			if wantMissing > 0 {
				purgeUnusedAssertAuthFiles(t, state, nil)
			} else {
				purgeUnusedAssertAuthFiles(t, state, tc.wantCredFiles)
			}
			purgeUnusedAssertRetention(t, state.retention, tc.wantPurged, nil)

			// The per-account verdict the portal renders must agree.
			doc := purgeUnusedReadRetention(t, state.retention)
			account, okEntry := doc.Accounts["1002"]
			if !okEntry {
				t.Fatalf("account 1002 missing from the retention registry: %+v", doc.Accounts)
			}
			wantReason := retentionReasonCredentialLive
			wantRetained := true
			if len(tc.wantPurged) > 0 {
				wantReason = retentionReasonUnused
				wantRetained = false
			}
			if account.Reason != wantReason || account.Retained != wantRetained {
				t.Fatalf("account 1002 = %s/%t, want %s/%t", account.Reason, account.Retained, wantReason, wantRetained)
			}
			if account.OwnsCredentials != true {
				t.Fatal("account 1002 owns a credential record and must report it")
			}
			if wantRetained && account.LiveCredentials != 1 {
				t.Fatalf("live_credentials = %d, want 1", account.LiveCredentials)
			}
		})
	}
}

// TestPurgeUnusedOneLiveOneDeadCredentialIsRetained covers the mixed case: one
// live credential is enough to retain the owner, and then NONE of its files may
// be removed - the dead one included, because removal only ever follows a sweep.
func TestPurgeUnusedOneLiveOneDeadCredentialIsRetained(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960},
		ownedCredentials: []string{"1002"},
		authFiles: map[string]string{
			credentialFileName("1002"):                    liveCredentialFile("user1002"),
			"antigravity-1002-secondary@example.com.json": deadCredentialFile("user1002-secondary"),
			"antigravity-1001-untouched@example.com.json": deadCredentialFile("user1001-untouched"),
		},
		plainLedgerRows: usedRow("sk-1001"),
	})
	// The second record belongs to 1002 as well, and the third to a kept account.
	creds := map[string]userCredEntry{
		credentialFileName("1002"):                    {Name: credentialFileName("1002"), Filename: credentialFileName("1002"), OwnerID: "1002"},
		"antigravity-1002-secondary@example.com.json": {Name: "antigravity-1002-secondary@example.com.json", Filename: "antigravity-1002-secondary@example.com.json", OwnerID: "1002"},
		"antigravity-1001-untouched@example.com.json": {Name: "antigravity-1001-untouched@example.com.json", Filename: "antigravity-1001-untouched@example.com.json", OwnerID: "1001"},
	}
	raw, errMarshal := json.MarshalIndent(creds, "", "  ")
	if errMarshal != nil {
		t.Fatalf("marshal creds: %v", errMarshal)
	}
	if err := os.WriteFile(state.credsPath, raw, 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{}`)

	if got := purgeUnusedIDs(t, resp.Purged); len(got) != 0 {
		t.Fatalf("purged = %v, want none: a live credential retains its owner", got)
	}
	if len(resp.CredFiles) != 0 {
		t.Fatalf("credential_files = %v, want none", resp.CredFiles)
	}
	if resp.CredDeleted != 0 || resp.CredProtected != 1 {
		t.Fatalf("deleted=%d protected=%d, want 0 and 1", resp.CredDeleted, resp.CredProtected)
	}
	// Not one file may be touched, dead ones included.
	purgeUnusedAssertAuthFiles(t, state, nil)
}

// cycleWatermarkCreds rewrites user-creds.json so the given credential record
// carries a liveness watermark, exactly as the portal writes it.
func cycleWatermarkCreds(t *testing.T, state purgeUnusedFixtureState, name string, activeAt time.Time, liveness string) {
	t.Helper()
	raw, errRead := os.ReadFile(state.credsPath)
	if errRead != nil {
		t.Fatalf("read creds: %v", errRead)
	}
	creds := map[string]userCredEntry{}
	if err := json.Unmarshal(raw, &creds); err != nil {
		t.Fatalf("unmarshal creds: %v", err)
	}
	rec, ok := creds[name]
	if !ok {
		t.Fatalf("credential %s is not recorded in user-creds.json", name)
	}
	rec.Liveness = liveness
	rec.CheckedAt = activeAt
	rec.LivenessActiveAt = activeAt
	creds[name] = rec
	out, errMarshal := json.MarshalIndent(creds, "", "  ")
	if errMarshal != nil {
		t.Fatalf("marshal creds: %v", errMarshal)
	}
	if err := os.WriteFile(state.credsPath, out, 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
}

// readCycleRegistry parses the retention registry the sweep just wrote.
func readCycleRegistry(t *testing.T, state purgeUnusedFixtureState) retentionDocument {
	t.Helper()
	raw, errRead := os.ReadFile(state.retention)
	if errRead != nil {
		t.Fatalf("read retention registry: %v", errRead)
	}
	var doc retentionDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal retention registry: %v", err)
	}
	return doc
}

// The retention cycle is seven days long, and the account is decided once per
// cycle: a credential that was observed live earlier in the cycle keeps the
// account for the rest of the cycle even though it has already stopped working
// by the time this cycle's sweep runs. The watermark is what carries that fact,
// because the credential's own current state no longer can.
func TestPurgeUnusedCredentialLiveEarlierInCycleIsRetained(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960},
		ownedCredentials: []string{"1002"},
		// The file is dead NOW: only the cycle watermark can retain the account.
		authFiles:       map[string]string{credentialFileName("1002"): deadCredentialFile("user1002")},
		plainLedgerRows: usedRow("sk-1001"),
	})
	cycleWatermarkCreds(t, state, credentialFileName("1002"), purgeUnusedClock.AddDate(0, 0, -3), "failed")
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{}`)

	if got := purgeUnusedIDs(t, resp.Purged); len(got) != 0 {
		t.Fatalf("purged = %v, want none: a credential live earlier in the cycle retains its owner", got)
	}
	if resp.CredDeleted != 0 || resp.CredProtected != 1 {
		t.Fatalf("deleted=%d protected=%d, want 0 and 1", resp.CredDeleted, resp.CredProtected)
	}
	purgeUnusedAssertAuthFiles(t, state, nil)

	account, ok := readCycleRegistry(t, state).Accounts["1002"]
	if !ok {
		t.Fatalf("account 1002 is missing from the retention registry")
	}
	if account.Reason != retentionReasonCredentialLive || account.Swept {
		t.Fatalf("1002 recorded as reason=%q swept=%v, want a retained credential_live verdict", account.Reason, account.Swept)
	}
	if account.CycleLiveCredentials != 1 || account.LiveCredentials != 0 {
		t.Fatalf("1002 cycle_live=%d live_now=%d, want 1 and 0", account.CycleLiveCredentials, account.LiveCredentials)
	}
}

// The next cycle re-decides on its own evidence: a credential whose liveness
// watermark predates the current cycle keeps nothing, so an account that neither
// called a model nor supplied a working credential this cycle is swept, and its
// credential file goes with it.
func TestPurgeUnusedCredentialLiveOnlyInEarlierCycleIsSwept(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960},
		ownedCredentials: []string{"1002"},
		authFiles:        map[string]string{credentialFileName("1002"): deadCredentialFile("user1002")},
		plainLedgerRows:  usedRow("sk-1001"),
	})
	cycleWatermarkCreds(t, state, credentialFileName("1002"), purgeUnusedClock.AddDate(0, 0, -10), "active")
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{}`)

	if got := purgeUnusedIDs(t, resp.Purged); len(got) != 1 || got[0] != "1002" {
		t.Fatalf("purged = %v, want only 1002", got)
	}
	if resp.CredDeleted != 1 {
		t.Fatalf("credential_files_deleted = %d, want 1", resp.CredDeleted)
	}
	purgeUnusedAssertAuthFiles(t, state, []string{credentialFileName("1002")})

	account := readCycleRegistry(t, state).Accounts["1002"]
	if account.Reason != retentionReasonUnused || !account.Swept {
		t.Fatalf("1002 recorded as reason=%q swept=%v, want an unused sweep", account.Reason, account.Swept)
	}
}

// A model call retains the account for the cycle it happened in, and no longer:
// an account whose last call predates the current cycle has to qualify again
// (another call, or a usable credential), so it is swept with its key.
func TestPurgeUnusedCallOutsideCycleNoLongerRetains(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts: map[string]int{"1001": 960, "1002": 960},
		// 1002 called a model, but ten days ago: outside this cycle.
		plainLedgerRows: append(usedRow("sk-1001"),
			ledgerRow("sk-1002", purgeUnusedClock.AddDate(0, 0, -10), "2")),
	})
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{}`)

	if got := purgeUnusedIDs(t, resp.Purged); len(got) != 1 || got[0] != "1002" {
		t.Fatalf("purged = %v, want only 1002: a call from an earlier cycle keeps nothing", got)
	}
	account := readCycleRegistry(t, state).Accounts["1002"]
	if account.Reason != retentionReasonUnused || !account.Swept {
		t.Fatalf("1002 recorded as reason=%q swept=%v, want an unused sweep", account.Reason, account.Swept)
	}
}

// A swept account comes back as a newcomer: its registration-code redemption is
// detached so the gateway no longer sees it as a converted member. The seat stays
// consumed, so the same person cannot re-enter the code they redeemed before.
func TestPurgeUnusedDetachesRegistrationCodeSeats(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:        map[string]int{"1001": 960, "1002": 960},
		plainLedgerRows: usedRow("sk-1001"),
	})
	// 1002 registered with a code: one modern multi-seat redemption and one legacy
	// single-use record, so both shapes are exercised.
	regsPath := filepath.Join(dir, "regcodes.json")
	regs := `{"enabled":true,"codes":{` +
		`"AAAABBBBCCCC":{"code":"AAAA-BBBB-CCCC","max_uses":5,"uses":[{"used_by_id":"1002","used_by_name":"user1002"}]},` +
		`"DDDDEEEEFFFF":{"code":"DDDD-EEEE-FFFF","used_by_id":"1002","used_by_name":"user1002"}}}`
	if err := os.WriteFile(regsPath, []byte(regs), 0o600); err != nil {
		t.Fatalf("write regcodes: %v", err)
	}
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{}`)

	if got := purgeUnusedIDs(t, resp.Purged); len(got) != 1 || got[0] != "1002" {
		t.Fatalf("purged = %v, want only 1002", got)
	}
	if resp.RegSeats != 2 {
		t.Fatalf("regcode_seats_detached = %d, want 2", resp.RegSeats)
	}

	after, errRead := readRegcodes()
	if errRead != nil {
		t.Fatalf("read regcodes: %v", errRead)
	}
	if redeemed := redeemedUserIDs(after); redeemed["1002"] {
		t.Fatalf("1002 still reads as a converted member after being swept")
	}
	multi := after.Codes["AAAABBBBCCCC"]
	if len(multi.Uses) != 1 || multi.Uses[0].UsedByID != purgeUnusedSeatDetachedID {
		t.Fatalf("multi-seat redemption = %+v, want the seat kept but detached", multi.Uses)
	}
	if used := regcodeUsedCountData(&multi); used != 1 {
		t.Fatalf("seat count = %d, want the seat to stay consumed", used)
	}
	// The store normalizes the legacy single-use field into the uses list, so the
	// detached seat is asserted there.
	legacy := after.Codes["DDDDEEEEFFFF"]
	if len(legacy.Uses) != 1 || legacy.Uses[0].UsedByID != purgeUnusedSeatDetachedID {
		t.Fatalf("legacy redemption = %+v, want the seat kept but detached", legacy.Uses)
	}
	if used := regcodeUsedCountData(&legacy); used != 1 {
		t.Fatalf("legacy seat count = %d, want the seat to stay consumed", used)
	}
}

// TestPurgeUnusedGraceWindowIsPerAccount pins the operator's per-account clock:
// two accounts registered on different days become eligible on different dates,
// so the same request sweeps one and keeps the other.
func TestPurgeUnusedGraceWindowIsPerAccount(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	// 1002 registered 3 days before the clock, 1003 registered 9 days before it.
	// With a 7-day window only 1003 is old enough on this run.
	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 72, "1003": 216},
		ownedCredentials: []string{"1003"},
		authFiles:        map[string]string{credentialFileName("1003"): deadCredentialFile("user1003")},
		plainLedgerRows:  usedRow("sk-1001"),
	})
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{"min_age_hours":168}`)

	if got := purgeUnusedIDs(t, resp.Purged); !equalIDs(got, []string{"1003"}) {
		t.Fatalf("purged = %v, want [1003]: only the 9-day-old account is past its own window", got)
	}
	doc := purgeUnusedReadRetention(t, state.retention)
	young, okYoung := doc.Accounts["1002"]
	if !okYoung {
		t.Fatal("account 1002 missing from the registry")
	}
	if young.Reason != retentionReasonNew || !young.Retained {
		t.Fatalf("1002 = %s/%t, want new/true", young.Reason, young.Retained)
	}
	wantGrace := purgeUnusedClock.Add(-72 * time.Hour).Add(168 * time.Hour).Format(time.RFC3339)
	if young.GraceUntil != wantGrace {
		t.Fatalf("1002 grace_until = %s, want %s", young.GraceUntil, wantGrace)
	}
	// The young account's own window ends 4 days from now, the old one's ended
	// 2 days ago: their eligibility dates differ.
	if !purgeUnusedClock.Add(-72 * time.Hour).Add(168 * time.Hour).After(purgeUnusedClock) {
		t.Fatal("fixture must place the young account inside its window")
	}
	if !purgeUnusedClock.Add(-216 * time.Hour).Add(168 * time.Hour).Before(purgeUnusedClock) {
		t.Fatal("fixture must place the old account past its window")
	}
	old, okOld := doc.Accounts["1003"]
	if !okOld {
		t.Fatal("account 1003 missing from the registry")
	}
	if old.Swept != true || old.Reason != retentionReasonUnused {
		t.Fatalf("1003 = %s/swept=%t, want unused/true", old.Reason, old.Swept)
	}
}

// TestPurgeUnusedDryRunListsFilesWithoutMutating asserts the audit contract: a
// dry run names exactly the files a commit would delete and still changes
// nothing on disk.
func TestPurgeUnusedDryRunListsFilesWithoutMutating(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, sweepFixture())
	h := newPurgeUnusedHandler(t, state)

	_, resp := postPurgeUnused(t, h, `{"dry_run":true}`)

	if !resp.DryRun {
		t.Fatal("dry_run must be reported")
	}
	if got := append([]string(nil), resp.CredFiles...); !equalIDs(got, credentialFilesForAccounts("1002")) {
		t.Fatalf("credential_files = %v, want [%s]", got, credentialFileName("1002"))
	}
	if resp.CredDeleted != 0 || resp.CredMissing != 0 {
		t.Fatalf("a dry run must delete nothing: deleted=%d missing=%d", resp.CredDeleted, resp.CredMissing)
	}
	// Every seeded file, plus user-keys.json and user-creds.json, byte-identical.
	purgeUnusedAssertAuthFiles(t, state, nil)
	keysAfter, errKeys := os.ReadFile(state.keysPath)
	if errKeys != nil {
		t.Fatalf("read keys: %v", errKeys)
	}
	if !bytes.Equal(state.keysBefore, keysAfter) {
		t.Fatal("a dry run must not rewrite user-keys.json")
	}
	credsAfter, errCreds := os.ReadFile(state.credsPath)
	if errCreds != nil {
		t.Fatalf("read creds: %v", errCreds)
	}
	if !bytes.Equal(state.credsBefore, credsAfter) {
		t.Fatal("a dry run must not rewrite user-creds.json")
	}
	if len(h.cfg.APIKeys) != 4 {
		t.Fatalf("a dry run must not revoke keys, got %v", h.cfg.APIKeys)
	}
	// A live credential owned by a kept account is reported as protected.
	if resp.CredProtected != 0 {
		t.Fatalf("credential_files_protected = %d, want 0 (1004 is retained as new, not by liveness)", resp.CredProtected)
	}
	// The classification is still reported in the response, but the registry file
	// is NOT written: a dry run is read-only.
	if resp.ReasonCounts[retentionReasonUnused] != 1 || resp.ReasonCounts[retentionReasonUsed] != 1 || resp.ReasonCounts[retentionReasonUnknown] != 1 || resp.ReasonCounts[retentionReasonNew] != 1 {
		t.Fatalf("unexpected reason buckets: %v", resp.ReasonCounts)
	}
	if resp.RetentionFile != state.retention {
		t.Fatalf("retention_file = %s, want the intended path %s", resp.RetentionFile, state.retention)
	}
	if resp.RetentionOK {
		t.Fatal("a dry run must not report the retention registry as written")
	}
	if _, err := os.Stat(state.retention); !os.IsNotExist(err) {
		t.Fatalf("a dry run must not create a retention registry: %v", err)
	}
}

// TestPurgeUnusedDisablesCredentialDeleteWhenManagerMissing asserts the guard on
// the removal helper: with no auth manager to unload from, the file is left
// alone and the failure is reported instead of silently deleting it.
func TestPurgeUnusedDisablesCredentialDeleteWhenManagerMissing(t *testing.T) {
	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960},
		ownedCredentials: []string{"1002"},
		authFiles:        map[string]string{credentialFileName("1002"): deadCredentialFile("user1002")},
		plainLedgerRows:  usedRow("sk-1001"),
	})
	h := newPurgeUnusedHandler(t, state)
	h.authManager = nil

	deleted, missing, failures := h.deleteSweptCredentialFiles(context.Background(), []sweptCredentialRef{{name: credentialFileName("1002"), id: "1002"}})

	if deleted != 0 || missing != 0 {
		t.Fatalf("deleted=%d missing=%d, want 0 and 0", deleted, missing)
	}
	if len(failures) != 1 {
		t.Fatalf("failures = %v, want exactly one", failures)
	}
	purgeUnusedAssertAuthFiles(t, state, nil)
}

// TestPurgeUnusedRefusesUnsafeCredentialName asserts that a traversal-shaped
// record cannot make the sweep delete a file outside the pool.
func TestPurgeUnusedRefusesUnsafeCredentialName(t *testing.T) {
	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:        map[string]int{"1001": 960},
		plainLedgerRows: usedRow("sk-1001"),
	})
	h := newPurgeUnusedHandler(t, state)

	outside := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(outside, []byte(`{"keep":true}`), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	deleted, missing, failures := h.deleteSweptCredentialFiles(context.Background(), []sweptCredentialRef{{name: "../outside.json", id: "1002"}})

	if deleted != 0 || missing != 0 || len(failures) != 1 {
		t.Fatalf("deleted=%d missing=%d failures=%v, want 0/0/one", deleted, missing, failures)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("the file outside the pool must survive: %v", err)
	}
}

// TestPurgeUnusedAuthFileLiveness unit-tests the file-level liveness read.
func TestPurgeUnusedAuthFileLiveness(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{name: "plain credential is live", data: liveCredentialFile("a@b.c"), want: true},
		{name: "disabled true is not live", data: deadCredentialFile("a@b.c"), want: false},
		{name: "disabled string true is not live", data: `{"disabled":"true"}`, want: false},
		{name: "metadata disabled is not live", data: `{"metadata":{"disabled":true}}`, want: false},
		{name: "error status is not live", data: `{"status":"error"}`, want: false},
		{name: "disabled status is not live", data: `{"status":"Disabled"}`, want: false},
		{name: "active status is live", data: `{"status":"active","disabled":false}`, want: true},
		{name: "empty file withholds the sweep", data: "  \n", want: true},
		{name: "unparsable file withholds the sweep", data: `{oops`, want: true},
		{name: "disabled false is live", data: `{"disabled":false}`, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authFileLooksLive([]byte(tc.data)); got != tc.want {
				t.Fatalf("authFileLooksLive(%s) = %t, want %t", tc.data, got, tc.want)
			}
		})
	}
}

// TestPurgeUnusedRefusesEmptyLedgerKeepsSweepableAccounts asserts the sanity
// guard directly on the case it protects: an old, credential-owning,
// never-calling account that would otherwise be revoked.
func TestPurgeUnusedRefusesEmptyLedgerKeepsSweepableAccounts(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960},
		ownedCredentials: []string{"1002"},
		emptyLedger:      true,
	})
	h := newPurgeUnusedHandler(t, state)

	rec, resp := postPurgeUnused(t, h, `{"include_unknown":true}`)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
	if resp.Error == "" {
		t.Fatalf("expected a refusal message, got %s", rec.Body.String())
	}
	keysAfter, errKeys := os.ReadFile(state.keysPath)
	if errKeys != nil {
		t.Fatalf("read keys: %v", errKeys)
	}
	if !bytes.Equal(state.keysBefore, keysAfter) {
		t.Fatalf("no account may be revoked on a refused run:\nbefore=%s\nafter=%s", state.keysBefore, keysAfter)
	}
	credsAfter, errCreds := os.ReadFile(state.credsPath)
	if errCreds != nil {
		t.Fatalf("read creds: %v", errCreds)
	}
	if !bytes.Equal(state.credsBefore, credsAfter) {
		t.Fatalf("no credential record may be cleared on a refused run")
	}
	if len(h.cfg.APIKeys) != 4 {
		t.Fatalf("no key may be revoked on a refused run, got %v", h.cfg.APIKeys)
	}
	if _, err := os.Stat(state.retention); !os.IsNotExist(err) {
		t.Fatalf("a refused run must not write a retention registry: %v", err)
	}
}

// TestPurgeUnusedRetentionDocument checks the registry content the portal reads:
// the reasons, the grace deadline of a "new" account and the informational
// ownership facts.
func TestPurgeUnusedRetentionDocument(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	fx := sweepFixture()
	fx.ownedCredentials = []string{"1002", "1004"}
	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, fx)
	h := newPurgeUnusedHandler(t, state)

	rec, resp := postPurgeUnused(t, h, `{"min_age_hours":168}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if resp.RetentionFile != state.retention {
		t.Fatalf("retention_file = %s, want %s", resp.RetentionFile, state.retention)
	}

	doc := purgeUnusedReadRetention(t, state.retention)
	if doc.MinAgeHours != 168 {
		t.Fatalf("min_age_hours = %d, want 168", doc.MinAgeHours)
	}
	if doc.GeneratedAt != purgeUnusedClock.Format(time.RFC3339) {
		t.Fatalf("generated_at = %s, want %s", doc.GeneratedAt, purgeUnusedClock.Format(time.RFC3339))
	}
	// The weekly job: next sweep is generated_at + 7 days.
	wantNext := purgeUnusedClock.Add(7 * 24 * time.Hour).Format(time.RFC3339)
	if doc.NextSweepAt != wantNext {
		t.Fatalf("next_sweep_at = %s, want %s", doc.NextSweepAt, wantNext)
	}
	if doc.CoverageStart != time.Unix(purgeUnusedCoverageTS, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("coverage_start = %s", doc.CoverageStart)
	}

	// With a 168h window every account is either used, unknown or new: 1002 is
	// 40 days old, so it is eligible and would be swept.
	wantReasons := map[string]string{
		"1001": retentionReasonUsed,
		"1002": retentionReasonUnused,
		"1003": retentionReasonUnknown,
		"1004": retentionReasonNew,
	}
	for id, reason := range wantReasons {
		acc, ok := doc.Accounts[id]
		if !ok {
			t.Fatalf("account %s missing from the registry: %+v", id, doc.Accounts)
		}
		if acc.Reason != reason {
			t.Fatalf("account %s reason = %s, want %s", id, acc.Reason, reason)
		}
		if want := reason != retentionReasonUnused; acc.Retained != want {
			t.Fatalf("account %s retained = %t, want %t", id, acc.Retained, want)
		}
		if want := reason == retentionReasonUnused; acc.Swept != want {
			t.Fatalf("account %s swept = %t, want %t", id, acc.Swept, want)
		}
		if acc.DecidedAt != purgeUnusedClock.Format(time.RFC3339) {
			t.Fatalf("account %s decided_at = %s", id, acc.DecidedAt)
		}
	}

	// A "new" account carries the instant it becomes eligible: created_at plus
	// the grace window. The fixture registers 1004 twelve hours before "now".
	grace := doc.Accounts["1004"].GraceUntil
	wantGrace := purgeUnusedClock.Add(-12 * time.Hour).Add(168 * time.Hour).Format(time.RFC3339)
	if grace != wantGrace {
		t.Fatalf("grace_until = %s, want %s", grace, wantGrace)
	}
	if !purgeUnusedClock.Before(purgeUnusedMustParse(t, grace)) {
		t.Fatalf("grace_until %s must be in the future at decision time %s", grace, purgeUnusedClock.Format(time.RFC3339))
	}
	if doc.Accounts["1001"].GraceUntil != "" {
		t.Fatalf("a used account must not carry a grace deadline: %q", doc.Accounts["1001"].GraceUntil)
	}

	// Informational facts: credential ownership and code redemption are reported
	// but do not retain an account (1002 owns credentials and is still unused).
	if !doc.Accounts["1002"].OwnsCredentials {
		t.Fatal("1002 must be reported as owning credentials")
	}
	if doc.Accounts["1001"].OwnsCredentials {
		t.Fatal("1001 owns no credential record")
	}
	if !doc.Accounts["1003"].RedeemedCode {
		t.Fatal("1003 redeemed a registration code")
	}
	if doc.Accounts["1001"].RedeemedCode {
		t.Fatal("1001 redeemed no code")
	}
}

type retentionDoc struct {
	GeneratedAt    string         `json:"generated_at"`
	CoverageStart  string         `json:"coverage_start"`
	MinAgeHours    int            `json:"min_age_hours"`
	IncludeUnknown bool           `json:"include_unknown"`
	NextSweepAt    string         `json:"next_sweep_at"`
	ReasonCounts   map[string]int `json:"reason_counts"`
	Accounts       map[string]struct {
		Retained        bool   `json:"retained"`
		Reason          string `json:"reason"`
		Swept           bool   `json:"swept"`
		GraceUntil      string `json:"grace_until"`
		GraceStartAt    string `json:"grace_start_at"`
		DecidedAt       string `json:"decided_at"`
		OwnsCredentials bool   `json:"owns_credentials"`
		RedeemedCode    bool   `json:"redeemed_code"`
		LiveCredentials int    `json:"live_credentials"`
	} `json:"accounts"`
}

func purgeUnusedReadRetention(t *testing.T, path string) retentionDoc {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read retention registry: %v", err)
	}
	var doc retentionDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode retention registry: %v; raw=%s", err, raw)
	}
	return doc
}

// purgeUnusedMustParse parses an RFC3339 timestamp produced by the handler.
func purgeUnusedMustParse(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return parsed
}

func purgeUnusedAssertRetention(t *testing.T, path string, wantPurged, wantUnknown []string) {
	t.Helper()
	doc := purgeUnusedReadRetention(t, path)
	if len(doc.Accounts) == 0 {
		t.Fatal("retention registry must list every registered account")
	}
	unknownSet := make(map[string]bool, len(wantUnknown))
	for _, id := range wantUnknown {
		unknownSet[id] = true
	}
	for _, id := range wantPurged {
		acc := doc.Accounts[id]
		if acc.Retained || !acc.Swept {
			t.Fatalf("swept account %s registry entry = %+v", id, acc)
		}
		// A swept account that predates ledger coverage keeps reason "unknown";
		// every other swept account is "unused".
		wantReason := retentionReasonUnused
		if unknownSet[id] {
			wantReason = retentionReasonUnknown
		}
		if acc.Reason != wantReason {
			t.Fatalf("swept account %s reason = %s, want %s", id, acc.Reason, wantReason)
		}
	}
	for _, id := range wantUnknown {
		acc := doc.Accounts[id]
		if acc.Reason != retentionReasonUnknown {
			t.Fatalf("unknown account %s reason = %s", id, acc.Reason)
		}
	}
}

// TestGetDiscordRetention covers the panel endpoint: missing before the first
// run, then the document written by the last run.
func TestGetDiscordRetention(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, sweepFixture())

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/discord/retention", nil)
	(&Handler{cfg: &config.Config{}}).GetDiscordRetention(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var missing struct {
		Missing  bool           `json:"missing"`
		Path     string         `json:"path"`
		Accounts map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &missing); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !missing.Missing {
		t.Fatalf("an unwritten registry must report missing=true: %s", rec.Body.String())
	}
	if missing.Path != state.retention {
		t.Fatalf("path = %s, want %s", missing.Path, state.retention)
	}

	// A dry run leaves the registry untouched, so it stays missing until a real
	// sweep commits.
	h := newPurgeUnusedHandler(t, state)
	if recPost, resp := postPurgeUnused(t, h, `{"dry_run":true}`); recPost.Code != http.StatusOK {
		t.Fatalf("dry run status = %d; body=%s", recPost.Code, recPost.Body.String())
	} else if resp.RetentionOK {
		t.Fatalf("dry run must not write the registry: %s", recPost.Body.String())
	}

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/discord/retention", nil)
	(&Handler{cfg: &config.Config{}}).GetDiscordRetention(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var pre map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pre); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if pre["missing"] != true {
		t.Fatalf("missing = %v, want true (a dry run writes nothing)", pre["missing"])
	}

	// A committing run writes it, and the panel endpoint serves that document.
	if recPost, _ := postPurgeUnused(t, h, `{}`); recPost.Code != http.StatusOK {
		t.Fatalf("commit status = %d; body=%s", recPost.Code, recPost.Body.String())
	}

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/discord/retention", nil)
	(&Handler{cfg: &config.Config{}}).GetDiscordRetention(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["missing"] != false {
		t.Fatalf("missing = %v, want false", got["missing"])
	}
	if got["generated_at"] != purgeUnusedClock.Format(time.RFC3339) {
		t.Fatalf("generated_at = %v", got["generated_at"])
	}
	accounts, ok := got["accounts"].(map[string]any)
	if !ok || len(accounts) != 4 {
		t.Fatalf("accounts = %v, want 4 entries", got["accounts"])
	}
}

// TestPurgeUnusedDryRunLeavesRegistryUntouched pins the read-only contract of a
// dry run: an existing registry must come back byte-identical. The station's
// deploy script runs a verification dry run minutes after the weekly sweep, and
// a dry run that rewrote the registry erased the markers of the accounts that
// sweep had just cut (they are gone from user-keys.json, so a recomputed
// registry cannot rediscover them).
func TestPurgeUnusedDryRunLeavesRegistryUntouched(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, sweepFixture())
	h := newPurgeUnusedHandler(t, state)

	// A first, committing sweep writes the registry and cuts 1002.
	recCommit, respCommit := postPurgeUnused(t, h, `{}`)
	if recCommit.Code != http.StatusOK {
		t.Fatalf("commit status = %d; body=%s", recCommit.Code, recCommit.Body.String())
	}
	if !respCommit.RetentionOK {
		t.Fatalf("a commit must write the registry: %s", recCommit.Body.String())
	}
	before, errBefore := os.ReadFile(state.retention)
	if errBefore != nil {
		t.Fatalf("read registry after commit: %v", errBefore)
	}

	// The verification dry run that follows must change nothing at all.
	recDry, respDry := postPurgeUnused(t, h, `{"dry_run":true}`)
	if recDry.Code != http.StatusOK {
		t.Fatalf("dry run status = %d; body=%s", recDry.Code, recDry.Body.String())
	}
	if respDry.RetentionErr != "" {
		t.Fatalf("dry run reported a retention error: %s", respDry.RetentionErr)
	}
	if respDry.RetentionFile != state.retention {
		t.Fatalf("dry run must still report the intended registry path, got %s", respDry.RetentionFile)
	}
	after, errAfter := os.ReadFile(state.retention)
	if errAfter != nil {
		t.Fatalf("read registry after dry run: %v", errAfter)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("a dry run must leave the retention registry byte-identical:\nbefore=%s\nafter=%s", before, after)
	}
	// And the swept marker of the committed sweep is still there.
	doc := purgeUnusedReadRetention(t, state.retention)
	acc, okAcc := doc.Accounts["1002"]
	if !okAcc || !acc.Swept || acc.Reason != retentionReasonUnused {
		t.Fatalf("1002 = %+v, want swept/unused to survive the dry run", acc)
	}
}

// TestPurgeUnusedCarriesSweptMarkersForward covers the second half of the same
// incident: once a sweep has cut an account, that account is no longer in
// user-keys.json, so a later registry rewrite would silently drop its swept
// marker and the portal badge would degrade from 已清退 to the default state.
// A committing run must carry the previous run's markers forward.
func TestPurgeUnusedCarriesSweptMarkersForward(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	dir := t.TempDir()
	state := seedPurgeUnusedEnv(t, dir, sweepFixture())
	h := newPurgeUnusedHandler(t, state)

	if rec, _ := postPurgeUnused(t, h, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("first sweep status = %d; body=%s", rec.Code, rec.Body.String())
	}
	first := purgeUnusedReadRetention(t, state.retention)
	if acc := first.Accounts["1002"]; !acc.Swept {
		t.Fatalf("first sweep must mark 1002 swept: %+v", acc)
	}

	// Re-run the sweep. 1002 is gone from user-keys.json now, so only the
	// carry-forward rule can keep its marker in the registry.
	if rec, _ := postPurgeUnused(t, h, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("second sweep status = %d; body=%s", rec.Code, rec.Body.String())
	}
	second := purgeUnusedReadRetention(t, state.retention)
	acc, okAcc := second.Accounts["1002"]
	if !okAcc {
		t.Fatal("a swept account's marker must survive the next registry rewrite")
	}
	if !acc.Swept || acc.Reason != retentionReasonUnused {
		t.Fatalf("1002 = %s/swept=%t, want unused/true", acc.Reason, acc.Swept)
	}
	// The accounts still registered are decided again, not merely carried.
	if acc1001 := second.Accounts["1001"]; acc1001.Reason != retentionReasonUsed || acc1001.Swept {
		t.Fatalf("1001 = %s/swept=%t, want used/false", acc1001.Reason, acc1001.Swept)
	}
}

// TestPurgeUnusedGraceRestartsOnRedemption pins the rule the portal's
// grace_start_at field exists for: an account that was swept and came back with a
// fresh registration code gets a full new grace window, measured from the
// redemption instead of the original registration, and is judged normally once
// that window expires. created_at is never touched, so an account that never
// re-redeems keeps exactly the behaviour it had before.
func TestPurgeUnusedGraceRestartsOnRedemption(t *testing.T) {
	oldNow := purgeUnusedNow
	purgeUnusedNow = func() time.Time { return purgeUnusedClock }
	defer func() { purgeUnusedNow = oldNow }()

	const minAgeHours = 168

	// 1002 registered long ago (960h) and re-redeemed 24h ago: it must be `new`
	// again even though the ledger proves it never called a model.
	dirFresh := t.TempDir()
	stateFresh := seedPurgeUnusedEnv(t, dirFresh, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1002": 960},
		graceStartHours:  map[string]int{"1002": 24},
		ownedCredentials: []string{"1002"},
		authFiles:        map[string]string{credentialFileName("1002"): deadCredentialFile("user1002")},
		plainLedgerRows:  usedRow("sk-1001"),
	})
	hFresh := newPurgeUnusedHandler(t, stateFresh)

	_, respFresh := postPurgeUnused(t, hFresh, `{"min_age_hours":168}`)
	if got := purgeUnusedIDs(t, respFresh.Purged); len(got) != 0 {
		t.Fatalf("purged = %v, want none: a re-redeemed account is inside its restarted window", got)
	}
	docFresh := purgeUnusedReadRetention(t, stateFresh.retention)
	accFresh, okFresh := docFresh.Accounts["1002"]
	if !okFresh {
		t.Fatal("1002 missing from the registry")
	}
	if accFresh.Reason != retentionReasonNew || !accFresh.Retained {
		t.Fatalf("1002 = %s/retained=%t, want new/true", accFresh.Reason, accFresh.Retained)
	}
	// The deadline is measured from the redemption, not the registration.
	wantGrace := purgeUnusedClock.Add(-24 * time.Hour).Add(minAgeHours * time.Hour).Format(time.RFC3339)
	if accFresh.GraceUntil != wantGrace {
		t.Fatalf("grace_until = %s, want %s (from grace_start_at)", accFresh.GraceUntil, wantGrace)
	}
	if accFresh.GraceStartAt == "" {
		t.Fatal("the registry must report the redemption that restarted the window")
	}
	// created_at is untouched on disk: the original registration stays on record.
	keysRaw, errKeys := os.ReadFile(stateFresh.keysPath)
	if errKeys != nil {
		t.Fatalf("read user-keys: %v", errKeys)
	}
	var stored map[string]userKeysEntry
	if err := json.Unmarshal(keysRaw, &stored); err != nil {
		t.Fatalf("decode user-keys: %v", err)
	}
	wantCreated := purgeUnusedClock.Add(-960 * time.Hour).UTC()
	if got := stored["1002"].CreatedAt.UTC(); !got.Equal(wantCreated) {
		t.Fatalf("created_at = %s, want the original registration %s", got, wantCreated)
	}
	if stored["1002"].GraceStartAt.IsZero() {
		t.Fatal("grace_start_at must be persisted")
	}

	// 1003 registered long ago and re-redeemed 400h ago: its restarted window has
	// expired, so it is judged normally and swept.
	dirOld := t.TempDir()
	stateOld := seedPurgeUnusedEnv(t, dirOld, purgeUnusedFixture{
		accounts:         map[string]int{"1001": 960, "1003": 960},
		graceStartHours:  map[string]int{"1003": 400},
		ownedCredentials: []string{"1003"},
		authFiles:        map[string]string{credentialFileName("1003"): deadCredentialFile("user1003")},
		plainLedgerRows:  usedRow("sk-1001"),
	})
	hOld := newPurgeUnusedHandler(t, stateOld)

	_, respOld := postPurgeUnused(t, hOld, `{"min_age_hours":168}`)
	if got := purgeUnusedIDs(t, respOld.Purged); !equalIDs(got, []string{"1003"}) {
		t.Fatalf("purged = %v, want [1003]: the restarted window expired, so the account is judged normally", got)
	}
	docOld := purgeUnusedReadRetention(t, stateOld.retention)
	if acc := docOld.Accounts["1003"]; acc.Reason != retentionReasonUnused || !acc.Swept {
		t.Fatalf("1003 = %s/swept=%t, want unused/true", acc.Reason, acc.Swept)
	}
}
