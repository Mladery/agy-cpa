package nebula

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func readAll(t *testing.T, body io.ReadCloser) string {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = body.Close()
	return string(raw)
}

// A gateway answering "Content-Encoding: br" without being asked handed its
// compressed bytes to the SSE parser and, on a non-streaming call, to the
// caller: 200 with a body of binary.
func TestDecodeUpstreamBodyBrotli(t *testing.T) {
	const payload = `{"choices":[{"message":{"content":"ok"}}]}`
	var buf bytes.Buffer
	bw := brotli.NewWriter(&buf)
	if _, err := bw.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	_ = bw.Close()

	res := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Encoding": []string{"br"}},
		Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
	}
	if err := decodeUpstreamBody(res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := readAll(t, res.Body); got != payload {
		t.Fatalf("body = %q, want %q", got, payload)
	}
	if res.Header.Get("Content-Encoding") != "" {
		t.Fatalf("content-encoding header survived: %q", res.Header.Get("Content-Encoding"))
	}
}

func TestDecodeUpstreamBodyGzipAndZstd(t *testing.T) {
	const payload = "hello 世界"

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(payload))
	_ = zw.Close()

	res := &http.Response{StatusCode: 200, Header: http.Header{"Content-Encoding": []string{"gzip"}}, Body: io.NopCloser(bytes.NewReader(gz.Bytes()))}
	if err := decodeUpstreamBody(res); err != nil {
		t.Fatalf("gzip decode: %v", err)
	}
	if got := readAll(t, res.Body); got != payload {
		t.Fatalf("gzip body = %q", got)
	}

	var zs bytes.Buffer
	enc, err := zstd.NewWriter(&zs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = enc.Write([]byte(payload))
	_ = enc.Close()

	res = &http.Response{StatusCode: 200, Header: http.Header{"Content-Encoding": []string{"zstd"}}, Body: io.NopCloser(bytes.NewReader(zs.Bytes()))}
	if err := decodeUpstreamBody(res); err != nil {
		t.Fatalf("zstd decode: %v", err)
	}
	if got := readAll(t, res.Body); got != payload {
		t.Fatalf("zstd body = %q", got)
	}
}

func TestDecodeUpstreamBodyLeavesPlainAndRejectsUnknown(t *testing.T) {
	res := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("plain"))}
	if err := decodeUpstreamBody(res); err != nil {
		t.Fatalf("identity rejected: %v", err)
	}
	if got := readAll(t, res.Body); got != "plain" {
		t.Fatalf("identity body = %q", got)
	}

	res = &http.Response{StatusCode: 200, Header: http.Header{"Content-Encoding": []string{"compress"}}, Body: io.NopCloser(strings.NewReader("x"))}
	if err := decodeUpstreamBody(res); err == nil {
		t.Fatalf("unknown encoding accepted: the body would reach the parser compressed")
	}
}
