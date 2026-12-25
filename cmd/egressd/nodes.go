package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Node is one fixed egress slot: a loopback listener that carries exactly one
// upstream proxy server.
//
// The gateway deliberately does not speak the upstream protocols itself. The
// live pool holds 498 entries spread over nine protocols (ss 199, http 130,
// trojan 52, vless 46, socks5 41, vmess 25, anytls 3, ssr 1, hysteria2 1), and
// only 7 of them are VLESS-over-WS. Reimplementing that set here would be a
// second proxy engine with its own bug surface. mihomo already pins one node per
// slot and exposes it on a loopback port, so a slot is simply an address to
// CONNECT through — the protocol handling stays where it is already tested.
type Node struct {
	Name string
	Port int
}

func (n *Node) addr() string {
	return fmt.Sprintf("127.0.0.1:%d", n.Port)
}

type listenerEntry struct {
	Name  string `yaml:"name"`
	Type  string `yaml:"type"`
	Port  int    `yaml:"port"`
	Proxy string `yaml:"proxy"`
}

type poolConfigFile struct {
	Listeners []listenerEntry `yaml:"listeners"`
}

// slotPrefix selects the slot family this process owns. The antigravity slots
// are agy-slot-*, and the ais-slot-* family belongs to the AIS gateway: sharing
// them would put two products on one egress IP, which is the exact collision the
// two-pool split exists to avoid.
var slotPrefix = "agy-slot-"

// loadNodes reads the fixed slot listeners out of the mihomo config.
//
// Ordering is by port so a restart reproduces the same assignment: the array
// index feeds credential routing, and a reshuffle would silently move live
// credentials to a different exit IP.
func loadNodes(path string) ([]*Node, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read pool config %s: %w", path, err)
	}
	var cf poolConfigFile
	if err := yaml.Unmarshal(raw, &cf); err != nil {
		return nil, fmt.Errorf("parse pool config %s: %w", path, err)
	}
	out := make([]*Node, 0, len(cf.Listeners))
	seen := make(map[int]struct{}, len(cf.Listeners))
	for _, l := range cf.Listeners {
		name := strings.TrimSpace(l.Name)
		if !strings.HasPrefix(name, slotPrefix) {
			continue
		}
		if l.Port <= 0 || l.Port > 65535 {
			continue
		}
		if _, dup := seen[l.Port]; dup {
			continue
		}
		seen[l.Port] = struct{}{}
		out = append(out, &Node{Name: name, Port: l.Port})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("pool config %s holds no %s* listener", path, slotPrefix)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out, nil
}
