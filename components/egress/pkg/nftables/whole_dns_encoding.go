// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

const wholeDNSBatchSize = 256
const wholeDNSGroupPrefix = "established_whole_group_"

var wholeDNSKeepSets = [...]struct{ addr, addrType, tcp, other string }{
	{"ip daddr", "ipv4_addr", "established_whole_tcp_v4", "established_whole_other_v4"},
	{"ip6 daddr", "ipv6_addr", "established_whole_tcp_v6", "established_whole_other_v6"},
}

// Borrowed masks can recur at nonadjacent addresses. Include length so a prefix is not an alias.
type wholeDNSBacking struct {
	first *policy.PortRange
	count int
}

func packWholeDNSPorts(dst []byte, ports tcpSpans) ([]byte, int) {
	dst = slices.Grow(dst[:0], 4*len(ports))
	wireBytes := 7 * len(ports) // Up to five digits plus ", " per singleton.
	for _, span := range ports {
		dst = binary.BigEndian.AppendUint32(dst, uint32(span.Lo)<<16|uint32(span.Hi))
		if span.Lo != span.Hi {
			wireBytes += 6 // Hyphen and high endpoint.
		}
	}
	return dst, wireBytes
}

func writeWholeDNSGroup(b *strings.Builder, name string, ports tcpSpans) {
	set := name + "_ports"
	fmt.Fprintf(b, "add set inet %s %s { type inet_service; flags interval; }\n", tableName, set)
	var decimal [5]byte
	for batch := range slices.Chunk(ports, wholeDNSBatchSize) {
		fmt.Fprintf(b, "add element inet %s %s { ", tableName, set)
		for i, span := range batch {
			if i != 0 {
				b.WriteString(", ")
			}
			b.Write(strconv.AppendInt(decimal[:0], int64(span.Lo), 10))
			if span.Lo != span.Hi {
				b.WriteByte('-')
				b.Write(strconv.AppendInt(decimal[:0], int64(span.Hi), 10))
			}
		}
		b.WriteString(" }\n")
	}
	fmt.Fprintf(b, "add chain inet %s %s\nadd rule inet %s %s tcp dport @%s accept\n", tableName, name, tableName, name, set)
}

func writeWholeDNSElements(b *strings.Builder, set string, addrs []netip.Addr, keeps map[netip.Addr]wholeDNSEstablishedKeep, byBacking map[wholeDNSBacking]int, verdict bool) {
	var address [64]byte
	n := 0
	for _, addr := range addrs {
		keep := keeps[addr]
		if verdict && len(keep.ports) == 0 || !verdict && !keep.other {
			continue
		}
		if n == 0 {
			fmt.Fprintf(b, "add element inet %s %s { ", tableName, set)
		} else {
			b.WriteString(", ")
		}
		b.Write(addr.AppendTo(address[:0]))
		if verdict {
			b.WriteString(" : jump " + wholeDNSGroupPrefix)
			group := byBacking[wholeDNSBacking{&keep.ports[0], len(keep.ports)}]
			b.Write(strconv.AppendInt(address[:0], int64(group), 10))
		}
		n++
		if n == wholeDNSBatchSize {
			b.WriteString(" }\n")
			n = 0
		}
	}
	if n != 0 {
		b.WriteString(" }\n")
	}
}

func writeWholeDNSEstablishedKeeps(b *strings.Builder, keeps map[netip.Addr]wholeDNSEstablishedKeep, blockDoT bool) {
	for _, family := range wholeDNSKeepSets {
		fmt.Fprintf(b, "add map inet %s %s { type %s : verdict; }\n", tableName, family.tcp, family.addrType)
		fmt.Fprintf(b, "add set inet %s %s { type %s; }\n", tableName, family.other, family.addrType)
		// A port miss in the jump target returns to inherited late drops.
		fmt.Fprintf(b, "add rule inet %s %s ct state established,related meta l4proto tcp %s vmap @%s\n", tableName, chainName, family.addr, family.tcp)
		// TCP port zero follows the portless companion, not positive TCP.
		fmt.Fprintf(b, "add rule inet %s %s %s @%s tcp dport 0 ct state established,related accept\n", tableName, chainName, family.addr, family.other)
		nonTCP := "meta l4proto != tcp"
		if blockDoT {
			fmt.Fprintf(b, "add rule inet %s %s %s @%s udp dport != 853 ct state established,related accept\n", tableName, chainName, family.addr, family.other)
			nonTCP = "meta l4proto != { tcp, udp }"
		}
		fmt.Fprintf(b, "add rule inet %s %s %s %s @%s ct state established,related accept\n", tableName, chainName, nonTCP, family.addr, family.other)
	}
	addrs := make([]netip.Addr, 0, len(keeps))
	for addr := range keeps {
		addrs = append(addrs, addr)
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	byBacking := make(map[wholeDNSBacking]int)
	byValue := make(map[string]int)
	var scratch []byte
	var groups []tcpSpans
	v4Count := 0
	verdictBytes := len(" : jump , ") + len(wholeDNSGroupPrefix) + len(strconv.Itoa(len(keeps)))
	payloadBytes := 0
	for _, addr := range addrs {
		keep := keeps[addr]
		addressBytes := 15
		if addr.Is6() {
			addressBytes = 40 + len(addr.Zone())
		} else {
			v4Count++
		}
		if keep.other {
			payloadBytes += addressBytes + 3
		}
		if ports := keep.ports; len(ports) != 0 {
			key := wholeDNSBacking{&ports[0], len(ports)}
			if byBacking[key] == 0 {
				var wireBytes int
				scratch, wireBytes = packWholeDNSPorts(scratch, ports)
				group := byValue[string(scratch)]
				if group == 0 {
					groups = append(groups, ports)
					group = len(groups)
					// Keep a copy of the exact key only for a distinct vector.
					byValue[string(scratch)] = group
					batches := (len(ports) + wholeDNSBatchSize - 1) / wholeDNSBatchSize
					payloadBytes += 256 + 80*batches + wireBytes
				}
				byBacking[key] = group
			}
			payloadBytes += addressBytes + verdictBytes
		}
	}
	// Reserve for distinct port vectors and address entries, not per-host port ranges.
	b.Grow(payloadBytes)
	for i, ports := range groups {
		writeWholeDNSGroup(b, wholeDNSGroupPrefix+strconv.Itoa(i+1), ports)
	}
	for i, addrs := range [2][]netip.Addr{addrs[:v4Count], addrs[v4Count:]} {
		family := wholeDNSKeepSets[i]
		writeWholeDNSElements(b, family.tcp, addrs, keeps, byBacking, true)
		writeWholeDNSElements(b, family.other, addrs, keeps, byBacking, false)
	}
}
