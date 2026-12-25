package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// gemapp 通道的账户隔离。
//
// 背景：robin-* 模型跑的是作者自己浏览器里 gemini.google.com 的额度，那条
// WebSocket 连接是用**某一把 API key** 建立并鉴权的。所以这条通道必须满足两件事：
//
//  1. 别人的请求不能落到我的浏览器上（否则等于替我烧额度、甚至读我的会话）；
//  2. 我没连浏览器时，我的模型列表里不该出现 robin-*（否则用户会看到一堆
//     调用必然失败的模型，还以为是网关坏了）。
//
// 第 1 条的主闸在调度器（authSelectionEligibility.allows），这里补的是请求入口
// 的**明确拒绝**——调度器只会说"没有可用凭证"，用户看不出是隔离在起作用。
// 第 2 条只能在这里做：模型目录是全局注册表，与请求者身份无关。

// callerOwnsGemApp reports whether the current request's key has a live browser
// connection. An empty key (unauthenticated path) never owns one.
func (s *Server) callerOwnsGemApp(c *gin.Context) bool {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil || c == nil {
		return false
	}
	key := strings.TrimSpace(c.GetString("userApiKey"))
	if key == "" {
		return false
	}
	for _, auth := range s.handlers.AuthManager.List() {
		if !coreauth.IsGemAppAuthOwnedBy(auth, key) {
			continue
		}
		if auth.Disabled || auth.Status != coreauth.StatusActive {
			continue
		}
		return true
	}
	return false
}

// callerGemAppModels returns the robin-* identifiers served by the caller's own
// browser connections.
//
// The catalogue endpoint aggregates every client in the global registry, so a
// caller who owns one browser would otherwise see the robin-* entries of every
// other connection too — models that are visible but impossible to call,
// because credential selection refuses another account's browser. The set
// returned here is what the caller may actually see and use.
func (s *Server) callerGemAppModels(c *gin.Context) map[string]struct{} {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil || c == nil {
		return nil
	}
	key := strings.TrimSpace(c.GetString("userApiKey"))
	if key == "" {
		return nil
	}
	reg := registry.GetGlobalRegistry()
	allowed := make(map[string]struct{})
	for _, auth := range s.handlers.AuthManager.List() {
		if auth == nil || auth.Disabled || auth.Status != coreauth.StatusActive {
			continue
		}
		if !coreauth.IsGemAppAuthOwnedBy(auth, key) {
			continue
		}
		for _, model := range reg.GetModelsForClient(auth.ID) {
			if model == nil {
				continue
			}
			if id := strings.ToLower(strings.TrimSpace(model.ID)); id != "" {
				allowed[id] = struct{}{}
			}
		}
	}
	return allowed
}

// gemappIsolationMiddleware rejects robin-* calls from keys that own no browser
// connection, and trims robin-* out of model lists for those same keys.
//
// It must run after authentication (it reads userApiKey) and before any quota or
// rate-limit middleware, so a rejected call consumes nothing.
func (s *Server) gemappIsolationMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil {
			c.Next()
			return
		}
		owns := s.callerOwnsGemApp(c)

		if isModelsListRequest(c) {
			// Always filter: entries hidden here are the ones the caller cannot
			// call. A caller with no browser keeps its old behaviour (every
			// robin-* entry dropped), and one with a browser sees only its own.
			allowed := s.callerGemAppModels(c)
			orig := c.Writer
			cw := &modelListWriter{ResponseWriter: orig, status: http.StatusOK}
			c.Writer = cw
			c.Next()
			c.Writer = orig

			body := cw.body.Bytes()
			if filtered, ok := filterGemAppModels(body, allowed); ok {
				body = filtered
			}
			if cw.status == 0 {
				cw.status = http.StatusOK
			}
			orig.WriteHeader(cw.status)
			if len(body) > 0 {
				_, _ = orig.Write(body)
			}
			return
		}

		model := readRequestBodyModel(c)
		if model != "" && executor.IsGemAppModel(model) && !owns {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": gin.H{
					"message": "robin- 开头的模型走的是你自己浏览器里 gemini.google.com 的额度，这条 key 当前没有已连接的浏览器。" +
						"先在门户下载扩展、填上这把 key、打开一个 Gemini 标签页，模型列表里才会出现它们。",
					"type":  "model_not_allowed",
					"code":  "gemapp_not_connected",
					"param": "model",
				},
			})
			return
		}
		c.Next()
	}
}

// filterGemAppModels drops robin-* entries the caller cannot call.
//
// allowed holds the identifiers served by the caller's own browser connections;
// nil means "no browser", which hides every robin-* entry. Non-robin entries are
// never touched. Returns false when the payload is not a shape we recognise
// (the caller then passes it through untouched, same contract as
// filterModelList).
func filterGemAppModels(raw []byte, allowed map[string]struct{}) ([]byte, bool) {
	keepRobin := func(id string) bool {
		id = strings.ToLower(strings.TrimSpace(id))
		_, ok := allowed[id]
		return ok
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false
	}
	if dataRaw, ok := doc["data"]; ok {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(dataRaw, &items); err != nil {
			return nil, false
		}
		kept := make([]map[string]json.RawMessage, 0, len(items))
		for _, item := range items {
			var id string
			// Unknown-shaped entries are kept: this filter's only job is to hide
			// robin-*, and guessing wrong here would empty the catalogue (the
			// codex client catalogue, for one, is keyed by "slug").
			if err := json.Unmarshal(item["id"], &id); err != nil {
				kept = append(kept, item)
				continue
			}
			if executor.IsGemAppModel(id) && !keepRobin(id) {
				continue
			}
			kept = append(kept, item)
		}
		newData, err := json.Marshal(kept)
		if err != nil {
			return nil, false
		}
		doc["data"] = newData
		out, err := json.Marshal(doc)
		if err != nil {
			return nil, false
		}
		return out, true
	}
	if modelsRaw, ok := doc["models"]; ok {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(modelsRaw, &items); err != nil {
			return nil, false
		}
		kept := make([]map[string]json.RawMessage, 0, len(items))
		for _, item := range items {
			var name string
			if err := json.Unmarshal(item["name"], &name); err != nil {
				kept = append(kept, item)
				continue
			}
			id := strings.TrimPrefix(name, "models/")
			if executor.IsGemAppModel(id) && !keepRobin(id) {
				continue
			}
			kept = append(kept, item)
		}
		newModels, err := json.Marshal(kept)
		if err != nil {
			return nil, false
		}
		doc["models"] = newModels
		out, err := json.Marshal(doc)
		if err != nil {
			return nil, false
		}
		return out, true
	}
	return nil, false
}
