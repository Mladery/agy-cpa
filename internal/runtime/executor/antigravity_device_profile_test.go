package executor

import "testing"

func TestAntigravityDeviceProfileStablePerCredential(t *testing.T) {
	a1 := antigravityProfileFor("cred-a")
	a2 := antigravityProfileFor("cred-a")
	if a1 != a2 {
		t.Fatalf("profile not stable for same credential: %+v vs %+v", a1, a2)
	}
}

func TestAntigravityDeviceProfileDistinctAcrossCredentials(t *testing.T) {
	seen := map[antigravityDeviceProfile]string{}
	for _, id := range []string{"cred-a", "cred-b", "cred-c", "cred-d", "cred-e"} {
		p := antigravityProfileFor(id)
		if other, clash := seen[p]; clash {
			t.Fatalf("credential %s profile collides with %s: %+v", id, other, p)
		}
		seen[p] = id
	}
}

func TestAntigravityDeviceProfileShape(t *testing.T) {
	p := antigravityProfileFor("shape-check")
	// The changelist is a plain decimal build number, not a fixed-width field:
	// it grew from nine digits to ten as the desktop shipped newer builds, so
	// pinning a width here asserts the past rather than the shape.
	if len(p.Hostname) == 0 || len(p.BuildCL) == 0 {
		t.Fatalf("bad shape: hostname=%q cl=%q", p.Hostname, p.BuildCL)
	}
	for _, r := range p.BuildCL {
		if r < '0' || r > '9' {
			t.Fatalf("build changelist is not a decimal number: %q", p.BuildCL)
		}
	}
	if p.IDEVersion[:2] != "2." || p.Connection == "" {
		t.Fatalf("bad ideVersion/connection: %q %q", p.IDEVersion, p.Connection)
	}
}
