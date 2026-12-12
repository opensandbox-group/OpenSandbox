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

func wholeDNSGroupName(id int) string { return wholeDNSGroupPrefix + strconv.Itoa(id) }

func wholeDNSGroupWireBytes(ports tcpSpans, wireBytes int) int {
	batches := (len(ports) + wholeDNSBatchSize - 1) / wholeDNSBatchSize
	return 256 + 80*batches + wireBytes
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

type wholeDNSElementWriter struct {
	b         *strings.Builder
	verb, set string
	n         int
}

func (w *wholeDNSElementWriter) add(addr netip.Addr, group int) {
	if w.n == 0 {
		fmt.Fprintf(w.b, "%s element inet %s %s { ", w.verb, tableName, w.set)
	} else {
		w.b.WriteString(", ")
	}
	var buf [64]byte
	w.b.Write(addr.AppendTo(buf[:0]))
	if group != 0 {
		w.b.WriteString(" : jump " + wholeDNSGroupPrefix)
		w.b.Write(strconv.AppendInt(buf[:0], int64(group), 10))
	}
	w.n++
	if w.n == wholeDNSBatchSize {
		w.finish()
	}
}

func (w *wholeDNSElementWriter) finish() {
	if w.n != 0 {
		w.b.WriteString(" }\n")
		w.n = 0
	}
}

func wholeDNSAddressBytes(addr netip.Addr) int {
	if addr.Is6() {
		return 40 + len(addr.Zone())
	}
	return 15
}

func writeWholeDNSElements(b *strings.Builder, set string, addrs []netip.Addr, keeps map[netip.Addr]wholeDNSEstablishedKeep, byBacking map[wholeDNSBacking]int, verdict bool) {
	w := wholeDNSElementWriter{b: b, verb: "add", set: set}
	for _, addr := range addrs {
		keep := keeps[addr]
		if verdict {
			if len(keep.ports) != 0 {
				w.add(addr, byBacking[wholeDNSBacking{&keep.ports[0], len(keep.ports)}])
			}
		} else if keep.other {
			w.add(addr, 0)
		}
	}
	w.finish()
}

func writeWholeDNSEstablishedKeeps(b *strings.Builder, keeps map[netip.Addr]wholeDNSEstablishedKeep, blockDoT bool) wholeDNSGroupRefs {
	for _, family := range wholeDNSKeepSets {
		fmt.Fprintf(b, "add map inet %s %s { type %s : verdict; }\n", tableName, family.tcp, family.addrType)
		fmt.Fprintf(b, "add set inet %s %s { type %s; }\n", tableName, family.other, family.addrType)
		// A port miss in the jump target returns to inherited late drops.
		fmt.Fprintf(b, "add rule inet %s %s ct state established,related meta l4proto tcp %s vmap @%s\n", tableName, withdrawalChain, family.addr, family.tcp)
		// TCP port zero follows the portless companion, not positive TCP.
		fmt.Fprintf(b, "add rule inet %s %s %s @%s tcp dport 0 ct state established,related accept\n", tableName, withdrawalChain, family.addr, family.other)
		nonTCP := "meta l4proto != tcp"
		if blockDoT {
			fmt.Fprintf(b, "add rule inet %s %s %s @%s udp dport != 853 ct state established,related accept\n", tableName, withdrawalChain, family.addr, family.other)
			nonTCP = "meta l4proto != { tcp, udp }"
		}
		fmt.Fprintf(b, "add rule inet %s %s %s %s @%s ct state established,related accept\n", tableName, withdrawalChain, nonTCP, family.addr, family.other)
	}
	addrs := make([]netip.Addr, 0, len(keeps))
	for addr := range keeps {
		addrs = append(addrs, addr)
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	byBacking := make(map[wholeDNSBacking]int)
	byPorts := make(map[string]wholeDNSGroupRef)
	var scratch []byte
	type group struct {
		key   string
		ports tcpSpans
		count int
	}
	var groups []group
	v4Count := 0
	verdictBytes := len(" : jump , ") + len(wholeDNSGroupPrefix) + len(strconv.Itoa(len(keeps)))
	payloadBytes := 0
	for _, addr := range addrs {
		keep := keeps[addr]
		addressBytes := wholeDNSAddressBytes(addr)
		if !addr.Is6() {
			v4Count++
		}
		if keep.other {
			payloadBytes += addressBytes + 3
		}
		if ports := keep.ports; len(ports) != 0 {
			key := wholeDNSBacking{&ports[0], len(ports)}
			id := byBacking[key]
			if id == 0 {
				var wireBytes int
				scratch, wireBytes = packWholeDNSPorts(scratch, ports)
				id = byPorts[string(scratch)].id
				if id == 0 {
					// Retain the exact key only for a distinct vector.
					packed := string(scratch)
					id = len(groups) + 1
					groups = append(groups, group{key: packed, ports: ports})
					byPorts[packed] = wholeDNSGroupRef{id: id}
					payloadBytes += wholeDNSGroupWireBytes(ports, wireBytes)
				}
				byBacking[key] = id
			}
			groups[id-1].count++
			payloadBytes += addressBytes + verdictBytes
		}
	}
	// Reserve for distinct port vectors and address entries, not per-host port ranges.
	b.Grow(payloadBytes)
	for i, group := range groups {
		id := i + 1
		writeWholeDNSGroup(b, wholeDNSGroupName(id), group.ports)
		byPorts[group.key] = wholeDNSGroupRef{id: id, count: group.count}
	}
	for i, addrs := range [2][]netip.Addr{addrs[:v4Count], addrs[v4Count:]} {
		family := wholeDNSKeepSets[i]
		writeWholeDNSElements(b, family.tcp, addrs, keeps, byBacking, true)
		writeWholeDNSElements(b, family.other, addrs, keeps, byBacking, false)
	}
	return wholeDNSGroupRefs{byPorts: byPorts, nextID: len(groups) + 1}
}
