// This file holds the two guards against a truncated answer, which users report as
// a reply that stops halfway with no client-side error.
//
// A client decides an answer is finished from the protocol's terminal marker alone
// (OpenAI finish_reason plus data: [DONE], Claude message_stop, Gemini
// finishReason), so a stream that closes without one is indistinguishable from a
// completed answer. StreamTerminalTracker watches the forwarded chunks for the
// marker and StreamForwardOptions.CloseError reports its absence when the upstream
// channel closes cleanly.
//
// Measured on the deployment over the last 40,000 usage attempts before these
// guards existed: p90 time to first token was 19.4 s on gemini-3.7-flash-high and
// 45.8 s on gemini-3.1-pro-low, with 129 attempts past 100 s (clustered at
// 122-124 s) - that is the byte-idle window StreamPeek exists to fill, because all
// three client-facing handlers peek at the first upstream chunk before committing
// SSE headers while the mid-stream keepalive only starts afterwards. Of 14,106
// successful attempts, 919 (6.5%) recorded input usage with no completion usage at
// all, which is the upper bound on silent truncation; the log line below counts the
// real thing. Output caps are ruled out as the cause: the largest observed
// completion was 65,522 tokens, only about 20 of 40,000 records sit at a common cap,
// and the Gemini path deletes maxOutputTokens before sending.
package handlers

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	log "github.com/sirupsen/logrus"
)

// defaultStreamingFirstChunkHeartbeatSeconds is how long a streaming handler may
// wait for the first upstream chunk before it commits the response and starts
// heartbeating. The first token of the large thinking models routinely takes tens
// of seconds, and until it arrives the client sees a completely idle socket.
const defaultStreamingFirstChunkHeartbeatSeconds = 8

// StreamFirstChunkHeartbeat returns how long a streaming handler may wait for the
// first upstream chunk before committing the response and heartbeating. An unset
// value uses the built-in default; a negative value disables the guard.
func StreamFirstChunkHeartbeat(cfg *config.SDKConfig) time.Duration {
	seconds := defaultStreamingFirstChunkHeartbeatSeconds
	if cfg != nil && cfg.Streaming.FirstChunkHeartbeatSeconds != 0 {
		seconds = cfg.Streaming.FirstChunkHeartbeatSeconds
	}
	if seconds < 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// StreamPeekEvent reports why a StreamPeek fired.
type StreamPeekEvent int

const (
	// StreamPeekExpired means the wait for the first chunk exceeded the heartbeat
	// delay: the caller must commit the response now.
	StreamPeekExpired StreamPeekEvent = iota
	// StreamPeekBeat means the caller should write one heartbeat while the wait
	// continues.
	StreamPeekBeat
)

// StreamPeek bounds the wait for the first upstream chunk.
//
// While the peek is pending nothing has been written to the client yet, so the
// socket is idle and a chat client cannot tell a slow first token from a dead
// connection: it gives up, or keeps a half answer, and the proxy learns about it
// only as a client cancellation. After the delay the caller commits the SSE
// headers and writes a heartbeat on every beat until the first chunk arrives, so
// the connection stays alive while the upstream is still working.
//
// A nil *StreamPeek is valid and never fires, which lets a caller keep its select
// loop unchanged when the guard is disabled.
type StreamPeek struct {
	events   chan StreamPeekEvent
	stop     chan struct{}
	stopOnce sync.Once
}

// NewStreamPeek starts a peek that fires StreamPeekExpired after delay and then
// StreamPeekBeat every interval. A delay of zero or less disables the peek and
// returns nil. An interval of zero or less, or longer than the delay, is clamped
// to the delay so the wait cannot go quiet again right after the first beat.
func NewStreamPeek(delay, interval time.Duration) *StreamPeek {
	if delay <= 0 {
		return nil
	}
	if interval <= 0 || interval > delay {
		interval = delay
	}
	peek := &StreamPeek{events: make(chan StreamPeekEvent), stop: make(chan struct{})}
	go peek.run(delay, interval)
	return peek
}

func (p *StreamPeek) run(delay, interval time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-p.stop:
		return
	case <-timer.C:
	}
	select {
	case p.events <- StreamPeekExpired:
	case <-p.stop:
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			select {
			case p.events <- StreamPeekBeat:
			case <-p.stop:
				return
			}
		}
	}
}

// C returns the event channel, or nil when the peek is disabled or absent.
func (p *StreamPeek) C() <-chan StreamPeekEvent {
	if p == nil {
		return nil
	}
	return p.events
}

// Stop ends the peek. It accepts a nil peek and may be called more than once.
func (p *StreamPeek) Stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() { close(p.stop) })
}

// StreamTerminalTracker records whether the chunks written to a streaming client
// carried the marker that tells that client the answer is complete.
//
// A stream that ends without its terminal marker is a truncated answer, not a
// finished one, but the client cannot tell the difference: it keeps whatever
// text arrived and reports nothing. The markers are the client-visible protocol
// markers, so this asks exactly the question the client asks.
type StreamTerminalTracker struct {
	markers []string
	seen    bool
}

// NewStreamTerminalTracker builds a tracker for one client protocol. Each marker
// is a byte sequence that only a completed response contains.
func NewStreamTerminalTracker(markers ...string) *StreamTerminalTracker {
	return &StreamTerminalTracker{markers: markers}
}

// Observe records one chunk written to the client. It is safe on a nil tracker.
//
// Matching ignores JSON whitespace: upstreams serialize SSE payloads both as
// {"finish_reason":"stop"} and as {"finish_reason": "stop"} (Python json.dumps
// puts a space after every colon). Without this a complete stream that simply
// formats its JSON differently was reported as truncated.
func (t *StreamTerminalTracker) Observe(chunk []byte) {
	if t == nil || t.seen || len(chunk) == 0 {
		return
	}
	compact := compactStreamWhitespace(chunk)
	for _, marker := range t.markers {
		normalized := string(compactStreamWhitespace([]byte(marker)))
		if normalized == "" {
			continue
		}
		if containsTerminalMarker(compact, normalized) {
			t.seen = true
			return
		}
	}
}

// compactStreamWhitespace drops ASCII whitespace so JSON markers match
// regardless of how the upstream pretty-prints its payloads.
func compactStreamWhitespace(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		}
		out = append(out, c)
	}
	return out
}

// containsTerminalMarker reports whether compact carries marker as a completed
// value. A marker ending in `:"` (the OpenAI finish_reason prefix) must not be
// satisfied by an empty string value such as `"finish_reason":""`.
func containsTerminalMarker(compact []byte, marker string) bool {
	emptyValueCheck := strings.HasSuffix(marker, `:"`)
	for start := 0; start+len(marker) <= len(compact); {
		idx := bytes.Index(compact[start:], []byte(marker))
		if idx < 0 {
			return false
		}
		at := start + idx
		if emptyValueCheck && at+len(marker) < len(compact) && compact[at+len(marker)] == '"' {
			start = at + 1
			continue
		}
		return true
	}
	return false
}

// Seen reports whether a terminal marker has been observed.
func (t *StreamTerminalTracker) Seen() bool {
	return t == nil || t.seen
}

// CloseError is the StreamForwardOptions.CloseError hook: it reports an error
// when a stream closed without its terminal marker, and nil when the stream
// completed. label names the path and model for the log line that counts how
// often this happens.
func (t *StreamTerminalTracker) CloseError(label string) *interfaces.ErrorMessage {
	if t.Seen() {
		return nil
	}
	log.Warnf("stream ended without a terminal marker, reporting a truncated stream: %s", label)
	return &interfaces.ErrorMessage{
		StatusCode: http.StatusBadGateway,
		Error:      errors.New("upstream stream ended before the response was complete"),
	}
}
