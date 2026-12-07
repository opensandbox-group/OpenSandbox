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
	"fmt"
	"net/netip"
	"runtime"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

// Mesh-compat redirect chain (upstream issue #3348, change 1): one inet table
// with a single nat output chain at priority -101, so it evaluates BEFORE
// istio-init's iptables-legacy nat rules (legacy nat is pinned at -100). This
// chain RELOCATES the normal DNS/transparent redirects — under mesh compat the
// stock-position installs (SetupRedirect / SetupTransparentHTTP) are skipped
// entirely. The mesh proxy UID (and the mitm UID) are exempted ON the 80/443
// redirect rule itself, mirroring the stock transparent rule, so Envoy's
// re-originated upstream dials are not re-captured. Relocation matters: if the
// stock -100 rules were also installed, the mesh-proxy exemption here would
// leave Envoy's 80/443 dials to the stock rules, which would REDIRECT them
// straight back into mitmproxy (an infinite mitm↔Envoy loop).
const meshCompatNftTable = "opensandbox_mesh"

// MeshCompatConfig carries everything the mesh-compat chain relocates from
// the normal redirect installs. MitmPort == 0 means transparent MITM is
// disabled: no HTTP(S) redirect (and therefore no UID condition) is rendered.
type MeshCompatConfig struct {
	DNSPort      int
	ExemptDst    []netip.Addr // nameserver exempt list, as in SetupRedirect
	MeshProxyUID uint32
	MitmPort     int
	MitmUID      uint32
	MitmDports   string // validated iptables --dports list (e.g. "80,443")
	// BlockDoT relocates the nft renderer's DoT drops (nftables.Options
	// BlockDoT, tcp/udp dport 853) into this chain. Under mesh compat the
	// mesh's -100 outbound REDIRECT rewrites captured workload TCP to
	// 127.0.0.1:<mesh outbound port> before the filter chain evaluates, so
	// the stock dport-853 drops can never match an original destination —
	// and 853 is not a MITM-intercepted dport, so no mitm addon covers it.
	// This -101 chain is the only point that still sees the original port.
	BlockDoT bool
}

// meshCompatNftScript renders the whole table idempotently (delete first; a
// missing table is retried without the delete). Rule order matters: the DNS
// exemptions (nameserver exempt list, scan/DNS marks) must precede the dport-53
// redirects, mirroring transparentNftScript — but the blanket loopback returns
// come only AFTER the dport-53 redirects: a 127.0.0.0/8 return ahead of them
// would let a pod-local DNS stub listening on 127.0.0.1:53 answer hostname
// lookups outside the policy path. The loopback returns still precede the
// 80/443 redirect so egress-local loopback listeners are not re-captured.
func meshCompatNftScript(cfg MeshCompatConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "delete table inet %s\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add table inet %s\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add chain inet %s output { type nat hook output priority -101; policy accept; }\n", meshCompatNftTable)
	// This chain is the ONLY redirect layer under mesh compat, so it must also
	// carry the stock chains' exemptions: the nameserver exempt list (dport-53
	// RETURN per destination, as in dnsRedirectNftScript) and the scan control
	// marks (as in both stock scripts).
	for _, addr := range cfg.ExemptDst {
		daddr := "ip daddr"
		if !addr.Is4() {
			daddr = "ip6 daddr"
		}
		fmt.Fprintf(&b, "add rule inet %s output %s %s udp dport 53 return\n", meshCompatNftTable, daddr, addr.String())
		fmt.Fprintf(&b, "add rule inet %s output %s %s tcp dport 53 return\n", meshCompatNftTable, daddr, addr.String())
	}
	for _, mark := range constants.ScanControlMarks() {
		fmt.Fprintf(&b, "add rule inet %s output meta mark %s return\n", meshCompatNftTable, mark)
	}
	// The DNS proxy marks its own upstream sockets (constants.MarkHex); keep
	// them exempt here exactly like dnsRedirectRules' RETURN on that mark,
	// which is scoped to dport 53. The scope matters: an unconditional mark
	// RETURN would let workload code that sets SO_MARK (e.g. under images
	// granted CAP_NET_ADMIN) skip the 80/443 MITM redirect below.
	fmt.Fprintf(&b, "add rule inet %s output meta mark %s udp dport 53 return\n", meshCompatNftTable, constants.MarkHex)
	fmt.Fprintf(&b, "add rule inet %s output meta mark %s tcp dport 53 return\n", meshCompatNftTable, constants.MarkHex)
	// The DNS :53 redirects are deliberately NOT UID-conditional: Envoy
	// resolving through the egress DNS proxy is harmless (verified), and a
	// standalone `meta skuid <uid> return` ahead of the redirects would let a
	// workload image running AS the reserved UID bypass all interception.
	fmt.Fprintf(&b, "add rule inet %s output udp dport 53 redirect to :%d\n", meshCompatNftTable, cfg.DNSPort)
	fmt.Fprintf(&b, "add rule inet %s output tcp dport 53 redirect to :%d\n", meshCompatNftTable, cfg.DNSPort)
	// The blanket loopback returns sit BETWEEN the DNS redirects and the 80/443
	// redirect: after the dport-53 redirects so a pod-local DNS stub at
	// 127.0.0.1:53 cannot bypass hostname policy, and before the 80/443
	// redirect so direct dials to egress-local loopback listeners (DNS proxy,
	// policy API, exported services) are not re-captured into mitmproxy.
	fmt.Fprintf(&b, "add rule inet %s output ip daddr 127.0.0.0/8 return\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add rule inet %s output ip6 daddr ::1 return\n", meshCompatNftTable)
	// DoT blocking must be enforced HERE, before the mesh's -100 REDIRECT
	// hides the original dport from the filter-chain drops (see the
	// MeshCompatConfig.BlockDoT comment). After the loopback returns —
	// mirroring the stock filter chain, whose oifname "lo" accept precedes
	// its 853 drops — and before the 80/443 redirect below.
	if cfg.BlockDoT {
		fmt.Fprintf(&b, "add rule inet %s output tcp dport 853 drop\n", meshCompatNftTable)
		fmt.Fprintf(&b, "add rule inet %s output udp dport 853 drop\n", meshCompatNftTable)
	}
	if cfg.MitmPort > 0 {
		// The UID exemptions live on the redirect rule itself, exactly like the
		// stock transparent rule's `! --uid-owner` / skuid handling: only the
		// mitm and mesh-proxy re-originated dials on these dports skip the
		// redirect, nothing else about their traffic is exempted.
		ports := strings.Join(strings.Split(cfg.MitmDports, ","), ", ")
		fmt.Fprintf(&b, "add rule inet %s output meta skuid != %d meta skuid != %d tcp dport { %s } redirect to :%d\n", meshCompatNftTable, cfg.MitmUID, cfg.MeshProxyUID, ports, cfg.MitmPort)
	}
	return b.String()
}

func setupMeshCompatNft(ctx context.Context, r redirectRunner, cfg MeshCompatConfig) error {
	script := meshCompatNftScript(cfg)
	output, err := r.runNft(ctx, script)
	if err != nil && isNftMissingTableErrorFor(output, err, meshCompatNftTable) {
		output, err = r.runNft(ctx, removeNftDeleteTableLineFor(script, meshCompatNftTable))
	}
	if err != nil {
		return fmt.Errorf("nft mesh-compat redirect failed: %w (output: %s)", err, strings.TrimSpace(string(output)))
	}
	log.Infof("nft mesh-compat redirect installed: nat output priority -101 (dns -> :%d, mitm port %d, http redirect skips uids %d/%d, dot block %v)", cfg.DNSPort, cfg.MitmPort, cfg.MitmUID, cfg.MeshProxyUID, cfg.BlockDoT)
	return nil
}

func removeMeshCompatNft(ctx context.Context, r redirectRunner) {
	script := fmt.Sprintf("delete table inet %s\n", meshCompatNftTable)
	if output, err := r.runNft(ctx, script); err != nil && !isNftMissingTableErrorFor(output, err, meshCompatNftTable) && !isNftUnavailableError(err) {
		log.Warnf("nft mesh-compat redirect remove table (ignored): %v (output: %s)", err, strings.TrimSpace(string(output)))
	}
}

// SetupMeshCompat installs the early-priority mesh-compat chain. It REPLACES
// the stock-position installs: callers must skip SetupRedirect and
// SetupTransparentHTTP when mesh compat is enabled, otherwise the mesh-proxy
// UID exemption here would leave Envoy's 80/443 dials to the stock -100
// REDIRECT rules and loop them back through mitmproxy.
// Always native nft — the whole point is a priority the legacy nat table
// cannot occupy, so there is no iptables rendering of this chain.
func SetupMeshCompat(cfg MeshCompatConfig) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("iptables mesh-compat: only supported on linux")
	}
	if cfg.DNSPort <= 0 {
		return fmt.Errorf("iptables mesh-compat: invalid dns port")
	}
	if cfg.MitmPort > 0 && strings.TrimSpace(cfg.MitmDports) == "" {
		return fmt.Errorf("iptables mesh-compat: empty mitm dports")
	}
	return setupMeshCompatNft(context.Background(), defaultRedirectRunner(), cfg)
}

// RemoveMeshCompat deletes the mesh-compat table; a missing table is ignored.
func RemoveMeshCompat() {
	if runtime.GOOS != "linux" {
		return
	}
	removeMeshCompatNft(context.Background(), defaultRedirectRunner())
	log.Infof("nft mesh-compat redirect removed")
}
