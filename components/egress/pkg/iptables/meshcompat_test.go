// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package iptables

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestMeshCompatNftScriptWithMitm(t *testing.T) {
	s := meshCompatNftScript(MeshCompatConfig{
		DNSPort:      15353,
		ExemptDst:    []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("fd00::53")},
		MeshProxyUID: 1337,
		MitmPort:     18081,
		MitmUID:      10042,
		MitmDports:   "80,443,8443",
	})
	for _, want := range []string{
		"delete table inet opensandbox_mesh",
		"add chain inet opensandbox_mesh output { type nat hook output priority -101; policy accept; }",
		"add rule inet opensandbox_mesh output ip daddr 127.0.0.0/8 return",
		"add rule inet opensandbox_mesh output ip6 daddr ::1 return",
		"add rule inet opensandbox_mesh output ip daddr 10.0.0.2 udp dport 53 return",
		"add rule inet opensandbox_mesh output ip daddr 10.0.0.2 tcp dport 53 return",
		"add rule inet opensandbox_mesh output ip6 daddr fd00::53 udp dport 53 return",
		"add rule inet opensandbox_mesh output ip6 daddr fd00::53 tcp dport 53 return",
		"add rule inet opensandbox_mesh output meta mark 0x1 udp dport 53 return",
		"add rule inet opensandbox_mesh output meta mark 0x1 tcp dport 53 return",
		"add rule inet opensandbox_mesh output udp dport 53 redirect to :15353",
		"add rule inet opensandbox_mesh output tcp dport 53 redirect to :15353",
		"add rule inet opensandbox_mesh output meta skuid != 10042 meta skuid != 1337 tcp dport { 80, 443, 8443 } redirect to :18081",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q:\n%s", want, s)
		}
	}
	// A standalone `meta skuid <uid> return` ahead of the redirects would let a
	// workload image running AS the reserved UID (1337 / mitm) bypass both the
	// DNS and HTTP interception. The UID condition must live only on the 80/443
	// redirect rule itself.
	for _, spoof := range []string{
		"meta skuid 1337 return",
		"meta skuid 10042 return",
	} {
		if strings.Contains(s, spoof) {
			t.Fatalf("standalone UID exemption %q enables spoofed bypass:\n%s", spoof, s)
		}
	}
	// The DNS-proxy mark exemption must be scoped to dport 53 exactly like the
	// stock dnsRedirectRules: an unconditional mark RETURN would let workload
	// code that sets SO_MARK on its own sockets skip the 80/443 MITM redirect.
	if strings.Contains(s, "meta mark 0x1 return") {
		t.Fatalf("unconditional mark exemption enables SO_MARK bypass of the mitm redirect:\n%s", s)
	}
	// The DNS :53 redirects must not be UID-conditional: Envoy resolving
	// through the egress DNS proxy is harmless and must stay intercepted.
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, "dport 53 redirect") && strings.Contains(line, "skuid") {
			t.Fatalf("dns redirect must not carry a UID condition: %q", line)
		}
	}
	// Every DNS exemption must come BEFORE the first redirect, or the DNS
	// proxy's marked upstream sockets loop on their own re-originated
	// connections.
	redir := strings.Index(s, "redirect to :")
	for _, exempt := range []string{
		"ip daddr 10.0.0.2 udp dport 53 return",
		"ip6 daddr fd00::53 tcp dport 53 return",
		"meta mark 0x1 udp dport 53 return",
		"meta mark 0x1 tcp dport 53 return",
	} {
		if i := strings.Index(s, exempt); i < 0 || i > redir {
			t.Fatalf("exemption %q must precede the redirects:\n%s", exempt, s)
		}
	}
	// The blanket loopback returns must come AFTER the dport-53 redirects — a
	// blanket 127.0.0.0/8 return ahead of them would let a pod-local DNS stub
	// at 127.0.0.1:53 bypass hostname policy — but BEFORE the 80/443 redirect
	// so egress-local loopback listeners are not re-captured into mitmproxy.
	dnsRedirTCP := strings.Index(s, "tcp dport 53 redirect to :15353")
	mitmRedir := strings.Index(s, "redirect to :18081")
	if dnsRedirTCP < 0 || mitmRedir < 0 {
		t.Fatalf("expected both dns and mitm redirects:\n%s", s)
	}
	for _, loopback := range []string{
		"ip daddr 127.0.0.0/8 return",
		"ip6 daddr ::1 return",
	} {
		i := strings.Index(s, loopback)
		if i < 0 || i < dnsRedirTCP {
			t.Fatalf("loopback return %q must come after the dport-53 redirects (local DNS stub bypass):\n%s", loopback, s)
		}
		if i > mitmRedir {
			t.Fatalf("loopback return %q must precede the 80/443 redirect:\n%s", loopback, s)
		}
	}
}

// Mesh compat RELOCATES the redirects: setup must render only the -101 mesh
// chain and never touch the stock-position installs (the -100 DNS/transparent
// nft tables or any iptables command). If the stock rules were also installed,
// the mesh-proxy UID condition above would leave Envoy's 80/443 dials to the
// stock REDIRECT and loop them back through mitmproxy.
func TestSetupMeshCompatSkipsStockRedirectInstalls(t *testing.T) {
	var commands [][]string
	var scripts []string
	r := redirectRunner{
		runCommand: func(_ context.Context, args []string) ([]byte, error) {
			commands = append(commands, args)
			return nil, nil
		},
		runNft: func(_ context.Context, script string) ([]byte, error) {
			scripts = append(scripts, script)
			return nil, nil
		},
	}
	cfg := MeshCompatConfig{
		DNSPort:      15353,
		ExemptDst:    []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		MeshProxyUID: 1337,
		MitmPort:     18081,
		MitmUID:      10042,
		MitmDports:   "80,443",
	}
	if err := setupMeshCompatNft(context.Background(), r, cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(commands) != 0 {
		t.Fatalf("mesh-compat setup must not run iptables commands, got %v", commands)
	}
	if len(scripts) != 1 {
		t.Fatalf("expected exactly one nft script, got %d", len(scripts))
	}
	for _, stock := range []string{dnsRedirectNftTable, mitmRedirectNftTable, "priority -100"} {
		if strings.Contains(scripts[0], stock) {
			t.Fatalf("mesh-compat script must not install stock redirect %q:\n%s", stock, scripts[0])
		}
	}
}

func TestMeshCompatNftScriptWithoutMitm(t *testing.T) {
	s := meshCompatNftScript(MeshCompatConfig{DNSPort: 15353, MeshProxyUID: 1337})
	for _, want := range []string{
		"add chain inet opensandbox_mesh output { type nat hook output priority -101; policy accept; }",
		"add rule inet opensandbox_mesh output udp dport 53 redirect to :15353",
		"add rule inet opensandbox_mesh output tcp dport 53 redirect to :15353",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q:\n%s", want, s)
		}
	}
	for _, unwanted := range []string{
		"tcp dport {",
		"meta skuid",
	} {
		if strings.Contains(s, unwanted) {
			t.Fatalf("script must not contain %q without transparent mitm:\n%s", unwanted, s)
		}
	}
}

// Under mesh compat the mesh's -100 REDIRECT rewrites workload TCP before the
// filter chain evaluates, so the stock nft dport-853 drops can never match the
// original destination and 853 is not a MITM-intercepted dport: the DoT drops
// must be rendered in this -101 chain, before the 80/443 redirect.
func TestMeshCompatNftScriptBlockDoT(t *testing.T) {
	cfg := MeshCompatConfig{
		DNSPort:      15353,
		MeshProxyUID: 1337,
		MitmPort:     18081,
		MitmUID:      10042,
		MitmDports:   "80,443",
		BlockDoT:     true,
	}
	s := meshCompatNftScript(cfg)
	mitmRedir := strings.Index(s, "redirect to :18081")
	if mitmRedir < 0 {
		t.Fatalf("expected the mitm redirect:\n%s", s)
	}
	// Both drops, matching the stock nft BlockDoT rendering (tcp and udp 853),
	// and both BEFORE the 80/443 redirect: a dial the redirect captured first
	// would reach mitmproxy instead of being dropped.
	for _, drop := range []string{
		"add rule inet opensandbox_mesh output tcp dport 853 drop",
		"add rule inet opensandbox_mesh output udp dport 853 drop",
	} {
		i := strings.Index(s, drop)
		if i < 0 {
			t.Fatalf("script missing DoT drop %q:\n%s", drop, s)
		}
		if i > mitmRedir {
			t.Fatalf("DoT drop %q must precede the 80/443 redirect:\n%s", drop, s)
		}
	}

	// Flag off: no 853 rule of any kind.
	cfg.BlockDoT = false
	if off := meshCompatNftScript(cfg); strings.Contains(off, "853") {
		t.Fatalf("script must not render DoT rules with BlockDoT off:\n%s", off)
	}

	// DoT blocking does not require transparent MITM: with mitm off the mesh
	// rewrite still hides the original dport from the filter chain.
	noMitm := meshCompatNftScript(MeshCompatConfig{DNSPort: 15353, MeshProxyUID: 1337, BlockDoT: true})
	if !strings.Contains(noMitm, "tcp dport 853 drop") || !strings.Contains(noMitm, "udp dport 853 drop") {
		t.Fatalf("DoT drops must render without transparent mitm:\n%s", noMitm)
	}
}

func TestSetupMeshCompatNftRetriesWithoutDeleteWhenTableIsMissing(t *testing.T) {
	var scripts []string
	r := redirectRunner{
		runNft: func(_ context.Context, script string) ([]byte, error) {
			scripts = append(scripts, script)
			if strings.Contains(script, "delete table inet opensandbox_mesh") {
				return []byte("Error: Could not process rule: No such file or directory\ndelete table inet opensandbox_mesh"), errors.New("exit status 1")
			}
			return nil, nil
		},
	}
	if err := setupMeshCompatNft(context.Background(), r, MeshCompatConfig{DNSPort: 15353, MeshProxyUID: 1337}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(scripts) != 2 {
		t.Fatalf("expected a retry without the delete line, got %d scripts", len(scripts))
	}
	if strings.Contains(scripts[1], "delete table") {
		t.Fatalf("retry still deletes:\n%s", scripts[1])
	}
}
