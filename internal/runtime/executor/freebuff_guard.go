package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	freebuffauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/freebuff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// Guard names used in local refusals and logs. They are stable so operators can
// grep for the reason a request was refused without an upstream call.
const (
	freebuffGuardBanned   = "banned"
	freebuffGuardCooldown = "cooldown"
	freebuffGuardModel    = "model-switch"
	freebuffGuardEgress   = "egress"
)

// freebuffGuard is the anti-ban layer of the provider. It owns the persisted
// circuit breaker, the per-credential single-flight pacing and the stable client
// identity, and it is the only place that decides whether an upstream call is
// allowed right now.
type freebuffGuard struct {
	executor *FreebuffExecutor
	store    *freebuffStateStore
	settings config.FreebuffConfig

	mu            sync.Mutex
	locks         map[string]chan struct{}
	lastCall      map[string]time.Time
	conversations map[string]freebuffConversation
	rng           *rand.Rand

	// egressPausedUntil pauses every upstream call of the provider, not just one
	// credential. The backend counts active users per egress IP, so when it answers
	// ip_capped the whole provider is behind the same wall: retrying the other
	// credentials only burns rotation slots and the global upstream slots.
	egressPausedUntil time.Time
	egressPauseReason string

	// now is injectable so tests can drive the cadence deterministically.
	now func() time.Time
}

// freebuffConversation maps a client conversation to its trace_session_id.
type freebuffConversation struct {
	traceSessionID string
	lastSeen       time.Time
}

// freebuffConversationTTL is how long an idle conversation keeps its trace id.
const freebuffConversationTTL = 2 * time.Hour

// freebuffConversationMax bounds the in-memory conversation table.
const freebuffConversationMax = 512

// newFreebuffUUID returns a random UUID string for the trace/session identities.
func newFreebuffUUID() string {
	return uuid.NewString()
}

func newFreebuffGuard(executor *FreebuffExecutor) *freebuffGuard {
	return &freebuffGuard{
		executor:      executor,
		store:         newFreebuffStateStore(executor.cfg),
		settings:      executor.cfg.FreebuffSettings(),
		locks:         make(map[string]chan struct{}),
		lastCall:      make(map[string]time.Time),
		conversations: make(map[string]freebuffConversation),
		rng:           rand.New(rand.NewSource(time.Now().UnixNano())),
		now:           time.Now,
	}
}

// lockFor returns the single-flight lock of one credential. Every upstream call
// of a credential takes it, so telemetry, session control calls and the chat call
// can never overlap. The lock is a one-slot channel rather than a mutex, because a
// caller whose context died must be able to leave the queue instead of waiting for
// the credential to become free.
func (g *freebuffGuard) lockFor(authKey string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	lock, ok := g.locks[authKey]
	if !ok {
		lock = make(chan struct{}, 1)
		g.locks[authKey] = lock
	}
	return lock
}

// beginUpstream serializes an upstream call for a credential and inserts the
// random inter-request delay, so the provider never bursts. The returned function
// must be called when the call finished (successfully or not).
func (g *freebuffGuard) beginUpstream(ctx context.Context, authKey string) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	// The provider-wide egress pause is checked before the per-credential lock, so
	// a paused provider fails fast without queueing behind other callers.
	if remaining, reason := g.egressPause(); remaining > 0 {
		retryAfter := remaining
		return nil, statusErr{
			code: http.StatusTooManyRequests,
			msg: fmt.Sprintf(
				"freebuff egress paused: %s; every upstream call is held back for %s",
				firstNonEmptyFreebuff(reason, freebuffErrIPCap), remaining.Round(time.Second)),
			retryAfter: &retryAfter,
		}
	}
	lock := g.lockFor(authKey)
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// A caller that gave up while it was queued must hold nothing and wait for
	// nothing, so the check comes before the delay as well.
	if err := ctx.Err(); err != nil {
		<-lock
		return nil, err
	}

	delay := g.nextDelay(authKey)
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			<-lock
			return nil, ctx.Err()
		}
	}
	g.markCalled(authKey)
	return func() { <-lock }, nil
}

// noteEgressPause holds back every upstream call of the provider until "until".
// It only ever extends the pause, so a shorter retry-after cannot cut a longer
// one short.
func (g *freebuffGuard) noteEgressPause(until time.Time, reason string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !until.After(g.now()) || !until.After(g.egressPausedUntil) {
		return
	}
	g.egressPausedUntil = until
	g.egressPauseReason = reason
}

// egressPause reports how long the provider is held back and why. A pause that
// has elapsed is cleared, so the next call is allowed through.
func (g *freebuffGuard) egressPause() (time.Duration, string) {
	if g == nil {
		return 0, ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	remaining := g.egressPausedUntil.Sub(g.now())
	if remaining <= 0 {
		g.egressPausedUntil = time.Time{}
		g.egressPauseReason = ""
		return 0, ""
	}
	return remaining, g.egressPauseReason
}

// nextDelay returns how long the caller should wait before the next upstream call
// of this credential: a random value between half and the full configured
// minimum interval since the previous call.
func (g *freebuffGuard) nextDelay(authKey string) time.Duration {
	interval := g.settings.MinRequestInterval
	if interval <= 0 {
		return 0
	}
	g.mu.Lock()
	last := g.lastCall[authKey]
	jitter := time.Duration(0)
	half := interval / 2
	if half > 0 {
		jitter = time.Duration(g.rng.Int63n(int64(half) + 1))
	}
	g.mu.Unlock()
	if last.IsZero() {
		return 0
	}
	target := half + jitter
	wait := target - g.now().Sub(last)
	if wait < 0 {
		return 0
	}
	return wait
}

func (g *freebuffGuard) markCalled(authKey string) {
	g.mu.Lock()
	g.lastCall[authKey] = g.now()
	g.mu.Unlock()
}

// state returns the persisted state of one credential.
func (g *freebuffGuard) state(authKey string) freebuffCredentialState {
	if g == nil || g.store == nil {
		return freebuffCredentialState{}
	}
	return g.store.credential(authKey)
}

// update mutates the persisted state of one credential.
func (g *freebuffGuard) update(authKey string, mutate func(*freebuffCredentialState)) {
	if g == nil || g.store == nil {
		return
	}
	g.store.update(authKey, mutate)
}

// check refuses a request locally before any upstream call is made: a banned
// credential is disabled forever, and a cooling credential must not be selected
// again until the cooldown expired.
func (g *freebuffGuard) check(authKey string, model string) error {
	if g == nil {
		return nil
	}
	state := g.state(authKey)
	now := g.now()
	if state.Disabled {
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"model":    model,
			"guard":    freebuffGuardBanned,
			"reason":   state.DisabledReason,
		}).Error("freebuff guard: credential is disabled after an upstream ban")
		return statusErr{
			code: http.StatusForbidden,
			msg: fmt.Sprintf("freebuff credential is disabled: upstream reported %s at %s; no request is sent for this credential any more",
				firstNonEmptyFreebuff(state.DisabledReason, freebuffGuardBanned), firstNonEmptyFreebuff(state.DisabledAt, "an earlier request")),
		}
	}
	if until := freebuffStateTime(state.CooldownUntil); !until.IsZero() && now.Before(until) {
		remaining := until.Sub(now)
		log.WithFields(log.Fields{
			"provider":  freebuffauth.ProviderKey,
			"model":     model,
			"guard":     freebuffGuardCooldown,
			"reason":    state.CooldownReason,
			"remaining": remaining.Round(time.Second).String(),
			"until":     until.UTC().Format(time.RFC3339),
		}).Warn("freebuff guard: credential is cooling down after an abuse signal")
		retryAfter := remaining
		return statusErr{
			code:       http.StatusTooManyRequests,
			msg:        fmt.Sprintf("freebuff credential is cooling down after %s until %s (%s remaining)", firstNonEmptyFreebuff(state.CooldownReason, "an abuse signal"), until.UTC().Format(time.RFC3339), remaining.Round(time.Second)),
			retryAfter: &retryAfter,
		}
	}
	return nil
}

// noteCooldown records an abuse cooldown for a credential. The longest active
// cooldown wins, so a shorter signal can never shorten a longer one.
func (g *freebuffGuard) noteCooldown(authKey, reason string, until time.Time) {
	if g == nil || authKey == "" {
		return
	}
	g.update(authKey, func(state *freebuffCredentialState) {
		existing := freebuffStateTime(state.CooldownUntil)
		if existing.After(until) {
			return
		}
		state.CooldownUntil = freebuffStateTimeString(until)
		state.CooldownReason = reason
	})
}

// noteDisabled permanently disables a credential after an upstream ban.
func (g *freebuffGuard) noteDisabled(authKey, reason string) {
	if g == nil || authKey == "" {
		return
	}
	g.update(authKey, func(state *freebuffCredentialState) {
		state.Disabled = true
		state.DisabledReason = reason
		if state.DisabledAt == "" {
			state.DisabledAt = freebuffStateTimeString(g.now())
		}
	})
}

// clientID returns the stable 11 character base36 client id of a credential,
// generating and persisting it on first use. The official client keeps one id for
// the lifetime of the installation, so a per-session id would stand out.
func (g *freebuffGuard) clientID(authKey string) string {
	if g == nil {
		return newFreebuffClientID()
	}
	if state := g.state(authKey); strings.TrimSpace(state.ClientID) != "" {
		return state.ClientID
	}
	generated := newFreebuffClientID()
	g.update(authKey, func(state *freebuffCredentialState) {
		if strings.TrimSpace(state.ClientID) == "" {
			state.ClientID = generated
		}
	})
	return g.state(authKey).ClientID
}

// clientSessionID returns the stable "anon_<uuid>" identifier the CLI uses for
// its telemetry records and analytics events.
func (g *freebuffGuard) clientSessionID(authKey string) string {
	if g == nil {
		return "anon_" + newFreebuffUUID()
	}
	if state := g.state(authKey); strings.TrimSpace(state.ClientSessionID) != "" {
		return state.ClientSessionID
	}
	generated := "anon_" + newFreebuffUUID()
	g.update(authKey, func(state *freebuffCredentialState) {
		if strings.TrimSpace(state.ClientSessionID) == "" {
			state.ClientSessionID = generated
		}
	})
	return g.state(authKey).ClientSessionID
}

// noteFingerprint persists the credential's fingerprint values so the CLI identity
// survives a restart even when the auth record is replaced.
func (g *freebuffGuard) noteFingerprint(authKey string, creds freebuffauth.Credentials) {
	if g == nil || authKey == "" {
		return
	}
	if strings.TrimSpace(creds.FingerprintID) == "" && strings.TrimSpace(creds.FingerprintHash) == "" {
		return
	}
	g.update(authKey, func(state *freebuffCredentialState) {
		if id := strings.TrimSpace(creds.FingerprintID); id != "" {
			state.FingerprintID = id
		}
		if hash := strings.TrimSpace(creds.FingerprintHash); hash != "" {
			state.FingerprintHash = hash
		}
	})
}

// traceSessionID returns the trace id of a client conversation. The id is stable
// while the same conversation keeps talking and fresh for a new conversation.
func (g *freebuffGuard) traceSessionID(conversationKey string) string {
	if g == nil {
		return newFreebuffUUID()
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneConversationsLocked(now)
	if entry, ok := g.conversations[conversationKey]; ok && strings.TrimSpace(conversationKey) != "" {
		entry.lastSeen = now
		g.conversations[conversationKey] = entry
		return entry.traceSessionID
	}
	entry := freebuffConversation{traceSessionID: newFreebuffUUID(), lastSeen: now}
	// An empty key means the client sent nothing to key on, so the call gets a
	// throwaway id instead of sharing one global conversation.
	if strings.TrimSpace(conversationKey) != "" {
		g.conversations[conversationKey] = entry
	}
	return entry.traceSessionID
}

func (g *freebuffGuard) pruneConversationsLocked(now time.Time) {
	for key, entry := range g.conversations {
		if now.Sub(entry.lastSeen) > freebuffConversationTTL {
			delete(g.conversations, key)
		}
	}
	if len(g.conversations) <= freebuffConversationMax {
		return
	}
	oldestKey, oldest := "", now
	for key, entry := range g.conversations {
		if oldestKey == "" || entry.lastSeen.Before(oldest) {
			oldestKey, oldest = key, entry.lastSeen
		}
	}
	if oldestKey != "" {
		delete(g.conversations, oldestKey)
	}
}

// nextStepNumber returns the llm_step_number for the next model call inside a
// session. The official client counts the steps of a session from one, so a
// constant "1" would look like a client that never continues a conversation.
func (g *freebuffGuard) nextStepNumber(authKey, instanceID string) int {
	if g == nil {
		return 1
	}
	state := g.state(authKey)
	if state.Session == nil || state.Session.InstanceID != instanceID {
		return 1
	}
	next := state.Session.Step + 1
	if next < 1 {
		next = 1
	}
	return next
}

// noteSession records the credential's current session, its model and expiry, and
// resets or advances the step counter.
func (g *freebuffGuard) noteSession(authKey, instanceID, model string, expiresAt time.Time, step int) {
	if g == nil || authKey == "" || instanceID == "" {
		return
	}
	g.update(authKey, func(state *freebuffCredentialState) {
		if state.Session == nil || state.Session.InstanceID != instanceID {
			state.Session = &freebuffSessionBook{InstanceID: instanceID}
		}
		state.Session.Model = model
		state.Session.ExpiresAt = freebuffStateTimeString(expiresAt)
		if step > 0 {
			state.Session.Step = step
		}
	})
}

// lastHeartbeat returns when the credential's session was last touched. A zero
// value means the session was never heartbeated in this process.
func (g *freebuffGuard) lastHeartbeat(authKey string) time.Time {
	if g == nil {
		return time.Time{}
	}
	state := g.state(authKey)
	if state.Session == nil {
		return time.Time{}
	}
	return freebuffStateTime(state.Session.LastHeartbeat)
}

// noteHeartbeat records when the session was last touched.
func (g *freebuffGuard) noteHeartbeat(authKey, instanceID string, at time.Time) {
	if g == nil || authKey == "" || instanceID == "" {
		return
	}
	g.update(authKey, func(state *freebuffCredentialState) {
		if state.Session == nil || state.Session.InstanceID != instanceID {
			return
		}
		state.Session.LastHeartbeat = freebuffStateTimeString(at)
	})
}

// clearSession forgets the session bookkeeping of a credential, for example after
// the session was released.
func (g *freebuffGuard) clearSession(authKey, instanceID string) {
	if g == nil || authKey == "" {
		return
	}
	g.update(authKey, func(state *freebuffCredentialState) {
		if state.Session == nil {
			return
		}
		if instanceID != "" && state.Session.InstanceID != instanceID {
			return
		}
		state.Session = nil
	})
}

// adoptedSession returns the persisted session of a credential when it is still
// usable for the requested model, so a restarted process resumes it instead of
// paying for a new hourly session.
func (g *freebuffGuard) adoptedSession(authKey, model string) (freebuffSessionBook, bool) {
	if g == nil {
		return freebuffSessionBook{}, false
	}
	state := g.state(authKey)
	if state.Session == nil || strings.TrimSpace(state.Session.InstanceID) == "" {
		return freebuffSessionBook{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(state.Session.Model), strings.TrimSpace(model)) {
		return freebuffSessionBook{}, false
	}
	if expires := freebuffStateTime(state.Session.ExpiresAt); !expires.IsZero() && !expires.After(g.now()) {
		return freebuffSessionBook{}, false
	}
	return *state.Session, true
}

// conversationKey derives a stable per-conversation key from the request. The
// first user turn and the system prompt identify a conversation across the turns
// of a chat, while a new conversation starts with different content.
func freebuffConversationKey(body []byte, systemText string) string {
	first := firstFreebuffUserText(body)
	if first == "" {
		first = strings.TrimSpace(systemText)
	}
	if first == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(first + "\x00" + strings.TrimSpace(systemText)))
	return hex.EncodeToString(sum[:16])
}

// firstFreebuffUserText returns the text of the first user message of a payload.
func firstFreebuffUserText(body []byte) string {
	for _, message := range gjson.GetBytes(body, "messages").Array() {
		if !strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "user") {
			continue
		}
		content := message.Get("content")
		if content.Type == gjson.String {
			return strings.TrimSpace(content.String())
		}
		if content.IsArray() {
			var b strings.Builder
			for _, part := range content.Array() {
				if text := part.Get("text").String(); text != "" {
					b.WriteString(text)
				}
			}
			return strings.TrimSpace(b.String())
		}
	}
	return ""
}
