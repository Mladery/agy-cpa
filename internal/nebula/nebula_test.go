package nebula

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// fresh points the package at a throwaway home and clears every in-memory
// cache, so one test cannot see another's quota or health bench.
func fresh(t *testing.T) {
	t.Helper()
	t.Setenv("NEBULA_HOME", t.TempDir())
	quotaMu.Lock()
	quotaMemo = nil
	quotaMu.Unlock()
	health.mu.Lock()
	health.entries = map[string]*healthState{}
	health.mu.Unlock()
}

// addChannel stores one channel and files its upstream ids into canonical
// models using the default alias rules.
func addChannel(t *testing.T, name, baseURL string, upstreams ...string) Endpoint {
	t.Helper()
	ep, err := UpsertEndpoint(Endpoint{Name: name, BaseURL: baseURL, APIKey: "sk-test", Enabled: true})
	if err != nil {
		t.Fatalf("upsert endpoint: %v", err)
	}
	if len(upstreams) > 0 {
		if _, err := GroupModels(ep.ID, upstreams, defaultWeight, nil); err != nil {
			t.Fatalf("group models: %v", err)
		}
	}
	return ep
}

func serve(body []byte) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	ServeChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body))), body)
	return rec
}

func TestDisabledByDefault(t *testing.T) {
	fresh(t)
	if Enabled() {
		t.Fatal("a fresh install must start switched off")
	}
	if DailyLimit() != defaultDailyLimit {
		t.Fatalf("default package = %d, want %d", DailyLimit(), defaultDailyLimit)
	}
	v := CurrentQuota()
	if v.Limit != defaultDailyLimit || v.Remaining != defaultDailyLimit {
		t.Fatalf("fresh quota view = %+v", v)
	}
	if rules := loadSettings().AliasPrefixes; len(rules) == 0 || rules[0] != "kiro-" {
		t.Fatalf("default alias rules = %v", rules)
	}
}

func TestSaveSettingsRoundTrip(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 80); err != nil {
		t.Fatalf("save: %v", err)
	}
	if !Enabled() || DailyLimit() != 80 {
		t.Fatalf("after save enabled=%v limit=%d", Enabled(), DailyLimit())
	}
	// A zero daily limit means "keep the previous size", never "unlimited by
	// accident" when a form posted an empty field.
	if _, err := SaveSettings(true, 0); err != nil {
		t.Fatalf("save zero: %v", err)
	}
	if DailyLimit() != 80 {
		t.Fatalf("zero overwrote the package: %d", DailyLimit())
	}
	// The switch and the package must survive an alias-rule edit.
	if _, err := SaveAliasRules([]string{"kiro-", "vendor-"}); err != nil {
		t.Fatalf("rules: %v", err)
	}
	if !Enabled() || DailyLimit() != 80 {
		t.Fatalf("alias edit reset the settings: %+v", loadSettings())
	}
	if got := loadSettings().AliasPrefixes; len(got) != 2 || got[1] != "vendor-" {
		t.Fatalf("rules = %v", got)
	}
}

func TestUpsertKeepsMaskedKey(t *testing.T) {
	fresh(t)
	saved, err := UpsertEndpoint(Endpoint{
		Name:    "free-1",
		BaseURL: "https://api.example.com/v1/",
		APIKey:  "sk-live-1234567890",
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if saved.BaseURL != "https://api.example.com/v1" {
		t.Fatalf("base url not normalised: %q", saved.BaseURL)
	}
	if saved.ID == "" {
		t.Fatal("id not generated")
	}

	// The panel sends the entry back with an empty key (it only ever saw the
	// mask). That must keep the stored key, not wipe it.
	saved.APIKey = ""
	saved.Name = "renamed"
	if _, err := UpsertEndpoint(saved); err != nil {
		t.Fatalf("update: %v", err)
	}
	list := LoadEndpoints()
	if len(list) != 1 {
		t.Fatalf("list length = %d", len(list))
	}
	if list[0].APIKey != "sk-live-1234567890" {
		t.Fatalf("masked round-trip lost the key: %q", list[0].APIKey)
	}
	if list[0].Name != "renamed" {
		t.Fatalf("name not updated: %q", list[0].Name)
	}
}

func TestUpsertRejectsBadURL(t *testing.T) {
	fresh(t)
	if _, err := UpsertEndpoint(Endpoint{BaseURL: "api.example.com"}); err == nil {
		t.Fatal("a base url without a scheme must be rejected")
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	fresh(t)
	saved := addChannel(t, "a", "https://a.example.com/v1", "m")
	if err := DeleteEndpoint(saved.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := DeleteEndpoint(saved.ID); err != nil {
		t.Fatalf("second delete must succeed: %v", err)
	}
	if len(LoadEndpoints()) != 0 {
		t.Fatal("endpoint came back")
	}
	// The routes that pointed at it must be gone too, or the model would keep
	// advertising a channel that no longer exists.
	if len(Models()) != 0 {
		t.Fatalf("models survived their only channel: %+v", Models())
	}
}

// The two naming conventions of the same model must land on one canonical
// entry, with one route per channel.
func TestGroupFilesAliasesIntoOneCanonicalModel(t *testing.T) {
	fresh(t)
	a := addChannel(t, "ch-a", "https://a.example.com/v1", "kiro-claude-opus-5.5")
	b := addChannel(t, "ch-b", "https://b.example.com/v1", "[0.1元]claude-opus-5.5")

	models := LoadModels()
	if len(models) != 1 {
		t.Fatalf("models = %+v, want one canonical model", models)
	}
	m := models[0]
	if m.ID != "claude-opus-5.5" {
		t.Fatalf("canonical id = %q", m.ID)
	}
	if len(m.Routes) != 2 {
		t.Fatalf("routes = %+v, want two", m.Routes)
	}
	if m.Routes[0].EndpointID != a.ID || m.Routes[0].Upstream != "kiro-claude-opus-5.5" {
		t.Fatalf("route 0 = %+v", m.Routes[0])
	}
	if m.Routes[1].EndpointID != b.ID || m.Routes[1].Upstream != "[0.1元]claude-opus-5.5" {
		t.Fatalf("route 1 = %+v", m.Routes[1])
	}
	ids := []string{}
	for _, info := range Models() {
		ids = append(ids, info.ID)
	}
	if len(ids) != 1 || ids[0] != "nebula-claude-opus-5.5" {
		t.Fatalf("advertised = %v", ids)
	}
}

func TestGroupOverrideNamesOneOff(t *testing.T) {
	fresh(t)
	ep, err := UpsertEndpoint(Endpoint{Name: "ch", BaseURL: "https://a.example.com/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := GroupModels(ep.ID, []string{"weird/name-7b", "plain-8b"}, 7, map[string]string{"weird/name-7b": "llama-7b"})
	if err != nil {
		t.Fatalf("group: %v", err)
	}
	if len(res.Created) != 2 {
		t.Fatalf("created = %v", res.Created)
	}
	byID := map[string]Model{}
	for _, m := range LoadModels() {
		byID[m.ID] = m
	}
	if _, ok := byID["llama-7b"]; !ok {
		t.Fatalf("override ignored: %v", byID)
	}
	if got := byID["llama-7b"].Routes[0]; got.Upstream != "weird/name-7b" || got.Weight != 7 {
		t.Fatalf("route = %+v", got)
	}
	// Re-grouping the same pair must update the weight, not duplicate the route.
	if _, err := GroupModels(ep.ID, []string{"weird/name-7b"}, 3, map[string]string{"weird/name-7b": "llama-7b"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range LoadModels() {
		if m.ID == "llama-7b" {
			if len(m.Routes) != 1 || m.Routes[0].Weight != 3 {
				t.Fatalf("regroup = %+v", m.Routes)
			}
		}
	}
}

func TestModelsOnlyListLiveRoutes(t *testing.T) {
	fresh(t)
	live := addChannel(t, "live", "https://a.example.com/v1", "gpt-4o")
	paused := addChannel(t, "paused", "https://b.example.com/v1", "gpt-4o", "qwen")
	off := addChannel(t, "off", "https://c.example.com/v1", "gemini")

	// Pausing one channel for one model must not unpublish the model.
	if err := SetRouteWeight("gpt-4o", paused.ID, 0); err != nil {
		t.Fatalf("pause route: %v", err)
	}
	// Pausing the only route of another model must unpublish that model.
	if err := SetRouteWeight("qwen", paused.ID, 0); err != nil {
		t.Fatalf("pause route: %v", err)
	}
	// Disabling the channel hides its models entirely.
	off.Enabled = false
	if _, err := UpsertEndpoint(off); err != nil {
		t.Fatalf("disable channel: %v", err)
	}

	got := map[string]ModelInfo{}
	for _, m := range Models() {
		got[m.ID] = m
	}
	if _, ok := got["nebula-gemini"]; ok {
		t.Fatal("a disabled channel still advertises its model")
	}
	if _, ok := got["nebula-qwen"]; ok {
		t.Fatal("a paused route still advertises its model")
	}
	gpt, ok := got["nebula-gpt-4o"]
	if !ok {
		t.Fatalf("gpt-4o disappeared: %+v", got)
	}
	if gpt.Sources != 1 {
		t.Fatalf("sources = %d, want 1 (the paused route must not count)", gpt.Sources)
	}
	if routes := Routes("gpt-4o"); len(routes) != 1 || routes[0].endpoint.ID != live.ID {
		t.Fatalf("routes = %+v", routes)
	}
}

func TestIsModelNameIsStrictPrefix(t *testing.T) {
	cases := map[string]bool{
		"nebula-gpt-4o": true,
		"NEBULA-qwen":   true,
		"nebula-":       true,
		"my-nebula-gpt": false,
		"gpt-nebula":    false,
		"":              false,
	}
	for in, want := range cases {
		if got := IsModelName(in); got != want {
			t.Fatalf("IsModelName(%q) = %v, want %v", in, got, want)
		}
	}
	if PublicName("nebula-gpt-4o") != "gpt-4o" {
		t.Fatalf("PublicName = %q", PublicName("nebula-gpt-4o"))
	}
}

func TestSuggestCanonical(t *testing.T) {
	fresh(t)
	cases := map[string]string{
		"kiro-claude-opus-5.5":  "claude-opus-5.5",
		"[0.1元]claude-opus-5.5": "claude-opus-5.5",
		"gpt-4o-mini":           "gpt-4o-mini",
		"deepseek-chat":         "deepseek-chat",
	}
	for in, want := range cases {
		if got := SuggestCanonical(in); got != want {
			t.Fatalf("SuggestCanonical(%q) = %q, want %q", in, got, want)
		}
	}
}

// upstream builds a fake OpenAI-compatible server that records the model it
// received and answers with the given status.
func upstream(t *testing.T, status int, seen *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		if seen != nil {
			*seen = payload.Model
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		if status >= 200 && status < 300 {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
}

func TestRoutingRewritesModel(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	var seen string
	live := upstream(t, 200, &seen)
	defer live.Close()
	ch := addChannel(t, "live", live.URL, "gpt-4o")
	_ = ch

	body := []byte(`{"model":"nebula-gpt-4o","messages":[{"role":"user","content":"hi"}],"temperature":0.3}`)
	rec := serve(body)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if seen != "gpt-4o" {
		t.Fatalf("upstream model = %q, want gpt-4o", seen)
	}
	if rec.Header().Get("x-nebula-upstream") != "live" {
		t.Fatalf("served by %q", rec.Header().Get("x-nebula-upstream"))
	}
	if got := rec.Header().Get("x-nebula-quota"); got != "1/50" {
		t.Fatalf("quota header = %q", got)
	}
}

func TestRoutedRequestUsesUpstreamId(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var seen string
	srv := upstream(t, 200, &seen)
	defer srv.Close()
	_, _ = UpsertEndpoint(Endpoint{Name: "v", BaseURL: srv.URL, Enabled: true})
	ep := LoadEndpoints()[0]
	if _, err := GroupModels(ep.ID, []string{"kiro-claude-opus-5.5"}, 10, nil); err != nil {
		t.Fatal(err)
	}
	rec := serve([]byte(`{"model":"nebula-claude-opus-5.5","messages":[]}`))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if seen != "kiro-claude-opus-5.5" {
		t.Fatalf("upstream saw %q, want the upstream id", seen)
	}
}

func TestWhitelistHidesUnknownUpstreamModels(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	srv := upstream(t, 200, nil)
	defer srv.Close()
	addChannel(t, "ch", srv.URL, "only-this")

	// A model the channel serves but the operator never whitelisted.
	rec := serve([]byte(`{"model":"nebula-not-whitelisted"}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestSingleDeadUpstreamIsBenched(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	dead := upstream(t, 500, nil)
	defer dead.Close()
	ch := addChannel(t, "dead", dead.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != 500 {
		t.Fatalf("status = %d, want the upstream status replayed", rec.Code)
	}
	if health.cooling(ch.ID) == 0 {
		t.Fatal("dead upstream was not benched")
	}
	if v := CurrentQuota(); v.Used != 0 {
		t.Fatalf("a failed request consumed quota: %+v", v)
	}
}

// The draw must honour each route's own weight: with 90 vs 10 the first
// candidate is the heavy one in roughly nine of ten draws.
func TestWeightedOrderHonoursRouteWeights(t *testing.T) {
	fresh(t)
	heavy := routeTarget{endpoint: Endpoint{ID: "heavy"}, weight: 90}
	light := routeTarget{endpoint: Endpoint{ID: "light"}, weight: 10}
	heavyFirst := 0
	const draws = 400
	for i := 0; i < draws; i++ {
		order := weightedOrder([]routeTarget{heavy, light})
		if order[0].endpoint.ID == "heavy" {
			heavyFirst++
		}
		if len(order) != 2 {
			t.Fatalf("order length = %d", len(order))
		}
	}
	if heavyFirst < 300 || heavyFirst > 390 {
		t.Fatalf("heavy picked %d/%d, want ~360", heavyFirst, draws)
	}
}

// A benched entry is skipped, so the live one is the only candidate left.
func TestBenchedEntrySkipsRetryChain(t *testing.T) {
	fresh(t)
	benched := Endpoint{ID: "benched"}
	live := Endpoint{ID: "live"}
	health.markFailure(benched.ID, "boom", 500, 30*time.Second)
	order := weightedOrder([]routeTarget{{endpoint: benched, weight: 100}, {endpoint: live, weight: 1}})
	if len(order) != 1 || order[0].endpoint.ID != "live" {
		t.Fatalf("order = %+v, want only live", order)
	}
}

// When every candidate is benched the chain still tries them: a stale bench is
// better than a guaranteed error.
func TestAllBenchedStillTries(t *testing.T) {
	fresh(t)
	a := Endpoint{ID: "a"}
	b := Endpoint{ID: "b"}
	health.markFailure(a.ID, "boom", 500, 30*time.Second)
	health.markFailure(b.ID, "boom", 500, 30*time.Second)
	order := weightedOrder([]routeTarget{{endpoint: a, weight: 1}, {endpoint: b, weight: 1}})
	if len(order) != 2 {
		t.Fatalf("order = %+v, want both", order)
	}
}

func TestFailoverAfterDeadKey(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	dead := upstream(t, 401, nil)
	defer dead.Close()
	var seen string
	live := upstream(t, 200, &seen)
	defer live.Close()

	badCh := addChannel(t, "dead", dead.URL, "m")
	goodCh := addChannel(t, "good", live.URL, "m")
	// Force the dead channel to be tried first, so failover is exercised.
	if err := SetRouteWeight("m", badCh.ID, 1000); err != nil {
		t.Fatal(err)
	}
	if err := SetRouteWeight("m", goodCh.ID, 1); err != nil {
		t.Fatal(err)
	}
	rec := serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s, want failover to the live channel", rec.Code, rec.Body.String())
	}
	if seen != "m" {
		t.Fatalf("live channel saw %q", seen)
	}
	if v := CurrentQuota(); v.Used != 1 {
		t.Fatalf("failover charged %d calls, want 1", v.Used)
	}
}

func TestAllUpstreamsFailRefundsQuota(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	bad := upstream(t, 502, nil)
	defer bad.Close()
	addChannel(t, "bad", bad.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != 502 {
		t.Fatalf("status = %d, want the upstream 502 replayed", rec.Code)
	}
	if v := CurrentQuota(); v.Used != 0 {
		t.Fatalf("a failed request consumed quota: %+v", v)
	}
}

func TestQuotaExhaustedIs429(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 2)
	ok := upstream(t, 200, nil)
	defer ok.Close()
	addChannel(t, "ok", ok.URL, "m")
	for i := 0; i < 2; i++ {
		if rec := serve([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
			t.Fatalf("call %d status = %d", i, rec.Code)
		}
	}
	rec := serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third call status = %d, want 429", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "daily_quota_spent") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestDisabledRouterRefuses(t *testing.T) {
	fresh(t)
	rec := serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if rec.Header().Get("x-nebula-status") != "disabled" {
		t.Fatalf("x-nebula-status = %q", rec.Header().Get("x-nebula-status"))
	}
}

func TestUnknownModelIs404(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	rec := serve([]byte(`{"model":"nebula-nope"}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminStateShape(t *testing.T) {
	fresh(t)
	addChannel(t, "ch-a", "https://a.example.com/v1", "kiro-claude-opus-5.5")
	state := AdminState()
	for _, key := range []string{"settings", "quota", "endpoints", "models", "exposed", "live", "live_models"} {
		if _, ok := state[key]; !ok {
			t.Fatalf("state is missing %q", key)
		}
	}
	models := state["models"].([]ModelView)
	if len(models) != 1 {
		t.Fatalf("models = %+v", models)
	}
	if models[0].ID != "claude-opus-5.5" || !models[0].Live {
		t.Fatalf("model view = %+v", models[0])
	}
	if got := models[0].Routes[0].EndpointName; got != "ch-a" {
		t.Fatalf("route shows %q, want the channel name", got)
	}
	if got := state["endpoints"].([]EndpointView)[0].Models; len(got) != 1 || got[0] != "kiro-claude-opus-5.5" {
		t.Fatalf("channel feed = %v", got)
	}
	if key := state["endpoints"].([]EndpointView)[0].APIKeyMasked; key == "sk-test" {
		t.Fatalf("key leaked: %q", key)
	}
}

func TestMaskKey(t *testing.T) {
	if got := maskKey("sk-live-1234567890"); got == "sk-live-1234567890" || !strings.Contains(got, "•") {
		t.Fatalf("mask leaked: %q", got)
	}
	if maskKey("") != "" {
		t.Fatal("empty key must stay empty")
	}
	if got := maskKey("short"); strings.Contains(got, "short") {
		t.Fatalf("short key leaked: %q", got)
	}
}

// 重置额度曾经把 quotaMu 拿着去调 CurrentQuota，而后者要同一个锁 —— 那次部署
// 直接把整条 nebula 管理接口和数据面一起挂死。判据只能是有超时：函数返回了就
// 说明没有自锁，而不是「看起来没报错」。
func TestAdminResetQuotaDoesNotDeadlock(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 5)
	if _, err := takeQuota(""); err != nil {
		t.Fatalf("take: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		status, payload := AdminResetQuota()
		if status != 200 {
			t.Errorf("status = %d", status)
		}
		if _, ok := payload["quota"]; !ok {
			t.Errorf("payload = %+v", payload)
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("AdminResetQuota blocked on its own mutex")
	}
	if v := CurrentQuota(); v.Used != 0 {
		t.Fatalf("quota not reset: %+v", v)
	}
}

// 老配置文件里没有 modes 字段，升级后必须保持原样：按模型名路由开着、
// allmodel 关着。判据是两条入口的实际状态，不是文件里有没有某个键。
func TestLegacySettingsKeepModelModeOnly(t *testing.T) {
	fresh(t)
	if err := os.WriteFile(settingsPath(), []byte(`{"enabled":true,"daily_limit":50}`), 0o600); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	if !ModelModeEnabled() {
		t.Fatal("老配置里按模型名路由必须继续开着")
	}
	if AllModelEnabled() {
		t.Fatal("老配置不该无端打开 allmodel")
	}
}

// 两个模式是独立的：只开 allmodel 时 nebula-<模型名> 必须被拒，反之亦然。
func TestModesToggleIndependently(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveModes(false, true); err != nil {
		t.Fatal(err)
	}
	if ModelModeEnabled() {
		t.Fatal("只开 allmodel 时按模型名的入口应该关着")
	}
	if !AllModelEnabled() {
		t.Fatal("allmodel 没开")
	}
	if _, err := SaveModes(true, false); err != nil {
		t.Fatal(err)
	}
	if !ModelModeEnabled() || AllModelEnabled() {
		t.Fatalf("模式没按最后一次写入生效: %+v", loadSettings().Modes)
	}
	// 总开关关着时，两个模式都不能单独放行。
	if _, err := SaveModes(true, true); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveSettings(false, 50); err != nil {
		t.Fatal(err)
	}
	if ModelModeEnabled() || AllModelEnabled() {
		t.Fatal("总开关关着时模式不该还能用")
	}
}

// allmodel 的候选链必须覆盖池子里的每个模型：否则「从所有模型随机」只是
// 换了个名字的按模型路由。
func TestAllModelCoversEveryModel(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	if _, err := SaveModes(true, true); err != nil {
		t.Fatal(err)
	}
	var seenA, seenB string
	srvA := upstream(t, 200, &seenA)
	defer srvA.Close()
	srvB := upstream(t, 200, &seenB)
	defer srvB.Close()
	addChannel(t, "a", srvA.URL, "m-one")
	addChannel(t, "b", srvB.URL, "m-two")

	got := map[string]bool{}
	for _, cand := range AllRoutes() {
		got[cand.canonical] = true
	}
	if !got["m-one"] || !got["m-two"] {
		t.Fatalf("allmodel 候选链只覆盖了 %v", got)
	}

	rec := serve([]byte(`{"model":"nebula-allmodel","messages":[]}`))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if c := rec.Header().Get("x-nebula-canonical"); c != "m-one" && c != "m-two" {
		t.Fatalf("x-nebula-canonical = %q", c)
	}
	if rec.Header().Get("x-nebula-upstream") == "" {
		t.Fatal("没有回 x-nebula-upstream")
	}
}

// 关着 allmodel 时必须 403 且错误码可分辨，不能被当成「路由没开」。
func TestAllModelRefusedWhenModeClosed(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	srv := upstream(t, 200, nil)
	defer srv.Close()
	addChannel(t, "ch", srv.URL, "m")
	rec := serve([]byte(`{"model":"nebula-allmodel"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "allmodel_disabled") {
		t.Fatalf("错误码不是 allmodel_disabled: %s", rec.Body.String())
	}

	// 反过来：只开 allmodel 时，按模型名的入口同样要拒。
	if _, err := SaveModes(false, true); err != nil {
		t.Fatal(err)
	}
	rec = serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "model_mode_disabled") {
		t.Fatalf("按模型名入口没被拒: %d %s", rec.Code, rec.Body.String())
	}
}

// allmodel 是保留名：既不能建成真实模型，批量归组也要跳过它。
func TestAllModelIdIsReserved(t *testing.T) {
	fresh(t)
	if _, err := UpsertModel(Model{ID: AllModelID, Enabled: true}); err == nil {
		t.Fatal("allmodel 不该能建成真实模型")
	}
	ep := addChannel(t, "ch", "https://example.com/v1")
	res, err := GroupModels(ep.ID, []string{"allmodel"}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 1 || res.Skipped[0] != "allmodel" {
		t.Fatalf("归组结果 = %+v", res)
	}
}

// 模型权重决定 allmodel 抽到谁的频率：99 对 1 时首个候选绝大多数是重的那一个。
func TestModelPickWeight(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	if _, err := SaveModes(true, true); err != nil {
		t.Fatal(err)
	}
	addChannel(t, "a", "https://a.example.com/v1", "heavy")
	addChannel(t, "b", "https://b.example.com/v1", "light")
	if err := SetModelWeight("heavy", 99); err != nil {
		t.Fatal(err)
	}
	if err := SetModelWeight("light", 1); err != nil {
		t.Fatal(err)
	}
	heavyFirst := 0
	for i := 0; i < 200; i++ {
		if routes := AllRoutes(); len(routes) > 0 && routes[0].canonical == "heavy" {
			heavyFirst++
		}
	}
	if heavyFirst < 150 {
		t.Fatalf("99:1 的权重下 heavy 只先手 %d/200 次", heavyFirst)
	}
}

// 总开关关着时，模式的选择必须留在文件里：否则关一次总开关再打开，
// 面板上「只开随机模型」的选择会静默变回默认值。
func TestStoredModesSurviveMasterOff(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveModes(false, true); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveSettings(false, 50); err != nil {
		t.Fatal(err)
	}
	modelMode, allMode := StoredModes()
	if modelMode || !allMode {
		t.Fatalf("存储里的模式被改动了: model=%v allmodel=%v", modelMode, allMode)
	}
	if v := viewOf(loadSettings()); v.ModeModel || v.ModeAllModel {
		t.Fatalf("总开关关着时视图不该显示任何模式在服务: %+v", v)
	}
}
