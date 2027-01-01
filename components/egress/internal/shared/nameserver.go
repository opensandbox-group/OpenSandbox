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

package shared

import (
	"net/netip"
	"slices"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const dnsPort = 53

// nameserverResolvers lists up to ResolvNameserverCap non-loopback / non-0.0.0.0 nameservers from resolvPath.
// Loopback needs no entry: the ruleset always accepts it, which covers the local DNS listen after REDIRECT.
func nameserverResolvers(resolvPath string) []netip.AddrPort {
	raw, _ := dnsproxy.ResolvNameserverIPs(resolvPath)

	var out []netip.AddrPort
	for _, ip := range raw {
		if len(out) >= constants.ResolvNameserverCap {
			break
		}
		if !isValidNameserverIP(ip) {
			continue
		}
		out = append(out, netip.AddrPortFrom(ip, dnsPort))
	}
	return out
}

func isValidNameserverIP(ip netip.Addr) bool {
	if ip.IsUnspecified() {
		return false
	}
	if ip.IsLoopback() {
		return false
	}
	return true
}

// AllowResolvers builds the DNS resolver endpoints that dns+nft keeps reachable under a default-deny policy.
// Only the DNS port of each address is included.
func AllowResolvers() []netip.AddrPort {
	resolvPath := PreferSnapshotFile(constants.ForwardSnapshotResolvPath, "/etc/resolv.conf")
	upstreams, err := dnsproxy.DiscoverUpstreamsFrom(resolvPath)
	if err != nil {
		log.Fatalf("failed to resolve DNS upstreams: %v", err)
	}
	resolvers := nameserverResolvers(resolvPath)
	for _, resolver := range dnsproxy.ResolversFromUpstreamAddrs(upstreams) {
		if !slices.Contains(resolvers, resolver) {
			resolvers = append(resolvers, resolver)
		}
	}

	// Exempt destinations: proxy dials them without SO_MARK; they must still be allowed by nft.
	for _, addr := range dnsproxy.ParseNameserverExemptList() {
		if resolver := netip.AddrPortFrom(addr, dnsPort); !slices.Contains(resolvers, resolver) {
			resolvers = append(resolvers, resolver)
		}
	}
	log.Infof("[dns] allowing %d resolver endpoint(s) in nft: %v", len(resolvers), resolvers)
	return resolvers
}
