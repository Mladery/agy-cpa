package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// withTestModelGate swaps the package-level convoy store for an isolated one
// backed by a temp file, and restores the previous store afterwards.
//
// The store is swapped rather than parameterised because the middleware reads
// the package var directly (same arrangement as accountQuotaStore): the point
// of these tests is the *behaviour at the HTTP boundary*, and threading a store
// through the Server would let the real wiring drift out from under the tests.
func withTestModelGate(t *testing.T, cfg modelGateConfig) *modelGateStore {
	t.Helper()
	prev := modelGate
	st := &modelGateStore{
		path:     filepath.Join(t.TempDir(), "model-gate.json"),
		pathSet:  true,
		state:    modelGateState{Config: cfg.normalize()},
		loaded:   true,
		cooldown: map[string]time.Time{},
	}
	modelGate = st
	t.Cleanup(func() {
		// Stop the persist loop before t.TempDir() deletes the directory.
		// Without this the ticker writes model-gate.json.tmp into a directory
		// that is being removed, and Windows makes the cleanup retry for ~30s
		// before failing with "The directory is not empty".
		st.haltFlusher()
		modelGate = prev
	})
	return st
}

// A closed gate must refuse the call itself, not just hide the model. The
// refusal has to come from the request chain, because that is the only place a
// direct API-key caller can be stopped.
func TestModelGateRefusesCallsWhileClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withTestModelGate(t, defaultModelGateConfig())

	server := &Server{}
	engine := gin.New()
	engine.Use(server.modelGateMiddleware())
	engine.POST("/v1/images/generations", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"data": []any{}})
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations",
		strings.NewReader(`{"model":"Qwen-Image-2.1","prompt":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-whatever")
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("closed gate status = %d, want 429", rr.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("refusal body is not JSON: %v", err)
	}
	if got["error_code"] != "model_gate_closed" {
		t.Fatalf("error_code = %v, want model_gate_closed", got["error_code"])
	}
	if _, ok := got["retry_after"]; !ok {
		t.Fatalf("refusal has no retry_after: %v", got)
	}
}

// An open gate must let the call through, and only a *successful* generation
// may move the cart: a 502 from a dead diffusion backend is not a contribution.
func TestModelGateCountsOnlySuccessfulResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := withTestModelGate(t, modelGateConfig{
		Models:          []string{"Qwen-Image-2.1"},
		InitMinutes:     30,
		StepPercent:     1,
		CheckpointHours: 1,
		Checkpoints:     []float64{33, 66, 100},
		CooldownSeconds: -1, // no cooldown, so each call is independently visible
	})
	now := time.Now()
	if _, err := st.applyAction("open", now); err != nil {
		t.Fatalf("open: %v", err)
	}

	server := &Server{}
	engine := gin.New()
	engine.Use(server.modelGateMiddleware())
	engine.POST("/v1/images/generations", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"data": []any{}})
	})
	engine.POST("/v1/images/broken", func(c *gin.Context) {
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream down"})
	})

	do := func(path string) int {
		req := httptest.NewRequest(http.MethodPost, path,
			strings.NewReader(`{"model":"Qwen-Image-2.1","prompt":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-whatever")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	if code := do("/v1/images/broken"); code != http.StatusBadGateway {
		t.Fatalf("broken path status = %d, want 502 (the handler must still run)", code)
	}
	if got := st.snapshot(time.Now()).Calls; got != 0 {
		t.Fatalf("calls after a 502 = %d, want 0 (failures must not push the cart)", got)
	}

	if code := do("/v1/images/generations"); code != http.StatusOK {
		t.Fatalf("open gate status = %d, want 200", code)
	}
	if got := st.snapshot(time.Now()).Calls; got != 1 {
		t.Fatalf("calls after one 2xx = %d, want 1", got)
	}
}

// Reaching a checkpoint must extend the window by exactly CheckpointHours, and
// a single call that crosses two checkpoints must pay both.
func TestModelGateCheckpointsExtendTheWindow(t *testing.T) {
	st := withTestModelGate(t, modelGateConfig{
		Models:          []string{"Qwen-Image-2.1"},
		InitMinutes:     10,
		StepPercent:     50, // one call crosses 33; the next crosses 66 and 100
		CheckpointHours: 1,
		Checkpoints:     []float64{33, 66, 100},
		CooldownSeconds: -1,
	})
	now := time.Now()
	if _, err := st.applyAction("open", now); err != nil {
		t.Fatalf("open: %v", err)
	}
	base := now.Add(10 * time.Minute)
	if got := st.snapshot(now).ExpiresAt; got != base.Format(time.RFC3339) {
		t.Fatalf("initial expiry = %s, want %s", got, base.Format(time.RFC3339))
	}

	counted, crossed := st.recordCall("u1", now)
	if !counted || len(crossed) != 1 || crossed[0] != 33 {
		t.Fatalf("first call crossed %v (counted=%v), want [33]", crossed, counted)
	}
	if got := st.snapshot(now).ExpiresAt; got != base.Add(time.Hour).Format(time.RFC3339) {
		t.Fatalf("expiry after 33%% = %s, want +1h", got)
	}

	counted, crossed = st.recordCall("u1", now)
	if !counted || len(crossed) != 2 {
		t.Fatalf("second call crossed %v (counted=%v), want two crossings", crossed, counted)
	}
	if got := st.snapshot(now).ExpiresAt; got != base.Add(3*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expiry after 66%%+100%% = %s, want +3h total", got)
	}
}

// Filling the bar completes a lap: the cart goes back to the start so the
// convoy can be pushed again, and the lap counter records how many times.
func TestModelGateFullBarStartsTheNextLap(t *testing.T) {
	st := withTestModelGate(t, modelGateConfig{
		Models:          []string{"Qwen-Image-2.1"},
		InitMinutes:     10,
		StepPercent:     100,
		CheckpointHours: 1,
		Checkpoints:     []float64{33, 66, 100},
		CooldownSeconds: -1,
	})
	now := time.Now()
	if _, err := st.applyAction("open", now); err != nil {
		t.Fatalf("open: %v", err)
	}
	// NOTE: recordCall returns (bool, []float64) — the second value is the list
	// of checkpoints crossed, NOT an error. Writing `_, err := ...; err != nil`
	// compiles fine and fails on every call, because a non-nil slice satisfies
	// it; writing `_, counted := ...` is the same mistake mirrored, binding the
	// slice to `counted`. Both cost a full test run to find. Keep the order.
	if counted, _ := st.recordCall("u1", now); !counted {
		t.Fatal("the first call on an open gate must count")
	}

	view := st.snapshot(now)
	if view.Progress != 0 {
		t.Fatalf("progress after a full bar = %v, want 0 (cart back at the start)", view.Progress)
	}
	if view.Lap != 2 {
		t.Fatalf("lap after a full bar = %d, want 2", view.Lap)
	}
	if len(view.Reached) != 0 {
		t.Fatalf("reached = %v after a lap reset, want empty", view.Reached)
	}
	// All three checkpoints were crossed in one call, so all three paid out.
	if got := st.snapshot(now).ExpiresAt; got != now.Add(10*time.Minute+3*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expiry after a full lap = %s, want init + 3 checkpoints", got)
	}
}

// One user must not be able to spam the cart: contributions inside the cooldown
// window are swallowed. This is what makes "0.05% per call" meaningful.
func TestModelGateCooldownSwallowsRepeatContributions(t *testing.T) {
	st := withTestModelGate(t, modelGateConfig{
		Models:          []string{"Qwen-Image-2.1"},
		InitMinutes:     30,
		StepPercent:     1,
		CheckpointHours: 1,
		Checkpoints:     []float64{33, 66, 100},
		CooldownSeconds: 15,
	})
	now := time.Now()
	if _, err := st.applyAction("open", now); err != nil {
		t.Fatalf("open: %v", err)
	}

	if counted, _ := st.recordCall("u1", now); !counted {
		t.Fatal("first call must count")
	}
	if counted, _ := st.recordCall("u1", now.Add(5*time.Second)); counted {
		t.Fatal("a call 5s later must be swallowed by the 15s cooldown")
	}
	if got := st.snapshot(now).Calls; got != 1 {
		t.Fatalf("calls = %d, want 1 (the second one must not count)", got)
	}

	if counted, _ := st.recordCall("u1", now.Add(20*time.Second)); !counted {
		t.Fatal("a call 20s later must count once the window has passed")
	}
	// A different user is unaffected: the cooldown is per account, not global.
	if counted, _ := st.recordCall("u2", now.Add(21*time.Second)); !counted {
		t.Fatal("another user must not be blocked by u1's cooldown")
	}
	if got := st.snapshot(now).Calls; got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
}

// When the window runs out the gate closes *and resets*: nothing may be left
// half-armed, and a later call must be refused rather than silently admitted.
func TestModelGateExpiryClosesAndResets(t *testing.T) {
	st := withTestModelGate(t, modelGateConfig{
		Models:          []string{"Qwen-Image-2.1"},
		InitMinutes:     10,
		StepPercent:     1,
		CheckpointHours: 1,
		Checkpoints:     []float64{33, 66, 100},
		CooldownSeconds: -1,
	})
	now := time.Now()
	if _, err := st.applyAction("open", now); err != nil {
		t.Fatalf("open: %v", err)
	}
	// NOTE: recordCall returns (bool, []float64) — the second value is the list
	// of checkpoints crossed, NOT an error. Writing `_, err := ...; err != nil`
	// compiles fine and fails on every call, because a non-nil slice satisfies
	// it; writing `_, counted := ...` is the same mistake mirrored, binding the
	// slice to `counted`. Both cost a full test run to find. Keep the order.
	if counted, _ := st.recordCall("u1", now); !counted {
		t.Fatal("the first call on an open gate must count")
	}

	later := now.Add(11 * time.Minute)
	view := st.snapshot(later)
	if view.Open {
		t.Fatal("gate must auto-close once the window has run out")
	}
	if view.ClosedBy != "expired" {
		t.Fatalf("closed_by = %q, want \"expired\"", view.ClosedBy)
	}
	if view.Progress != 0 || view.Lap != 0 || view.Calls != 0 || len(view.Reached) != 0 {
		t.Fatalf("expiry must reset the convoy, got %+v", view)
	}
	if view.RemainingSeconds != 0 {
		t.Fatalf("remaining_seconds = %d after expiry, want 0", view.RemainingSeconds)
	}

	open, _ := st.admit(later)
	if open {
		t.Fatal("admit() must refuse after expiry")
	}
	// A late success must not sneak a contribution in after the gate shut.
	if counted, _ := st.recordCall("u1", later); counted {
		t.Fatal("recordCall after expiry must not count")
	}

	// ★ The gate must STAY shut. Auto-extending on traffic would make a
	// "time-limited opening" extendable by anyone who keeps calling, which is
	// exactly what the operator asked to avoid: 时间耗尽就停止，等我手动下一次开启。
	// So: no amount of later traffic, and no amount of elapsed time, may reopen it.
	for _, delay := range []time.Duration{time.Hour, 24 * time.Hour, 30 * 24 * time.Hour} {
		far := later.Add(delay)
		if view := st.snapshot(far); view.Open {
			t.Fatalf("gate reopened by itself %v after expiry; only a manual open may do that", delay)
		}
		if counted, _ := st.recordCall("u1", far); counted {
			t.Fatalf("a call %v after expiry counted; the closed gate must stay closed", delay)
		}
	}
	// And the explicit action is what re-arms it — with a fresh cart.
	if _, err := st.applyAction("open", later.Add(time.Hour)); err != nil {
		t.Fatalf("manual open: %v", err)
	}
	reopened := st.snapshot(later.Add(time.Hour + time.Second))
	if !reopened.Open || reopened.Lap != 1 || reopened.Progress != 0 {
		t.Fatalf("manual reopen produced %+v, want open=true lap=1 progress=0", reopened)
	}
}

// The gate only applies to the models it names — everything else must pass
// through untouched, or the middleware would throttle the whole station.
func TestModelGateIgnoresOtherModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withTestModelGate(t, defaultModelGateConfig())

	server := &Server{}
	engine := gin.New()
	engine.Use(server.modelGateMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"claude-sonnet-4","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-whatever")
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("ungated model status = %d, want 200 (the gate must not touch it)", rr.Code)
	}
}

// A request with no model at all must not be gated: bodyless GETs (such as
// /v1/models) have nothing to match on and must keep working while the gate is
// closed, otherwise the station's model list would disappear with it.
func TestModelGateIgnoresRequestsWithoutAModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withTestModelGate(t, defaultModelGateConfig())

	server := &Server{}
	engine := gin.New()
	engine.Use(server.modelGateMiddleware())
	engine.GET("/v1/models", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"data": []any{}})
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-whatever")
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, want 200 while the gate is closed", rr.Code)
	}
}

// The convoy must survive a restart, but with two different durability levels:
// open/close/config are flushed immediately (they are rare, operator-triggered,
// and a lost "close" is the one failure that actually matters), while progress
// is batch-flushed by the ticker so the hot path does no disk I/O. This test
// pins BOTH, by asserting the batching is really there and then flushing.
func TestModelGatePersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model-gate.json")

	first := &modelGateStore{path: path, pathSet: true, cooldown: map[string]time.Time{}}
	t.Cleanup(first.haltFlusher)
	now := time.Now()
	if _, err := first.applyAction("open", now); err != nil {
		t.Fatalf("open: %v", err)
	}
	if counted, _ := first.recordCall("u1", now); !counted {
		t.Fatal("the call must count before the state is reloaded")
	}

	second := &modelGateStore{path: path, pathSet: true, cooldown: map[string]time.Time{}}
	t.Cleanup(second.haltFlusher)
	immediate := second.snapshot(now)

	if !immediate.Open {
		t.Fatal("reloaded gate is closed; the immediately-flushed open state was lost")
	}
	want := first.snapshot(now)
	if immediate.ExpiresAt != want.ExpiresAt {
		t.Fatalf("reloaded expiry = %s, want %s", immediate.ExpiresAt, want.ExpiresAt)
	}
	if immediate.InitMinutes != 30 || immediate.StepPercent != 0.05 || immediate.CooldownSeconds != 15 {
		t.Fatalf("reloaded config = %+v, want the defaults", immediate)
	}
	// Reverse control: the progress the ticker has not written yet must NOT be
	// on disk. If this ever starts passing, the hot path is doing disk I/O.
	if immediate.Progress != 0 || immediate.Calls != 0 {
		t.Fatalf("progress reached disk before the flush tick: progress=%v calls=%d",
			immediate.Progress, immediate.Calls)
	}

	// Now force the tick and the progress must come back intact.
	first.mu.Lock()
	first.flushLocked()
	first.mu.Unlock()

	third := &modelGateStore{path: path, pathSet: true, cooldown: map[string]time.Time{}}
	t.Cleanup(third.haltFlusher)
	got := third.snapshot(now)
	if got.Progress != want.Progress || got.Calls != want.Calls || got.Lap != want.Lap {
		t.Fatalf("after flush: progress=%v calls=%d lap=%d, want progress=%v calls=%d lap=%d",
			got.Progress, got.Calls, got.Lap, want.Progress, want.Calls, want.Lap)
	}
	if got.ExpiresAt != want.ExpiresAt {
		t.Fatalf("after flush: expiry = %s, want %s", got.ExpiresAt, want.ExpiresAt)
	}
}

// Config normalisation is where a hand-edited file or a partially filled form
// is turned into something the state machine can trust. Zero must mean "unset"
// (fall back to the default) while a negative cooldown is the documented
// escape hatch for "no cooldown at all".
func TestModelGateConfigNormalize(t *testing.T) {
	def := defaultModelGateConfig()

	got := modelGateConfig{}.normalize()
	if got.InitMinutes != 30 || got.StepPercent != 0.05 || got.CheckpointHours != 1 {
		t.Fatalf("empty config normalised to %+v, want the defaults", got)
	}
	if got.CooldownSeconds != 15 {
		t.Fatalf("cooldown from an absent field = %v, want 15", got.CooldownSeconds)
	}
	if len(got.Models) != len(def.Models) || len(got.Checkpoints) != 3 {
		t.Fatalf("empty config lost models/checkpoints: %+v", got)
	}

	if neg := (modelGateConfig{CooldownSeconds: -1}).normalize(); neg.CooldownSeconds != 0 {
		t.Fatalf("negative cooldown normalised to %v, want 0 (no cooldown)", neg.CooldownSeconds)
	}
	if big := (modelGateConfig{StepPercent: 500, CooldownSeconds: 99999}).normalize(); big.StepPercent != 100 || big.CooldownSeconds != 3600 {
		t.Fatalf("clamping failed: %+v", big)
	}
	if cps := (modelGateConfig{Checkpoints: []float64{0, -5, 200}}).normalize(); len(cps.Checkpoints) != 3 {
		t.Fatalf("all-invalid checkpoints must fall back to the defaults, got %v", cps.Checkpoints)
	}
	if sorted := (modelGateConfig{Checkpoints: []float64{100, 33, 66}}).normalize(); sorted.Checkpoints[0] != 33 {
		t.Fatalf("checkpoints must be sorted ascending, got %v", sorted.Checkpoints)
	}
	if blank := (modelGateConfig{Models: []string{"  ", ""}}).normalize(); len(blank.Models) == 0 {
		t.Fatal("an all-blank model list must fall back to the defaults")
	}
	// The RPM / concurrency knobs are placeholders: they must be storable (so
	// the panel's fields are not discarded) while 0 means "unlimited".
	if knobs := (modelGateConfig{RPMLimit: -3, MaxConcurrency: 5}).normalize(); knobs.RPMLimit != 0 || knobs.MaxConcurrency != 5 {
		t.Fatalf("placeholder knobs normalised to %+v, want rpm=0 concurrency=5", knobs)
	}
	// And they must never claim to be enforced.
	if view := (&modelGateStore{loaded: true, state: modelGateState{Config: defaultModelGateConfig()}}).snapshot(time.Now()); view.RPMEnforced {
		t.Fatal("rpm_enforced must stay false while enforcement is not wired up")
	}
}

// The management endpoints are what the panel's button and form talk to.
func TestModelGateEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withTestModelGate(t, defaultModelGateConfig())
	server := &Server{}

	call := func(method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		r.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = r
		switch {
		case method == http.MethodGet:
			server.handleModelGateGet(c)
		case strings.HasSuffix(path, "/config"):
			server.handleModelGatePutConfig(c)
		default:
			server.handleModelGatePut(c)
		}
		return rr
	}

	// GET on a fresh gate: closed, but with the defaults filled in so the form
	// has something to render.
	rr := call(http.MethodGet, "/v0/management/model-gate", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rr.Code)
	}
	var envelope struct {
		View modelGateView `json:"model-gate"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("GET body: %v", err)
	}
	if envelope.View.Open {
		t.Fatal("a fresh gate must be closed")
	}
	if envelope.View.InitMinutes != 30 {
		t.Fatalf("GET returned init_minutes=%v, want the default 30", envelope.View.InitMinutes)
	}

	// The button.
	rr = call(http.MethodPut, "/v0/management/model-gate", `{"action":"open"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("open status = %d (%s), want 200", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("open body: %v", err)
	}
	if !envelope.View.Open || envelope.View.RemainingSeconds <= 0 {
		t.Fatalf("open returned %+v, want open with a positive remaining window", envelope.View)
	}

	// Closing it again.
	if rr = call(http.MethodPut, "/v0/management/model-gate", `{"action":"close"}`); rr.Code != http.StatusOK {
		t.Fatalf("close status = %d, want 200", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &envelope)
	if envelope.View.Open {
		t.Fatal("close did not close the gate")
	}

	// An unknown action must be rejected rather than silently ignored.
	if rr = call(http.MethodPut, "/v0/management/model-gate", `{"action":"explode"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown action status = %d, want 400", rr.Code)
	}
	if rr = call(http.MethodPut, "/v0/management/model-gate", `not json`); rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed body status = %d, want 400", rr.Code)
	}

	// Saving the form.
	rr = call(http.MethodPut, "/v0/management/model-gate/config",
		`{"value":{"models":["Qwen-Image-2.1"],"init_minutes":45,"step_percent":0.1,"checkpoint_hours":2,"checkpoints":[50,100],"cooldown_seconds":30}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("config status = %d (%s), want 200", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("config body: %v", err)
	}
	v := envelope.View
	if v.InitMinutes != 45 || v.StepPercent != 0.1 || v.CheckpointHours != 2 || v.CooldownSeconds != 30 {
		t.Fatalf("config was not stored: %+v", v)
	}
	if len(v.Checkpoints) != 2 || v.Checkpoints[0] != 50 {
		t.Fatalf("checkpoints not stored: %v", v.Checkpoints)
	}
}

// 局部配置必须被**拒绝**，而不是"接受然后悄悄重置其余字段"。
//
// 生产上真的发生过：一行 curl 发 {"value":{"temp_key_enabled":false}} 拿到 200，
// 同时把手工调好的 init=6min / step=1% / cp=0.1h 一起重置成了默认的
// 30min / 0.05% / 1h。没有任何报错，只有下一轮推车的时长会不对。
//
// 起手值刻意用**非默认值** —— 用默认值起手的话，配置真的被重置了这个测试
// 也照样全绿（恒真），那正是这类守卫最容易写废的地方。
func TestPartialConfigPutIsRefusedAndChangesNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := defaultModelGateConfig()
	cfg.InitMinutes = 6
	cfg.StepPercent = 1.0
	cfg.CheckpointHours = 0.1
	withTestModelGate(t, cfg)
	server := &Server{}

	put := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, "/v0/management/model-gate/config",
			strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = r
		server.handleModelGatePutConfig(c)
		return rr
	}
	current := func() modelGateView {
		modelGate.mu.Lock()
		defer modelGate.mu.Unlock()
		return modelGate.snapshotLocked(time.Now())
	}

	before := current()
	if before.InitMinutes != 6 || before.StepPercent != 1.0 || before.CheckpointHours != 0.1 {
		t.Fatalf("前提不成立：起手配置应是 6/1.0/0.1，实际 %v/%v/%v",
			before.InitMinutes, before.StepPercent, before.CheckpointHours)
	}

	// 只带一个字段 → 400 + config_partial，且配置一个字节都不能动
	rr := put(`{"value":{"temp_key_enabled":false}}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("局部配置应被拒（400），实际 %d：%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "config_partial") {
		t.Fatalf("拒绝理由应是 config_partial：%s", rr.Body.String())
	}
	after := current()
	if after.InitMinutes != 6 || after.StepPercent != 1.0 || after.CheckpointHours != 0.1 {
		t.Fatalf("被拒的局部配置居然改动了配置：%v/%v/%v",
			after.InitMinutes, after.StepPercent, after.CheckpointHours)
	}
	if after.Open {
		t.Fatalf("被拒的请求不该有其他副作用")
	}

	// 其他畸形 body 也必须是 400，不能有一个滑成 200
	for _, bad := range []string{`{}`, `{"value":[]}`, `{"value":123}`, `{"value":"x"}`, `nope`} {
		if rr := put(bad); rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s 应为 400，实际 %d：%s", bad, rr.Code, rr.Body.String())
		}
	}

	// 反向对照：整份发回来必须成功，且真的生效 —— 否则这道守卫就是把
	// 管理面板本身也一起锁死了（面板每次都是整份提交）。
	full := `{"value":{"models":["Qwen-Image-2.1","Qwen/Qwen-Image-2.1"],` +
		`"init_minutes":6,"step_percent":1.0,"checkpoint_hours":0.1,` +
		`"checkpoints":[33,66,100],"cooldown_seconds":15,"rpm_limit":0,` +
		`"max_concurrency":0,"temp_key_enabled":false,"temp_key_ttl_minutes":0,` +
		`"max_temp_keys":200,"max_temp_keys_per_source":2}}`
	rr = put(full)
	if rr.Code != http.StatusOK {
		t.Fatalf("整份配置应被接受，实际 %d：%s", rr.Code, rr.Body.String())
	}
	final := current()
	if final.InitMinutes != 6 || final.StepPercent != 1.0 || final.CheckpointHours != 0.1 {
		t.Fatalf("整份配置没有真的写进去：%v/%v/%v",
			final.InitMinutes, final.StepPercent, final.CheckpointHours)
	}
	if final.TempKeyEnabled {
		t.Fatalf("整份配置里的 temp_key_enabled=false 没有生效")
	}
}
