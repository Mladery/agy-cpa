package executor

import (
	"net/http"
	"testing"
	"time"
)

func TestParseRetryAfterSeconds(t *testing.T) {
	delay, ok := parseRetryAfter(" 3600 ")
	if !ok {
		t.Fatalf("delay-seconds form was rejected")
	}
	if delay != time.Hour {
		t.Fatalf("delay = %v, want 1h", delay)
	}
}

func TestParseRetryAfterHTTPDate(t *testing.T) {
	when := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	delay, ok := parseRetryAfter(when)
	if !ok {
		t.Fatalf("http-date form was rejected")
	}
	// The header has second resolution, so allow a couple of seconds of slack.
	if delay < 85*time.Second || delay > 92*time.Second {
		t.Fatalf("delay = %v, want about 90s", delay)
	}
}

func TestParseRetryAfterRejectsGarbage(t *testing.T) {
	for _, raw := range []string{"", "   ", "0", "-5", "soon", "Wed, 32 Nov 2026 00:00:00 GMT"} {
		if _, ok := parseRetryAfter(raw); ok {
			t.Fatalf("%q was accepted", raw)
		}
	}
}

func TestStatusErrFromResponseCarriesRetryAfter(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"32027"}},
	}
	errStatus := statusErrFromResponse(resp, []byte(`{"error":"FreeUsageLimitError"}`))
	if errStatus.code != http.StatusTooManyRequests {
		t.Fatalf("code = %d, want 429", errStatus.code)
	}
	if errStatus.retryAfter == nil {
		t.Fatalf("retryAfter was dropped")
	}
	if *errStatus.retryAfter != 32027*time.Second {
		t.Fatalf("retryAfter = %v, want 32027s", *errStatus.retryAfter)
	}
	if errStatus.msg != `{"error":"FreeUsageLimitError"}` {
		t.Fatalf("msg = %q, body was not preserved", errStatus.msg)
	}
}

func TestStatusErrFromResponseWithoutHeader(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}}
	errStatus := statusErrFromResponse(resp, []byte("boom"))
	if errStatus.retryAfter != nil {
		t.Fatalf("retryAfter = %v, want nil", *errStatus.retryAfter)
	}
}
