package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// key-model-scopes：让某一把客户端 key 只能看见、只能调用指定的模型。
//
// 背景：api-keys 是纯字符串数组，任何一把 key 都能打到全部上游。对外分发
// （公益站、灰度测试）时这把 key 会顺带拿到整个站的模型目录 —— 那是把上游
// 凭证池一起送出去。这里把"限模型"做成配置项，而不是另起一个网关。
//
// 两条判定缺一不可：
//   - 列表端点要裁剪，否则对方看到 300 个模型、只有 11 个能用；
//   - 调用端点要拦，否则列表能裁剪、请求照样能打穿（列表只是装饰）。

// keyScopeFor 返回当前请求所用 key 的 scope；没有则返回 nil。
//
// 用线性扫描而不是 map：scopes 通常个位数，而 cfg 指针会被整体替换，
// 建 map 反而要跟着失效重建。
func (s *Server) keyScopeFor(c *gin.Context) *config.KeyModelScope {
	if s == nil || s.cfg == nil || c == nil {
		return nil
	}
	scopes := s.cfg.KeyModelScopes
	if len(scopes) == 0 {
		return nil
	}
	raw, ok := c.Get("userApiKey")
	if !ok {
		return nil
	}
	key, _ := raw.(string)
	if key == "" {
		return nil
	}
	for i := range scopes {
		if scopes[i].Key == key {
			return &scopes[i]
		}
	}
	return nil
}

// isModelsListRequest 判断是不是模型目录端点。三种前缀都要认：
// /v1/models、/v1beta/models、/openai/v1/models。
func isModelsListRequest(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	if c.Request.Method != http.MethodGet {
		return false
	}
	return strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/models")
}

// modelListWriter 暂存 handler 的响应体，供中间件裁剪后一次性写回。
type modelListWriter struct {
	gin.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *modelListWriter) WriteHeader(code int) { w.status = code }

func (w *modelListWriter) Write(b []byte) (int, error) { return w.body.Write(b) }

func (w *modelListWriter) WriteString(s string) (int, error) { return w.body.WriteString(s) }

// filterModelList 按 scope 裁剪模型目录，保留上游给的元数据。
// 返回 false 表示这份响应结构不认识，调用方应原样透传。
func filterModelList(raw []byte, scope *config.KeyModelScope) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false
	}
	// OpenAI 风格：{"object":"list","data":[{"id":...}]}
	if dataRaw, ok := doc["data"]; ok {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(dataRaw, &items); err != nil {
			return nil, false
		}
		kept := make([]map[string]json.RawMessage, 0, len(items))
		for _, item := range items {
			var id string
			if err := json.Unmarshal(item["id"], &id); err != nil {
				continue
			}
			if scope.MatchesModel(id) {
				kept = append(kept, item)
			}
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
	// Gemini 风格：{"models":[{"name":"models/xxx"}]}
	if modelsRaw, ok := doc["models"]; ok {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(modelsRaw, &items); err != nil {
			return nil, false
		}
		kept := make([]map[string]json.RawMessage, 0, len(items))
		for _, item := range items {
			var name string
			if err := json.Unmarshal(item["name"], &name); err != nil {
				continue
			}
			if scope.MatchesModel(strings.TrimPrefix(name, "models/")) {
				kept = append(kept, item)
			}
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

// keyModelScopeMiddleware 拦住越界模型的调用，并把模型目录裁成白名单。
//
// 必须挂在鉴权之后（依赖 userApiKey）、且早于任何限流/配额中间件 ——
// 越界请求不该消耗任何额度。四个路由组都要挂，漏一个就是绕过通道。
func (s *Server) keyModelScopeMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil {
			c.Next()
			return
		}
		scope := s.keyScopeFor(c)
		if scope == nil || scope.IsWildcard() {
			c.Next()
			return
		}

		if isModelsListRequest(c) {
			orig := c.Writer
			cw := &modelListWriter{ResponseWriter: orig, status: http.StatusOK}
			c.Writer = cw
			c.Next()
			c.Writer = orig

			body := cw.body.Bytes()
			if filtered, ok := filterModelList(body, scope); ok {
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
		if model == "" {
			// 解析不到模型名的路径（例如固定模型的端点）交给下游自己判；
			// 这类端点都在上面四个组里，且都以模型名寻址，不会静默放量。
			c.Next()
			return
		}
		if !scope.MatchesModel(model) {
			allowed := strings.Join(scope.Models, ", ")
			c.JSON(http.StatusForbidden, gin.H{
				"error": gin.H{
					"message": "这把 key 只能调用：" + allowed + "；" + model + " 不在范围内。",
					"type":    "model_not_allowed",
					"code":    "model_not_allowed",
					"param":   "model",
				},
			})
			c.Abort()
			return
		}
		c.Next()
	}
}
