// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
)

type wholeDNSGroupRef struct{ id, count int }

// The registry covers the installed generation, including references from both families.
// Keys are exact packed port vectors and IDs are never reused within the generation.
type wholeDNSGroupRefs struct {
	byPorts map[string]wholeDNSGroupRef
	nextID  int  // Next available; the first ID is 1.
	guard   bool // Whether the installed withdrawal chain has a DNS deny guard.
}

// Call after deleting the verdict maps that reference these groups.
func (r wholeDNSGroupRefs) writeDeletes(b *strings.Builder) {
	ids := make([]int, 0, len(r.byPorts))
	for _, ref := range r.byPorts {
		ids = append(ids, ref.id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		deleteWholeDNSGroup(b, id)
	}
}

func deleteWholeDNSGroup(b *strings.Builder, id int) {
	name := wholeDNSGroupName(id)
	fmt.Fprintf(b, "flush chain inet %s %s\ndelete chain inet %s %s\ndelete set inet %s %s_ports\n", tableName, name, tableName, name, tableName, name)
}

type wholeDNSMember struct {
	addr   netip.Addr
	jump   int
	remove bool
	other  bool
}

type wholeDNSGroupChange struct {
	key string
	wholeDNSGroupRef
	ports tcpSpans // Borrowed only when this plan creates the group.
}

type wholeDNSGroupDelta struct {
	members []wholeDNSMember
	groups  []wholeDNSGroupChange
	nextID  int
	bytes   int
}

// next contains only the hosts affected by this DNS update. Resolve their old
// and new vectors and net the references before deciding which objects to retire.
func planWholeDNSGroups(old, next map[netip.Addr]wholeDNSEstablishedKeep, refs wholeDNSGroupRefs) wholeDNSGroupDelta {
	d := wholeDNSGroupDelta{nextID: refs.nextID}
	addrs := make([]netip.Addr, 0, len(next))
	for addr := range next {
		addrs = append(addrs, addr)
	}
	slices.SortFunc(addrs, netip.Addr.Compare)

	byBacking := make(map[wholeDNSBacking]int)
	byPorts := make(map[string]int)
	var scratch []byte
	groupIndex := func(ports tcpSpans) int {
		backing := wholeDNSBacking{&ports[0], len(ports)}
		if index := byBacking[backing]; index != 0 {
			return index - 1
		}
		var wireBytes int
		scratch, wireBytes = packWholeDNSPorts(scratch, ports)
		index := byPorts[string(scratch)]
		if index == 0 {
			change := wholeDNSGroupChange{key: string(scratch)}
			change.wholeDNSGroupRef = refs.byPorts[change.key]
			if change.id == 0 {
				change.id = d.nextID
				d.nextID++
				change.ports = ports
				d.bytes += wholeDNSGroupWireBytes(ports, wireBytes)
			}
			d.groups = append(d.groups, change)
			index = len(d.groups)
			byPorts[change.key] = index
		}
		byBacking[backing] = index
		return index - 1
	}
	for _, addr := range addrs {
		keep, prior := next[addr], old[addr]
		m := wholeDNSMember{addr: addr, other: keep.other && !prior.other}
		addressBytes := wholeDNSAddressBytes(addr)
		if !slices.Equal(prior.ports, keep.ports) {
			if len(prior.ports) != 0 {
				index := groupIndex(prior.ports)
				d.groups[index].count--
				m.remove = true
				d.bytes += addressBytes + 3
			}
			if len(keep.ports) != 0 {
				index := groupIndex(keep.ports)
				group := &d.groups[index]
				group.count++
				m.jump = group.id
				d.bytes += addressBytes + len(" : jump , ") + len(wholeDNSGroupPrefix) + 20
			}
		}
		if m.other {
			d.bytes += addressBytes + 3
		}
		if m.remove || m.jump != 0 || m.other {
			if d.members == nil {
				d.members = make([]wholeDNSMember, 0, len(next))
			}
			d.members = append(d.members, m)
		}
	}
	return d
}

func (d wholeDNSGroupDelta) write(b *strings.Builder) {
	if len(d.members) == 0 {
		return
	}
	b.Grow(d.bytes + 6*128) // Up to three element-command headers per family.
	for _, group := range d.groups {
		if len(group.ports) != 0 {
			writeWholeDNSGroup(b, wholeDNSGroupName(group.id), group.ports)
		}
	}
	cut := sort.Search(len(d.members), func(i int) bool { return d.members[i].addr.Is6() })
	for i, members := range [2][]wholeDNSMember{d.members[:cut], d.members[cut:]} {
		family := wholeDNSKeepSets[i]
		remove := wholeDNSElementWriter{b: b, verb: "delete", set: family.tcp}
		add := wholeDNSElementWriter{b: b, verb: "add", set: family.tcp}
		other := wholeDNSElementWriter{b: b, verb: "add", set: family.other}
		for _, m := range members {
			if m.remove {
				remove.add(m.addr, 0)
			}
		}
		remove.finish()
		for _, m := range members {
			if m.jump != 0 {
				add.add(m.addr, m.jump)
			}
		}
		add.finish()
		for _, m := range members {
			if m.other {
				other.add(m.addr, 0)
			}
		}
		other.finish()
	}
	// Both verdict maps have released their references before deleting groups.
	for _, group := range d.groups {
		if group.count == 0 {
			deleteWholeDNSGroup(b, group.id)
		}
	}
}

func (d wholeDNSGroupDelta) publish(refs *wholeDNSGroupRefs) {
	if len(d.groups) == 0 {
		return
	}
	if refs.byPorts == nil {
		refs.byPorts = make(map[string]wholeDNSGroupRef, len(d.groups))
	}
	for _, group := range d.groups {
		if group.count == 0 {
			delete(refs.byPorts, group.key)
		} else {
			refs.byPorts[group.key] = group.wholeDNSGroupRef
		}
	}
	refs.nextID = d.nextID
}
