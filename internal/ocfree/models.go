package ocfree

// 免费模型清单的实时刷新。
//
// 原先 freeModels 是硬编码的 9 个名字。2026-11-29 对着上游
// /inference/openai/v1/models 实测：110 条模型里 10 条是免费 chat 模型，
// 其中 seaglass-alpha-free 是新上的，而配置里还躺着两条早就下线的
// longcat-2.5-free / tidepool-alpha-free。硬编码的后果是双向的：新模型
// 看不见，下线的模型调用必 404。
//
// 判据只认结构化字段，不认名字后缀：
//
//	type == "chat" 且 cost.text.input.price == 0 且 cost.text.output.price == 0
//
// big-pickle 免费但没有 -free 后缀；jev-1.13-free 有后缀却是 decision 类型
// （不能跑 chat）。按后缀筛两头都会错。

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
)

// FreeModel 是免费通道对外暴露的一条模型。Name/Description 只用于展示，
// 路由与计价一律只认 ID。
type FreeModel struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	Description   string `json:"description,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
}

type freeModelState struct {
	models   []FreeModel
	set      map[string]struct{}
	source   string // embedded | upstream
	updated  time.Time
	lastTry  time.Time
	lastErr  string
	attempts int
}

var (
	freeMu    sync.RWMutex
	freeState = seedFreeModels()

	freeHookMu sync.Mutex
	freeHook   func(added, removed []string)

	// refreshMu 保证同一时刻只有一次刷新在跑：手动触发与定时任务撞车时，
	// 后到的直接拿到「正在进行」而不是再打一次上游。
	refreshMu sync.Mutex
)

func seedFreeModels() freeModelState {
	models := make([]FreeModel, 0, len(embeddedFreeModels))
	for _, id := range embeddedFreeModels {
		models = append(models, FreeModel{ID: id})
	}
	return freeModelState{
		models:  models,
		set:     freeModelSet(models),
		source:  "embedded",
		updated: time.Now(),
	}
}

func freeModelSet(models []FreeModel) map[string]struct{} {
	set := make(map[string]struct{}, len(models))
	for _, m := range models {
		if id := strings.ToLower(strings.TrimSpace(m.ID)); id != "" {
			set[id] = struct{}{}
		}
	}
	return set
}

// ModelIDs 返回这条通道当前的模型名，供 CPA 的模型注册与并行闸判定复用。
func ModelIDs() []string {
	freeMu.RLock()
	defer freeMu.RUnlock()
	ids := make([]string, 0, len(freeState.models))
	for _, m := range freeState.models {
		ids = append(ids, m.ID)
	}
	return ids
}

// ModelDetails 返回带展示字段的快照，供 /_ocfree/v1/models 使用。
func ModelDetails() []FreeModel {
	freeMu.RLock()
	defer freeMu.RUnlock()
	return append([]FreeModel(nil), freeState.models...)
}

// IsFreeModel 判断一个模型名是否落在这条通道上。
// 中间件阶段还没有 provider 解析结果，只能按模型名判定，所以这个查找必须便宜。
func IsFreeModel(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return false
	}
	freeMu.RLock()
	defer freeMu.RUnlock()
	_, ok := freeState.set[key]
	return ok
}

// ModelSource 返回当前清单的来源：embedded（编译期兜底）或 upstream。
// 调用方靠它区分「还没刷新过」与「已经与上游对齐」，避免拿兜底清单去覆盖
// 配置里可能比它更新的条目。
func ModelSource() string {
	freeMu.RLock()
	defer freeMu.RUnlock()
	return freeState.source
}

// ModelsStatus 给管理接口用：清单、来源、上次尝试/成功时间、上次错误。
func ModelsStatus() map[string]any {
	freeMu.RLock()
	defer freeMu.RUnlock()
	models := make([]map[string]any, 0, len(freeState.models))
	for _, m := range freeState.models {
		entry := map[string]any{"id": m.ID}
		if m.Name != "" {
			entry["name"] = m.Name
		}
		if m.Description != "" {
			entry["description"] = m.Description
		}
		if m.ContextLength > 0 {
			entry["context_length"] = m.ContextLength
		}
		models = append(models, entry)
	}
	status := map[string]any{
		"models":   models,
		"count":    len(models),
		"source":   freeState.source,
		"attempts": freeState.attempts,
	}
	if !freeState.updated.IsZero() {
		status["updated"] = freeState.updated.UTC().Format(time.RFC3339)
	}
	if !freeState.lastTry.IsZero() {
		status["last_attempt"] = freeState.lastTry.UTC().Format(time.RFC3339)
	}
	if freeState.lastErr != "" {
		status["error"] = freeState.lastErr
	}
	return status
}

// SetModelChangeHook 注册清单变化回调。回调在锁外触发，可以安全地做重注册。
// 只保留一个回调；后注册的替换前一个。
func SetModelChangeHook(fn func(added, removed []string)) {
	freeHookMu.Lock()
	freeHook = fn
	freeHookMu.Unlock()
}

func fireModelChangeHook(added, removed []string) {
	if len(added) == 0 && len(removed) == 0 {
		return
	}
	freeHookMu.Lock()
	fn := freeHook
	freeHookMu.Unlock()
	if fn != nil {
		fn(added, removed)
	}
}

// modelsEndpoint 由 chat 路径推出模型清单路径：
// /inference/openai/v1/chat/completions → /inference/openai/v1/models
func modelsEndpoint() string {
	p := strings.TrimSpace(path)
	if p == "" {
		p = "/inference/openai/v1/chat/completions"
	}
	if i := strings.LastIndex(p, "/chat/completions"); i >= 0 {
		p = p[:i]
	}
	return strings.TrimRight(p, "/") + "/models"
}

type upstreamModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Type        string `json:"type"`
	Cost        struct {
		Text struct {
			Input struct {
				Price float64 `json:"price"`
			} `json:"input"`
			Output struct {
				Price float64 `json:"price"`
			} `json:"output"`
		} `json:"text"`
	} `json:"cost"`
	Limit struct {
		Context int `json:"context"`
	} `json:"limit"`
}

// parseFreeModels 只挑「chat 且输入输出都计价 0」的条目。
// 上游把计价写成嵌套结构，缓存读写价可以缺省；这里只看 input/output 的
// 基础单价，缓存价不参与判定（免费模型的缓存价同为 0，付费模型不可能只在
// 缓存上收费）。
func parseFreeModels(body []byte) ([]FreeModel, error) {
	var doc struct {
		Data []upstreamModel `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("上游模型清单不是合法 JSON: %w", err)
	}
	if len(doc.Data) == 0 {
		return nil, fmt.Errorf("上游模型清单为空")
	}
	out := make([]FreeModel, 0, 16)
	for _, m := range doc.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if m.Type != "" && !strings.EqualFold(m.Type, "chat") {
			continue
		}
		if m.Cost.Text.Input.Price != 0 || m.Cost.Text.Output.Price != 0 {
			continue
		}
		out = append(out, FreeModel{
			ID:            id,
			Name:          strings.TrimSpace(m.Name),
			Description:   strings.TrimSpace(m.Description),
			ContextLength: m.Limit.Context,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// RefreshModels 拉一次上游清单并原子替换。返回相对上一份的增删。
func RefreshModels(ctx context.Context) (added, removed []string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	refreshMu.Lock()
	defer refreshMu.Unlock()

	freeMu.Lock()
	freeState.lastTry = time.Now()
	freeState.attempts++
	freeMu.Unlock()

	target := modelsEndpoint()
	var (
		code  int
		body  []byte
		lastE error
	)
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			lastE = err
			break
		}
		proxy := ""
		if pool != nil {
			proxy = pool.pick()
		}
		code, body, lastE = modelsGet(target, proxy)
		if lastE == nil && code == http.StatusOK {
			break
		}
		if lastE == nil {
			lastE = fmt.Errorf("上游 %s 返回 %d: %s", target, code, truncate(body, 200))
		}
	}
	if lastE != nil {
		recordModelError(lastE)
		return nil, nil, lastE
	}

	models, parseErr := parseFreeModels(body)
	if parseErr != nil {
		recordModelError(parseErr)
		return nil, nil, parseErr
	}
	// 少于 3 条一律当异常：上游改格式、半截响应、被中间页拦截都会长这样。
	// 真按它替换等于把通道清空，比不刷新坏得多。
	if len(models) < 3 {
		guardErr := fmt.Errorf("上游只给出 %d 条免费模型，判为异常响应，保留现有清单", len(models))
		recordModelError(guardErr)
		return nil, nil, guardErr
	}

	added, removed = replaceModels(models, "upstream")
	return added, removed, nil
}

func replaceModels(models []FreeModel, source string) (added, removed []string) {
	freeMu.Lock()
	before := freeState.set
	next := freeModelSet(models)
	added = make([]string, 0, 4)
	removed = make([]string, 0, 4)
	for id := range next {
		if _, ok := before[id]; !ok {
			added = append(added, id)
		}
	}
	for id := range before {
		if _, ok := next[id]; !ok {
			removed = append(removed, id)
		}
	}
	freeState.models = models
	freeState.set = next
	freeState.source = source
	freeState.updated = time.Now()
	freeState.lastErr = ""
	freeMu.Unlock()

	sort.Strings(added)
	sort.Strings(removed)
	if len(added) > 0 || len(removed) > 0 {
		log.Printf("ocfree: 免费模型清单已对齐上游 %d 条（新增 %v，下线 %v）", len(models), added, removed)
	}
	return added, removed
}

func recordModelError(err error) {
	freeMu.Lock()
	freeState.lastErr = err.Error()
	freeMu.Unlock()
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// modelsGet 用与 chat 完全相同的 ClientHello 与出口去打模型清单。
// 清单端点目前不校验指纹（curl 也能拿到 200），但出口要一致：同一个槽位
// 在 A 出口能通、B 出口被墙时，清单与推理必须看到同一个结果。
func modelsGet(target, proxy string) (int, []byte, error) {
	specMu.Lock()
	spec, err := buildSpec()
	specMu.Unlock()
	if err != nil {
		return 0, nil, err
	}
	conn, err := dialUpstream(proxy)
	if err != nil {
		return 0, nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(60 * time.Second))

	u := utls.UClient(conn, &utls.Config{ServerName: "opencode.ai"}, utls.HelloCustom)
	if err := u.ApplyPreset(spec); err != nil {
		return 0, nil, err
	}
	if err := u.Handshake(); err != nil {
		return 0, nil, err
	}

	host, _, _ := net.SplitHostPort(upstream)
	// 这里**不能**用 currentSession()：线上配的是 session-rotate: 1，每次调用
	// 都会消耗并轮转当日会话名额，而清单请求根本不进推理、不需要会话。
	// 用一个一次性的、形状合法的 id 即可（服务端只校验 ses_ + 26 位混合）。
	probeSession := "ses_" + randomID(26)
	head := "GET " + target + " HTTP/1.1" + crlf +
		"Authorization: Bearer public" + crlf +
		"User-Agent: opencode/latest/2.4.0/cli" + crlf +
		"x-opencode-client: cli" + crlf +
		"x-opencode-project: " + currentProject() + crlf +
		"x-opencode-session: " + probeSession + crlf +
		"x-opencode-session-id: " + probeSession + crlf +
		"x-session-affinity: " + probeSession + crlf +
		"x-session-id: " + probeSession + crlf +
		"Accept: application/json" + crlf +
		"Accept-Encoding: identity" + crlf +
		"Host: " + host + crlf +
		"Connection: close" + crlf + crlf
	if _, err := u.Write([]byte(head)); err != nil {
		return 0, nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(u), nil)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		zr, zerr := gzip.NewReader(bytes.NewReader(raw))
		if zerr == nil {
			if plain, derr := io.ReadAll(io.LimitReader(zr, 8<<20)); derr == nil {
				raw = plain
			}
			zr.Close()
		}
	}
	return resp.StatusCode, raw, nil
}

// modelsIntervalFromEnv 允许运维调整清单刷新节奏，默认 10 分钟、下限 1 分钟。
// 清单端点不参与计费也没有 hfcr 窗口，频率只受「别把上游当监控打」约束。
func modelsIntervalFromEnv() time.Duration {
	const def = 10 * time.Minute
	raw := strings.TrimSpace(os.Getenv("OCFREE_MODELS_INTERVAL"))
	if raw == "" {
		return def
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed < time.Minute {
		log.Printf("ocfree: OCFREE_MODELS_INTERVAL=%q 无效，用默认 %s", raw, def)
		return def
	}
	return parsed
}

// StartModelRefresher 起后台刷新。首次延迟 25 秒，避开启动时的凭证预热。
func StartModelRefresher(ctx context.Context, interval time.Duration) {
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = modelsIntervalFromEnv()
	}
	log.Printf("ocfree: 免费模型清单每 %s 刷新一次（上游 %s）", interval, modelsEndpoint())
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(25 * time.Second):
		}
		for {
			added, removed, err := RefreshModels(ctx)
			if err != nil {
				log.Printf("ocfree: 免费模型清单刷新失败: %v", err)
			} else if len(added) > 0 || len(removed) > 0 {
				fireModelChangeHook(added, removed)
			}
			next := interval
			if d := time.Duration(float64(interval) * (0.8 + 0.4*rand.Float64())); d > time.Minute {
				next = d
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(next):
			}
		}
	}()
}
