package executor

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
)

// Native Antigravity installs are one-device-one-account: hostname, build
// number and feature-flag identity stay constant per credential and differ
// across machines. When a proxy serves many credentials, deriving every
// request from one global device identity makes those credentials cluster in
// upstream statistics. A device profile is therefore derived deterministically
// from each credential ID: stable across restarts, distinct across accounts.

type antigravityDeviceProfile struct {
	Hostname   string // e.g. DESKTOP-K3XQ7ZP
	Username   string // local session user; kept constant, hostname varies
	BuildCL    string // aidev_client changelist of the shipped client
	IDEVersion string // hub version of the shipped client
	Connection string // unleash connection id (stable per credential)
}

var (
	antigravityProfileMu    sync.RWMutex
	antigravityProfileCache = map[string]antigravityDeviceProfile{}
)

// The device profile varies the machine, never the client build. A shipped
// desktop reports one version and one changelist to every account; deriving
// either from the credential would name builds that never existed, which is a
// stronger signal than any hostname. Both values therefore come from the
// client constants and are identical across credentials.

// usernameForProfiles keeps the human part constant across profiles: real
// deployments vary machines, not usernames on the same machine fleet.
func currentUsername() string {
	if u := os.Getenv("USERNAME"); u != "" {
		return u
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "Administrator"
}

func baseHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "DESKTOP-" + randToken(7)
	}
	return h
}

func randToken(n int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	var seed [8]byte
	binary.BigEndian.PutUint64(seed[:], uint64(time.Now().UnixNano()))
	sum := sha256.Sum256(seed[:])
	for i := range b {
		b[i] = alphabet[int(sum[i]%byte(len(alphabet)))]
	}
	return string(b)
}

func antigravityProfileFor(credentialID string) antigravityDeviceProfile {
	if credentialID == "" {
		credentialID = "anonymous"
	}
	antigravityProfileMu.RLock()
	p, ok := antigravityProfileCache[credentialID]
	antigravityProfileMu.RUnlock()
	if ok {
		return p
	}

	sum := sha256.Sum256([]byte("agy-device:" + credentialID))
	sum2 := sha256.Sum256(sum[:])
	u64 := func(seed [32]byte, word int) uint64 {
		return binary.BigEndian.Uint64(seed[word*8 : word*8+8])
	}
	w1 := func(word int) uint64 { return u64(sum, word) }
	w2 := func(word int) uint64 { return u64(sum2, word) }

	hostname := baseHostname()
	if !strings.HasPrefix(strings.ToUpper(hostname), "DESKTOP-") {
		// Only synthesize when the host name is not already desktop-shaped;
		// otherwise reuse it so single-credential setups look exactly native.
		hostname = fmt.Sprintf("DESKTOP-%c%c%c%c%c%c%c",
			alphabetAt(w1(0), 0), alphabetAt(w1(0), 1),
			alphabetAt(w1(1), 2), alphabetAt(w1(1), 3),
			alphabetAt(w1(2), 4), alphabetAt(w1(2), 5),
			alphabetAt(w1(3), 6))
	}

	cl := misc.AntigravityClientBuildCL
	ideVersion := misc.AntigravityBuildVersion()

	p = antigravityDeviceProfile{
		Hostname:   hostname,
		Username:   currentUsername(),
		BuildCL:    cl,
		IDEVersion: ideVersion,
		Connection: fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			w2(2)>>32, w2(2)&0xffff, (w2(3)>>48)&0xffff,
			(w2(3)>>32)&0xffff, w2(3)&0xffffffff),
	}

	antigravityProfileMu.Lock()
	antigravityProfileCache[credentialID] = p
	antigravityProfileMu.Unlock()
	return p
}

func alphabetAt(v uint64, idx int) byte {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	shift := (uint(idx)*13 + 7) % 64
	return alphabet[int((v>>shift)%uint64(len(alphabet)))]
}
