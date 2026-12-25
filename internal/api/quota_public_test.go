package api

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func clearQuotaCache(t *testing.T) {
	t.Helper()
	antigravityQuotaCache.Range(func(k, _ any) bool {
		antigravityQuotaCache.Delete(k)
		return true
	})
	t.Cleanup(func() {
		antigravityQuotaCache.Range(func(k, _ any) bool {
			antigravityQuotaCache.Delete(k)
			return true
		})
	})
}

func TestQuotaCachePersistRoundTrip(t *testing.T) {
	clearQuotaCache(t)

	now := time.Now()
	antigravityQuotaCache.Store("project-a", quotaCacheItem{
		entry: antigravityQuotaEntry{
			Email:     "a@example.com",
			ProjectID: "project-a",
			Status:    "ok",
			HTTPCode:  200,
			Groups: []quotaGroup{{
				DisplayName: "Gemini Models",
				Buckets: []quotaBucket{{
					BucketID: "gemini-5h",
					Window:   "5h",
					Fraction: 0.75,
				}},
			}},
			UpdatedAt: now.Format(time.RFC3339),
		},
		ts: now,
	})
	antigravityQuotaCache.Store("project-b", quotaCacheItem{
		entry: antigravityQuotaEntry{
			Email:     "b@example.com",
			ProjectID: "project-b",
			Status:    "exhausted",
			HTTPCode:  429,
			UpdatedAt: now.Format(time.RFC3339),
		},
		ts: now,
	})

	path := filepath.Join(t.TempDir(), "quota_cache.json")
	if err := persistQuotaCache(path); err != nil {
		t.Fatalf("persistQuotaCache() error = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("persisted cache file missing: %v", err)
	}

	// Clear the in-memory cache, then reload from disk.
	antigravityQuotaCache.Range(func(k, _ any) bool {
		antigravityQuotaCache.Delete(k)
		return true
	})
	loadQuotaCache(path)

	v, ok := antigravityQuotaCache.Load("project-a")
	if !ok {
		t.Fatalf("project-a missing after load")
	}
	item := v.(quotaCacheItem)
	if item.entry.Status != "ok" || item.entry.HTTPCode != 200 {
		t.Fatalf("project-a entry = %#v", item.entry)
	}
	if len(item.entry.Groups) != 1 || len(item.entry.Groups[0].Buckets) != 1 || item.entry.Groups[0].Buckets[0].Fraction != 0.75 {
		t.Fatalf("project-a groups = %#v", item.entry.Groups)
	}
	if time.Since(item.ts) > time.Minute {
		t.Fatalf("loaded entry ts = %v, want treated as fresh", item.ts)
	}
	if _, ok := antigravityQuotaCache.Load("project-b"); !ok {
		t.Fatalf("project-b missing after load")
	}
}

func TestQuotaCacheLoadIgnoresCorruptFile(t *testing.T) {
	clearQuotaCache(t)

	badPath := filepath.Join(t.TempDir(), "quota_cache.json")
	if err := os.WriteFile(badPath, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	loadQuotaCache(badPath) // must not panic or crash

	// Entries with no project id / status are skipped, not loaded.
	okPath := filepath.Join(t.TempDir(), "quota_cache.json")
	if err := os.WriteFile(okPath, []byte(`{"saved_at":"2026-09-08T00:00:00Z","entries":[{"email":"x@example.com","project_id":"","status":"ok"},{"email":"y@example.com","project_id":"project-y","status":""},{"email":"z@example.com","project_id":"project-z","status":"ok"}]}`), 0o644); err != nil {
		t.Fatalf("write partial file: %v", err)
	}
	loadQuotaCache(okPath)
	if _, ok := antigravityQuotaCache.Load("project-z"); !ok {
		t.Fatalf("project-z should have been loaded")
	}
	count := 0
	antigravityQuotaCache.Range(func(_, _ any) bool {
		count++
		return true
	})
	if count != 1 {
		t.Fatalf("loaded %d entries, want 1 (invalid rows skipped)", count)
	}
}

// A restart must not lose per-credential continuity: both the per-credential
// rows and the project aggregates have to survive a persist/load round trip.
func TestQuotaCachePersistRestoresPerCredentialEntries(t *testing.T) {
	clearQuotaCache(t)

	credentialKey := antigravityQuotaCredentialCacheKey("agy_shared_1.json", "one@example.com")
	if credentialKey == "" {
		t.Fatalf("credential cache key is empty")
	}
	antigravityQuotaCache.Store(credentialKey, quotaCacheItem{
		entry: antigravityQuotaEntry{
			Email:     "one@example.com",
			ProjectID: "shared-project",
			Status:    "ok",
			HTTPCode:  200,
			Groups: []quotaGroup{{
				DisplayName: "Claude and GPT models",
				Buckets:     []quotaBucket{{BucketID: "3p-weekly", Window: "weekly", Fraction: 0.42}},
			}},
		},
		ts: time.Now(),
	})
	antigravityQuotaCache.Store("shared-project", quotaCacheItem{
		entry: antigravityQuotaEntry{
			ProjectID: "shared-project",
			Status:    "ok",
			HTTPCode:  200,
			Groups: []quotaGroup{{
				DisplayName: "Claude and GPT models",
				Buckets:     []quotaBucket{{BucketID: "3p-weekly", Window: "weekly", Fraction: 0.90}},
			}},
		},
		ts: time.Now(),
	})

	path := filepath.Join(t.TempDir(), "quota_cache.json")
	if err := persistQuotaCache(path); err != nil {
		t.Fatalf("persistQuotaCache() error = %v", err)
	}
	clearQuotaCache(t)
	loadQuotaCache(path)

	item, ok := loadQuotaCacheItem(credentialKey)
	if !ok {
		t.Fatalf("credential entry %q missing after load", credentialKey)
	}
	if item.entry.Status != "ok" || item.entry.Groups[0].Buckets[0].Fraction != 0.42 {
		t.Fatalf("credential entry = %#v", item.entry)
	}
	project, ok := loadQuotaCacheItem("shared-project")
	if !ok {
		t.Fatalf("project aggregate missing after load")
	}
	if project.entry.Groups[0].Buckets[0].Fraction != 0.90 {
		t.Fatalf("project aggregate = %#v", project.entry)
	}
}

// A dead credential must not make its healthy siblings of the same project look
// drained, and a project with no readable credential must still report failure.
func TestAggregateProjectQuotaEntryKeepsHealthySiblingsReadable(t *testing.T) {
	dead := antigravityQuotaEntry{ProjectID: "p", Status: "error", HTTPCode: 403, Message: "unexpected status 403"}
	drained := antigravityQuotaEntry{ProjectID: "p", Status: "ok", HTTPCode: 200, Groups: []quotaGroup{
		{DisplayName: "Claude and GPT models", Buckets: []quotaBucket{
			{BucketID: "3p-weekly", Window: "weekly", Fraction: 0, ResetTime: "2026-09-14T00:00:00Z"},
			{BucketID: "3p-5h", Window: "5h", Fraction: 0},
		}},
	}}
	healthy := antigravityQuotaEntry{ProjectID: "p", Status: "ok", HTTPCode: 200, Groups: []quotaGroup{
		{DisplayName: "Claude and GPT models", Buckets: []quotaBucket{
			{BucketID: "3p-weekly", Window: "weekly", Fraction: 0.62, ResetTime: "2026-09-15T00:00:00Z"},
			{BucketID: "3p-5h", Window: "5h", Fraction: 0.44, ResetTime: "2026-09-11T20:00:00Z"},
		}},
	}}

	agg := aggregateProjectQuotaEntry("p", []antigravityQuotaEntry{dead, drained, healthy})
	if agg.Status != "ok" {
		t.Fatalf("aggregate status = %q, want ok (one readable credential is enough)", agg.Status)
	}
	fiveH, weekly, have := quotaWindowsForFamily(agg, "claude")
	if !have || !fiveH.Exists || !weekly.Exists {
		t.Fatalf("aggregate windows = %+v / %+v (have=%v)", fiveH, weekly, have)
	}
	if fiveH.Remaining != 0.44 || weekly.Remaining != 0.62 {
		t.Fatalf("aggregate fractions = 5h %v weekly %v, want the best credential's", fiveH.Remaining, weekly.Remaining)
	}
	if weekly.ResetTime.Format(time.RFC3339) != "2026-09-15T00:00:00Z" {
		t.Fatalf("weekly reset = %v, want it to travel with the winning bucket", weekly.ResetTime)
	}

	// The project-level hooks read exactly this aggregate out of the cache.
	clearQuotaCache(t)
	antigravityQuotaCache.Store("p", quotaCacheItem{entry: agg, ts: time.Now()})
	if frac := quotaFractionForProjectFamily("p", "claude"); frac != 0.44 {
		t.Fatalf("quotaFractionForProjectFamily = %v, want 0.44", frac)
	}
	reset, ok := quotaResetTimeForProjectFamily("p", "claude")
	if !ok || reset.Format(time.RFC3339) != "2026-09-11T20:00:00Z" {
		t.Fatalf("quotaResetTimeForProjectFamily = %v (ok=%v)", reset, ok)
	}

	// With every credential dead the project reports the failure instead of a
	// fabricated healthy aggregate.
	allDead := aggregateProjectQuotaEntry("p", []antigravityQuotaEntry{dead, {ProjectID: "p", Status: "error", HTTPCode: 500}})
	if allDead.Status != "error" || len(allDead.Groups) != 0 {
		t.Fatalf("all-dead aggregate = %#v, want an error entry without buckets", allDead)
	}
	if _, _, have := quotaWindowsForFamily(allDead, "claude"); have {
		t.Fatalf("all-dead aggregate must not report a readable family")
	}
	// And the project-level hook must see no data rather than another project's.
	if _, _, ok := quotaStateForProjectFamily("p-missing", "claude"); ok {
		t.Fatalf("unknown project reported a readable family")
	}
}
