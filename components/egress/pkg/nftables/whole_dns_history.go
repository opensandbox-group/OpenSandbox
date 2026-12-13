// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

type wholeDNSEstablishedKeep struct {
	ports tcpSpans
	other bool
}

func (h wholeDNSEstablishedKeep) size() int {
	if h.other {
		return len(h.ports) + 1
	}
	return len(h.ports)
}

// The invalid prefix represents a targetless TCP port rule.
type scopedEstablishedKeepCoverage struct {
	scopes map[netip.Prefix]tcpSpans
	depths []int

	// Lazy, plan-local memoization by most-specific match. The budget counts
	// owned backing capacity, not the clipped slices lent to callers.
	unions                map[netip.Prefix]tcpSpans
	unionUsed, unionLimit int
}

func (c *scopedEstablishedKeepCoverage) compile(d EstablishedDrops) {
	*c = scopedEstablishedKeepCoverage{}
	if len(d.KeepAddrs)+len(d.KeepPrefixes)+len(d.KeepPorts) == 0 {
		return
	}
	c.scopes = make(map[netip.Prefix]tcpSpans)
	for _, addr := range d.KeepAddrs {
		if addr.IsValid() {
			c.scopes[hostPrefix(addr)] = allTCP
		}
	}
	for _, prefix := range d.KeepPrefixes {
		if prefix.IsValid() {
			c.scopes[prefix.Masked()] = allTCP
		}
	}
	for _, keep := range d.KeepPorts {
		if len(keep.Ports)+len(keep.Ranges) == 0 {
			continue // the renderer does not emit an empty scoped rule
		}
		scope := keep.Prefix.Masked()
		if keep.Addr.IsValid() {
			scope = hostPrefix(keep.Addr)
		}
		spans := c.scopes[scope]
		if spans.coversBounds(allTCP) {
			continue
		}
		for _, port := range keep.Ports {
			spans = append(spans, policy.PortRange{Lo: port, Hi: port})
		}
		c.scopes[scope] = append(spans, keep.Ranges...)
	}

	var depths [129]bool
	for scope, spans := range c.scopes {
		if scope.IsValid() {
			depths[scope.Bits()] = true
		}
		if len(spans) > 1 {
			// Borrowers clip the visible capacity. Compact the owned buffer
			// here so a short borrowed window cannot pin the original array.
			spans = mergeTCP(spans).compact()
			c.scopes[scope] = spans
		}
		c.unionLimit = min(c.unionLimit+cap(spans), maxWholeDNSHistoryEntries)
	}
	for depth, used := range depths {
		if used {
			c.depths = append(c.depths, depth)
		}
	}
}

// The most-specific match determines every matching ancestor, including the
// targetless scope. Check for its union before looking up the rest of the path.
func (c *scopedEstablishedKeepCoverage) spansAt(addr netip.Addr) tcpSpans {
	wildcard := c.scopes[netip.Prefix{}]
	if wildcard.coversBounds(allTCP) {
		return allTCP
	}
	bits := addr.BitLen()
	if bits == 0 {
		return slices.Clip(wildcard)
	}
	for i := len(c.depths) - 1; i >= 0; i-- {
		depth := c.depths[i]
		if depth > bits {
			continue
		}
		scope := netip.PrefixFrom(addr, depth).Masked()
		if spans := c.scopes[scope]; len(spans) != 0 {
			if spans.coversBounds(allTCP) {
				return allTCP
			}
			if ports, ok := c.unions[scope]; ok {
				return slices.Clip(ports)
			}
			return c.unionAt(scope, spans, wildcard, c.depths[:i])
		}
	}
	return slices.Clip(wildcard)
}

func (c *scopedEstablishedKeepCoverage) unionAt(scope netip.Prefix, first, wildcard tcpSpans, ancestors []int) tcpSpans {
	// Identify every matching scope before making an owned copy. A broader
	// match may cover all TCP even when the narrower vectors are large.
	var path [128]tcpSpans
	matches := path[:0]
	for _, depth := range ancestors {
		if spans := c.scopes[netip.PrefixFrom(scope.Addr(), depth).Masked()]; len(spans) != 0 {
			if spans.coversBounds(allTCP) {
				return allTCP
			}
			matches = append(matches, spans)
		}
	}
	if len(matches)+len(wildcard) == 0 {
		return slices.Clip(first)
	}
	ports := hostSpans{spans: slices.Clip(wildcard)}
	for _, spans := range matches {
		ports.add(spans)
	}
	ports.add(first)
	if !ports.merge {
		return ports.spans // A compiled scope already covered the path.
	}
	merged := ports.normalized().compact()
	if cap(merged) <= c.unionLimit-c.unionUsed {
		if c.unions == nil {
			c.unions = make(map[netip.Prefix]tcpSpans)
		}
		c.unions[scope] = merged
		c.unionUsed += cap(merged)
	}
	return slices.Clip(merged)
}

// wholeDNSAdmissionView indexes only the scopes needed by the static plan.
type wholeDNSAdmissionView struct {
	denyWhole, denyTCP scopedEstablishedKeepCoverage
	keepWhole, keepTCP scopedEstablishedKeepCoverage
	lateWhole, lateTCP scopedEstablishedKeepCoverage
}

func (r *wholeDNSAdmissionView) index(p *policy.NetworkPolicy, d EstablishedDrops, opts Options) {
	r.compileDenies(p, d, opts)
	r.keepWhole.compile(EstablishedDrops{KeepAddrs: d.KeepAddrs, KeepPrefixes: d.KeepPrefixes})
	r.keepTCP.compile(EstablishedDrops{KeepPorts: d.KeepPorts})
	if !d.CatchAll {
		r.lateWhole.compile(EstablishedDrops{KeepAddrs: d.Addrs, KeepPrefixes: d.Prefixes})
		r.lateTCP.compile(EstablishedDrops{KeepPorts: d.PortDrops})
	}
}

func (r *wholeDNSAdmissionView) compileDenies(p *policy.NetworkPolicy, d EstablishedDrops, opts Options) {
	_, _, denyV4, denyV6 := p.StaticIPSets()
	deniedPrefixes := slices.Clone(d.DenyPrefixes)
	for _, family := range [2][]string{denyV4, denyV6} {
		for _, target := range family {
			if prefix, err := parseAsPrefix(target); err == nil {
				deniedPrefixes = append(deniedPrefixes, prefix)
			}
		}
	}
	r.denyWhole.compile(EstablishedDrops{KeepAddrs: d.DenyAddrs, KeepPrefixes: deniedPrefixes})
	denied := slices.Clone(d.DenyPortDrops)
	portDeny, _ := p.PortScopedRules()
	for _, rule := range portDeny {
		target := EstablishedPortDrop{Ports: rule.Ports, Ranges: rule.Ranges}
		if rule.Target != "" {
			// Match the fresh rule's family and literal identity, not the
			// legacy withdrawal renderer's unmapped host representation.
			if addr, err := netip.ParseAddr(rule.Target); err == nil && addr.Zone() != "" {
				continue
			}
			prefix, err := parseAsPrefix(rule.Target)
			if err != nil || prefix.Addr().Is6() != rule.IsV6 {
				continue
			}
			target.Prefix = prefix
		}
		denied = append(denied, target)
	}
	if opts.BlockDoT {
		denied = append(denied, EstablishedPortDrop{Ports: []int{853}})
	}
	if opts.BlockDoH443 {
		if len(opts.DoHBlocklistV4)+len(opts.DoHBlocklistV6) == 0 {
			denied = append(denied, EstablishedPortDrop{Ports: []int{443}})
		}
		for _, family := range [2][]string{opts.DoHBlocklistV4, opts.DoHBlocklistV6} {
			for _, target := range family {
				if prefix, err := parseAsPrefix(target); err == nil {
					denied = append(denied, EstablishedPortDrop{Prefix: prefix, Ports: []int{443}})
				}
			}
		}
	}
	r.denyTCP.compile(EstablishedDrops{KeepPorts: denied})
}

// lateWindow excludes durable whole-address keeps. TCP-only keeps are
// subtracted from the relevant port window by the caller.
func (r *wholeDNSAdmissionView) lateWindow(d EstablishedDrops, addr netip.Addr) wholeDNSEstablishedKeep {
	if addr.IsLoopback() || len(r.keepWhole.spansAt(addr)) != 0 {
		return wholeDNSEstablishedKeep{}
	}
	whole := d.CatchAll || len(r.lateWhole.spansAt(addr)) != 0
	ports := allTCP
	if !whole {
		ports = r.lateTCP.spansAt(addr)
	}
	return wholeDNSEstablishedKeep{ports: ports, other: whole}
}

func captureWholeDNS(views [2]*wholeDNSAdmissionView, pair *tcpDenyPair, addr netip.Addr, window, prior wholeDNSEstablishedKeep, kept tcpSpans, deadlines [2]time.Time) (wholeDNSEstablishedKeep, time.Time) {
	window.other = window.other && !prior.other
	if prior.ports.coversBounds(window.ports) {
		window.ports = nil
	}
	if window.size() == 0 {
		return window, time.Time{}
	}
	// A missing or wholly denied view admits nothing, equivalent to
	// blocking every TCP port when computing the union of admissions.
	denied := tcpOverlap{allTCP, allTCP}
	for view, expiry := range deadlines {
		if expiry.IsZero() {
			continue
		}
		if len(views[view].denyWhole.spansAt(addr)) != 0 {
			deadlines[view] = time.Time{}
		} else if len(window.ports) != 0 {
			denied[view] = views[view].denyTCP.spansAt(addr)
		}
	}
	if deadlines[0].IsZero() && deadlines[1].IsZero() {
		return wholeDNSEstablishedKeep{}, time.Time{}
	}
	// After excluding prior history and durable keeps, a port is missing
	// from the union only if both views deny it.
	window.ports = pair.subtract(window.ports, prior.ports, kept, denied)
	var witness time.Time
	for view, expiry := range deadlines {
		if expiry.IsZero() || !witness.IsZero() && !expiry.Before(witness) {
			continue
		}
		if window.other || !denied[view].coversAll(window.ports) {
			witness = expiry
		}
	}
	return window, witness
}

func (ports tcpSpans) needsCompaction() bool {
	return ports != nil && (len(ports) == 0 || cap(ports)-len(ports) > max(64, len(ports)))
}

// compact is only for retained values: large unions can collapse to a few
// intervals. Leave small slack alone and never write borrowed spans.
func (ports tcpSpans) compact() tcpSpans {
	if len(ports) == 0 {
		return nil
	}
	if ports.needsCompaction() {
		compacted := make(tcpSpans, len(ports))
		copy(compacted, ports)
		return compacted
	}
	return ports
}

// Bound retained history independently of the active DNS cache limits.
const (
	maxWholeDNSHistoryHosts   = 16_384
	maxWholeDNSHistoryEntries = 2_097_152
)

var (
	errWholeDNSHistoryHosts   = errors.New("too many whole DNS hosts with established exceptions")
	errWholeDNSHistoryEntries = errors.New("too many whole DNS established exceptions")
)

// A plain apply must keep flows genuinely admitted by a live DNS lease under
// either policy, but must not replace port-specific admission with a host keep.
func (m *Manager) keepOrdinaryWholeDNSLocked(plan *staticApplyPlan, p *policy.NetworkPolicy, now time.Time) error {
	drops := &plan.drops
	// A default-allow generation records confirmed grants by address, not
	// by domain. Its addresses do not overlap the domain-owner path below.
	var defaultAllowGrants map[netip.Addr]time.Time
	if m.domainPolicy != nil && m.domainPolicy.DefaultAction == policy.ActionAllow {
		defaultAllowGrants = m.tracker.dynamicIPs
	}
	if len(drops.wholeDNSKeeps) == 0 && len(m.domains)+len(plan.leases)+len(defaultAllowGrants) == 0 {
		return nil
	}
	var current wholeDNSAdmissionView
	current.index(p, *drops, m.opts)
	// Deduplicate owners before computing port windows. Collect only deadlines
	// here; stage one host at a time so the span budget also bounds pending history.
	const oldView, newView = 0, 1
	live := make(map[netip.Addr][2]time.Time, len(plan.leases))
	// Replacement leases already contain the latest live deadline per
	// retained DNS address. A default-allow replacement installs none.
	for addr, expiry := range plan.leases {
		live[addr] = [2]time.Time{newView: expiry}
	}
	// Direct admission does not require permission to resolve the name again.
	directAdmission := p.DefaultAction == policy.ActionAllow
	for domain, entry := range m.domains {
		oldAdmitted := m.domainPolicy.Evaluate(domain) == policy.ActionAllow
		if entry == nil || !oldAdmitted && !directAdmission {
			continue
		}
		for addr, lease := range entry.addresses {
			expiry := lease.deadline()
			if installed := m.tracker.dynamicIPs[addr]; installed.Before(expiry) {
				expiry = installed
			}
			deadlines := live[addr]
			for view, admitted := range [...]bool{oldAdmitted, directAdmission} {
				if admitted && expiry.After(now) && expiry.After(deadlines[view]) {
					deadlines[view] = expiry
					live[addr] = deadlines
				}
			}
		}
	}
	var previous wholeDNSAdmissionView
	views := [2]*wholeDNSAdmissionView{&current, &current}
	if m.domainPolicy != nil && len(m.domains)+len(defaultAllowGrants) != 0 {
		// Both views include the same operator floor. Reuse the current deny
		// view when policy identity and explicit teardown denies coincide.
		if m.domainPolicy != p ||
			!slices.Equal(m.lastDrops.DenyAddrs, drops.DenyAddrs) ||
			!slices.Equal(m.lastDrops.DenyPrefixes, drops.DenyPrefixes) ||
			!slices.EqualFunc(m.lastDrops.DenyPortDrops, drops.DenyPortDrops, samePortDrop) {
			previous.compileDenies(m.domainPolicy, m.lastDrops, m.opts)
			// Reloads can decode identical rules into separate policies. The
			// indexed scopes and normalized spans determine the deny view.
			if !maps.EqualFunc(previous.denyWhole.scopes, current.denyWhole.scopes, slices.Equal[tcpSpans]) ||
				!maps.EqualFunc(previous.denyTCP.scopes, current.denyTCP.scopes, slices.Equal[tcpSpans]) {
				views[oldView] = &previous
			}
		}
	}
	var denyPair tcpDenyPair
	var staged map[netip.Addr]wholeDNSEstablishedKeep
	hosts, spans := 0, 0
	finalize := func(addr netip.Addr, prior wholeDNSEstablishedKeep, deadlines [2]time.Time) error {
		window := current.lateWindow(*drops, addr)
		// Confirmed history depends on the remaining late drops and durable
		// keeps, not on a transient DNS permit or the replacement's denies.
		next := wholeDNSEstablishedKeep{ports: prior.ports.intersect(window.ports), other: prior.other && window.other}
		var kept tcpSpans
		hasLive := !deadlines[oldView].IsZero() || !deadlines[newView].IsZero()
		if len(window.ports) != 0 && (len(next.ports) != 0 || hasLive) {
			kept = current.keepTCP.spansAt(addr)
			next.ports = next.ports.subtract(kept)
		}
		if hasLive {
			admitted, witness := captureWholeDNS(views, &denyPair, addr, window, prior, kept, deadlines)
			if !witness.IsZero() && (plan.nextExpiry.IsZero() || witness.Before(plan.nextExpiry)) {
				plan.nextExpiry = witness
			}
			next.ports = next.ports.union(admitted.ports)
			next.other = next.other || admitted.other
		}
		// Charge the final, coalesced host after recording its witness. An
		// unvisited host cannot reduce a count that is already over quota.
		size := next.size()
		if size != 0 {
			hosts++
			if hosts > maxWholeDNSHistoryHosts {
				return fmt.Errorf("%w (limit %d)", errWholeDNSHistoryHosts, maxWholeDNSHistoryHosts)
			}
			spans += size
			if spans > maxWholeDNSHistoryEntries {
				return fmt.Errorf("%w (limit %d)", errWholeDNSHistoryEntries, maxWholeDNSHistoryEntries)
			}
		}
		if next.other == prior.other && !prior.ports.needsCompaction() && slices.Equal(next.ports, prior.ports) {
			return nil
		}
		if staged == nil {
			staged = maps.Clone(drops.wholeDNSKeeps)
			if staged == nil {
				staged = make(map[netip.Addr]wholeDNSEstablishedKeep)
			}
		}
		if size == 0 {
			delete(staged, addr)
		} else {
			staged[addr] = wholeDNSEstablishedKeep{ports: next.ports.compact(), other: next.other}
		}
		return nil
	}
	for addr, prior := range drops.wholeDNSKeeps {
		if defaultAllowGrants[addr].After(now) {
			continue // Finalize this history and its live grant together below.
		}
		if err := finalize(addr, prior, live[addr]); err != nil {
			return err
		}
		delete(live, addr)
	}
	for addr, deadlines := range live {
		if err := finalize(addr, wholeDNSEstablishedKeep{}, deadlines); err != nil {
			return err
		}
	}
	// Stream the address-only grants: unlike named DNS owners their input
	// count is not bounded by the per-domain limit.
	for addr, expiry := range defaultAllowGrants {
		if !expiry.After(now) {
			continue
		}
		deadlines := [2]time.Time{oldView: expiry}
		if directAdmission {
			deadlines[newView] = expiry
		}
		if err := finalize(addr, drops.wholeDNSKeeps[addr], deadlines); err != nil {
			return err
		}
	}
	if staged != nil {
		if len(staged) == 0 {
			staged = nil
		}
		drops.wholeDNSKeeps = staged
	}
	return nil
}
