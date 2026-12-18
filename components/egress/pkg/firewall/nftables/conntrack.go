// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
)

func localInterfaceAddrs() map[netip.Addr]struct{} {
	addrs, err := net.InterfaceAddrs()
	if err != nil || len(addrs) == 0 {
		return nil
	}
	out := make(map[netip.Addr]struct{}, len(addrs))
	for _, raw := range addrs {
		var ip net.IP
		switch v := raw.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if parsed, ok := netip.AddrFromSlice(ip); ok {
			out[parsed.Unmap()] = struct{}{}
		}
	}
	return out
}

func countMatchingConntrackFlowsData(data []byte, drops EstablishedDrops) int {
	return countMatchingConntrackFlowsDataWithLocal(data, drops, nil)
}

func countMatchingConntrackFlowsDataWithLocal(data []byte, drops EstablishedDrops, localAddrs map[netip.Addr]struct{}) int {
	if len(data) == 0 || drops.Empty() {
		return 0
	}
	matched := 0
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[2] != "tcp" {
			continue
		}
		if f[5] == "TIME_WAIT" || f[5] == "CLOSE" {
			continue
		}
		var src, dst netip.Addr
		dport := 0
		marked := false
		for _, tok := range f[6:] {
			if v, ok := strings.CutPrefix(tok, "mark="); ok {
				// Marked proxy upstream flows are accepted ahead of teardown.
				// The chain matches `meta mark 0x1` exactly, so mirror that.
				if n, err := strconv.ParseUint(v, 0, 32); err == nil && n == constants.MarkValue {
					marked = true
				}
				continue
			}
			if v, ok := strings.CutPrefix(tok, "src="); ok && !src.IsValid() {
				if a, err := netip.ParseAddr(v); err == nil {
					src = a.Unmap()
				}
				continue
			}
			if v, ok := strings.CutPrefix(tok, "dst="); ok && !dst.IsValid() {
				if a, err := netip.ParseAddr(v); err == nil {
					dst = a.Unmap()
				}
				continue
			}
			if v, ok := strings.CutPrefix(tok, "dport="); ok && dport == 0 {
				if p, err := strconv.Atoi(v); err == nil {
					dport = p
				}
			}
		}
		// Inbound connections have an original tuple targeting a local interface IP
		// from a remote source; outbound teardown rules match ct direction original only.
		if len(localAddrs) > 0 && dst.IsValid() && src != dst {
			if _, isLocalDst := localAddrs[dst]; isLocalDst {
				continue
			}
		}
		if !marked && dst.IsValid() && drops.MatchesFlow(dst, dport) {
			matched++
		}
	}
	return matched
}
