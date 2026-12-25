package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
)

// waitForPeek reads one peek event, failing the test instead of blocking forever
// when a peek that should fire does not: a blocking receive on a disabled peek
// hangs the whole package run rather than reporting the regression.
func waitForPeek(t *testing.T, peek *StreamPeek) StreamPeekEvent {
	t.Helper()
	select {
	case event := <-peek.C():
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("the peek never fired: the first-chunk heartbeat is disabled")
		return StreamPeekExpired
	}
}

func TestStreamPeekDisabledIsNil(t *testing.T) {
	peek := NewStreamPeek(0, time.Second)
	if peek != nil {
		t.Fatalf("NewStreamPeek(0, ...) = %v, want nil so the caller's select loop is unchanged", peek)
	}
	if peek.C() != nil {
		t.Fatal("a disabled peek must expose a nil channel so its select case never fires")
	}
	peek.Stop() // must accept a nil peek

	// The disabled peek must never deliver an event, which is what keeps a caller
	// that skips the guard behaving exactly as before.
	select {
	case event := <-peek.C():
		t.Fatalf("a disabled peek delivered %v", event)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStreamPeekExpiresThenBeats(t *testing.T) {
	peek := NewStreamPeek(20*time.Millisecond, 10*time.Millisecond)
	defer peek.Stop()

	if event := waitForPeek(t, peek); event != StreamPeekExpired {
		t.Fatalf("first event = %v, want StreamPeekExpired", event)
	}

	beats := 0
	deadline := time.After(2 * time.Second)
	for beats < 2 {
		select {
		case event := <-peek.C():
			if event != StreamPeekBeat {
				t.Fatalf("later event = %v, want StreamPeekBeat", event)
			}
			beats++
		case <-deadline:
			t.Fatalf("saw %d beats after the expiry, want at least 2", beats)
		}
	}
}

func TestStreamPeekClampsIntervalToDelay(t *testing.T) {
	// An interval longer than the delay would go quiet again right after the first
	// beat, which is the silence the peek exists to remove.
	peek := NewStreamPeek(20*time.Millisecond, time.Hour)
	defer peek.Stop()

	if event := waitForPeek(t, peek); event != StreamPeekExpired {
		t.Fatalf("first event = %v, want StreamPeekExpired", event)
	}
	select {
	case event := <-peek.C():
		if event != StreamPeekBeat {
			t.Fatalf("second event = %v, want StreamPeekBeat", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no beat within the delay, so the interval was not clamped to the delay")
	}
}

func TestStreamPeekStopEndsEvents(t *testing.T) {
	peek := NewStreamPeek(10*time.Millisecond, 10*time.Millisecond)
	if event := waitForPeek(t, peek); event != StreamPeekExpired {
		t.Fatalf("first event = %v, want StreamPeekExpired", event)
	}
	peek.Stop()
	peek.Stop() // idempotent

	select {
	case event := <-peek.C():
		t.Fatalf("event %v arrived after Stop", event)
	case <-time.After(200 * time.Millisecond):
		// No further event: the peek stopped when the first chunk arrived.
	}
}

func TestStreamFirstChunkHeartbeatIsOnByDefault(t *testing.T) {
	if got := StreamFirstChunkHeartbeat(nil); got != 8*time.Second {
		t.Fatalf("StreamFirstChunkHeartbeat(nil) = %v, want the 8s default: the guard must be on unless it is turned off", got)
	}
	if got := StreamFirstChunkHeartbeat(&config.SDKConfig{}); got != 8*time.Second {
		t.Fatalf("unset first-chunk heartbeat = %v, want the 8s default", got)
	}
	cfg := &config.SDKConfig{}
	cfg.Streaming.FirstChunkHeartbeatSeconds = 3
	if got := StreamFirstChunkHeartbeat(cfg); got != 3*time.Second {
		t.Fatalf("configured first-chunk heartbeat = %v, want 3s", got)
	}
	cfg.Streaming.FirstChunkHeartbeatSeconds = -1
	if got := StreamFirstChunkHeartbeat(cfg); got != 0 {
		t.Fatalf("negative first-chunk heartbeat = %v, want 0 (disabled)", got)
	}
}

func TestStreamTerminalTrackerNeedsACompletionMarker(t *testing.T) {
	tracker := NewStreamTerminalTracker(`"finish_reason":"`)
	tracker.Observe([]byte(`data: {"choices":[{"delta":{"content":"half"}}]}`))
	if tracker.Seen() {
		t.Fatal("a chunk without a finish_reason must not count as complete")
	}
	// A null finish_reason is what intermediate OpenAI chunks carry, so it must not
	// be mistaken for a completed answer.
	tracker.Observe([]byte(`data: {"choices":[{"delta":{},"finish_reason":null}]}`))
	if tracker.Seen() {
		t.Fatal("finish_reason:null must not count as a completion marker")
	}
	tracker.Observe([]byte(`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`))
	if !tracker.Seen() {
		t.Fatal("a chunk carrying finish_reason must count as complete")
	}
}

func TestStreamTerminalTrackerMarkersPerProtocol(t *testing.T) {
	claude := NewStreamTerminalTracker("message_stop")
	claude.Observe([]byte("event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"))
	if claude.Seen() {
		t.Fatal("message_delta alone must not count as complete: the terminal event is message_stop")
	}
	claude.Observe([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	if !claude.Seen() {
		t.Fatal("message_stop must count as complete")
	}

	gemini := NewStreamTerminalTracker("finishReason")
	gemini.Observe([]byte(`{"candidates":[{"content":{"parts":[{"text":"half"}]}}]}`))
	if gemini.Seen() {
		t.Fatal("a Gemini chunk without finishReason must not count as complete")
	}
	gemini.Observe([]byte(`{"candidates":[{"finishReason":"STOP"}]}`))
	if !gemini.Seen() {
		t.Fatal("finishReason must count as complete")
	}
}

func TestStreamTerminalTrackerToleratesJSONWhitespace(t *testing.T) {
	// Python json.dumps writes a space after every colon, and
	// the raw SSE line also carries the "data: " prefix and a trailing newline.
	spaced := NewStreamTerminalTracker(`"finish_reason":"`)
	spaced.Observe([]byte("data: {\"choices\": [{\"delta\": {}, \"finish_reason\": null}]}\n\n"))
	if spaced.Seen() {
		t.Fatal("finish_reason: null with whitespace must not count as complete")
	}
	spaced.Observe([]byte("data: {\"choices\": [{\"delta\": {}, \"finish_reason\": \"\"}]}\n\n"))
	if spaced.Seen() {
		t.Fatal("an empty finish_reason string must not count as complete")
	}
	spaced.Observe([]byte("data: {\"choices\": [{\"delta\": {}, \"finish_reason\": \"stop\"}]}\n\n"))
	if !spaced.Seen() {
		t.Fatal("finish_reason with whitespace around the colon must count as complete")
	}

	claude := NewStreamTerminalTracker("message_stop")
	claude.Observe([]byte("event: message_stop\ndata: {\"type\": \"message_stop\"}\n\n"))
	if !claude.Seen() {
		t.Fatal("message_stop with whitespace must count as complete")
	}
}

func TestStreamTerminalTrackerCloseError(t *testing.T) {
	truncated := NewStreamTerminalTracker(`"finish_reason":"`)
	errMsg := truncated.CloseError("test model=truncated")
	if errMsg == nil {
		t.Fatal("CloseError must report a stream that ended without its terminal marker")
	}
	if errMsg.StatusCode != http.StatusBadGateway {
		t.Fatalf("CloseError status = %d, want %d", errMsg.StatusCode, http.StatusBadGateway)
	}
	if errMsg.Error == nil || !strings.Contains(errMsg.Error.Error(), "before the response was complete") {
		t.Fatalf("CloseError message = %v, want it to say the stream ended early", errMsg.Error)
	}

	completed := NewStreamTerminalTracker(`"finish_reason":"`)
	completed.Observe([]byte(`"finish_reason":"stop"`))
	if errMsg := completed.CloseError("test model=complete"); errMsg != nil {
		t.Fatalf("CloseError on a completed stream = %v, want nil", errMsg)
	}

	// A nil tracker is how a path without the guard keeps its old behaviour.
	var absent *StreamTerminalTracker
	if !absent.Seen() {
		t.Fatal("a nil tracker must report Seen so a path without one is never treated as truncated")
	}
	if errMsg := absent.CloseError("test model=legacy"); errMsg != nil {
		t.Fatalf("CloseError on a nil tracker = %v, want nil", errMsg)
	}
}

type peekTestWriter struct {
	header  http.Header
	body    strings.Builder
	status  int
	flushes int
}

func (w *peekTestWriter) Header() http.Header { return w.header }

func (w *peekTestWriter) Write(data []byte) (int, error) { return w.body.Write(data) }

func (w *peekTestWriter) WriteHeader(status int) { w.status = status }

func (w *peekTestWriter) Flush() { w.flushes++ }

// TestForwardStreamReportsATruncatedStream is the end-to-end guard for the
// reported bug: an upstream stream that closes after some text but without its
// terminal marker used to be closed with a clean completion, so the client kept a
// half answer and reported nothing.
func TestForwardStreamReportsATruncatedStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newContext := func() (*gin.Context, *peekTestWriter) {
		writer := &peekTestWriter{header: http.Header{}}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		return c, writer
	}

	// Truncated: the channel closes after one chunk and no terminal marker arrives.
	c, writer := newContext()
	tracker := NewStreamTerminalTracker(`"finish_reason":"`)
	data := make(chan []byte, 1)
	data <- []byte(`data: {"choices":[{"delta":{"content":"half"}}]}`)
	close(data)
	errs := make(chan *interfaces.ErrorMessage)
	close(errs)

	var terminalErr *interfaces.ErrorMessage
	doneCalled := false
	cancelErr := errors.New("sentinel")
	handler := &BaseAPIHandler{}
	handler.ForwardStream(c, writer, func(err error) { cancelErr = err }, data, errs, StreamForwardOptions{
		WriteChunk: func(chunk []byte) {
			tracker.Observe(chunk)
			_, _ = c.Writer.Write(chunk)
		},
		CloseError:         func() *interfaces.ErrorMessage { return tracker.CloseError("test model=truncated") },
		WriteTerminalError: func(errMsg *interfaces.ErrorMessage) { terminalErr = errMsg },
		WriteDone:          func() { doneCalled = true },
	})

	if terminalErr == nil {
		t.Fatal("a truncated stream must reach WriteTerminalError instead of finishing cleanly")
	}
	if doneCalled {
		t.Fatal("a truncated stream must not be closed with a completion marker")
	}
	if cancelErr == nil || cancelErr.Error() != terminalErr.Error.Error() {
		t.Fatalf("cancel error = %v, want the terminal error", cancelErr)
	}
	if !strings.Contains(writer.body.String(), "half") {
		t.Fatalf("body %q lost the text received before the truncation", writer.body.String())
	}

	// Positive control: the same shape carrying a terminal marker completes cleanly.
	c2, writer2 := newContext()
	tracker2 := NewStreamTerminalTracker(`"finish_reason":"`)
	data2 := make(chan []byte, 1)
	data2 <- []byte(`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	close(data2)
	errs2 := make(chan *interfaces.ErrorMessage)
	close(errs2)
	var terminalErr2 *interfaces.ErrorMessage
	done2 := false
	handler.ForwardStream(c2, writer2, func(error) {}, data2, errs2, StreamForwardOptions{
		WriteChunk: func(chunk []byte) {
			tracker2.Observe(chunk)
			_, _ = c2.Writer.Write(chunk)
		},
		CloseError:         func() *interfaces.ErrorMessage { return tracker2.CloseError("test model=complete") },
		WriteTerminalError: func(errMsg *interfaces.ErrorMessage) { terminalErr2 = errMsg },
		WriteDone:          func() { done2 = true },
	})
	if terminalErr2 != nil {
		t.Fatalf("a completed stream reported %v, want no terminal error", terminalErr2)
	}
	if !done2 {
		t.Fatal("a completed stream must be closed with its completion marker")
	}
}

// TestStreamingHandlersWireTheTruncationGuard is a static check: the guard only
// works if each client-facing streaming handler builds a terminal tracker, starts
// the first-chunk peek, and consults the tracker on BOTH paths that can end the
// stream - the wait for the first chunk, and the forwarder that takes over after
// it. A handler that forgets one of them silently goes back to keeping half
// answers, and no runtime assertion can see that, because the runtime path that
// regresses is the one where the upstream stops talking.
func TestStreamingHandlersWireTheTruncationGuard(t *testing.T) {
	files := map[string]string{
		"openai": "openai/openai_handlers.go",
		"claude": "claude/code_handlers.go",
		"gemini": "gemini/gemini_handlers.go",
	}
	for name, path := range files {
		source, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatalf("read %s: %v", path, errRead)
		}
		text := string(source)
		for _, want := range []string{"NewStreamTerminalTracker", "NewStreamPeek", "CloseError:", "WriteTerminalError:"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s handler does not wire %q, so a truncated stream would look like a finished answer", name, want)
			}
		}
		// One call site is the first-chunk wait, the other is the forwarder that
		// takes over afterwards; a no-op hook keeps this count at one and would let
		// a truncated stream through on that path.
		if got := strings.Count(text, "tracker.CloseError("); got < 2 {
			t.Fatalf("%s handler consults the terminal tracker %d time(s), want 2: both the first-chunk wait and the forwarder must report a stream that ended without its marker", name, got)
		}
	}
}
