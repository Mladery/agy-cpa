package config

// EgressPoolConfig wires the proxy to the single-port egress gateway.
//
// The gateway (cmd/egressd) owns the credential -> egress-IP mapping: it listens
// on one SOCKS5 port, takes the credential identity from the SOCKS5 username and
// routes that stream through the egress node assigned to it. Credentials are
// packed a few per egress IP, and a node that one credential reports unusable is
// blacklisted and everyone sharing it is migrated.
//
// This replaces the previous arrangement of one statically assigned local port
// per credential plus a controller-driven rotation group. With Enabled, every
// Antigravity request — including the OAuth token refresh — leaves through the
// pool, so a credential never appears from the host's own address.
type EgressPoolConfig struct {
	// Enabled turns the pool on. When false the legacy per-auth proxy-url /
	// global proxy-url behaviour is kept untouched.
	Enabled bool `yaml:"enabled" json:"enabled"`

	// SocksAddr is the single SOCKS5 endpoint, e.g. 127.0.0.1:7900.
	SocksAddr string `yaml:"socks-addr" json:"socks-addr"`

	// ControlSocket is the gateway's UNIX control socket. The proxy reports
	// egress-attributable failures here so the gateway can blacklist that node
	// and migrate the credentials behind it.
	ControlSocket string `yaml:"control-socket" json:"control-socket"`

	// ReportCooldownSeconds throttles failure reports per credential. A single
	// failing credential can emit several failures per second; the gateway only
	// needs the first one to act.
	ReportCooldownSeconds int `yaml:"report-cooldown-seconds,omitempty" json:"report-cooldown-seconds,omitempty"`
}
