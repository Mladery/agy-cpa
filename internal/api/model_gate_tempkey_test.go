package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/tempkeys"
)

// openTestGate arms the store and returns the deadline it granted.
func openTestGate(t *testing.T, st *modelGateStore, now time.Time) time.Time {
	t.Helper()
	st.mu.Lock()
	st.openLocked(now)
	deadline := st.state.ExpiresAt
	st.mu.Unlock()
	return deadline
}

func TestIssueRequiresOpenGate(t *testing.T) {
	st := withTestModelGate(t, defaultModelGateConfig())
	t.Cleanup(tempkeys.Clear)

	// 关着 → 必须拒，且理由要是"闸门没开"（面向访客最有用的一条）
	_, err := st.issueTempKey("1.2.3.4", "访客", time.Now())
	if err == nil {
		t.Fatalf("关闸时必须拒绝签发临时 key")
	}
	var te *tempKeyError
	if !asTempKeyError(err, &te) || te.Code != "temp_key_gate_closed" {
		t.Fatalf("拒绝理由应是 temp_key_gate_closed，实际 %v", err)
	}
	if tempkeys.Count() != 0 {
		t.Fatalf("被拒的签发不该留下任何 key，实际 %d 个", tempkeys.Count())
	}
}

func TestIssueRejectedWhenChannelDisabled(t *testing.T) {
	cfg := defaultModelGateConfig()
	off := false
	cfg.TempKeyEnabled = &off
	st := withTestModelGate(t, cfg)
	t.Cleanup(tempkeys.Clear)
	openTestGate(t, st, time.Now())

	_, err := st.issueTempKey("1.2.3.4", "访客", time.Now())
	var te *tempKeyError
	if !asTempKeyError(err, &te) || te.Code != "temp_key_disabled" {
		t.Fatalf("通道关闭时应报 temp_key_disabled，实际 %v", err)
	}
}

func TestIssuedKeyAuthenticatesAndDiesWithTheGate(t *testing.T) {
	st := withTestModelGate(t, defaultModelGateConfig())
	t.Cleanup(tempkeys.Clear)
	openTestGate(t, st, time.Now())

	entry, err := st.issueTempKey("1.2.3.4", "访客", time.Now())
	if err != nil {
		t.Fatalf("开闸时应能签发：%v", err)
	}
	if !strings.HasPrefix(entry.Key, modelGateTempKeyPrefix) {
		t.Fatalf("临时 key 应带可识别前缀，实际 %q", entry.Key)
	}
	if _, ok := tempkeys.Lookup(entry.Key); !ok {
		t.Fatalf("签发后鉴权层应立刻认这把 key")
	}

	// 手动关闸 → 统一销毁
	st.applyAction("close", time.Now())
	if _, ok := tempkeys.Lookup(entry.Key); ok {
		t.Fatalf("关闸后临时 key 仍然可用 —— 「统一销毁」没生效")
	}
	if n := tempkeys.Count(); n != 0 {
		t.Fatalf("关闸后应一把不剩，实际 %d 把", n)
	}
}

// 倒计时归零自动关闸也必须销毁。这是最容易漏的一条路径：
// 手动关会记得测，自动关常常被忘掉，而它恰恰是**最常发生**的那条。
func TestExpiryAlsoDestroysTempKeys(t *testing.T) {
	st := withTestModelGate(t, defaultModelGateConfig())
	t.Cleanup(tempkeys.Clear)
	deadline := openTestGate(t, st, time.Now())

	entry, err := st.issueTempKey("1.2.3.4", "访客", time.Now())
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}
	if _, ok := tempkeys.Lookup(entry.Key); !ok {
		t.Fatalf("前置条件：key 应可用")
	}

	// 把时钟推到窗口之外，触发自动关闸
	st.mu.Lock()
	st.expireLocked(deadline.Add(time.Second))
	open := st.state.Open
	st.mu.Unlock()

	if open {
		t.Fatalf("超时后闸门应已关闭")
	}
	if _, ok := tempkeys.Lookup(entry.Key); ok {
		t.Fatalf("超时自动关闸后临时 key 仍然可用 —— 销毁漏了自动化那条路径")
	}
}

// 开新一轮时，上一轮残留的 key 必须不能复活。
// 残留来自"进程被 kill、没走到 closeLocked"，所以不能只靠 close 保证。
func TestOpenClearsLeftoverKeysFromPreviousRound(t *testing.T) {
	st := withTestModelGate(t, defaultModelGateConfig())
	t.Cleanup(tempkeys.Clear)
	openTestGate(t, st, time.Now())
	first, err := st.issueTempKey("1.2.3.4", "访客", time.Now())
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}

	// 伪造"进程被杀过"：状态里留着 key，但没人调 closeLocked。
	st.mu.Lock()
	leftover := st.state.TempKeys
	st.state.Open = false
	st.mu.Unlock()
	if len(leftover) == 0 {
		t.Fatalf("前置条件：应有一把残留 key")
	}

	openTestGate(t, st, time.Now())
	if _, ok := tempkeys.Lookup(first.Key); ok {
		t.Fatalf("新一轮开启后上一轮的 key 复活了")
	}
	st.mu.Lock()
	n := len(st.state.TempKeys)
	st.mu.Unlock()
	if n != 0 {
		t.Fatalf("新一轮应清空上一轮残留，实际还剩 %d 把", n)
	}
}

// 单把 key 的过期时间绝不能晚于闸门本身 —— 这是"推车结束统一销毁"的兜底：
// 就算有人忘了关闸门，key 也不会活得比这一轮久。
func TestTempKeyNeverOutlivesTheRound(t *testing.T) {
	st := withTestModelGate(t, defaultModelGateConfig())
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	deadline := openTestGate(t, st, now)

	entry, err := st.issueTempKey("1.2.3.4", "访客", now)
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}
	if !entry.ExpiresAt.Equal(deadline) {
		t.Fatalf("TTL=0 时应与闸门同刻到期：key=%v gate=%v", entry.ExpiresAt, deadline)
	}

	// 设成比闸门长得多，仍然不能超过闸门
	cfg := defaultModelGateConfig()
	cfg.TempKeyTTLMinutes = 60 * 24 * 7
	st.setConfig(cfg)
	// 用 openTestGate 返回的原始 time.Time 比较，不要用 snapshot 里的 RFC3339
	// 字符串 —— 那个只精确到秒，会把"同一时刻"比出 0.1 秒的差，属于测试自身的错。
	strictDeadline := openTestGate(t, st, now)
	entry2, err := st.issueTempKey("1.2.3.4", "访客", now)
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}
	if entry2.ExpiresAt.After(strictDeadline) {
		t.Fatalf("key 的过期时间 %v 晚于闸门 %v —— 兜底失效", entry2.ExpiresAt, strictDeadline)
	}
	if !entry2.ExpiresAt.Equal(strictDeadline) {
		t.Fatalf("TTL 比本轮长时，过期时间应被夹到闸门时刻 %v，实际 %v", strictDeadline, entry2.ExpiresAt)
	}
}

// TTL 比闸门短时，以 TTL 为准（运营想"一把 key 只给 10 分钟"时靠这个）。
func TestTempKeyTTLCapsShorterThanTheRound(t *testing.T) {
	cfg := defaultModelGateConfig()
	cfg.TempKeyTTLMinutes = 10
	st := withTestModelGate(t, cfg)
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	openTestGate(t, st, now)

	entry, err := st.issueTempKey("1.2.3.4", "访客", now)
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}
	want := now.Add(10 * time.Minute)
	if diff := entry.ExpiresAt.Sub(want); diff > time.Second || diff < -time.Second {
		t.Fatalf("TTL=10min 时过期时间应为 %v，实际 %v", want, entry.ExpiresAt)
	}
}

func TestTotalAndPerSourceLimits(t *testing.T) {
	cfg := defaultModelGateConfig()
	cfg.MaxTempKeys = 2
	cfg.MaxTempKeysPerSource = 1
	st := withTestModelGate(t, cfg)
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	openTestGate(t, st, now)

	if _, err := st.issueTempKey("1.1.1.1", "访客", now); err != nil {
		t.Fatalf("第一把应成功：%v", err)
	}
	// 同一来源第二把 → 按来源拒
	_, err := st.issueTempKey("1.1.1.1", "访客", now)
	var te *tempKeyError
	if !asTempKeyError(err, &te) || te.Code != "temp_key_source_limit" {
		t.Fatalf("同一来源应被 per-source 限制挡住，实际 %v", err)
	}
	// 换来源 → 可以，但总量只剩 1
	if _, err := st.issueTempKey("2.2.2.2", "访客", now); err != nil {
		t.Fatalf("第二个来源应成功：%v", err)
	}
	// 总量满了
	_, err = st.issueTempKey("3.3.3.3", "访客", now)
	if !asTempKeyError(err, &te) || te.Code != "temp_key_limit" {
		t.Fatalf("总量应被限制挡住，实际 %v", err)
	}
	if tempkeys.Count() != 2 {
		t.Fatalf("应恰好 2 把，实际 %d", tempkeys.Count())
	}
}

// 反向对照：限制不能把"第一把"也挡掉（否则检查恒假，功能直接不可用）。
func TestLimitsDoNotBlockTheFirstKey(t *testing.T) {
	cfg := defaultModelGateConfig()
	cfg.MaxTempKeys = 1
	cfg.MaxTempKeysPerSource = 1
	st := withTestModelGate(t, cfg)
	t.Cleanup(tempkeys.Clear)
	openTestGate(t, st, time.Now())

	if _, err := st.issueTempKey("9.9.9.9", "访客", time.Now()); err != nil {
		t.Fatalf("反向对照失败：第一把就该能发出来，实际 %v", err)
	}
}

// 空 source 不做 per-source 限制：没有来源就等于没有身份，
// 按它限流会把所有访客算成同一个来源，比不限更糟。
func TestEmptySourceStillIssues(t *testing.T) {
	cfg := defaultModelGateConfig()
	cfg.MaxTempKeysPerSource = 1
	st := withTestModelGate(t, cfg)
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	openTestGate(t, st, now)

	for i := 0; i < 3; i++ {
		if _, err := st.issueTempKey("", "访客", now); err != nil {
			t.Fatalf("空来源第 %d 把应成功（不该被 per-source 挡住）：%v", i+1, err)
		}
	}
}

// 重启后：落盘的临时 key 必须仍然可用，且面板数字要对得上。
// 否则用户会看到"面板说有 key、实际 401"—— 比直接销毁更难查。
func TestTempKeysSurviveRestart(t *testing.T) {
	cfg := defaultModelGateConfig()
	cfg.InitMinutes = 60
	st := withTestModelGate(t, cfg)
	t.Cleanup(tempkeys.Clear)
	openTestGate(t, st, time.Now())
	entry, err := st.issueTempKey("1.2.3.4", "访客", time.Now())
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}
	path := st.path

	// 模拟进程重启：清空注册表 + 用同一个文件重建 store
	tempkeys.Clear()
	if _, ok := tempkeys.Lookup(entry.Key); ok {
		t.Fatalf("前置条件：清空后不该认这把 key")
	}
	revived := &modelGateStore{path: path, pathSet: true}
	t.Cleanup(revived.haltFlusher)
	prev := modelGate
	modelGate = revived
	t.Cleanup(func() { modelGate = prev })

	if _, ok := tempkeys.Lookup(entry.Key); ok {
		t.Fatalf("换 store 但还没 load 时不该已经认这把 key（说明检查恒真）")
	}
	revived.initAtStartup()
	if _, ok := tempkeys.Lookup(entry.Key); !ok {
		t.Fatalf("启动 load 之后落盘的临时 key 应恢复可用")
	}
	if got := revived.snapshot(time.Now()).TempKeyCount; got != 1 {
		t.Fatalf("面板应显示 1 把 key，实际 %d", got)
	}
}

// revoke-all 是运营的止血阀：必须立刻生效，且**不能**顺手把闸门关掉
// （那会连累所有正常用户）。
func TestRevokeAllKeepsTheGateOpen(t *testing.T) {
	st := withTestModelGate(t, defaultModelGateConfig())
	t.Cleanup(tempkeys.Clear)
	openTestGate(t, st, time.Now())
	a, _ := st.issueTempKey("1.1.1.1", "访客", time.Now())
	b, _ := st.issueTempKey("2.2.2.2", "访客", time.Now())

	n := st.revokeTempKeys()
	if n != 2 {
		t.Fatalf("应销毁 2 把，实际 %d", n)
	}
	if _, ok := tempkeys.Lookup(a.Key); ok {
		t.Fatalf("a 应已失效")
	}
	if _, ok := tempkeys.Lookup(b.Key); ok {
		t.Fatalf("b 应已失效")
	}
	if !st.snapshot(time.Now()).Open {
		t.Fatalf("revoke-all 不该把闸门也关掉")
	}
	// 止血之后还能继续发新的
	if _, err := st.issueTempKey("3.3.3.3", "访客", time.Now()); err != nil {
		t.Fatalf("止血后应能继续签发：%v", err)
	}
}

// ---------------------------------------------------------------------------
// 作用域中间件 —— 「只能调生图模型」
// ---------------------------------------------------------------------------

func scopeEngine(t *testing.T, kind string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	server := &Server{}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		if kind != "" {
			c.Set("accessMetadata", map[string]string{"kind": kind})
			c.Set("userApiKey", "sk-under-test")
		}
		c.Next()
	})
	engine.Use(server.tempKeyScopeMiddleware())
	engine.Any("/*any", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	return engine
}

func doScope(t *testing.T, engine *gin.Engine, method, path, body string, contentType string) int {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	return w.Code
}

func TestTempKeyScopeBlocksNonImageTraffic(t *testing.T) {
	withTestModelGate(t, defaultModelGateConfig())
	engine := scopeEngine(t, "temp")

	blocked := []struct {
		name, method, path, body string
	}{
		{"聊天模型", http.MethodPost, "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`},
		{"生图端点上的别的模型", http.MethodPost, "/v1/images/generations", `{"model":"gpt-image-1","prompt":"x"}`},
		{"未知端点", http.MethodPost, "/v1/embeddings", `{"model":"text-embedding-3"}`},
		{"换掉图片名字碰运气", http.MethodPost, "/v1/images/generations-x", `{"model":"Qwen-Image-2.1"}`},
	}
	for _, tc := range blocked {
		if code := doScope(t, engine, tc.method, tc.path, tc.body, "application/json"); code != http.StatusForbidden {
			t.Fatalf("%s 应被 403 拦住，实际 %d", tc.name, code)
		}
	}
}

// 反向对照：该放行的必须放行，否则"拦住"是恒真的，功能等于不可用。
func TestTempKeyScopeAllowsTheImageModel(t *testing.T) {
	withTestModelGate(t, defaultModelGateConfig())
	engine := scopeEngine(t, "temp")

	allowed := []struct {
		name, method, path, body string
	}{
		{"生图（别名）", http.MethodPost, "/v1/images/generations", `{"model":"Qwen-Image-2.1","prompt":"x"}`},
		{"生图（上游 id）", http.MethodPost, "/v1/images/generations", `{"model":"Qwen/Qwen-Image-2.1","prompt":"x"}`},
		{"取回图片", http.MethodGet, "/v1/images/img_abc/content", ""},
		{"只读模型列表", http.MethodGet, "/v1/models", ""},
	}
	for _, tc := range allowed {
		if code := doScope(t, engine, tc.method, tc.path, tc.body, "application/json"); code != http.StatusOK {
			t.Fatalf("%s 应放行，实际 %d", tc.name, code)
		}
	}
}

// 静态 key 完全不受这套限制影响 —— 中间件只认 kind=temp。
// 这条是防止"为了加临时 key，把老用户的权限也收窄了"。
func TestStaticKeyIsNotScoped(t *testing.T) {
	withTestModelGate(t, defaultModelGateConfig())
	engine := scopeEngine(t, "static")
	if code := doScope(t, engine, http.MethodPost, "/v1/chat/completions",
		`{"model":"gpt-5","messages":[]}`, "application/json"); code != http.StatusOK {
		t.Fatalf("静态 key 不该被作用域限制拦住，实际 %d", code)
	}
}

func TestMultipartEditsModelIsExtracted(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "gpt-image-1")
	_ = mw.WriteField("prompt", "make it blue")
	fw, _ := mw.CreateFormFile("image", "a.png")
	_, _ = fw.Write([]byte("not-a-real-png"))
	_ = mw.Close()

	got := modelFromMultipartForm(buf.Bytes())
	if got != "gpt-image-1" {
		t.Fatalf("multipart 里的 model 没解析出来，得到 %q", got)
	}

	withTestModelGate(t, defaultModelGateConfig())
	engine := scopeEngine(t, "temp")
	if code := doScope(t, engine, http.MethodPost, "/v1/images/edits",
		buf.String(), mw.FormDataContentType()); code != http.StatusForbidden {
		t.Fatalf("multipart 指定了非生图模型时应被拦住，实际 %d", code)
	}
}

// 反向对照：multipart 里没有 model 字段时不能"解析出"任何东西
// （否则一个恒返回非空串的实现会误伤所有 edits 请求）。
func TestMultipartWithoutModelFieldYieldsEmpty(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "no model here")
	_ = mw.Close()
	if got := modelFromMultipartForm(buf.Bytes()); got != "" {
		t.Fatalf("没有 model 字段时应返回空，实际 %q", got)
	}
	if got := modelFromMultipartForm(nil); got != "" {
		t.Fatalf("空 body 应返回空，实际 %q", got)
	}
	if got := modelFromMultipartForm([]byte(`{"model":"x"}`)); got != "" {
		t.Fatalf("非 multipart 的 JSON 不该被当成表单解析，实际 %q", got)
	}
}

func TestTempKeyAllowedPathTable(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/v1/images/generations", true},
		{http.MethodPost, "/v1/images/edits", true},
		{http.MethodGet, "/v1/images/abc/content", true},
		{http.MethodGet, "/v1/models", true},
		{http.MethodDelete, "/v1/images/generations", false},
		{http.MethodPost, "/v1/chat/completions", false},
		{http.MethodGet, "/v1/images/abc/thumbnail", false},
		{http.MethodGet, "/v1/images/a/b/content", false},
		{http.MethodGet, "/v1/images//content", false},
		{http.MethodGet, "/v1/models/gpt-5", false},
		{http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", false},
	}
	for _, tc := range cases {
		if got := tempKeyAllowedPath(tc.method, tc.path); got != tc.want {
			t.Fatalf("%s %s = %v，期望 %v", tc.method, tc.path, got, tc.want)
		}
	}
}

// asTempKeyError 是 errors.As 的小包装，避免测试文件到处 import errors。
func asTempKeyError(err error, target **tempKeyError) bool {
	te, ok := err.(*tempKeyError)
	if ok {
		*target = te
	}
	return ok
}
