package api

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	log "github.com/sirupsen/logrus"
)

// The probes store is fed by the live usage observer, so a restarted process
// starts with no history: the per-user profile (and every other per-day figure)
// would stay empty until enough observed days accumulate. The ledger on disk
// already holds that history, so it is replayed once per process at startup,
// day by day, into the same aggregation the live path uses.

const (
	// probeBackfillLineBudget bounds how many ledger lines one replay reads, so a
	// pathological file cannot keep the background scan busy forever. A normal
	// ledger (~1 million lines over a couple of weeks) stays far below it.
	probeBackfillLineBudget = 5000000

	// probeBackfillScanBuffer is the largest single ledger line the scanner will
	// accept. Rows carry request bodies, so the default 64 KiB is too small.
	probeBackfillScanBuffer = 1 << 20
)

// probeBackfillStats summarises one replay for logging and tests.
type probeBackfillStats struct {
	Files      int
	Lines      int
	Rows       int // rows folded into a day the store did not hold yet
	HeldDays   int // rows skipped because their day is already recorded
	OutOfRange int // rows skipped as too old, or belonging to the in-flight day
	Unparsable int // rows skipped as malformed
	Capped     bool
}

// probeBackfillRow is the subset of a ledger row the per-user profile needs. The
// sink always writes these three fields, so a replay is faithful: attribution
// uses the raw API key and the outcome the row recorded.
type probeBackfillRow struct {
	Timestamp string `json:"ts"`
	APIKey    string `json:"api_key"`
	Failed    bool   `json:"failed"`
}

// probeUserBackfill decides which days a ledger replay may fill. The decision is
// taken once, before any row is read: a day the store already holds belongs to
// the live observer or to an earlier replay and is never touched, while every
// day it does not hold is filled from the ledger in full. Reading the store per
// row would instead stop a day after its first row.
type probeUserBackfill struct {
	held map[string]struct{}
}

// newProbeUserBackfill snapshots the days the store already holds.
func newProbeUserBackfill() probeUserBackfill {
	return probeUserBackfill{held: stationProbes.heldUserProfileDays()}
}

// holds reports whether the day is already recorded and must be left alone.
func (b probeUserBackfill) holds(day string) bool {
	_, ok := b.held[day]
	return ok
}

// feed folds one ledger row into the per-user profile.
func (b probeUserBackfill) feed(apiKey string, at time.Time, success bool) bool {
	return stationProbes.appendUserProfileRow(apiKey, at, success)
}

var probeBackfillOnce sync.Once

// startProbeUserProfileBackfill replays the usage ledger into the probes store
// once per process, in a single background goroutine. It mirrors the calibration
// sampler: no ticker, no polling, and any failure leaves the live path untouched.
// The ledger location is resolved here, on the caller's goroutine, so the worker
// never reads the server's configuration while a reload could swap it.
func (s *Server) startProbeUserProfileBackfill() {
	if s == nil {
		return
	}
	path := logging.ResolveUsageJSONLPath(s.cfg)
	probeBackfillOnce.Do(func() {
		go runProbeUserProfileBackfill(path)
	})
}

// runProbeUserProfileBackfill resolves the ledger files and replays them.
func runProbeUserProfileBackfill(path string) {
	files := probeBackfillLedgerFiles(path)
	if len(files) == 0 {
		log.Infof("probes: no usage ledger at %s, per-user profile starts from live traffic", path)
		return
	}
	stats := replayProbeUserProfileLedger(files, time.Now().UTC(), probesDefaultWindowDays, probeBackfillLineBudget)
	log.Infof("probes: user profile backfill: %d file(s), %d lines, %d rows replayed, "+
		"%d rows on held days, %d rows out of range, %d unparsable, capped=%t",
		stats.Files, stats.Lines, stats.Rows, stats.HeldDays, stats.OutOfRange, stats.Unparsable, stats.Capped)
}

// replayProbeUserProfileLedger streams the given ledger files, oldest first, and
// folds every row that falls inside the window into the per-user profile. Rows
// of a day the store already holds are skipped, which makes a replay idempotent:
// replaying the same file again, or after a restart, cannot double-count a day.
func replayProbeUserProfileLedger(files []string, now time.Time, windowDays, lineBudget int) probeBackfillStats {
	stats := probeBackfillStats{}
	if windowDays <= 0 {
		windowDays = probesDefaultWindowDays
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	// The window covers windowDays complete days ending yesterday, so anything
	// older is out of range and is skipped without being folded in.
	first := today.AddDate(0, 0, -windowDays)
	backfill := newProbeUserBackfill()
	for _, file := range files {
		if !scanProbeBackfillFile(file, first, today, lineBudget, backfill, &stats) {
			return stats
		}
	}
	return stats
}

// scanProbeBackfillFile replays one ledger file. It reports false when the line
// budget is exhausted and the whole replay must stop.
func scanProbeBackfillFile(path string, first, today time.Time, lineBudget int, backfill probeUserBackfill, stats *probeBackfillStats) bool {
	handle, err := os.Open(path)
	if err != nil {
		// A ledger that cannot be read is not fatal: the live observer keeps
		// feeding the store exactly as before.
		log.Warnf("probes: backfill skipping unreadable ledger %s: %v", path, err)
		return true
	}
	defer func() {
		if err := handle.Close(); err != nil {
			log.Warnf("probes: backfill failed to close %s: %v", path, err)
		}
	}()
	stats.Files++
	scanner := bufio.NewScanner(handle)
	scanner.Buffer(make([]byte, 0, 64*1024), probeBackfillScanBuffer)
	for scanner.Scan() {
		stats.Lines++
		if lineBudget > 0 && stats.Lines > lineBudget {
			stats.Capped = true
			log.Warnf("probes: backfill stopped after %d lines (budget %d)", stats.Lines-1, lineBudget)
			return false
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row probeBackfillRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			stats.Unparsable++
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(row.Timestamp))
		if err != nil {
			stats.Unparsable++
			continue
		}
		utc := at.UTC()
		// The in-flight day belongs to the live observer: its rows are still
		// being written while this scan runs, and the day is excluded from every
		// window anyway, so replaying it could only double-count.
		if !utc.Before(today) || utc.Before(first) {
			stats.OutOfRange++
			continue
		}
		if backfill.holds(utc.Format(probeUserProfileDayLayout)) {
			stats.HeldDays++
			continue
		}
		if backfill.feed(row.APIKey, utc, !row.Failed) {
			stats.Rows++
		}
	}
	if err := scanner.Err(); err != nil {
		log.Warnf("probes: backfill stopped reading %s: %v", path, err)
	}
	return true
}

// probeBackfillLedgerFiles lists the ledger files to replay, oldest first. The
// sink writes a single usage.jsonl today, but rotation is handled defensively:
// every usage*.jsonl sibling in the same directory belongs to the same history.
func probeBackfillLedgerFiles(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type candidate struct {
		path    string
		modTime time.Time
	}
	found := make([]candidate, 0, 4)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, stem) || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		found = append(found, candidate{path: filepath.Join(dir, name), modTime: info.ModTime()})
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].modTime.Equal(found[j].modTime) {
			return found[i].path < found[j].path
		}
		return found[i].modTime.Before(found[j].modTime)
	})
	out := make([]string, 0, len(found))
	for _, item := range found {
		out = append(out, item.path)
	}
	return out
}
