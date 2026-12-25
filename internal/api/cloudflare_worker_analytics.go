package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const cloudflareWorkerDailyLimit int64 = 100000

type cloudflareWorkerDaily struct {
	Used      int64   `json:"used"`
	Limit     int64   `json:"limit"`
	Remaining int64   `json:"remaining"`
	Percent   float64 `json:"percent"`
}

// cloudflareAnalyticsResponse parses the Workers HTTP Analytics GraphQL reply
// (accounts -> httpRequestsAdaptiveGroups -> count). Pages/Workers traffic is
// counted here, not under workersInvocationsAdaptive.
type cloudflareAnalyticsResponse struct {
	Data struct {
		Viewer struct {
			Accounts []struct {
				HTTPRequests []struct {
					Count int64 `json:"count"`
				} `json:"httpRequestsAdaptiveGroups"`
			} `json:"accounts"`
		} `json:"viewer"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// queryCloudflareWorkerUsed returns today's request count for the given account.
func queryCloudflareWorkerUsed(ctx context.Context, accountID, token string) (int64, error) {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(token) == "" {
		return 0, nil
	}
	day := time.Now().UTC().Format("2006-01-02")
	start := day + "T00:00:00.000Z"
	end := day + "T23:59:59.999Z"
	query := map[string]any{
		"query": fmt.Sprintf(`query GetWorkersAnalytics { viewer { accounts(filter: {accountTag: %q}) {
			httpRequestsAdaptiveGroups(limit: 10000, filter: {datetime_geq: %q, datetime_leq: %q}) {
				count
			}
		} } }`, accountID, start, end),
	}
	body, err := json.Marshal(query)
	if err != nil {
		return 0, fmt.Errorf("build Cloudflare query: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.cloudflare.com/client/v4/graphql", bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build Cloudflare request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("Cloudflare Analytics request failed: %w", err)
	}
	defer resp.Body.Close()

	var result cloudflareAnalyticsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, fmt.Errorf("invalid Cloudflare Analytics response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || len(result.Errors) > 0 {
		message := "Cloudflare Analytics query failed"
		if len(result.Errors) > 0 && strings.TrimSpace(result.Errors[0].Message) != "" {
			message = result.Errors[0].Message
		}
		return 0, fmt.Errorf("%s", message)
	}

	var used int64
	if len(result.Data.Viewer.Accounts) > 0 {
		for _, row := range result.Data.Viewer.Accounts[0].HTTPRequests {
			used += row.Count
		}
	}
	return used, nil
}

// workerActiveSource resolves the currently active subscription ("primary" or
// "secondary") from the pool refresh state file written by refresh_pool.py.
func workerActiveSource() string {
	path := strings.TrimSpace(os.Getenv("CPA_POOL_WORKER_STATE"))
	if path == "" {
		path = "pool-worker-state.json"
	}
	if !filepath.IsAbs(path) {
		if cwd, err := os.Getwd(); err == nil {
			candidate := filepath.Join(cwd, path)
			if _, err := os.Stat(candidate); err == nil {
				path = candidate
			}
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "primary"
	}
	var state struct {
		Active string `json:"active"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return "primary"
	}
	if strings.EqualFold(strings.TrimSpace(state.Active), "secondary") {
		return "secondary"
	}
	return "primary"
}

func (s *Server) handleCloudflareWorkerAnalytics(c *gin.Context) {
	type accountRow struct {
		Key       string  `json:"key"`
		Used      int64   `json:"used"`
		Limit     int64   `json:"limit"`
		Remaining int64   `json:"remaining"`
		Percent   float64 `json:"percent"`
		Active    bool    `json:"active"`
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()

	day := time.Now().UTC().Format("2006-01-02")

	primaryAccountID := strings.TrimSpace(os.Getenv("CLOUDFLARE_ACCOUNT_ID"))
	primaryToken := strings.TrimSpace(os.Getenv("CLOUDFLARE_API_TOKEN"))
	secondaryAccountID := strings.TrimSpace(os.Getenv("CLOUDFLARE_SECONDARY_ACCOUNT_ID"))
	secondaryToken := strings.TrimSpace(os.Getenv("CLOUDFLARE_SECONDARY_API_TOKEN"))

	if primaryAccountID == "" || primaryToken == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Cloudflare Analytics credentials are not configured"})
		return
	}

	primaryUsed, errPrimary := queryCloudflareWorkerUsed(ctx, primaryAccountID, primaryToken)
	if errPrimary != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": errPrimary.Error()})
		return
	}
	secondaryUsed, errSecondary := queryCloudflareWorkerUsed(ctx, secondaryAccountID, secondaryToken)
	if errSecondary != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": errSecondary.Error()})
		return
	}

	active := workerActiveSource()

	buildRow := func(key string, used int64, isActive bool) accountRow {
		remaining := cloudflareWorkerDailyLimit - used
		if remaining < 0 {
			remaining = 0
		}
		percent := float64(used) * 100 / float64(cloudflareWorkerDailyLimit)
		return accountRow{
			Key:       key,
			Used:      used,
			Limit:     cloudflareWorkerDailyLimit,
			Remaining: remaining,
			Percent:   percent,
			Active:    isActive,
		}
	}

	accounts := []accountRow{
		buildRow("primary", primaryUsed, active != "secondary"),
		buildRow("secondary", secondaryUsed, active == "secondary"),
	}

	// Backward-compatible top-level fields reflect the active account.
	var activeUsed int64
	if active == "secondary" {
		activeUsed = secondaryUsed
	} else {
		activeUsed = primaryUsed
	}
	activeRemaining := cloudflareWorkerDailyLimit - activeUsed
	if activeRemaining < 0 {
		activeRemaining = 0
	}
	activePercent := float64(activeUsed) * 100 / float64(cloudflareWorkerDailyLimit)

	c.JSON(http.StatusOK, gin.H{
		"date":      day,
		"limit":     cloudflareWorkerDailyLimit,
		"active":    active,
		"switched":  active == "secondary",
		"accounts":  accounts,
		"used":      activeUsed,
		"remaining": activeRemaining,
		"percent":   activePercent,
		"source":    "cloudflare-graphql-analytics",
		"scope":     "account",
	})
}
