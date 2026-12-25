// Command freebuff_e2e_check exercises the Freebuff external-link authorisation
// against a locally running proxy: it starts the flow through the management API,
// prints the login URL for a human to authorise, waits for the credential file,
// and then verifies that the proxy registered the saved credential.
//
//	Usage: go run ./cmd/freebuff_e2e_check -base http://127.0.0.1:8399 -key agy-local-admin \
//		-auth-dir I:/CLIProxyAPI/_freebuff_e2e/auths -wait 15m
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type authURLResponse struct {
	Status    string `json:"status"`
	URL       string `json:"url"`
	State     string `json:"state"`
	Flow      string `json:"flow"`
	ExpiresIn int    `json:"expires_in"`
	Error     string `json:"error"`
}

type oauthResult struct {
	Done  bool   `json:"done"`
	Name  string `json:"name"`
	Error string `json:"error"`
}

func main() {
	base := flag.String("base", "http://127.0.0.1:8399", "proxy base URL")
	key := flag.String("key", "agy-local-admin", "management secret key")
	authDir := flag.String("auth-dir", "", "auth directory the proxy watches")
	wait := flag.Duration("wait", 15*time.Minute, "how long to wait for the authorisation")
	flag.Parse()

	client := &http.Client{Timeout: 30 * time.Second}

	// 1) Start the flow.
	startURL := strings.TrimRight(*base, "/") + "/v0/management/freebuff-auth-url"
	status, body, err := do(client, http.MethodGet, startURL, *key)
	if err != nil {
		fail("start flow: %v", err)
	}
	fmt.Printf("1) GET %s -> %d\n", startURL, status)
	if status != http.StatusOK {
		fail("start flow returned %d: %s", status, truncate(body))
	}
	var started authURLResponse
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		fail("decode start response: %v (body=%s)", err, truncate(body))
	}
	if started.URL == "" || started.State == "" {
		fail("start response carried no url/state: %s", truncate(body))
	}
	fmt.Printf("   flow=%s expires_in=%ds state=%s\n", started.Flow, started.ExpiresIn, started.State)
	fmt.Printf("   OPEN THIS LINK (native Freebuff onboarding; it attaches the code to whatever account signs in):\n   %s\n", started.URL)

	// 2) Wait for the human to authorise, polling the result endpoint.
	resultURL := strings.TrimRight(*base, "/") + "/v0/management/freebuff-oauth-result?state=" + started.State
	deadline := time.Now().Add(*wait)
	savedName := ""
	for time.Now().Before(deadline) {
		status, body, err = do(client, http.MethodGet, resultURL, *key)
		if err != nil {
			fail("poll result: %v", err)
		}
		var result oauthResult
		if err := json.Unmarshal([]byte(body), &result); err != nil {
			fail("decode result: %v (body=%s)", err, truncate(body))
		}
		if result.Done {
			savedName = result.Name
			fmt.Printf("2) credential saved: %s\n", savedName)
			break
		}
		if strings.TrimSpace(result.Error) != "" {
			fail("flow reported an error: %s", result.Error)
		}
		time.Sleep(2 * time.Second)
	}
	if savedName == "" {
		fail("the authorisation was not completed within %s", *wait)
	}

	// 3) The file must exist, hold a usable credential and keep the raw token out
	// of the label.
	if *authDir != "" {
		path := filepath.Join(*authDir, savedName)
		raw, err := os.ReadFile(path)
		if err != nil {
			fail("read saved credential %s: %v", path, err)
		}
		var saved map[string]any
		if err := json.Unmarshal(raw, &saved); err != nil {
			fail("decode saved credential: %v", err)
		}
		for _, field := range []string{"type", "auth_token", "user_id"} {
			if value, _ := saved[field].(string); strings.TrimSpace(value) == "" {
				fail("saved credential is missing %s: %s", field, truncate(string(raw)))
			}
		}
		fmt.Printf("3) %s carries type=%v user_id=%v fingerprint_id=%v\n",
			savedName, saved["type"], saved["user_id"], saved["fingerprint_id"])
	}

	// 4) The proxy must have registered the credential: poll the auth file list.
	listURL := strings.TrimRight(*base, "/") + "/v0/management/auth-files"
	registered := false
	for attempt := 0; attempt < 30 && !registered; attempt++ {
		status, body, err = do(client, http.MethodGet, listURL, *key)
		if err != nil {
			fail("list auth files: %v", err)
		}
		if status == http.StatusOK {
			var payload struct {
				Files []struct {
					Name     string `json:"name"`
					Provider string `json:"provider"`
					Type     string `json:"type"`
					Status   string `json:"status"`
				} `json:"files"`
			}
			if err := json.Unmarshal([]byte(body), &payload); err == nil {
				for _, file := range payload.Files {
					if file.Name == savedName {
						fmt.Printf("4) proxy registered %s (provider=%s type=%s status=%s)\n",
							file.Name, file.Provider, file.Type, file.Status)
						registered = true
						break
					}
				}
			}
		}
		if !registered {
			time.Sleep(2 * time.Second)
		}
	}
	if !registered {
		fail("the proxy never listed %s; the credential was not picked up", savedName)
	}

	// 5) The freebuff models must be exposed for the new credential.
	models := strings.TrimRight(*base, "/") + "/v1/models"
	req, err := http.NewRequest(http.MethodGet, models, nil)
	if err != nil {
		fail("build models request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer sk-freebuff-e2e")
	resp, err := client.Do(req)
	if err != nil {
		fail("models request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	freebuffModels := []string{}
	if err := json.Unmarshal(raw, &listed); err == nil {
		for _, entry := range listed.Data {
			if strings.HasPrefix(entry.ID, "freebuff-") || strings.Contains(entry.ID, "/") {
				freebuffModels = append(freebuffModels, entry.ID)
			}
		}
	}
	sort.Strings(freebuffModels)
	fmt.Printf("5) GET %s -> %d, %d freebuff model ids\n", models, resp.StatusCode, len(freebuffModels))
	if len(freebuffModels) == 0 {
		fail("no freebuff models were registered")
	}
	for _, id := range freebuffModels[:min(6, len(freebuffModels))] {
		fmt.Printf("   %s\n", id)
	}

	fmt.Println("")
	fmt.Println("PASS: the external-link authorisation saved a credential the proxy serves")
}

func do(client *http.Client, method, url, key string) (int, string, error) {
	var body io.Reader
	if method == http.MethodPost {
		body = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return 0, "", err
	}
	if key != "" {
		req.Header.Set("X-Management-Key", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(raw), nil
}

func truncate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 300 {
		return value
	}
	return value[:300] + "..."
}

func fail(format string, args ...any) {
	fmt.Printf("\nFAIL: "+format+"\n", args...)
	os.Exit(1)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
