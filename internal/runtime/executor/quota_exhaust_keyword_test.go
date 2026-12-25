package executor

import "testing"

func TestDecide429ResourceExhausted(t *testing.T) {
	cases := []struct {
		name string
		body string
		want antigravity429DecisionKind
	}{
		{
			name: "Resource has been exhausted, no status field",
			body: `{"error":{"message":"Resource has been exhausted (e.g. check quota)."}}`,
			want: antigravity429DecisionFullQuotaExhausted,
		},
		{
			name: "RESOURCE_EXHAUSTED status with QUOTA_EXHAUSTED reason",
			body: `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
			want: antigravity429DecisionFullQuotaExhausted,
		},
		{
			name: "plain soft 429, no exhaustion keyword",
			body: `{"error":{"message":"rate limited, slow down"}}`,
			want: antigravity429DecisionSoftRetry,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := decideAntigravity429([]byte(c.body)).kind
			if got != c.want {
				t.Fatalf("body=%s -> kind=%s, want %s", c.body, got, c.want)
			}
		})
	}
}
