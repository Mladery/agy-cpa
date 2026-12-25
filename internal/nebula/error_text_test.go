package nebula

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// A caller-side status must not bench the channel. This is the regression that
// took a healthy upstream out of rotation for five minutes because one request
// carried a 400.
func TestCooldownForSeparatesRequestFromChannel(t *testing.T) {
	cases := []struct {
		status int
		want   time.Duration
	}{
		{http.StatusBadRequest, 0},
		{http.StatusNotFound, 0},
		{http.StatusRequestEntityTooLarge, 0},
		{http.StatusUnprocessableEntity, 0},
		{http.StatusUnauthorized, 3 * time.Minute},
		{http.StatusForbidden, 3 * time.Minute},
		{http.StatusTooManyRequests, 30 * time.Second},
		{http.StatusInternalServerError, 30 * time.Second},
		{http.StatusBadGateway, 30 * time.Second},
	}
	for _, c := range cases {
		if got := cooldownFor(c.status); got != c.want {
			t.Fatalf("cooldownFor(%d) = %s, want %s", c.status, got, c.want)
		}
	}
}

func TestMarkFailureWithZeroBaseRecordsWithoutBenching(t *testing.T) {
	const id = "ep-test-zero-base"
	defer forgetHealth(id)

	for i := 0; i < 3; i++ {
		health.markFailure(id, "bad payload", http.StatusBadRequest, cooldownFor(http.StatusBadRequest))
	}
	if left := health.cooling(id); left != 0 {
		t.Fatalf("400 benched the channel for %s", left)
	}
	v := healthView(id)
	if v.Failures != 0 {
		t.Fatalf("failures = %d, want 0: a caller error must not ratchet the next bench", v.Failures)
	}
	if v.LastStatus != http.StatusBadRequest || v.LastError != "bad payload" {
		t.Fatalf("last error not recorded: %+v", v)
	}
}

// The same entry still has to be benched when the status really is a verdict.
func TestMarkFailureWithBaseBenches(t *testing.T) {
	const id = "ep-test-benched"
	defer forgetHealth(id)

	health.markFailure(id, "key revoked", http.StatusUnauthorized, cooldownFor(http.StatusUnauthorized))
	if left := health.cooling(id); left <= 0 {
		t.Fatalf("401 did not bench the channel")
	}
	if v := healthView(id); v.Failures != 1 {
		t.Fatalf("failures = %d, want 1", v.Failures)
	}
}

func TestErrorTextKeepsReadableBodies(t *testing.T) {
	body := []byte(`{"error":{"message":"context length exceeded","type":"invalid_request_error"}}`)
	if got := errorText(body, "application/json"); got != string(body) {
		t.Fatalf("errorText = %q, want the body itself", got)
	}
	if got := errorText(nil, "application/json"); got != "" {
		t.Fatalf("empty body produced %q", got)
	}
}

// A binary body used to reach the panel as a wall of U+FFFD: JSON encoding
// replaces every invalid byte, which is unrecoverable and tells nobody anything.
func TestErrorTextSummarisesBinaryBodies(t *testing.T) {
	raw := []byte{0x7e, 0x44, 0x89, 0xd9, 0x1e, 0x45, 0x24, 0xff, 0x00, 0x8c, 0x2b, 0x7f, 0x10}
	got := errorText(raw, "application/octet-stream")
	if strings.ContainsAny(got, "\ufffd") {
		t.Fatalf("binary body still leaked replacement characters: %q", got)
	}
	if !strings.Contains(got, "非文本响应") || !strings.Contains(got, "13B") {
		t.Fatalf("summary missing size or label: %q", got)
	}
	if !strings.Contains(got, "7e 44 89") {
		t.Fatalf("summary missing hex head: %q", got)
	}
}

func TestErrorTextUnpacksGzip(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(`{"error":"rate limit reached"}`)); err != nil {
		t.Fatal(err)
	}
	_ = zw.Close()

	got := errorText(buf.Bytes(), "application/json")
	if got != `{"error":"rate limit reached"}` {
		t.Fatalf("gzip body not unpacked: %q", got)
	}
}

// Cutting bytes at offset n splits a rune; the panel then ends with a stray
// replacement character that looks like corruption.
func TestTruncateRunesDoesNotSplitCharacters(t *testing.T) {
	s := strings.Repeat("额度", 300)
	got := truncateRunes(s, 20)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated string is not valid UTF-8")
	}
	if strings.ContainsAny(got, "\ufffd") {
		t.Fatalf("truncation produced replacement characters: %q", got)
	}
	if utf8.RuneCountInString(strings.TrimSuffix(got, "…")) != 20 {
		t.Fatalf("kept %d runes, want 20", utf8.RuneCountInString(strings.TrimSuffix(got, "…")))
	}
}
