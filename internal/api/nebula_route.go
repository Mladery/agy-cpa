package api

// Nebula data-plane wiring.
//
// Two things happen here:
//
//  1. /_nebula/v1 is mounted on loopback for anyone who wants to configure it as
//     a plain openai-compatibility provider.
//  2. The gateway's own /v1 routes intercept nebula-* models directly. That is
//     the path the panel and the portal rely on: it needs no provider block, so
//     adding an upstream is a panel action rather than a config edit and a
//     restart.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/nebula"
)

// nebulaChatMiddleware serves a nebula-* request from the in-process pool and
// leaves every other model to the normal handler chain. It must be registered
// right after authentication and before the model gates: those gates reject
// models they do not know, and a nebula model is never in the registry.
func (s *Server) nebulaChatMiddleware() gin.HandlerFunc {
	initNebulaIdentity()
	return func(c *gin.Context) {
		if !nebulaPayloadPath(c.Request.URL.Path) {
			return
		}
		// readRequestBodyModel restores the body, so a passthrough call still
		// sees the full payload.
		model := readRequestBodyModel(c)
		if !nebula.IsModelName(model) {
			return
		}
		body := readRequestBodyRaw(c)
		nebula.ServeChat(c.Writer, c.Request, body)
		c.Abort()
	}
}

// nebulaPayloadPath bounds the intercept to the routes whose request and
// response shape nebula actually speaks (OpenAI chat/completions). A nebula
// model posted to /v1/messages falls through and gets the usual "unknown model"
// answer instead of an OpenAI body in an Anthropic envelope.
func nebulaPayloadPath(path string) bool {
	return strings.HasSuffix(path, "/chat/completions") || strings.HasSuffix(path, "/completions")
}

// nebulaModelsMiddleware appends the pool's models to the gateway catalogue.
// It captures the handler's JSON because the catalogue is written straight to
// the client; the payload is one small object, so the copy is cheap.
func (s *Server) nebulaModelsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodGet || !strings.HasSuffix(c.Request.URL.Path, "/models") {
			return
		}
		if !nebula.Enabled() {
			return
		}
		extra := nebula.Catalogue()
		if len(extra) == 0 {
			return
		}

		buf := &bufferedWriter{header: http.Header{}}
		original := c.Writer
		c.Writer = &ginWriterAdapter{ResponseWriter: buf}
		c.Next()
		c.Writer = original

		// The inner handler reported an error or something that is not the
		// model catalogue: pass it through untouched.
		merged, ok := mergeNebulaModels(buf, extra)
		if !ok {
			copyBuffered(c, buf)
			return
		}
		for name, values := range buf.header {
			for _, v := range values {
				c.Writer.Header().Add(name, v)
			}
		}
		c.Writer.Header().Set("content-type", "application/json")
		c.Writer.WriteHeader(buf.status)
		_, _ = c.Writer.Write(merged)
		c.Abort()
	}
}

func mergeNebulaModels(buf *bufferedWriter, extra []nebula.ModelInfo) ([]byte, bool) {
	if buf.status < 200 || buf.status >= 300 {
		return nil, false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(buf.body.Bytes(), &payload); err != nil {
		return nil, false
	}
	rawData, ok := payload["data"]
	if !ok {
		return nil, false
	}
	var rows []map[string]any
	if err := json.Unmarshal(rawData, &rows); err != nil {
		return nil, false
	}
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if id, ok := row["id"].(string); ok {
			seen[id] = struct{}{}
		}
	}
	for _, m := range extra {
		if _, dup := seen[m.ID]; dup {
			continue
		}
		rows = append(rows, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"owned_by": m.OwnedBy,
			"created":  time.Now().Unix(),
		})
	}
	merged, err := json.Marshal(rows)
	if err != nil {
		return nil, false
	}
	payload["data"] = merged
	out, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	return out, true
}

func copyBuffered(c *gin.Context, buf *bufferedWriter) {
	for name, values := range buf.header {
		for _, v := range values {
			c.Writer.Header().Add(name, v)
		}
	}
	status := buf.status
	if status == 0 {
		status = http.StatusOK
	}
	c.Writer.WriteHeader(status)
	_, _ = io.Copy(c.Writer, bytes.NewReader(buf.body.Bytes()))
	c.Abort()
}

// bufferedWriter captures a handler's output so it can be merged before the
// client sees it.
type bufferedWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (b *bufferedWriter) Header() http.Header { return b.header }
func (b *bufferedWriter) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}
func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// ginWriterAdapter makes the buffered writer speak the slice of gin.ResponseWriter
// the inner handler touches: Status, WriteHeaderNow, Written, Size, WriteString,
// Flush. Hijack and Pusher are stubbed: this writer only ever carries one JSON
// object, never a stream or a websocket.
type ginWriterAdapter struct {
	http.ResponseWriter
}

func (g *ginWriterAdapter) Status() int {
	if bw, ok := g.ResponseWriter.(*bufferedWriter); ok && bw.status != 0 {
		return bw.status
	}
	return http.StatusOK
}

func (g *ginWriterAdapter) Size() int { return 0 }

func (g *ginWriterAdapter) Written() bool {
	if bw, ok := g.ResponseWriter.(*bufferedWriter); ok {
		return bw.status != 0
	}
	return false
}

func (g *ginWriterAdapter) WriteHeaderNow() {}

func (g *ginWriterAdapter) WriteString(s string) (int, error) { return g.Write([]byte(s)) }

func (g *ginWriterAdapter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

func (g *ginWriterAdapter) CloseNotify() <-chan bool { return make(chan bool) }

func (g *ginWriterAdapter) Flush() {}

func (g *ginWriterAdapter) Pusher() http.Pusher { return nil }
