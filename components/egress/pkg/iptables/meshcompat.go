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
// entirely — plus a `meta skuid <meshProxyUID> return` so Envoy's
// re-originated upstream dials are not re-captured. Relocation matters: if the
// stock -100 rules were also installed, the mesh-proxy exemption here would
// RETURN without NAT and the stock rules would then REDIRECT Envoy's 80/443
// dials straight back into mitmproxy (an infinite mitm↔Envoy loop).
const meshCompatNftTable = "opensandbox_mesh"

// MeshCompatConfig carries everything the mesh-compat chain relocates from
// the normal redirect installs. MitmPort == 0 means transparent MITM is
// disabled: no HTTP(S) redirect and no mitm-UID exemption are rendered.
type MeshCompatConfig struct {
	DNSPort      int
	ExemptDst    []netip.Addr // nameserver exempt list, as in SetupRedirect
	MeshProxyUID uint32
	MitmPort     int
	MitmUID      uint32
	MitmDports   string // validated iptables --dports list (e.g. "80,443")
}

// meshCompatNftScript renders the whole table idempotently (delete first; a
// missing table is retried without the delete). Rule order matters: every
// exemption must precede the redirects, mirroring transparentNftScript.
func meshCompatNftScript(cfg MeshCompatConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "delete table inet %s\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add table inet %s\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add chain inet %s output { type nat hook output priority -101; policy accept; }\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add rule inet %s output ip daddr 127.0.0.0/8 return\n", meshCompatNftTable)
	fmt.Fprintf(&b, "add rule inet %s output ip6 daddr ::1 return\n", meshCompatNftTable)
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
	// them exempt here exactly like dnsRedirectRules' RETURN on that mark.
	fmt.Fprintf(&b, "add rule inet %s output meta mark %s return\n", meshCompatNftTable, constants.MarkHex)
	fmt.Fprintf(&b, "add rule inet %s output meta skuid %d return\n", meshCompatNftTable, cfg.MeshProxyUID)
	if cfg.MitmPort > 0 {
		fmt.Fprintf(&b, "add rule inet %s output meta skuid %d return\n", meshCompatNftTable, cfg.MitmUID)
	}
	fmt.Fprintf(&b, "add rule inet %s output udp dport 53 redirect to :%d\n", meshCompatNftTable, cfg.DNSPort)
	fmt.Fprintf(&b, "add rule inet %s output tcp dport 53 redirect to :%d\n", meshCompatNftTable, cfg.DNSPort)
	if cfg.MitmPort > 0 {
		ports := strings.Join(strings.Split(cfg.MitmDports, ","), ", ")
		fmt.Fprintf(&b, "add rule inet %s output tcp dport { %s } redirect to :%d\n", meshCompatNftTable, ports, cfg.MitmPort)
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
	log.Infof("nft mesh-compat redirect installed: nat output priority -101 (dns -> :%d, mitm port %d, skip mesh uid %d)", cfg.DNSPort, cfg.MitmPort, cfg.MeshProxyUID)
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
// UID exemption here would RETURN Envoy's 80/443 dials into the stock -100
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
