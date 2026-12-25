package tempkeys

import (
	"testing"
	"time"
)

func TestLookupFindsLiveEntry(t *testing.T) {
	t.Cleanup(Clear)
	now := time.Now()
	Replace(map[string]Entry{
		"sk-qwen-tmp-a": {Key: "sk-qwen-tmp-a", Label: "访客", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	})

	got, ok := Lookup("sk-qwen-tmp-a")
	if !ok {
		t.Fatalf("a live temp key must be accepted")
	}
	if got.Label != "访客" {
		t.Fatalf("label not preserved: %q", got.Label)
	}
}

// 反向对照：这是安全边界，必须证明它**会拒**。
// 如果 Lookup 写成恒真（比如忘了判过期），线上就是"关闸后白嫖"。
func TestLookupRejectsExpiredAndUnknown(t *testing.T) {
	t.Cleanup(Clear)
	now := time.Now()
	Replace(map[string]Entry{
		"sk-qwen-tmp-old": {Key: "sk-qwen-tmp-old", IssuedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
		"sk-qwen-tmp-new": {Key: "sk-qwen-tmp-new", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	})

	if _, ok := Lookup("sk-qwen-tmp-old"); ok {
		t.Fatalf("an expired temp key must be rejected")
	}
	if _, ok := Lookup("sk-not-issued"); ok {
		t.Fatalf("an unknown key must be rejected")
	}
	if _, ok := Lookup(""); ok {
		t.Fatalf("an empty key must be rejected")
	}
	// 同时确认"过期判定"没有把邻居一起带走
	if _, ok := Lookup("sk-qwen-tmp-new"); !ok {
		t.Fatalf("rejecting the expired entry must not disturb live ones")
	}
}

func TestExpiredEntryIsDroppedAndStaysRejected(t *testing.T) {
	t.Cleanup(Clear)
	now := time.Now()
	Replace(map[string]Entry{
		"k": {Key: "k", IssuedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Second)},
	})
	if Count() != 1 {
		t.Fatalf("precondition: entry should be held, got %d", Count())
	}
	Lookup("k")
	if Count() != 0 {
		t.Fatalf("an expired entry should be dropped on lookup, still have %d", Count())
	}
	if _, ok := Lookup("k"); ok {
		t.Fatalf("second lookup must also reject")
	}
}

func TestReplaceIsAuthoritative(t *testing.T) {
	t.Cleanup(Clear)
	now := time.Now()
	Replace(map[string]Entry{
		"a": {Key: "a", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
		"b": {Key: "b", IssuedAt: now, ExpiresAt: now.Add(time.Hour)},
	})
	// 统一销毁 = Replace(nil)
	Replace(nil)
	if Count() != 0 {
		t.Fatalf("Replace(nil) must clear everything, got %d", Count())
	}
	if _, ok := Lookup("a"); ok {
		t.Fatalf("a revoked key must be rejected")
	}
}

func TestSnapshotIsSortedOldestFirst(t *testing.T) {
	t.Cleanup(Clear)
	base := time.Now()
	Replace(map[string]Entry{
		"c": {Key: "c", IssuedAt: base.Add(2 * time.Minute)},
		"a": {Key: "a", IssuedAt: base},
		"b": {Key: "b", IssuedAt: base.Add(time.Minute)},
	})
	snap := Snapshot()
	if len(snap) != 3 {
		t.Fatalf("want 3 entries, got %d", len(snap))
	}
	for i, want := range []string{"a", "b", "c"} {
		if snap[i].Key != want {
			t.Fatalf("entry %d = %q, want %q", i, snap[i].Key, want)
		}
	}
}

// Replace 要挡住空白 key —— 否则 "" 会变成一个"人人可用的通行证"
// （鉴权层对空值本来就跳过，但登记表里出现空 key 说明上游有 bug，早点显形）。
func TestReplaceDropsBlankKeys(t *testing.T) {
	t.Cleanup(Clear)
	Replace(map[string]Entry{
		"":   {Key: ""},
		"  ": {Key: "  "},
		"ok": {Key: "ok", ExpiresAt: time.Now().Add(time.Hour)},
	})
	if Count() != 1 {
		t.Fatalf("blank keys must not be stored, count=%d", Count())
	}
	if _, ok := Lookup(""); ok {
		t.Fatalf("blank key must not authenticate")
	}
}

func TestExpiredZeroTimeIsTreatedAsLive(t *testing.T) {
	// ExpiresAt 为零值表示"随闸门一起销毁、自己不单独过期"。
	// 这条钉住 Expired() 的判据：零值不能当成"已过期"，
	// 否则签发时忘了填时间就会变成一把谁都认不出的 key（静默失效）。
	t.Cleanup(Clear)
	Replace(map[string]Entry{"k": {Key: "k"}})
	if _, ok := Lookup("k"); !ok {
		t.Fatalf("zero ExpiresAt must mean 'no per-key expiry', not 'expired'")
	}
}
