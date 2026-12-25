package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func newScopeTestServer(scopes []config.KeyModelScope) *Server {
	return &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{KeyModelScopes: scopes}}}
}

func runScopeMiddleware(s *Server, key, method, path, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if key != "" {
			c.Set("userApiKey", key)
		}
		c.Next()
	})
	r.Use(s.keyModelScopeMiddleware())
	r.GET("/v1/models", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"object": "list", "data": []gin.H{
			{"id": "deepseek-v4.1-flash-free", "object": "model", "context_length": 131072},
			{"id": "big-pickle", "object": "model", "context_length": 200000},
			{"id": "gemini-3-flash", "object": "model", "context_length": 1048576},
		}})
	})
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// 两向对照：白名单内放行、白名单外 403；没配 scope 的 key 一律不受影响。
func TestKeyModelScopeMiddleware(t *testing.T) {
	scopes := []config.KeyModelScope{{
		Key:    "sk-oc-test",
		Models: []string{"deepseek-v4.1-flash-free", "big-pickle"},
	}}
	s := newScopeTestServer(scopes)

	cases := []struct {
		name string
		key  string
		body string
		want int
	}{
		{"白名单内", "sk-oc-test", `{"model":"big-pickle","messages":[]}`, http.StatusOK},
		{"白名单外", "sk-oc-test", `{"model":"gemini-3-flash","messages":[]}`, http.StatusForbidden},
		{"无 scope 的 key", "sk-normal", `{"model":"gemini-3-flash","messages":[]}`, http.StatusOK},
		{"没带 key", "", `{"model":"gemini-3-flash","messages":[]}`, http.StatusOK},
	}
	for _, tc := range cases {
		rec := runScopeMiddleware(s, tc.key, http.MethodPost, "/v1/chat/completions", tc.body)
		if rec.Code != tc.want {
			t.Fatalf("%s: code=%d want=%d body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
		if tc.want == http.StatusForbidden {
			var got struct {
				Error struct {
					Code string `json:"code"`
					Type string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("%s: 拒答不是 JSON: %s", tc.name, rec.Body.String())
			}
			if got.Error.Code != "model_not_allowed" || got.Error.Type != "model_not_allowed" {
				t.Fatalf("%s: 拒答码不对: %+v", tc.name, got.Error)
			}
		}
	}
}

// /v1/models 必须只吐白名单，且保留上游给的元数据（context_length 之类）。
func TestKeyModelScopeModelsList(t *testing.T) {
	scopes := []config.KeyModelScope{{
		Key:    "sk-oc-test",
		Models: []string{"deepseek-v4.1-flash-free", "big-pickle"},
	}}
	s := newScopeTestServer(scopes)

	rec := runScopeMiddleware(s, "sk-oc-test", http.MethodGet, "/v1/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var doc struct {
		Object string `json:"object"`
		Data   []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("不是 JSON: %s", rec.Body.String())
	}
	if len(doc.Data) != 2 {
		t.Fatalf("应只剩 2 条，实际 %d: %+v", len(doc.Data), doc.Data)
	}
	seen := map[string]int{}
	for _, d := range doc.Data {
		seen[d.ID] = d.ContextLength
	}
	if seen["deepseek-v4.1-flash-free"] != 131072 || seen["big-pickle"] != 200000 {
		t.Fatalf("元数据丢了: %+v", seen)
	}

	// 对照：没 scope 的 key 看到完整三条。
	rec2 := runScopeMiddleware(s, "sk-normal", http.MethodGet, "/v1/models", "")
	var doc2 struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &doc2); err != nil {
		t.Fatalf("不是 JSON: %s", rec2.Body.String())
	}
	if len(doc2.Data) != 3 {
		t.Fatalf("普通 key 应看到 3 条，实际 %d", len(doc2.Data))
	}
}

// Gemini 风格目录（{"models":[{"name":"models/xxx"}]}）也要能裁。
func TestFilterModelListGeminiShape(t *testing.T) {
	scope := &config.KeyModelScope{Key: "k", Models: []string{"gemini-3-flash"}}
	raw := []byte(`{"models":[{"name":"models/gemini-3-flash","displayName":"Flash"},{"name":"models/gemini-3-pro","displayName":"Pro"}]}`)
	out, ok := filterModelList(raw, scope)
	if !ok {
		t.Fatal("Gemini 结构没被识别")
	}
	var doc struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("输出不是 JSON: %s", out)
	}
	if len(doc.Models) != 1 || doc.Models[0].Name != "models/gemini-3-flash" {
		t.Fatalf("裁剪结果不对: %+v", doc.Models)
	}
}

func TestKeyModelScopeMatchesModel(t *testing.T) {
	s := &config.KeyModelScope{Models: []string{"exact-model", "deepseek-*", "*"}}
	if !s.MatchesModel("exact-model") {
		t.Fatal("精确名应命中")
	}
	if !s.MatchesModel("deepseek-v4.1") {
		t.Fatal("前缀通配应命中")
	}
	if !s.MatchesModel("anything") {
		t.Fatal("* 应命中全部")
	}
	bare := &config.KeyModelScope{Models: []string{"only-this"}}
	if bare.MatchesModel("other") {
		t.Fatal("不该命中")
	}
	if bare.MatchesModel("") {
		t.Fatal("空模型名不该命中")
	}
	if !bare.IsWildcard() == false && bare.IsWildcard() {
		t.Fatal("没有 * 就不是通配")
	}
}
