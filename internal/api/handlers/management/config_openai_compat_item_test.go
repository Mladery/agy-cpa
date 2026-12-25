package management

// 单条增删的判据：
//  1. 只写一条 —— 文件里跟这条 provider 无关的字节不能动（这是它存在的理由）；
//  2. 走增量应用 —— 不能调用整份 reload 的钩子（那是 789 ms 的读 + 全量重建）；
//  3. 走不通时能退 —— 没有增量钩子就退到整份重载，行为回到改动前。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"gopkg.in/yaml.v3"
)

const itemTestConfig = `port: 8317
api-keys:
  - sk-a
  - sk-b
account-rate-limits:
  100: 3
  200: 3
openai-compatibility:
  - name: ais-aaaa
    base-url: http://127.0.0.1:8820/v1
    models:
      - name: app/gemini-pro
        alias: ap-aaaa-gemini-pro
  - name: ais-bbbb
    base-url: http://127.0.0.1:8820/v1
    models:
      - name: app/gemini-flash
        alias: ap-bbbb-gemini-flash
`

func newItemHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(itemTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(cfg, path, nil), path
}

func itemRequest(t *testing.T, method, target string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	var reader *strings.Reader
	if body == nil {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(string(body))
	}
	request := httptest.NewRequest(method, target, reader)
	request.Header.Set("Content-Type", "application/json")
	ctx.Request = request
	return ctx, rec
}

func readConfigFile(t *testing.T, path string) *config.Config {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("写完之后配置解析不了: %v\n%s", err, raw)
	}
	return &cfg
}

func TestPutOpenAICompatItemAppendsWithoutTouchingOtherBytes(t *testing.T) {
	h, path := newItemHandler(t)

	var incrementalCalls int
	var gotNames []string
	var gotChanged []string
	h.SetIncrementalProviderReload(func(_ context.Context, cfg *config.Config, names []string) {
		incrementalCalls++
		gotChanged = names
		gotNames = nil
		for _, item := range cfg.OpenAICompatibility {
			gotNames = append(gotNames, item.Name)
		}
	})
	// 全量钩子必须一次都不被调用：调了就等于没省下那 789 ms。
	h.SetConfigReloadHook(func(context.Context, *config.Config) {
		t.Error("单条写入触发了整份 reload")
	})

	body, err := json.Marshal(map[string]any{
		"name":            "ais-cccc",
		"base-url":        "http://127.0.0.1:8820/v1",
		"api-key-entries": []map[string]any{{"api-key": "cred_cccc", "proxy-url": "direct"}},
		"models":          []map[string]any{{"name": "app/gemini-pro", "alias": "ap-cccc-gemini-pro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, rec := itemRequest(t, http.MethodPut, "/v0/management/openai-compatibility/item", body)
	h.PutOpenAICompatItem(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，想要 200: %s", rec.Code, rec.Body.String())
	}
	if incrementalCalls != 1 {
		t.Fatalf("增量应用被调了 %d 次，想要 1", incrementalCalls)
	}
	if len(gotNames) != 3 || gotNames[2] != "ais-cccc" {
		t.Fatalf("增量钩子收到的 provider 列表 = %v", gotNames)
	}
	// 只把变动的那一条交给运行时：全量重算所有 provider 等于把省下的钱又花回去。
	if len(gotChanged) != 1 || gotChanged[0] != "ais-cccc" {
		t.Fatalf("增量钩子收到的变更名单 = %v，想要 [ais-cccc]", gotChanged)
	}

	cfg := readConfigFile(t, path)
	if len(cfg.OpenAICompatibility) != 3 {
		t.Fatalf("文件里 provider 数 = %d，想要 3", len(cfg.OpenAICompatibility))
	}
	if len(cfg.APIKeys) != 2 || len(cfg.AccountRateLimits) != 2 || cfg.Port != 8317 {
		t.Fatalf("其它设置被改了: port=%d api-keys=%d rate-limits=%d",
			cfg.Port, len(cfg.APIKeys), len(cfg.AccountRateLimits))
	}
	last := cfg.OpenAICompatibility[2]
	if last.Name != "ais-cccc" || len(last.APIKeyEntries) != 1 || last.APIKeyEntries[0].APIKey != "cred_cccc" {
		t.Fatalf("追加进去的条目不对: %+v", last)
	}
	if last.APIKeyEntries[0].ProxyURL != "direct" {
		t.Fatalf("proxy-url 丢了: %+v", last.APIKeyEntries)
	}
	// 内存里的 cfg 也要跟着变，否则同一个进程后续的 GET 会看到旧列表。
	if len(h.cfg.OpenAICompatibility) != 3 {
		t.Fatalf("内存里 provider 数 = %d，想要 3", len(h.cfg.OpenAICompatibility))
	}
}

// 同名再写一次是替换，不是又追加一条。
func TestPutOpenAICompatItemReplacesInPlace(t *testing.T) {
	h, path := newItemHandler(t)
	h.SetIncrementalProviderReload(func(context.Context, *config.Config, []string) {})

	body, err := json.Marshal(map[string]any{
		"name":            "ais-aaaa",
		"base-url":        "http://127.0.0.1:9999/v1",
		"api-key-entries": []map[string]any{{"api-key": "cred_new"}},
		"models":          []map[string]any{{"name": "app/gemini-pro", "alias": "ap-aaaa-gemini-pro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, rec := itemRequest(t, http.MethodPut, "/v0/management/openai-compatibility/item", body)
	h.PutOpenAICompatItem(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，想要 200: %s", rec.Code, rec.Body.String())
	}

	cfg := readConfigFile(t, path)
	if len(cfg.OpenAICompatibility) != 2 {
		t.Fatalf("替换后 provider 数 = %d，想要 2（追加了？）", len(cfg.OpenAICompatibility))
	}
	if cfg.OpenAICompatibility[0].Name != "ais-aaaa" || cfg.OpenAICompatibility[0].BaseURL != "http://127.0.0.1:9999/v1" {
		t.Fatalf("替换没生效或位置变了: %+v", cfg.OpenAICompatibility[0])
	}
	if cfg.OpenAICompatibility[1].Name != "ais-bbbb" {
		t.Fatalf("后一条被动了: %+v", cfg.OpenAICompatibility[1])
	}
}

// 落盘的那一份必须是 sanitize 之后的：否则文件里的写法（prefix 之类）会和
// 运行时视图分叉，下次整份重写时又会莫名其妙地变一次。
func TestPutOpenAICompatItemPersistsNormalizedEntry(t *testing.T) {
	h, path := newItemHandler(t)
	h.SetIncrementalProviderReload(func(context.Context, *config.Config, []string) {})

	body, err := json.Marshal(map[string]any{
		"name":     "  ais-pppp  ",
		"base-url": "  http://127.0.0.1:8820/v1  ",
		"prefix":   "zz/",
		"models":   []map[string]any{{"name": "app/gemini-pro", "alias": "ap-pppp-gemini-pro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, rec := itemRequest(t, http.MethodPut, "/v0/management/openai-compatibility/item", body)
	h.PutOpenAICompatItem(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，想要 200: %s", rec.Code, rec.Body.String())
	}

	cfg := readConfigFile(t, path)
	var stored *config.OpenAICompatibility
	for i := range cfg.OpenAICompatibility {
		if cfg.OpenAICompatibility[i].Name == "ais-pppp" {
			stored = &cfg.OpenAICompatibility[i]
		}
	}
	if stored == nil {
		t.Fatalf("没写进文件: %+v", cfg.OpenAICompatibility)
	}
	if stored.Prefix != "zz" {
		t.Fatalf("文件里的 prefix = %q，想要 zz", stored.Prefix)
	}
	if stored.BaseURL != "http://127.0.0.1:8820/v1" {
		t.Fatalf("文件里的 base-url = %q", stored.BaseURL)
	}
	// 内存视图和文件必须一致，否则增量写和整份写会来回抖。
	if len(h.cfg.OpenAICompatibility) != 3 || h.cfg.OpenAICompatibility[2].Prefix != stored.Prefix {
		t.Fatalf("内存视图与文件不一致: %+v", h.cfg.OpenAICompatibility)
	}
}

func TestPutOpenAICompatItemRejectsMissingName(t *testing.T) {
	h, path := newItemHandler(t)
	ctx, rec := itemRequest(t, http.MethodPut, "/v0/management/openai-compatibility/item", []byte(`{"base-url":"http://x/v1"}`))
	h.PutOpenAICompatItem(ctx)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d，想要 400", rec.Code)
	}
	if cfg := readConfigFile(t, path); len(cfg.OpenAICompatibility) != 2 {
		t.Fatalf("被拒的请求改动了文件: %d 条", len(cfg.OpenAICompatibility))
	}
}

func TestDeleteOpenAICompatItemRemovesOnlyTarget(t *testing.T) {
	h, path := newItemHandler(t)
	// 删除走整份 reload（要连带摘掉运行时那条 auth），这里只等它别炸。
	done := make(chan struct{})
	h.SetConfigReloadHook(func(context.Context, *config.Config) { close(done) })

	ctx, rec := itemRequest(t, http.MethodDelete, "/v0/management/openai-compatibility/item?name=ais-aaaa", nil)
	h.DeleteOpenAICompatItem(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，想要 200: %s", rec.Code, rec.Body.String())
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("删除后没有触发重载")
	}

	cfg := readConfigFile(t, path)
	if len(cfg.OpenAICompatibility) != 1 || cfg.OpenAICompatibility[0].Name != "ais-bbbb" {
		t.Fatalf("剩下的 provider 不对: %+v", cfg.OpenAICompatibility)
	}
	if len(cfg.APIKeys) != 2 {
		t.Fatalf("api-keys 被动了: %d", len(cfg.APIKeys))
	}
}

func TestDeleteOpenAICompatItemMissingReturns404(t *testing.T) {
	h, path := newItemHandler(t)
	ctx, rec := itemRequest(t, http.MethodDelete, "/v0/management/openai-compatibility/item?name=ais-不存在", nil)
	h.DeleteOpenAICompatItem(ctx)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 %d，想要 404", rec.Code)
	}
	if cfg := readConfigFile(t, path); len(cfg.OpenAICompatibility) != 2 {
		t.Fatalf("删不存在的条目却改动了文件: %d 条", len(cfg.OpenAICompatibility))
	}
}
