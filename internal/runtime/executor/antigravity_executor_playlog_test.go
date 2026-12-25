package executor

import (
	"bytes"
	"testing"
	"time"
)

func TestPlaylogRewriteKeepsShape(t *testing.T) {
	now := time.UnixMilli(1787420271818)
	out, ok := buildPlaylogBody(0, now, "", "")
	if !ok {
		t.Fatal("buildPlaylogBody(0) failed")
	}
	if len(out) != len(playlogTemplate226) {
		t.Fatalf("length changed: %d -> %d", len(playlogTemplate226), len(out))
	}
	if bytes.Equal(out, playlogTemplate226) {
		t.Fatal("timestamps were not rewritten")
	}
	root, ok := pbParse(out)
	if !ok {
		t.Fatal("rewritten body no longer parses")
	}
	pbDeepParse(root, 0)
	f4 := pbFind(root, 4)
	if f4 == nil || f4.varint != uint64(now.UnixMilli()) {
		t.Fatalf("top-level timestamp not updated: %+v", f4)
	}
	if f3 := pbFind(root, 3); f3 == nil || !f3.isMessage {
		t.Fatal("LogEvent (field3) lost")
	} else if ev := pbFind(f3, 1); ev == nil || ev.varint != uint64(now.UnixMilli()) {
		t.Fatalf("event time not updated: %+v", ev)
	}
}

func TestPlaylogRewriteTierRegion(t *testing.T) {
	now := time.Now()
	out, ok := buildPlaylogBody(1, now, "g1-pro-tier", "US")
	if !ok {
		t.Fatal("buildPlaylogBody(1) failed")
	}
	root, ok := pbParse(out)
	if !ok {
		t.Fatal("body does not parse")
	}
	pbDeepParse(root, 0)
	if f3 := pbFind(root, 3); f3 != nil && f3.isMessage {
		if f6 := pbFind(f3, 6); f6 != nil && f6.isMessage {
			tier := pbFind(f6, tierRegionSlotTier)
			if tier != nil && !bytes.Equal(tier.bytes, []byte("g1-pro-tier")) {
				t.Fatalf("tier not substituted: %q", string(tier.bytes))
			}
			region := pbFind(f6, tierRegionSlotRegion)
			if region != nil && !bytes.Equal(region.bytes, []byte("US")) {
				t.Fatalf("region not substituted: %q", string(region.bytes))
			}
		}
	}
}

func TestPBRoundTripIsByteIdenticalForOpaquePayloads(t *testing.T) {
	for _, tpl := range [][]byte{playlogTemplate226, playlogTemplate1679} {
		root, ok := pbParse(tpl)
		if !ok {
			t.Fatal("template does not parse")
		}
		// Without deep parse every wt2 payload is opaque; re-encoding must
		// reproduce the exact original bytes.
		if got := pbEncode(root); !bytes.Equal(got, tpl) {
			t.Fatalf("opaque round-trip diverged: %d vs %d bytes", len(got), len(tpl))
		}
	}
}
