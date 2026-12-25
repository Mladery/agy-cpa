package executor

import (
	"strings"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestIsAntigravityOpenAIImageRequest(t *testing.T) {
	imagesOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-image"),
		Metadata:     map[string]interface{}{cliproxyexecutor.RequestPathMetadataKey: "/v1/images/generations"},
	}
	if !isAntigravityOpenAIImageRequest(imagesOpts) {
		t.Fatal("expected /v1/images/generations with openai-image source format to be detected")
	}

	editsOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-image"),
		Metadata:     map[string]interface{}{cliproxyexecutor.RequestPathMetadataKey: "/v1/images/edits"},
	}
	if !isAntigravityOpenAIImageRequest(editsOpts) {
		t.Fatal("expected /v1/images/edits with openai-image source format to be detected")
	}

	chatOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Metadata:     map[string]interface{}{cliproxyexecutor.RequestPathMetadataKey: "/v1/chat/completions"},
	}
	if isAntigravityOpenAIImageRequest(chatOpts) {
		t.Fatal("chat requests must not be treated as images requests")
	}

	noPath := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-image")}
	if isAntigravityOpenAIImageRequest(noPath) {
		t.Fatal("images request without a path must not be detected")
	}
}

func TestBuildAntigravityImageGeminiRequest(t *testing.T) {
	req := buildAntigravityImageGeminiRequest("a red circle")

	if got := gjson.GetBytes(req, "model").String(); got != "" {
		t.Fatalf("model should be empty (set later), got %q", got)
	}
	if got := gjson.GetBytes(req, "request.contents.0.parts.0.text").String(); got != "a red circle" {
		t.Fatalf("prompt text = %q", got)
	}
	// The Antigravity backend proto rejects imageConfig; the request must not
	// carry it.
	if gjson.GetBytes(req, "request.imageConfig").Exists() {
		t.Fatal("imageConfig must not be sent (unsupported by the Antigravity backend)")
	}
	// Safety settings always present.
	if !gjson.GetBytes(req, "request.safetySettings").IsArray() {
		t.Fatal("safetySettings must be present")
	}
	if !gjson.GetBytes(req, "request.generationConfig.maxOutputTokens").Exists() {
		t.Fatal("maxOutputTokens must be present")
	}
}

func TestCollectAntigravityImageParts(t *testing.T) {
	sse := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"sig","text":"Here is a red circle."}]}}]}}
{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"sig","inlineData":{"mimeType":"image/jpeg","data":"/9j/AA=="}}]}}]}}
{"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgo="}}]}}]}}
{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}]}}
`

	images, revised, err := collectAntigravityImageParts(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("collectAntigravityImageParts error: %v", err)
	}
	if len(images) != 2 {
		t.Fatalf("images = %d, want 2", len(images))
	}
	if images[0].MimeType != "image/jpeg" || images[0].B64JSON != "/9j/AA==" {
		t.Fatalf("image[0] = %+v", images[0])
	}
	if images[1].MimeType != "image/png" || images[1].B64JSON != "iVBORw0KGgo=" {
		t.Fatalf("image[1] = %+v", images[1])
	}
	if revised != "Here is a red circle." {
		t.Fatalf("revised = %q", revised)
	}

	// Empty inlineData is skipped.
	sse2 := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":""}}]}}]}}`
	images2, _, err := collectAntigravityImageParts(strings.NewReader(sse2))
	if err != nil {
		t.Fatalf("collect error: %v", err)
	}
	if len(images2) != 0 {
		t.Fatalf("images = %d, want 0 for empty data", len(images2))
	}
}

func TestBuildAntigravityImagesAPIResponse(t *testing.T) {
	images := []antigravityImageResult{
		{MimeType: "image/jpeg", B64JSON: "AAAA"},
		{MimeType: "image/png", B64JSON: "BBBB"},
	}
	out := buildAntigravityImagesAPIResponse(images, "a red circle", "b64_json")
	if got := gjson.GetBytes(out, "data.#").Int(); got != 2 {
		t.Fatalf("data count = %d, want 2; out=%s", got, out)
	}
	if got := gjson.GetBytes(out, "data.0.b64_json").String(); got != "AAAA" {
		t.Fatalf("data.0.b64_json = %q", got)
	}
	if got := gjson.GetBytes(out, "data.1.b64_json").String(); got != "BBBB" {
		t.Fatalf("data.1.b64_json = %q", got)
	}
	if got := gjson.GetBytes(out, "data.0.revised_prompt").String(); got != "a red circle" {
		t.Fatalf("revised_prompt = %q", got)
	}
	if gjson.GetBytes(out, "created").Int() <= 0 {
		t.Fatal("created must be a positive unix timestamp")
	}
	if gjson.GetBytes(out, "data.0.url").Exists() {
		t.Fatal("url must be absent in b64_json mode")
	}

	out = buildAntigravityImagesAPIResponse(images, "", "url")
	if got := gjson.GetBytes(out, "data.0.url").String(); got != "data:image/jpeg;base64,AAAA" {
		t.Fatalf("data.0.url = %q", got)
	}
	if got := gjson.GetBytes(out, "data.1.url").String(); got != "data:image/png;base64,BBBB" {
		t.Fatalf("data.1.url = %q", got)
	}
	if gjson.GetBytes(out, "data.0.b64_json").Exists() {
		t.Fatal("b64_json must be absent in url mode")
	}
	if gjson.GetBytes(out, "data.0.revised_prompt").Exists() {
		t.Fatal("revised_prompt must be absent when empty")
	}
}

func TestAntigravityImagesResponseFormat(t *testing.T) {
	for _, raw := range []string{"", "b64_json", "B64_JSON"} {
		if got := antigravityImagesResponseFormat(raw); got != "b64_json" {
			t.Fatalf("antigravityImagesResponseFormat(%q) = %q", raw, got)
		}
	}
	if got := antigravityImagesResponseFormat("url"); got != "url" {
		t.Fatalf("antigravityImagesResponseFormat(url) = %q", got)
	}
}
