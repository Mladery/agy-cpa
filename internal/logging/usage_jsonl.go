package logging

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// UsageJSONLFileEnv is the environment variable that overrides where the usage
// JSONL sink writes (default: <logs dir>/usage.jsonl).
const UsageJSONLFileEnv = "CPA_USAGE_FILE"

// ResolveUsageJSONLPath returns where the per-request usage ledger lives: the
// CPA_USAGE_FILE override when set, otherwise usage.jsonl in the log directory.
// The sink and the readers of the ledger must agree on this path.
func ResolveUsageJSONLPath(cfg *config.Config) string {
	if path := strings.TrimSpace(os.Getenv(UsageJSONLFileEnv)); path != "" {
		return path
	}
	return filepath.Join(ResolveLogDirectory(cfg), "usage.jsonl")
}

// usageJSONLRecord is the on-disk shape of one usage event.
type usageJSONLRecord struct {
	Timestamp           string `json:"ts"`
	APIKey              string `json:"api_key"`
	Discord             string `json:"discord,omitempty"`
	Provider            string `json:"provider,omitempty"`
	ExecutorType        string `json:"executor_type,omitempty"`
	Model               string `json:"model,omitempty"`
	Alias               string `json:"alias,omitempty"`
	Source              string `json:"source,omitempty"`
	AuthID              string `json:"auth_id,omitempty"`
	AuthType            string `json:"auth_type,omitempty"`
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	ReasoningTokens     int64  `json:"reasoning_tokens"`
	CachedTokens        int64  `json:"cached_tokens"`
	CacheReadTokens     int64  `json:"cache_read_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_tokens"`
	TotalTokens         int64  `json:"total_tokens"`
	Failed              bool   `json:"failed"`
	StatusCode          int    `json:"status_code,omitempty"`
	FailBody            string `json:"fail_body,omitempty"`
	LatencyMS           int64  `json:"latency_ms"`
	TTFTMS              int64  `json:"ttft_ms,omitempty"`
}

// UsageJSONLSink implements usage.Plugin by appending one JSON line per record
// to a chmod-0600 file. It enriches each record with the Discord username that
// owns the API key (when the user-keys registry is configured).
type UsageJSONLSink struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// NewUsageJSONLSink opens (creating if needed) the sink file at path.
func NewUsageJSONLSink(path string) (*UsageJSONLSink, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &UsageJSONLSink{path: path, f: f}, nil
}

// HandleUsage implements usage.Plugin.
func (s *UsageJSONLSink) HandleUsage(_ context.Context, record usage.Record) {
	if s == nil || s.f == nil {
		return
	}
	rec := usageJSONLRecord{
		Timestamp:           record.RequestedAt.Format(time.RFC3339Nano),
		APIKey:              record.APIKey,
		Discord:             DiscordUsernameForHeader(record.APIKey),
		Provider:            record.Provider,
		ExecutorType:        record.ExecutorType,
		Model:               record.Model,
		Alias:               record.Alias,
		Source:              record.Source,
		AuthID:              record.AuthID,
		AuthType:            record.AuthType,
		InputTokens:         record.Detail.InputTokens,
		OutputTokens:        record.Detail.OutputTokens,
		ReasoningTokens:     record.Detail.ReasoningTokens,
		CachedTokens:        record.Detail.CachedTokens,
		CacheReadTokens:     record.Detail.CacheReadTokens,
		CacheCreationTokens: record.Detail.CacheCreationTokens,
		TotalTokens:         record.Detail.TotalTokens,
		Failed:              record.Failed,
		StatusCode:          record.Fail.StatusCode,
		FailBody:            truncate(record.Fail.Body, 400),
		LatencyMS:           record.Latency.Milliseconds(),
		TTFTMS:              record.TTFT.Milliseconds(),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.f.Write(append(line, '\n'))
}

// Close closes the underlying file.
func (s *UsageJSONLSink) Close() error {
	if s == nil || s.f == nil {
		return nil
	}
	return s.f.Close()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
