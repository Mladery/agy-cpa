package api

import (
	"os"
	"testing"
	"time"
)

// TestMain parks every background persist loop far in the future for the whole
// package. The stores are package-global singletons whose flushers never stop,
// so under `go test` a 10-60s ticker keeps rewriting files after the test that
// owned them has ended: on Windows that surfaces as a TempDir cleanup failure
// ("directory is not empty"), and it silently leaks one test's counters (or
// wager state, or wallet) into the next one.
//
// Every test that cares about persistence flushes explicitly via flushLocked(),
// so parking the timers costs no coverage; production keeps the real intervals
// because this file only exists in the test binary.
func TestMain(m *testing.M) {
	accountQuotaFlushInterval = time.Hour
	cacheRefundFlushInterval = time.Hour
	gameWagerFlushInterval = time.Hour
	modelGateFlushInterval = time.Hour
	probesFlushInterval = time.Hour
	seaCashFlushInterval = time.Hour
	os.Exit(m.Run())
}
