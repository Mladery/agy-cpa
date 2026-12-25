package helps

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestEnsureGeminiTrailingUserContent(t *testing.T) {
	tests := []struct {
		name              string
		inputJSON         string
		path              string
		wantRoles         string
		wantTrailingEmpty bool
		wantUnchanged     bool
	}{
		{
			name:              "trailing model turn gains empty user",
			inputJSON:         `{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"answer"}]}]}`,
			path:              "contents",
			wantRoles:         "user,model,user",
			wantTrailingEmpty: true,
		},
		{
			name:          "trailing user turn is unchanged",
			inputJSON:     `{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"answer"}]},{"role":"user","parts":[{"text":"continue"}]}]}`,
			path:          "contents",
			wantRoles:     "user,model,user",
			wantUnchanged: true,
		},
		{
			name:              "nested contents are normalized",
			inputJSON:         `{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"answer"}]}]}}`,
			path:              "request.contents",
			wantRoles:         "user,model,user",
			wantTrailingEmpty: true,
		},
		{
			name:          "empty contents are unchanged",
			inputJSON:     `{"contents":[]}`,
			path:          "contents",
			wantRoles:     "",
			wantUnchanged: true,
		},
		{
			name:          "missing contents are unchanged",
			inputJSON:     `{"model":"test"}`,
			path:          "contents",
			wantRoles:     "",
			wantUnchanged: true,
		},
		{
			name:          "non-object payload is unchanged",
			inputJSON:     `[]`,
			path:          "contents",
			wantRoles:     "",
			wantUnchanged: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(tt.inputJSON)
			out := EnsureGeminiTrailingUserContent(input, tt.path)
			contents := gjson.GetBytes(out, tt.path).Array()
			roles := make([]string, 0, len(contents))
			for _, content := range contents {
				roles = append(roles, content.Get("role").String())
			}
			if got := strings.Join(roles, ","); got != tt.wantRoles {
				t.Fatalf("roles = %q, want %q; output=%s", got, tt.wantRoles, out)
			}
			if tt.wantTrailingEmpty {
				last := contents[len(contents)-1]
				if string(last.Raw) != string(emptyGeminiUserTurnJSON) {
					t.Fatalf("trailing turn = %s, want %s", last.Raw, emptyGeminiUserTurnJSON)
				}
				text := last.Get("parts.0.text")
				if !text.Exists() || text.String() != "" {
					t.Fatalf("trailing empty user part missing; output=%s", out)
				}
			}
			if tt.wantUnchanged && !bytes.Equal(out, input) {
				t.Fatalf("payload changed: %s", out)
			}
		})
	}
}

func TestEnsureGeminiTrailingUserContentIsIdempotent(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"answer"}]}]}}`)

	once := EnsureGeminiTrailingUserContent(input, "request.contents")
	twice := EnsureGeminiTrailingUserContent(once, "request.contents")
	if !bytes.Equal(once, twice) {
		t.Fatalf("second application changed the payload:\nonce=%s\ntwice=%s", once, twice)
	}
}
