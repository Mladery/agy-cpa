package configaccess

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/tempkeys"
)

func TestStaticKeyStillWorksAndIsTaggedStatic(t *testing.T) {
	t.Cleanup(tempkeys.Clear)
	p := newProvider("cfg", []string{"sk-static"})
	req := httptest.NewRequest("POST", "/v1/images/generations", nil)
	req.Header.Set("Authorization", "Bearer sk-static")

	res, err := p.Authenticate(context.Background(), req)
	if err != nil {
		t.Fatalf("static key must authenticate: %v", err)
	}
	if res.Principal != "sk-static" {
		t.Fatalf("principal = %q", res.Principal)
	}
	if res.Metadata["kind"] != "static" {
		t.Fatalf("static key must be tagged kind=static, got %q", res.Metadata["kind"])
	}
}

func TestTempKeyIsAcceptedAndTaggedTemp(t *testing.T) {
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	tempkeys.Replace(map[string]tempkeys.Entry{
		"sk-qwen-tmp-alpha": {
			Key: "sk-qwen-tmp-alpha", Label: "访客",
			IssuedAt: now, ExpiresAt: now.Add(30 * time.Minute),
		},
	})

	p := newProvider("cfg", []string{"sk-static"})
	req := httptest.NewRequest("POST", "/v1/images/generations", nil)
	req.Header.Set("Authorization", "Bearer sk-qwen-tmp-alpha")

	res, err := p.Authenticate(context.Background(), req)
	if err != nil {
		t.Fatalf("a live temp key must authenticate: %v", err)
	}
	if res.Metadata["kind"] != "temp" {
		t.Fatalf("temp key must be tagged kind=temp, got %q", res.Metadata["kind"])
	}
	if res.Metadata["temp_label"] != "访客" {
		t.Fatalf("label not propagated: %q", res.Metadata["temp_label"])
	}
	if res.Metadata["temp_expires_at"] == "" {
		t.Fatalf("expiry must be propagated so the scope layer/panel can show it")
	}
}

// 反向对照：临时 key 的接受面不能是恒真的。
// 喂几个"必须被拒"的输入，任何一个被放过都是安全事故
// （关闸后还能白嫖生图 / 外部随便编一把 key 就能用）。
func TestUnknownAndRevokedTempKeysAreRejected(t *testing.T) {
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	tempkeys.Replace(map[string]tempkeys.Entry{
		"sk-qwen-tmp-live": {Key: "sk-qwen-tmp-live", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		"sk-qwen-tmp-dead": {Key: "sk-qwen-tmp-dead", IssuedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
	})

	p := newProvider("cfg", []string{"sk-static"})

	rejected := []struct {
		name string
		key  string
	}{
		{"未签发", "sk-qwen-tmp-forged"},
		{"已过期", "sk-qwen-tmp-dead"},
		{"静态也不对", "sk-nope"},
	}
	for _, tc := range rejected {
		req := httptest.NewRequest("POST", "/v1/images/generations", nil)
		req.Header.Set("Authorization", "Bearer "+tc.key)
		if res, err := p.Authenticate(context.Background(), req); err == nil {
			t.Fatalf("反向对照失败：%s 的 key 被放过了（principal=%q）", tc.name, res.Principal)
		}
	}

	// 统一销毁之后，原本活着的那把也必须立刻失效
	tempkeys.Replace(nil)
	req := httptest.NewRequest("POST", "/v1/images/generations", nil)
	req.Header.Set("Authorization", "Bearer sk-qwen-tmp-live")
	if _, err := p.Authenticate(context.Background(), req); err == nil {
		t.Fatalf("统一销毁后临时 key 仍然可用 —— 「推车结束统一销毁」没有生效")
	}
}

// 临时 key 要和静态 key 走**同样**的五个凭据位置，不能只在 Authorization 上生效。
// 少一个位置 = 那条路静默绕过鉴权。
func TestTempKeyWorksAcrossAllCredentialLocations(t *testing.T) {
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	entries := map[string]tempkeys.Entry{}
	for i, k := range []string{"a", "b", "c", "d", "e"} {
		_ = i
		key := "sk-qwen-tmp-" + k
		entries[key] = tempkeys.Entry{Key: key, IssuedAt: now, ExpiresAt: now.Add(time.Hour)}
	}
	tempkeys.Replace(entries)

	p := newProvider("cfg", []string{"sk-static"})

	build := []struct {
		name string
		req  *http.Request
	}{
		{"Authorization", func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/images/generations", nil)
			r.Header.Set("Authorization", "Bearer sk-qwen-tmp-a")
			return r
		}()},
		{"X-Goog-Api-Key", func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/images/generations", nil)
			r.Header.Set("X-Goog-Api-Key", "sk-qwen-tmp-b")
			return r
		}()},
		{"X-Api-Key", func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/images/generations", nil)
			r.Header.Set("X-Api-Key", "sk-qwen-tmp-c")
			return r
		}()},
		{"?key=", httptest.NewRequest("POST", "/v1/images/generations?key=sk-qwen-tmp-d", nil)},
		{"?auth_token=", httptest.NewRequest("POST", "/v1/images/generations?auth_token=sk-qwen-tmp-e", nil)},
	}

	for _, tc := range build {
		res, err := p.Authenticate(context.Background(), tc.req)
		if err != nil {
			t.Fatalf("%s 位置上临时 key 没被接受：%v", tc.name, err.Message)
		}
		if res.Metadata["kind"] != "temp" {
			t.Fatalf("%s：kind=%q，应为 temp", tc.name, res.Metadata["kind"])
		}
	}
}

// 静态 key 的优先级/判定不能被临时 key 那段影响：
// 一把既不在静态表、也不在临时表的 key，仍然必须是 InvalidCredential。
func TestNoCredentialsVsInvalidCredentialDistinction(t *testing.T) {
	t.Cleanup(tempkeys.Clear)
	now := time.Now()
	tempkeys.Replace(map[string]tempkeys.Entry{
		"k": {Key: "k", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	})
	p := newProvider("cfg", []string{"sk-static"})

	// 完全不带凭据 → NoCredentials（沿用历史语义，前端据此提示"要带 key"）
	res, err := p.Authenticate(context.Background(), httptest.NewRequest("POST", "/v1/x", nil))
	if err == nil || res != nil {
		t.Fatalf("no credentials must yield an auth error")
	}
	noCred := err

	// 带了但不对 → InvalidCredential
	req := httptest.NewRequest("POST", "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer sk-bogus")
	_, badErr := p.Authenticate(context.Background(), req)
	if badErr == nil {
		t.Fatalf("bogus credentials must be rejected")
	}

	// 两类错误必须**可区分**：如果实现把所有失败都归成一种，
	// 客户端就分不清"我忘了带 key"和"我带的 key 是错的"。
	if noCred.Code == badErr.Code && noCred.Message == badErr.Message {
		t.Fatalf("「没带凭据」与「凭据错误」被归成了同一种错误：%q", noCred.Message)
	}
	if !strings.Contains(strings.ToLower(noCred.Message), "credential") {
		t.Logf("note: no-credential message = %q", noCred.Message)
	}
}
