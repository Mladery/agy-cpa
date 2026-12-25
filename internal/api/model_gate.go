package api

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/tempkeys"
	log "github.com/sirupsen/logrus"
)

// ---------------------------------------------------------------------------
// 模型闸门 —— 「推车」模式
// ---------------------------------------------------------------------------
//
// 干什么：让一个模型**默认不可用**，管理员在面板点按钮开门；开门后按「推车」
// 规则决定它还能开多久 ——
//   1. 开门即得到 InitMinutes 分钟的初始时长；
//   2. 此后**每成功出图一次**给总进度加 StepPercent；
//   3. 进度经过 33% / 66% / 100% 时，各延长 CheckpointHours 小时；
//   4. 推满 100% → 发完最后一档奖励后**回到起点**，开始下一圈（Lap++）；
//   5. 倒计时归零 → 自动关门并重置，**然后就停在那里，不会自己再开** ——
//      下一轮必须由管理员重新点按钮（用户 2026-10-07 的原话：
//      「时间耗尽就停止，等我手动下一次开启」）。
//
//   所以这个闸门的"自动"只体现在**关**上：开永远是人为的。
//   这样限时开放不会因为有人刷进度而无限延长 —— 延长只能在开门后的窗口内、
//   通过检查点发生，且窗口一到就归零。
//
// 为什么闸门必须在这一层（gin 中间件）而不是门户页：
//   门户页只是**展示**。真正能挡住调用的是请求链路 —— 拿到 API key 的人
//   直接打 /v1/images/generations 就能绕过任何前端。所以拒绝必须发生在这里。
//
// 为什么挂在 /v1 group：chat/completions 与 images/generations、images/edits
//   共用同一条中间件链，一处注册就全覆盖（拒绝和计数都只需要一个挂点）。
//
// 计数口径（用户 2026-10-07 定的，别再改）：
//   · 只有 **2xx** 才算一次 —— 失败 / 超时 / 被拒都不算，免得刷失败请求推进度；
//   · 按人去重：同一用户 CooldownSeconds 秒内只计一次。
//     15 秒 × 0.05%/次 意味着一个人**卡着冷却**连续刷也要 8 小时以上才能推满，
//     所以"一个人把车推到底"实际上被冷却挡住了。
//
// ⚠️ 这是一个**有状态**的闸门，所以状态必须落盘：否则每次重启（或管理端保存
//    配置触发的热重载）都会把进度和剩余时间清掉。落盘沿用本仓库既有写法：
//    tmp + os.Rename 原子替换，后台 ticker 定期 flush。
// ---------------------------------------------------------------------------

// modelGateFileEnv overrides where the convoy state is persisted.
// Defaults to <log dir>/model-gate.json.
const modelGateFileEnv = "CPA_MODEL_GATE_FILE"

// modelGateFlushInterval bounds how much convoy progress a crash can lose.
// The state is a single small object, so flushing often is nearly free.
// It is a var (not a const) so the test binary can park the persist loop —
// production never changes it.
var modelGateFlushInterval = 10 * time.Second

// modelGateConfig is the operator-editable half: everything the panel can set.
// Fields that are zero/absent are filled from defaults by normalize(), so a
// partially written or hand-edited file can never produce a zero-length window.
type modelGateConfig struct {
	// Models matched case-insensitively; a request hits the gate when its model
	// equals an entry or contains it. Both the exposed alias and the upstream id
	// are listed by default so either name is gated.
	Models []string `json:"models"`
	// InitMinutes is the window granted the moment the gate is opened.
	InitMinutes float64 `json:"init_minutes"`
	// StepPercent is how much one *successful* generation pushes the cart.
	StepPercent float64 `json:"step_percent"`
	// CheckpointHours is granted once per checkpoint crossed.
	CheckpointHours float64 `json:"checkpoint_hours"`
	// Checkpoints are progress percentages, ascending. 33/66/100 by default.
	Checkpoints []float64 `json:"checkpoints"`
	// CooldownSeconds de-duplicates repeat contributions from one user.
	// Negative means "no cooldown at all" (documented escape hatch).
	CooldownSeconds float64 `json:"cooldown_seconds"`

	// RPMLimit and MaxConcurrency are **placeholders on purpose**: the operator
	// asked for the fields to exist on the panel now, while enforcement is
	// deliberately not wired up yet ("暂时这个模型不设 RPM 和并发限制，但必须留面板").
	// They are persisted so the operator's intent is not lost, and the API
	// reports rpm_enforced=false so the panel can say so out loud instead of
	// letting someone believe a limit is active when it is not.
	RPMLimit       int `json:"rpm_limit"`
	MaxConcurrency int `json:"max_concurrency"`

	// ---- 临时授权通道（推车开放期间给未注册访客发 key）----
	//
	// TempKeyEnabled 用**指针**是有意的：缺省（老状态文件、或还不认识这个
	// 字段的面板）必须解释成"开"，而不是 Go 零值的 false —— 运营要的就是
	// "闸门一开，临时通道就在"。用普通 bool 会把"没写"和"明确关掉"混成
	// 同一个值，那种静默关闭正是最难查的一类故障。
	TempKeyEnabled *bool `json:"temp_key_enabled"`
	// TempKeyTTLMinutes 是单把 key 的生命上限；0 = 不单独过期，活到本轮闸门
	// 关闭为止（用户要的「推车结束后统一销毁」就是这个语义）。
	TempKeyTTLMinutes float64 `json:"temp_key_ttl_minutes"`
	// MaxTempKeys 是同时存活的上限。0/缺省 → 默认值；**负数 = 不限**
	// （与 CooldownSeconds 的"负数是逃生舱"约定保持一致）。
	MaxTempKeys int `json:"max_temp_keys"`
	// MaxTempKeysPerSource 限制同一个来源（网关传进来的 IP 提示）能同时持有
	// 几把 —— 防止一个人把额度刷干。0/缺省 → 默认值；负数 = 不限。
	MaxTempKeysPerSource int `json:"max_temp_keys_per_source"`
}

// tempKeyEntry is one temporary credential as persisted. It is stored inside the
// gate state on purpose: 用户要的是「推车结束后**统一销毁**」，把两者的生命周期
// 绑在同一个对象里，就没有"闸门关了、key 还活着"这种中间态可钻。
type tempKeyEntry struct {
	Key       string    `json:"key"`
	Label     string    `json:"label,omitempty"`
	Source    string    `json:"source,omitempty"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Calls     int64     `json:"calls,omitempty"`
}

// modelGateState is what actually gets persisted: config + the live convoy.
type modelGateState struct {
	Config    modelGateConfig `json:"config"`
	Open      bool            `json:"open"`
	OpenedAt  time.Time       `json:"opened_at"`
	ExpiresAt time.Time       `json:"expires_at"`
	Progress  float64         `json:"progress"`
	Lap       int             `json:"lap"`
	Calls     int64           `json:"calls"`
	Reached   []float64       `json:"reached"`
	ClosedBy  string          `json:"closed_by,omitempty"`
	// TempKeys are the live temporary credentials. Cleared on open and on every
	// kind of close, so they never survive a round.
	TempKeys map[string]tempKeyEntry `json:"temp_keys,omitempty"`
}

// modelGateDefaultMaxTempKeys bounds how many temporary keys can be live at
// once. It is a safety rail against unbounded map growth and against one person
// minting thousands of keys — not a usage quota.
const modelGateDefaultMaxTempKeys = 200

// modelGateDefaultMaxTempKeysPerSource is the per-source concurrency cap.
const modelGateDefaultMaxTempKeysPerSource = 2

// modelGateTempKeyPrefix makes a temp credential recognisable on sight in logs
// and in the visitor's own client config.
const modelGateTempKeyPrefix = "sk-qwen-tmp-"

func defaultModelGateConfig() modelGateConfig {
	enabled := true
	return modelGateConfig{
		Models:          []string{"Qwen-Image-2.1", "Qwen/Qwen-Image-2.1"},
		InitMinutes:     30,
		StepPercent:     0.05,
		CheckpointHours: 1,
		Checkpoints:     []float64{33, 66, 100},
		CooldownSeconds: 15,

		TempKeyEnabled:       &enabled,
		TempKeyTTLMinutes:    0, // 活到本轮结束
		MaxTempKeys:          modelGateDefaultMaxTempKeys,
		MaxTempKeysPerSource: modelGateDefaultMaxTempKeysPerSource,
	}
}

// tempKeysOn reports whether the temporary-key channel is enabled, treating an
// absent value as ON.
func (cfg modelGateConfig) tempKeysOn() bool {
	return cfg.TempKeyEnabled == nil || *cfg.TempKeyEnabled
}

// normalize fills unset fields with defaults and clamps nonsense into a range
// that cannot break the state machine. It returns the sanitised value rather
// than mutating, so callers stay honest about what was actually stored.
func (cfg modelGateConfig) normalize() modelGateConfig {
	d := defaultModelGateConfig()
	out := cfg

	if len(out.Models) == 0 {
		out.Models = d.Models
	} else {
		clean := make([]string, 0, len(out.Models))
		for _, m := range out.Models {
			if m = strings.TrimSpace(m); m != "" {
				clean = append(clean, m)
			}
		}
		if len(clean) == 0 {
			clean = d.Models
		}
		out.Models = clean
	}

	switch {
	case out.InitMinutes <= 0:
		out.InitMinutes = d.InitMinutes
	case out.InitMinutes > 60*24*7: // a week; beyond this is certainly a typo
		out.InitMinutes = 60 * 24 * 7
	}
	switch {
	case out.StepPercent <= 0:
		out.StepPercent = d.StepPercent
	case out.StepPercent > 100:
		out.StepPercent = 100
	}
	switch {
	case out.CheckpointHours <= 0:
		out.CheckpointHours = d.CheckpointHours
	case out.CheckpointHours > 24*30:
		out.CheckpointHours = 24 * 30
	}

	if len(out.Checkpoints) == 0 {
		out.Checkpoints = d.Checkpoints
	} else {
		clean := make([]float64, 0, len(out.Checkpoints))
		for _, p := range out.Checkpoints {
			if p > 0 && p <= 100 {
				clean = append(clean, p)
			}
		}
		if len(clean) == 0 {
			clean = d.Checkpoints
		}
		sort.Float64s(clean)
		out.Checkpoints = clean
	}

	switch {
	case out.CooldownSeconds < 0: // explicit "no cooldown"
		out.CooldownSeconds = 0
	case out.CooldownSeconds == 0: // absent → default, not "disabled"
		out.CooldownSeconds = d.CooldownSeconds
	case out.CooldownSeconds > 3600:
		out.CooldownSeconds = 3600
	}

	// Placeholder knobs: 0 (or anything negative) means "unlimited", which is
	// also the only value that has any meaning today since nothing reads them.
	if out.RPMLimit < 0 {
		out.RPMLimit = 0
	}
	if out.MaxConcurrency < 0 {
		out.MaxConcurrency = 0
	}

	// ---- 临时授权通道 ----
	if out.TempKeyEnabled == nil {
		out.TempKeyEnabled = d.TempKeyEnabled // 缺省 = 开
	}
	switch {
	case out.TempKeyTTLMinutes < 0:
		out.TempKeyTTLMinutes = 0 // 负数没有意义，收敛到"不单独过期"
	case out.TempKeyTTLMinutes > 60*24*7:
		out.TempKeyTTLMinutes = 60 * 24 * 7
	}
	// 注意负数要**先**判：0 是"没填 → 用默认"，负数是"我就要不限"。
	if out.MaxTempKeys == 0 {
		out.MaxTempKeys = d.MaxTempKeys
	}
	if out.MaxTempKeysPerSource == 0 {
		out.MaxTempKeysPerSource = d.MaxTempKeysPerSource
	}
	return out
}

// modelGateStore holds the convoy. The cooldown table is deliberately
// memory-only: a restart forgives the last partial window instead of persisting
// per-user timestamps (which would grow without bound).
type modelGateStore struct {
	mu       sync.Mutex
	path     string
	pathSet  bool
	state    modelGateState
	loaded   bool
	dirty    bool
	flushed  bool
	cooldown map[string]time.Time
	// stopFlusher ends the background persist loop. It exists so tests can stop
	// the loop before deleting their temp directory — otherwise the ticker keeps
	// writing model-gate.json.tmp into a directory that is being removed, and
	// Windows makes t.TempDir() retry the cleanup for ~30s before failing.
	stopFlusher chan struct{}
}

var modelGate = &modelGateStore{}

// resolvePath returns the persistence file path, honouring CPA_MODEL_GATE_FILE
// and falling back to <log dir>/model-gate.json.
func (st *modelGateStore) resolvePath(cfg *config.Config) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pathSet {
		return st.path
	}
	st.pathSet = true
	if p := strings.TrimSpace(os.Getenv(modelGateFileEnv)); p != "" {
		st.path = p
	} else {
		st.path = filepath.Join(logging.ResolveLogDirectory(cfg), "model-gate.json")
	}
	return st.path
}

// loadLocked reads the persisted state once. Callers must hold st.mu.
func (st *modelGateStore) loadLocked() {
	if st.loaded {
		return
	}
	st.loaded = true
	st.state = modelGateState{Config: defaultModelGateConfig()}
	if st.cooldown == nil {
		st.cooldown = map[string]time.Time{}
	}
	if st.path == "" {
		return
	}
	raw, err := os.ReadFile(st.path)
	if err != nil {
		return // first run, or the file was never written
	}
	var s modelGateState
	if err := json.Unmarshal(raw, &s); err != nil {
		log.Warnf("model gate: ignoring unreadable state file %s: %v", st.path, err)
		return
	}
	s.Config = s.Config.normalize()
	st.state = s
	// 重启后把落盘的临时 key 重新发布给鉴权层，并顺手清掉已经过期的。
	// 不做这两步的话，重启后已经发出去的 key 会**全部失效**，而面板还显示着
	// 它们 —— 那种"面板说有、实际不认"的状态比直接销毁更难排查。
	st.dropExpiredTempKeysLocked(time.Now())
	st.syncTempKeysLocked()
}

// initAtStartup forces the lazy load to happen now, so the auth layer is
// populated before the first request arrives. Without this, the very first
// request carrying a still-valid temp key would be rejected: the gate's state
// (and therefore tempkeys) is loaded lazily on first use.
func (st *modelGateStore) initAtStartup() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	// 启动时也把过期的闸门收掉：进程停机期间可能已经超时，
	// 不该等第一个请求来了才发现。
	st.expireLocked(time.Now())
	st.dropExpiredTempKeysLocked(time.Now())
	st.syncTempKeysLocked()
}

// flushLocked writes the state atomically (tmp + rename). Callers must hold st.mu.
func (st *modelGateStore) flushLocked() {
	if !st.dirty || st.path == "" {
		return
	}
	data, err := json.MarshalIndent(st.state, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(st.path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Warnf("model gate: failed to write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, st.path); err != nil {
		log.Warnf("model gate: failed to persist %s: %v", st.path, err)
		return
	}
	st.dirty = false
}

// ensureFlusherLocked starts the background persist loop once. Callers must
// hold st.mu (the hot path already does), so no lock is taken here.
func (st *modelGateStore) ensureFlusherLocked() {
	if st.flushed {
		return
	}
	st.flushed = true
	stop := make(chan struct{})
	st.stopFlusher = stop
	go func() {
		ticker := time.NewTicker(modelGateFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				st.mu.Lock()
				st.flushLocked()
				st.mu.Unlock()
			}
		}
	}()
}

// haltFlusher stops the background persist loop and prevents it from ever
// starting again (flushed stays true). Production never calls this — the store
// lives for the process lifetime — it is here for tests that delete the file
// out from under a still-ticking loop.
func (st *modelGateStore) haltFlusher() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stopFlusher != nil {
		close(st.stopFlusher)
		st.stopFlusher = nil
	}
}

// hasCheckpoint reports whether p is already in the reached list. The list is
// tiny (three entries by default), so a linear scan is the right shape.
func hasCheckpoint(reached []float64, p float64) bool {
	for _, r := range reached {
		if r == p {
			return true
		}
	}
	return false
}

// expireLocked closes the gate when its window has run out and resets the
// convoy, so nothing is ever left half-armed. Returns true when it fired.
func (st *modelGateStore) expireLocked(now time.Time) bool {
	if !st.state.Open || now.Before(st.state.ExpiresAt) {
		return false
	}
	st.closeLocked("expired")
	return true
}

// closeLocked shuts the gate and resets progress. The user's chosen semantics:
// expire → auto-close → reset, so the next open is a brand-new round.
//
// ⚠️ 这里也是**临时授权统一销毁**的唯一落点。所有关闸路径（手动 close、
// reset、倒计时归零、以及 recordCall 里发现已超时的那条）都走这个函数，
// 所以把销毁放在这里就等于"没有任何一条关闸路径会漏掉销毁"。
func (st *modelGateStore) closeLocked(reason string) {
	st.state.Open = false
	st.state.ClosedBy = reason
	st.state.Progress = 0
	st.state.Reached = nil
	st.state.Lap = 0
	st.state.Calls = 0
	st.state.ExpiresAt = time.Time{}
	st.cooldown = map[string]time.Time{}
	st.state.TempKeys = nil // 统一销毁
	st.dirty = true
	st.ensureFlusherLocked()
	st.syncTempKeysLocked()
}

// openLocked arms the gate and grants the initial window.
func (st *modelGateStore) openLocked(now time.Time) {
	st.state.Open = true
	st.state.OpenedAt = now
	st.state.ExpiresAt = now.Add(minutesToDuration(st.state.Config.InitMinutes))
	st.state.Progress = 0
	st.state.Reached = nil
	st.state.Lap = 1
	st.state.Calls = 0
	st.state.ClosedBy = ""
	st.cooldown = map[string]time.Time{}
	// 上一轮可能留下了 key（例如进程被 kill 掉、没走到 closeLocked）。
	// 开新的一轮就一定要从干净状态开始，否则上一轮的 key 会"复活"。
	st.state.TempKeys = nil
	st.dirty = true
	st.ensureFlusherLocked()
	st.syncTempKeysLocked()
}

func minutesToDuration(min float64) time.Duration {
	return time.Duration(min * float64(time.Minute))
}

// matches reports whether a request naming this model is subject to the gate.
// An empty model never matches: only a request that actually names a gated
// model can generate anything, and blanking the field would fail routing anyway.
func (st *modelGateStore) matches(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	// An AIS alias is served by the caller's own uploaded credential: it neither
	// spends our upstream quota nor advances the convoy, so the gate must not
	// stop it. Without this, a pattern like "gemini-3-flash" would also match
	// "pg-<cred>-gemini-3-flash" through the substring test below and lock the
	// uploader out of a model they pay for themselves.
	if isAISModelAlias(m) {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	for _, pat := range st.state.Config.Models {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			continue
		}
		if p == "*" || m == p || strings.Contains(m, p) {
			return true
		}
	}
	return false
}

// admit reports whether a call to a gated model may proceed, and returns the
// state so the caller can build an accurate error message.
func (st *modelGateStore) admit(now time.Time) (bool, modelGateState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	st.expireLocked(now)
	return st.state.Open, st.state
}

// recordCall applies one *successful* generation to the convoy. It returns
// whether the call counted (the per-user cooldown can swallow it) plus the
// checkpoints it crossed, so the caller can log an announcement.
func (st *modelGateStore) recordCall(userID string, now time.Time) (bool, []float64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	if !st.state.Open {
		return false, nil
	}
	if now.After(st.state.ExpiresAt) {
		st.closeLocked("expired")
		return false, nil
	}

	// Per-user cooldown. An empty userID (a plain proxy key rather than a
	// gateway account) is never de-duplicated: one shared key used by many
	// people would otherwise collapse into a single contribution slot.
	if uid := strings.TrimSpace(userID); uid != "" && st.state.Config.CooldownSeconds > 0 {
		window := time.Duration(st.state.Config.CooldownSeconds * float64(time.Second))
		if last, ok := st.cooldown[uid]; ok && now.Sub(last) < window {
			return false, nil
		}
		if st.cooldown == nil {
			st.cooldown = map[string]time.Time{}
		}
		st.cooldown[uid] = now
	}

	before := st.state.Progress
	st.state.Progress += st.state.Config.StepPercent
	if st.state.Progress > 100 {
		st.state.Progress = 100
	}

	// A single call may cross more than one checkpoint when StepPercent is
	// large, so collect every crossing instead of breaking on the first.
	crossed := make([]float64, 0, len(st.state.Config.Checkpoints))
	for _, cp := range st.state.Config.Checkpoints {
		if cp <= 0 || cp > 100 {
			continue
		}
		if before < cp && st.state.Progress >= cp && !hasCheckpoint(st.state.Reached, cp) {
			crossed = append(crossed, cp)
			st.state.Reached = append(st.state.Reached, cp)
		}
	}
	if len(crossed) > 0 {
		st.state.ExpiresAt = st.state.ExpiresAt.Add(
			time.Duration(float64(len(crossed)) * st.state.Config.CheckpointHours * float64(time.Hour)))
	}

	st.state.Calls++
	// Filling the bar completes a lap: pay the 100% reward (already added
	// above), then put the cart back at the start so the convoy can run again.
	if st.state.Progress >= 100 {
		st.state.Lap++
		st.state.Progress = 0
		st.state.Reached = nil
	}
	st.dirty = true
	st.ensureFlusherLocked()
	return true, crossed
}

// modelGateView is the JSON shape shared by the management endpoint and (via
// the gateway's MgmtClient) the portal card. Times are RFC3339 strings so the
// portal does not have to guess at a time layout.
type modelGateView struct {
	Open            bool      `json:"open"`
	Models          []string  `json:"models"`
	InitMinutes     float64   `json:"init_minutes"`
	StepPercent     float64   `json:"step_percent"`
	CheckpointHours float64   `json:"checkpoint_hours"`
	Checkpoints     []float64 `json:"checkpoints"`
	CooldownSeconds float64   `json:"cooldown_seconds"`
	RPMLimit        int       `json:"rpm_limit"`
	MaxConcurrency  int       `json:"max_concurrency"`
	// RPMEnforced tells the panel whether the two fields above actually do
	// anything. Hard-coded false today: the operator wants the controls on the
	// panel but not yet enforced, and a panel that silently implies enforcement
	// is worse than one that says "尚未生效".
	RPMEnforced      bool      `json:"rpm_enforced"`
	Progress         float64   `json:"progress"`
	Lap              int       `json:"lap"`
	Calls            int64     `json:"calls"`
	Reached          []float64 `json:"reached"`
	OpenedAt         string    `json:"opened_at,omitempty"`
	ExpiresAt        string    `json:"expires_at,omitempty"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	ClosedBy         string    `json:"closed_by,omitempty"`

	// ---- 临时授权通道（门户/面板都要展示）----
	TempKeyEnabled       bool    `json:"temp_key_enabled"`
	TempKeyCount         int     `json:"temp_key_count"`
	MaxTempKeys          int     `json:"max_temp_keys"`
	MaxTempKeysPerSource int     `json:"max_temp_keys_per_source"`
	TempKeyTTLMinutes    float64 `json:"temp_key_ttl_minutes"`
}

func (st *modelGateStore) snapshot(now time.Time) modelGateView {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	st.expireLocked(now)
	return st.snapshotLocked(now)
}

// snapshotLocked builds the view for callers that already hold st.mu.
func (st *modelGateStore) snapshotLocked(now time.Time) modelGateView {
	s := st.state
	v := modelGateView{
		Open:            s.Open,
		Models:          append([]string(nil), s.Config.Models...),
		InitMinutes:     s.Config.InitMinutes,
		StepPercent:     s.Config.StepPercent,
		CheckpointHours: s.Config.CheckpointHours,
		Checkpoints:     append([]float64(nil), s.Config.Checkpoints...),
		CooldownSeconds: s.Config.CooldownSeconds,
		RPMLimit:        s.Config.RPMLimit,
		MaxConcurrency:  s.Config.MaxConcurrency,
		RPMEnforced:     false,
		Progress:        s.Progress,
		Lap:             s.Lap,
		Calls:           s.Calls,
		Reached:         append([]float64(nil), s.Reached...),
		ClosedBy:        s.ClosedBy,

		TempKeyEnabled:       s.Config.tempKeysOn(),
		TempKeyCount:         len(s.TempKeys),
		MaxTempKeys:          s.Config.MaxTempKeys,
		MaxTempKeysPerSource: s.Config.MaxTempKeysPerSource,
		TempKeyTTLMinutes:    s.Config.TempKeyTTLMinutes,
	}
	if !s.OpenedAt.IsZero() {
		v.OpenedAt = s.OpenedAt.Format(time.RFC3339)
	}
	if !s.ExpiresAt.IsZero() {
		v.ExpiresAt = s.ExpiresAt.Format(time.RFC3339)
	}
	if s.Open && now.Before(s.ExpiresAt) {
		v.RemainingSeconds = int64(s.ExpiresAt.Sub(now).Seconds())
	}
	return v
}

// setConfig validates, stores and persists a new configuration. Changing the
// numbers does not disturb a running convoy: the new values apply from the
// next open / next call onward, which is what an operator expects when they
// tweak a knob mid-round.
func (st *modelGateStore) setConfig(cfg modelGateConfig) modelGateView {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	st.state.Config = cfg.normalize()
	st.dirty = true
	st.ensureFlusherLocked()
	st.flushLocked()
	return st.snapshotLocked(time.Now())
}

// applyAction opens / closes / resets the gate. All three persist immediately:
// they are rare, operator-triggered transitions, and a lost "close" would be
// the one failure that actually matters.
func (st *modelGateStore) applyAction(action string, now time.Time) (modelGateView, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "open":
		st.openLocked(now)
	case "close":
		st.closeLocked("manual")
	case "reset":
		st.closeLocked("reset")
	default:
		return modelGateView{}, fmt.Errorf("unknown action %q (want open|close|reset)", action)
	}
	st.flushLocked()
	return st.snapshotLocked(now), nil
}

// ---------------------------------------------------------------------------
// 临时授权通道（推车开放期间发给未注册访客）
// ---------------------------------------------------------------------------
//
// 规则（用户 2026-10-07 定的）：
//   · 只在**闸门开着**的时候能领；
//   · 领到的 key **只能调生图模型**（由 tempKeyScopeMiddleware 在请求链上保证）；
//   · 推车结束（手动关 / 归零自动关 / reset）→ **统一销毁**。
//
// 为什么"只调生图"必须在中间件里做、不能靠门户页：拿到 key 的人完全可以直接
// 打 /v1/chat/completions。门户是入口，请求链才是边界 —— 这一点和闸门本身
// 是同一条理由。
//
// 存储：跟着闸门状态一起落盘。一是重启后已发出的 key 不会变成"面板说有、
// 实际不认"，二是"统一销毁"只需要清一个字段。

// tempKeyError carries an HTTP-visible reason so the endpoint can answer with a
// code the caller (the gateway, then the visitor's browser) can act on.
type tempKeyError struct {
	Code    string
	Message string
	Status  int
}

func (e *tempKeyError) Error() string { return e.Message }

// syncTempKeysLocked publishes the live set to the shared registry consulted by
// the auth layer. Callers must hold st.mu. Expired entries are filtered here as
// well, so the registry never advertises something it would reject.
func (st *modelGateStore) syncTempKeysLocked() {
	now := time.Now()
	out := make(map[string]tempkeys.Entry, len(st.state.TempKeys))
	for k, v := range st.state.TempKeys {
		if k == "" {
			continue
		}
		if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
			continue
		}
		out[k] = tempkeys.Entry{
			Key:       k,
			Label:     v.Label,
			IssuedAt:  v.IssuedAt,
			ExpiresAt: v.ExpiresAt,
			Source:    v.Source,
		}
	}
	tempkeys.Replace(out)
}

// dropExpiredTempKeysLocked removes keys that outlived their own TTL (not the
// gate's). Returns true when it changed anything.
func (st *modelGateStore) dropExpiredTempKeysLocked(now time.Time) bool {
	changed := false
	for k, v := range st.state.TempKeys {
		if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
			delete(st.state.TempKeys, k)
			changed = true
		}
	}
	return changed
}

// issueTempKey mints one credential. Every refusal is explicit — a silently
// missing key would look to the visitor like "the button is broken".
func (st *modelGateStore) issueTempKey(source, label string, now time.Time) (tempKeyEntry, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	st.dropExpiredTempKeysLocked(now)

	if !st.state.Open || !now.Before(st.state.ExpiresAt) {
		return tempKeyEntry{}, &tempKeyError{
			Code: "temp_key_gate_closed", Status: http.StatusConflict,
			Message: "推车当前未开放，等管理员开启后可以领临时授权。",
		}
	}
	if !st.state.Config.tempKeysOn() {
		return tempKeyEntry{}, &tempKeyError{
			Code: "temp_key_disabled", Status: http.StatusForbidden,
			Message: "本轮未开启临时授权通道。",
		}
	}

	limit := st.state.Config.MaxTempKeys
	if limit >= 0 && len(st.state.TempKeys) >= limit {
		return tempKeyEntry{}, &tempKeyError{
			Code: "temp_key_limit", Status: http.StatusTooManyRequests,
			Message: fmt.Sprintf("临时授权已发满（%d 个），等本轮结束后会统一销毁。", limit),
		}
	}
	if per := st.state.Config.MaxTempKeysPerSource; per >= 0 {
		count := 0
		src := strings.TrimSpace(source)
		for _, v := range st.state.TempKeys {
			if src != "" && v.Source == src {
				count++
			}
		}
		// source 为空时不做按来源的限制：没有来源就等于没有身份，
		// 按它限流会把所有人算成同一个来源，比不限更糟。
		if src != "" && count >= per {
			return tempKeyEntry{}, &tempKeyError{
				Code: "temp_key_source_limit", Status: http.StatusTooManyRequests,
				Message: fmt.Sprintf("同一个来源同时最多持有 %d 个临时授权。", per),
			}
		}
	}

	// 过期时间：取「本轮闸门结束」和「单把 key 的 TTL」中更早的那个。
	// 关键的是**永远不超过闸门** —— 这正是「推车结束后统一销毁」的兜底：
	// 就算有人忘了关闸门，key 也不会活得比这一轮久。
	expires := st.state.ExpiresAt
	if ttl := st.state.Config.TempKeyTTLMinutes; ttl > 0 {
		if cap := now.Add(minutesToDuration(ttl)); cap.Before(expires) {
			expires = cap
		}
	}

	key, err := newTempKey()
	if err != nil {
		return tempKeyEntry{}, &tempKeyError{
			Code: "temp_key_entropy", Status: http.StatusInternalServerError,
			Message: err.Error(),
		}
	}
	entry := tempKeyEntry{
		Key:       key,
		Label:     label,
		Source:    strings.TrimSpace(source),
		IssuedAt:  now,
		ExpiresAt: expires,
	}
	if st.state.TempKeys == nil {
		st.state.TempKeys = map[string]tempKeyEntry{}
	}
	st.state.TempKeys[entry.Key] = entry
	st.dirty = true
	st.ensureFlusherLocked()
	// 签发是低频的人工动作，而且"发了 key 却没落盘"会让重启后的行为与面板
	// 不符，所以这里**立刻**落盘，不等 ticker。
	st.flushLocked()
	st.syncTempKeysLocked()
	return entry, nil
}

// revokeTempKeysLocked destroys every live temporary key. Callers must hold st.mu.
func (st *modelGateStore) revokeTempKeysLocked() int {
	n := len(st.state.TempKeys)
	if n > 0 {
		st.state.TempKeys = nil
		st.dirty = true
	}
	st.syncTempKeysLocked()
	return n
}

// revokeTempKeys destroys every live temporary key and persists immediately.
// Separate from closeLocked so an operator can cut off abuse without ending the
// round (which would punish everyone else).
func (st *modelGateStore) revokeTempKeys() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	st.dropExpiredTempKeysLocked(time.Now())
	n := st.revokeTempKeysLocked()
	if n > 0 {
		st.dirty = true
		st.flushLocked()
	}
	return n
}

// newTempKey returns a fresh credential. 24 random bytes is far beyond guessing
// range and keeps the string short enough to paste into a client config.
//
// 熵源坏掉时**宁可报错也不退回可预测的值** —— 那把 key 会直接变成公开口令。
func newTempKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成临时 key 失败（系统熵源不可用）: %w", err)
	}
	return modelGateTempKeyPrefix + hex.EncodeToString(buf), nil
}

// ---------------------------------------------------------------------------
// 临时 key 的作用域 —— 「只能调生图模型」
// ---------------------------------------------------------------------------
//
// 这一层是**必须**有的安全边界，不是锦上添花：
// 临时 key 一旦被接受，它就和一个静态 key 一样能过鉴权。如果不在请求链上
// 再判一次作用域，拿到 key 的人可以直接拿它去打 /v1/chat/completions ——
// 门户页上写"只能生图"完全拦不住他。
//
// 判据分两层，缺一不可：
//   1. **路径**：只放行生图相关的端点（外加只读的模型列表，方便访客知道
//      模型叫什么）。因为 /v1/images/edits 是 multipart，模型名不一定出现，
//      光靠"模型名"判会因为解析不出来而放行 —— 那等于没判。
//   2. **模型名**：只要解析出了模型名，就必须落在闸门的 Models 列表里。
//      这挡住的是"用临时 key 去调别的（可能更贵的）模型"。
//
// 残余风险（如实写下来，不假装密不透风）：如果 /v1/images/edits 被配置成
// 路由到另一个非 Qwen 的模型，而访客又不带 model 字段，那么第 2 层无从判定。
// 第 1 层保证他至少只能碰"生图"这个语义的端点。

// tempKeyAllowedPath reports whether a temporary key may touch this endpoint at
// all. Everything not listed is refused, which is the safe default.
func tempKeyAllowedPath(method, path string) bool {
	p := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(path)), "/")
	m := strings.ToUpper(strings.TrimSpace(method))

	// 只读的模型目录：让访客能查到模型名，便于他填进客户端。
	// 它不产生任何上游调用，也不暴露凭据。
	if m == http.MethodGet || m == http.MethodHead {
		switch p {
		case "/v1/models", "/v1beta/models":
			return true
		}
	}

	// 生图端点。必须**精确**匹配前两个：前缀放行会让
	// /v1/images/generations-anything 这类未来新增的路由意外继承权限。
	switch p {
	case "/v1/images/generations", "/v1/images/edits":
		return m == http.MethodPost
	}

	// 取回已生成的图：响应里的 url 是相对路径，客户端会回来取。
	// 形状固定为 /v1/images/<id>/content。
	if m == http.MethodGet && strings.HasPrefix(p, "/v1/images/") && strings.HasSuffix(p, "/content") {
		mid := strings.TrimSuffix(strings.TrimPrefix(p, "/v1/images/"), "/content")
		return mid != "" && !strings.Contains(mid, "/")
	}

	return false
}

// modelFromMultipartForm sniffs the "model" form field out of a multipart body.
//
// 为什么不用 Request.FormValue：那会触发 ParseMultipartForm，把整个上传
// （可能几十 MB 的图片）缓冲到内存或临时文件里，只为了读一个短字符串。
// 这里直接按 multipart 的结构找 name="model" 之后那个 part 的首行 ——
// 结构是 RFC 定死的，"模型名里带 CRLF"不可能发生。
func modelFromMultipartForm(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	marker := []byte(`name="model"`)
	idx := bytes.Index(raw, marker)
	if idx < 0 {
		return ""
	}
	rest := raw[idx+len(marker):]
	// 跳过 part 头剩余部分，定位到 header/body 之间的空行。
	sep := bytes.Index(rest, []byte("\r\n\r\n"))
	if sep < 0 {
		return ""
	}
	value := rest[sep+4:]
	// 值一直取到这一 part 的结束边界。
	for _, end := range [][]byte{[]byte("\r\n--"), []byte("\n--")} {
		if cut := bytes.Index(value, end); cut >= 0 {
			value = value[:cut]
		}
	}
	return strings.TrimSpace(string(value))
}

// tempKeyScopeModel resolves the model for the scope check, extending the shared
// extractor with the multipart case it does not cover.
func tempKeyScopeModel(c *gin.Context) string {
	if m := readRequestBodyModel(c); m != "" {
		return m
	}
	return modelFromMultipartForm(readRequestBodyRaw(c))
}

// isTempKeyRequest reports whether the credential that authenticated this
// request was a temporary one.
func isTempKeyRequest(c *gin.Context) bool {
	if c == nil {
		return false
	}
	raw, ok := c.Get("accessMetadata")
	if !ok {
		return false
	}
	meta, ok := raw.(map[string]string)
	if !ok {
		return false
	}
	return meta["kind"] == "temp"
}

// tempKeyScopeMiddleware refuses a temporary key's request unless it targets the
// image generation model. It must run **after** AuthMiddleware (it depends on the
// metadata set there) and on every group that serves the model — a group that
// forgets it is a silent bypass.
func (s *Server) tempKeyScopeMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil {
			c.Next()
			return
		}
		if !isTempKeyRequest(c) {
			c.Next()
			return
		}

		path := c.Request.URL.Path
		if !tempKeyAllowedPath(c.Request.Method, path) {
			rejectTempKeyScope(c, fmt.Sprintf(
				"临时授权只能用于生图接口（%s 不在允许范围内）。", path))
			return
		}

		model := tempKeyScopeModel(c)
		if model == "" {
			// 路径已经过筛，这里解析不到模型名是允许的（例如 edits 不带 model）。
			c.Next()
			return
		}
		if !modelGate.matches(model) {
			rejectTempKeyScope(c, fmt.Sprintf(
				"临时授权只能调用生图模型，不能调用 %s。", model))
			return
		}
		c.Next()
	}
}

func rejectTempKeyScope(c *gin.Context, message string) {
	c.JSON(http.StatusForbidden, gin.H{
		"error":      message,
		"error_code": "temp_key_scope",
		"hint":       "去门户页的 Qwen 推车卡片领一把临时授权，它只能用于生图。",
	})
	c.Abort()
}

// ---------------------------------------------------------------------------
// 中间件 —— 唯一能真正拦住调用的地方
// ---------------------------------------------------------------------------

// modelGateMiddleware refuses calls to a gated model while the gate is shut,
// and pushes the cart forward after each *successful* generation.
//
// Ordering matters: the refusal happens before c.Next() so no upstream work is
// spent, and the counting happens after it so only completed 2xx responses
// count (a 502 from a dead diffusion backend must not move the cart).
func (s *Server) modelGateMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c == nil || c.Request == nil {
			c.Next()
			return
		}
		if c.GetHeader("Authorization") == "" {
			c.Next()
			return
		}
		model := readRequestBodyModel(c)
		if !modelGate.matches(model) {
			c.Next()
			return
		}

		now := time.Now()
		open, st := modelGate.admit(now)
		if !open {
			retry := 60
			if st.ExpiresAt.After(now) {
				retry = int(st.ExpiresAt.Sub(now).Seconds()) + 1
			}
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error": fmt.Sprintf("%s 当前未开放（推车进度 %s%% / 第 %d 圈 / 已贡献 %d 次）。"+
					"等管理员开启后重试。", model, trimFloat(st.Progress), st.Lap, st.Calls),
				"error_code":  "model_gate_closed",
				"retry_after": retry,
			})
			c.Abort()
			return
		}

		c.Next()

		status := c.Writer.Status()
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			return
		}
		userID := logging.DiscordUserIDForHeader(c.GetHeader("Authorization"))
		// 临时 key 的"人"是那把 key 本身：访客没有 Discord 账号，按账号去重会
		// 让所有访客塌缩成同一个空字符串 —— 那样要么全部只算一次（进度推不动），
		// 要么全都不去重（一个人就能刷）。一人一把 key，正好一把算一个人。
		if isTempKeyRequest(c) {
			if apiKey := c.GetString("userApiKey"); apiKey != "" {
				userID = "tmp:" + apiKey
			}
		}
		counted, crossed := modelGate.recordCall(userID, now)
		if counted && len(crossed) > 0 {
			for _, cp := range crossed {
				log.Infof("model gate: checkpoint %.0f%% reached, convoy extended by %.2fh",
					cp, modelGate.currentCheckpointHours())
			}
		}
	}
}

// currentCheckpointHours exposes the per-checkpoint reward for logging without
// taking the lock twice in the caller.
func (st *modelGateStore) currentCheckpointHours() float64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked()
	}
	return st.state.Config.CheckpointHours
}

// trimFloat renders a float the way a human would read it: integers without a
// decimal point, everything else with at most two places. 0.05 must not print
// as 0, and 33 must not print as 33.000000.
func trimFloat(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

// ---------------------------------------------------------------------------
// 管理端端点
//   GET    /v0/management/model-gate             读状态
//   PUT    /v0/management/model-gate             {"action":"open"|"close"|"reset"}
//   PUT    /v0/management/model-gate/config      {"value":{...}}
//   POST   /v0/management/model-gate/temp-key    {"source","label"} → 签发一把
//   DELETE /v0/management/model-gate/temp-keys   统一销毁（保留闸门不动）
// ---------------------------------------------------------------------------

func (s *Server) handleModelGateGet(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"model-gate": modelGate.snapshot(time.Now())})
}

func (s *Server) handleModelGatePut(c *gin.Context) {
	var body struct {
		Action string `json:"action"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: want {\"action\":\"open|close|reset\"}"})
		return
	}
	view, err := modelGate.applyAction(body.Action, time.Now())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	log.Infof("model gate: action %q applied (open=%v progress=%.2f lap=%d)",
		body.Action, view.Open, view.Progress, view.Lap)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "model-gate": view})
}

// handleModelGatePutConfig replaces the whole gate config.
//
// 这个端点是**整份替换**，不是按字段合并 —— 于是「只想改一个字段」的调用方
// （curl、脚本、以后的自己）会踩一个很贵的坑：body 里没写的字段会变成 Go 零值，
// 再被 normalize() 填成**默认值**。2026-10-07 就是这么把生产上手工调好的
// 6min / 1% / 0.1h 静默改回 30min / 0.05% / 1h 的 —— 请求返回 200，
// 面板看着正常，只有下一轮推车的时长会莫名其妙不对。
//
// 所以这里硬性要求 body 里必须带 models：它没有"合理缺省"可言，缺了就说明
// 调用方在发局部配置。挡住它只让调用方重试一次；放它过去要等一轮推车跑歪
// 才有人发现。
func (s *Server) handleModelGatePutConfig(c *gin.Context) {
	var raw struct {
		Value json.RawMessage `json:"value"`
	}
	if err := c.ShouldBindJSON(&raw); err != nil || len(raw.Value) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: want {\"value\":{...}}"})
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw.Value, &probe); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: \"value\" must be an object"})
		return
	}
	if _, ok := probe["models"]; !ok {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "配置是整份替换：body 里必须带 models 在内的全部字段。" +
				"先 GET /v0/management/model-gate 读出当前配置，改完再整份发回来 ——" +
				"只发局部字段会把没写的字段重置成默认值。",
			"error_code": "config_partial",
		})
		return
	}
	var cfg modelGateConfig
	if err := json.Unmarshal(raw.Value, &cfg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	view := modelGate.setConfig(cfg)
	log.Infof("model gate: config updated (models=%v init=%.1fmin step=%.3f%% cp=%.2fh cooldown=%.0fs tempkeys=%v)",
		view.Models, view.InitMinutes, view.StepPercent, view.CheckpointHours, view.CooldownSeconds,
		view.TempKeyEnabled)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "model-gate": view})
}

// handleModelGateIssueTempKey mints one temporary credential.
//
// 默认从 c.ClientIP() 取来源，调用方可以用 {"source":"..."} 覆盖 ——
// 网关在网关那一侧看到的是访客的真实 IP，它比代理看到的（可能是隧道地址）
// 更可信，所以允许它传进来，用于"同一来源最多几把"的限制。
func (s *Server) handleModelGateIssueTempKey(c *gin.Context) {
	var body struct {
		Source string `json:"source"`
		Label  string `json:"label"`
	}
	// 空 body 也算合法：直接用客户端 IP 当来源。
	if c.Request != nil && c.Request.ContentLength != 0 {
		_ = c.ShouldBindJSON(&body)
	}
	source := strings.TrimSpace(body.Source)
	if source == "" {
		source = c.ClientIP()
	}
	label := strings.TrimSpace(body.Label)
	if label == "" {
		label = "访客"
	}

	entry, err := modelGate.issueTempKey(source, label, time.Now())
	if err != nil {
		var te *tempKeyError
		if errors.As(err, &te) {
			c.JSON(te.Status, gin.H{"error": te.Message, "error_code": te.Code})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "error_code": "temp_key_failed"})
		return
	}

	log.Infof("model gate: temp key issued (source=%s label=%s expires=%s live=%d)",
		source, label, entry.ExpiresAt.Format(time.RFC3339), modelGate.snapshot(time.Now()).TempKeyCount)

	// 只在这里、也只在这一个响应里回吐 key 本体。列表接口不返回 key，
	// 免得它出现在面板的 DOM、日志和截图里。
	payload := gin.H{
		"key":        entry.Key,
		"label":      entry.Label,
		"issued_at":  entry.IssuedAt.UTC().Format(time.RFC3339),
		"models":     modelGate.snapshot(time.Now()).Models,
		"usage_hint": "Authorization: Bearer <key>；只能调用生图接口，推车结束后自动失效。",
	}
	if !entry.ExpiresAt.IsZero() {
		payload["expires_at"] = entry.ExpiresAt.UTC().Format(time.RFC3339)
		payload["remaining_seconds"] = int64(time.Until(entry.ExpiresAt).Seconds())
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "temp-key": payload, "model-gate": modelGate.snapshot(time.Now())})
}

// handleModelGateRevokeTempKeys destroys every live temporary key immediately
// without touching the gate. Operator escape hatch for abuse.
func (s *Server) handleModelGateRevokeTempKeys(c *gin.Context) {
	n := modelGate.revokeTempKeys()
	log.Infof("model gate: temp keys revoked (count=%d)", n)
	c.JSON(http.StatusOK, gin.H{
		"status":     "ok",
		"revoked":    n,
		"model-gate": modelGate.snapshot(time.Now()),
	})
}
