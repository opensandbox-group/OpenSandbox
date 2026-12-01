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

package nftables

import (
	"maps"
	"net/netip"
	"slices"
	"sort"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// defaultEstablishedCarryTTL is the Linux default for
// nf_conntrack_tcp_timeout_established (432000s), used when the sysctl cannot
// be read.
const defaultEstablishedCarryTTL = 5 * 24 * time.Hour

// EstablishedPortDrop is a destination:port teardown (or keep) target for
// TCP flows. Exactly one of Addr/Prefix is set for a scoped target; when both
// are unset the entry covers every destination (port-only rule).
type EstablishedPortDrop struct {
	Addr   netip.Addr
	Prefix netip.Prefix
	Ports  []int
	Ranges []policy.PortRange
}

// EstablishedDrops lists destinations whose established/related flows a
// policy change should tear down. The nft chain evaluates the buckets in this
// order, and MatchesFlow mirrors it:
//
//  1. infrastructure accepts (mark, loopback, DNS redirect, ::1, upstream proxy)
//  2. explicit Deny* withdrawals, ahead of dyn_allow_v4/v6 established accepts
//     (on an ordinary carry, the DNS bypass also checks fresh-flow denies)
//  3. Keep*: surviving keeps and static allows, plus eligible established-only
//     DNS history on an ordinary carry
//  4. Addrs/Prefixes/PortDrops: allows the change removed — dropped
//  5. CatchAll ? blanket established drop : blanket established accept
type EstablishedDrops struct {
	DenyAddrs     []netip.Addr
	DenyPrefixes  []netip.Prefix
	DenyPortDrops []EstablishedPortDrop

	Addrs     []netip.Addr
	Prefixes  []netip.Prefix
	PortDrops []EstablishedPortDrop
	CatchAll  bool

	KeepAddrs    []netip.Addr
	KeepPrefixes []netip.Prefix
	KeepPorts    []EstablishedPortDrop

	guardWholeDNS bool
	wholeDNSKeeps map[netip.Addr]wholeDNSEstablishedKeep // established-only history
}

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

func (d EstablishedDrops) hasLegacyLateDrop() bool {
	return d.CatchAll || len(d.Addrs)+len(d.Prefixes)+len(d.PortDrops) != 0
}

// Empty reports whether there is nothing to drop. Keep entries alone never
// change the ruleset.
func (d EstablishedDrops) Empty() bool {
	return len(d.DenyAddrs) == 0 && len(d.DenyPrefixes) == 0 && len(d.DenyPortDrops) == 0 &&
		len(d.Addrs) == 0 && len(d.Prefixes) == 0 && len(d.PortDrops) == 0 && !d.CatchAll
}

// Matches reports whether addr is covered by this drop set (port-agnostic).
// Port-scoped drops are ignored here; callers that know a dport should use
// MatchesFlow.
func (d EstablishedDrops) Matches(addr netip.Addr) bool {
	return d.MatchesFlow(addr, 0)
}

// MatchesFlow reports whether an ORIGINAL-direction TCP flow to addr[:dport]
// is torn down by the generated chain. dport 0 means "any/unknown port" and
// only matches portless address/prefix/catch-all targets. Loopback
// destinations are always accepted ahead of the teardown rules.
func (d EstablishedDrops) MatchesFlow(addr netip.Addr, dport int) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return false
	}
	if targetsMatch(d.DenyAddrs, d.DenyPrefixes, d.DenyPortDrops, addr, dport) {
		return true
	}
	if targetsMatch(d.KeepAddrs, d.KeepPrefixes, d.KeepPorts, addr, dport) {
		return false
	}
	keep := d.wholeDNSKeeps[addr]
	if keep.ports.contains(dport) || dport == 0 && keep.other {
		return false
	}
	if d.CatchAll {
		return true
	}
	return targetsMatch(d.Addrs, d.Prefixes, d.PortDrops, addr, dport)
}

func targetsMatch(addrs []netip.Addr, prefixes []netip.Prefix, ports []EstablishedPortDrop, addr netip.Addr, dport int) bool {
	for _, a := range addrs {
		if a.Unmap() == addr {
			return true
		}
	}
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	if dport > 0 {
		for _, pd := range ports {
			if portDropCoversAddr(pd, addr) && portDropCoversPort(pd, dport) {
				return true
			}
		}
	}
	return false
}

func portDropCoversAddr(pd EstablishedPortDrop, addr netip.Addr) bool {
	if pd.Addr.IsValid() {
		return pd.Addr.Unmap() == addr
	}
	if pd.Prefix.IsValid() {
		return pd.Prefix.Contains(addr)
	}
	return true // port-only: every destination
}

func portDropCoversPort(pd EstablishedPortDrop, dport int) bool {
	for _, p := range pd.Ports {
		if p == dport {
			return true
		}
	}
	for _, r := range pd.Ranges {
		if r.Contains(dport) {
			return true
		}
	}
	return false
}

// SnapshotResolvedDomains returns DNS addresses still eligible for renewal.
func (m *Manager) SnapshotResolvedDomains() map[string][]netip.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	renewable, _ := m.snapshotResolvedDomainsLocked(time.Time{})
	return renewable
}

// A teardown snapshot uses all tracked history to identify revoked grants,
// but only live leases can keep a connection. A zero liveAt returns only
// the renewal view.
func (m *Manager) snapshotResolvedDomainsLocked(liveAt time.Time) (history, live map[string][]netip.Addr) {
	history = make(map[string][]netip.Addr, len(m.domains))
	teardown := !liveAt.IsZero()
	if teardown {
		live = make(map[string][]netip.Addr, len(m.domains))
	}
	for domain, entry := range m.domains {
		if entry == nil || len(entry.addresses) == 0 {
			continue
		}
		var addrs []netip.Addr
		for addr, lease := range entry.addresses {
			if teardown || lease.renewable {
				addrs = append(addrs, addr)
			}
			if teardown && lease.deadline().After(liveAt) {
				live[domain] = append(live[domain], addr)
			}
		}
		if len(addrs) == 0 {
			continue
		}
		if !teardown {
			sort.Slice(addrs, func(i, j int) bool { return addrs[i].Compare(addrs[j]) < 0 })
		}
		history[domain] = addrs
	}
	return history, live
}

// ComputeEstablishedDrops derives the teardown set for oldPol → newPol.
// priorDomains is the pre-apply DNS-learned map (from the manager snapshot).
//
// Deny* comes from newPol's explicit IP/CIDR/port deny rules. Addrs/Prefixes/
// PortDrops are removed allows (removed domains' learned IPs, removed IP/CIDR
// allows minus retained subnets, removed port-scoped allows). Keep* is always
// computed from what newPol still allows — static allows minus portless
// denies, surviving domain-lease IPs, and port-scoped allows (including
// port-only ones) — so a removed prefix can never cut a flow newPol permits.
func ComputeEstablishedDrops(oldPol, newPol *policy.NetworkPolicy, priorDomains map[string][]netip.Addr) EstablishedDrops {
	return computeEstablishedDrops(oldPol, newPol, priorDomains, priorDomains)
}

func computeEstablishedDrops(oldPol, newPol *policy.NetworkPolicy, priorDomains, liveDomains map[string][]netip.Addr) EstablishedDrops {
	if newPol == nil {
		newPol = policy.DefaultDenyPolicy()
	}
	portFilter := newTeardownPortFilter(newPol)
	ipPolicy := portFilter.ips

	// IPs still covered by a surviving domain lease (and not explicitly denied).
	survivingDomainIPs := make(map[netip.Addr]struct{})
	for domain, ips := range liveDomains {
		if newPol.Evaluate(domain) != policy.ActionAllow {
			continue
		}
		for _, ip := range ips {
			if !ip.IsValid() {
				continue
			}
			ip = ip.Unmap()
			if ipPolicy.denies(ip) {
				continue
			}
			survivingDomainIPs[ip] = struct{}{}
		}
	}

	var out EstablishedDrops
	removedAddrs := newAddrSet()
	removedPrefixes := newPrefixSet()

	// Removed-domain candidates, excluding shared CDN IPs that a surviving
	// lease or an explicit IP/CIDR allow still permits.
	for domain, ips := range priorDomains {
		if newPol.Evaluate(domain) == policy.ActionAllow {
			continue
		}
		for _, ip := range ips {
			if !ip.IsValid() {
				continue
			}
			ip = ip.Unmap()
			if _, keep := survivingDomainIPs[ip]; keep {
				continue
			}
			if ipPolicy.allows(ip) {
				continue
			}
			removedAddrs.add(ip)
		}
	}

	if oldPol != nil {
		for _, r := range oldPol.Egress {
			if r.Action != policy.ActionAllow {
				continue
			}
			hasPorts := len(r.Ports) > 0 || len(r.PortRanges) > 0
			switch {
			case hasPorts && looksLikeIP(r):
				ip := parseRuleIP(r)
				if !ip.IsValid() {
					continue
				}
				if _, keep := survivingDomainIPs[ip]; keep {
					continue
				}
				ports, ranges := portFilter.portsNoLongerAllowed(ip, r.Ports, r.PortRanges)
				if len(ports) == 0 && len(ranges) == 0 {
					continue
				}
				out.PortDrops = append(out.PortDrops, EstablishedPortDrop{Addr: ip, Ports: ports, Ranges: ranges})
			case hasPorts && looksLikeCIDR(r):
				pfx := parseRulePrefix(r)
				if !pfx.IsValid() {
					continue
				}
				if portFilter.portsFullyAllowedOnPrefix(pfx, r.Ports, r.PortRanges) {
					continue
				}
				out.PortDrops = append(out.PortDrops, EstablishedPortDrop{
					Prefix: pfx.Masked(),
					Ports:  append([]int(nil), r.Ports...),
					Ranges: append([]policy.PortRange(nil), r.PortRanges...),
				})
			case hasPorts:
				// Port-only allow removal: tearing down every destination on
				// those ports would need the full complement of newPol's allows.
				// Leave it to conntrack; callers can tighten with a port deny.
				continue
			case looksLikeIP(r):
				ip := parseRuleIP(r)
				if !ip.IsValid() || newPol.EvaluateIP(ip) == policy.ActionAllow {
					continue
				}
				if _, keep := survivingDomainIPs[ip]; keep {
					continue
				}
				removedAddrs.add(ip)
			case looksLikeCIDR(r):
				for _, removed := range removedPrefixParts(ipPolicy, parseRulePrefix(r)) {
					removedPrefixes.add(removed)
				}
			}
		}
	}

	// Explicit denies in newPol cut established flows even when the previous
	// policy was default-allow with no explicit allow entry. They are emitted
	// ahead of every keep so an overlapping allow cannot shield them.
	denyAddrs := newAddrSet()
	denyPrefixes := newPrefixSet()
	for _, r := range newPol.Egress {
		if r.Action != policy.ActionDeny || len(r.Ports) > 0 || len(r.PortRanges) > 0 {
			continue
		}
		if looksLikeIP(r) {
			denyAddrs.add(parseRuleIP(r))
		} else if looksLikeCIDR(r) {
			denyPrefixes.add(parseRulePrefix(r))
		}
	}
	for _, r := range portFilter.rawDeny {
		if pd, ok := portDropFromScoped(r); ok {
			out.DenyPortDrops = append(out.DenyPortDrops, pd)
		}
	}
	out.DenyAddrs = denyAddrs.sorted()
	out.DenyPrefixes = denyPrefixes.sorted()
	out.Addrs = removedAddrs.sorted()
	out.Prefixes = removedPrefixes.sorted()

	out.CatchAll = oldPol != nil &&
		oldPol.DefaultAction == policy.ActionAllow &&
		newPol.DefaultAction != policy.ActionAllow

	// Keeps: everything newPol still allows, deny-aware.
	keepAddrs := newAddrSet()
	for ip := range survivingDomainIPs {
		keepAddrs.add(ip)
	}
	keepPrefixes := newPrefixSet()
	ipPolicy.addKeeps(keepAddrs, keepPrefixes)
	for _, r := range portFilter.rawAllow {
		if pd, ok := portDropFromScoped(r); ok {
			out.KeepPorts = append(out.KeepPorts, pd)
		}
	}
	out.KeepAddrs = keepAddrs.sorted()
	out.KeepPrefixes = keepPrefixes.sorted()
	return out
}

// stillRelevant returns the part of a previously applied teardown set that
// must be re-emitted when p is applied without dropEstablished, so the next
// full ruleset rebuild does not silently reopen flows a dropEstablished commit
// closed. Destinations p allows again stop being dropped, and keeps accumulate
// (p's static allows and any learned IPs supplied by an unguarded caller).
// Whole-DNS history is carried separately so it cannot revive denied siblings.
func (d EstablishedDrops) stillRelevant(p *policy.NetworkPolicy, learned []netip.Addr) EstablishedDrops {
	if d.Empty() {
		return EstablishedDrops{}
	}
	if p == nil {
		p = policy.DefaultDenyPolicy()
	}
	portFilter := newTeardownPortFilter(p)
	ipPolicy := portFilter.ips
	var out EstablishedDrops

	// Deny bucket: only what p still explicitly denies (it precedes keeps).
	denyAddrs := newAddrSet()
	for _, a := range d.DenyAddrs {
		if ipPolicy.denies(a) {
			denyAddrs.add(a)
		}
	}
	denyPrefixes := newPrefixSet()
	curDeny := ipPolicy.deny
	for _, old := range d.DenyPrefixes {
		for _, cur := range curDeny {
			if !old.Overlaps(cur) {
				continue
			}
			if old.Bits() >= cur.Bits() {
				denyPrefixes.add(old)
			} else {
				denyPrefixes.add(cur)
			}
		}
	}
	for _, old := range d.DenyPortDrops {
		for _, r := range portFilter.rawDeny {
			if cur, ok := portDropFromScoped(r); ok && samePortDrop(old, cur) {
				out.DenyPortDrops = append(out.DenyPortDrops, old)
				break
			}
		}
	}
	out.DenyAddrs = denyAddrs.sorted()
	out.DenyPrefixes = denyPrefixes.sorted()

	// Removed bucket: drop entries p fully allows again; partial re-allows
	// are shielded by the recomputed keeps.
	removedAddrs := newAddrSet()
	for _, a := range d.Addrs {
		if p.EvaluateIP(a) != policy.ActionAllow {
			removedAddrs.add(a)
		}
	}
	removedPrefixes := newPrefixSet()
	for _, pfx := range d.Prefixes {
		for _, part := range removedPrefixParts(ipPolicy, pfx) {
			removedPrefixes.add(part)
		}
	}
	for _, pd := range d.PortDrops {
		switch {
		case pd.Addr.IsValid():
			ports, ranges := portFilter.portsNoLongerAllowed(pd.Addr, pd.Ports, pd.Ranges)
			if len(ports) > 0 || len(ranges) > 0 {
				out.PortDrops = append(out.PortDrops, EstablishedPortDrop{Addr: pd.Addr, Ports: ports, Ranges: ranges})
			}
		case pd.Prefix.IsValid():
			if !portFilter.portsFullyAllowedOnPrefix(pd.Prefix, pd.Ports, pd.Ranges) {
				out.PortDrops = append(out.PortDrops, pd)
			}
		}
	}
	out.Addrs = removedAddrs.sorted()
	out.Prefixes = removedPrefixes.sorted()
	out.CatchAll = d.CatchAll && p.DefaultAction != policy.ActionAllow

	if out.Empty() {
		return EstablishedDrops{}
	}

	// Keeps accumulate: previous keeps ∪ p's allows ∪ learned domain IPs.
	keepAddrs := newAddrSet()
	for _, a := range d.KeepAddrs {
		keepAddrs.add(a)
	}
	for _, a := range learned {
		keepAddrs.add(a)
	}
	keepPrefixes := newPrefixSet()
	for _, pfx := range d.KeepPrefixes {
		keepPrefixes.add(pfx)
	}
	ipPolicy.addKeeps(keepAddrs, keepPrefixes)
	out.KeepAddrs = keepAddrs.sorted()
	out.KeepPrefixes = keepPrefixes.sorted()
	out.KeepPorts = append([]EstablishedPortDrop(nil), d.KeepPorts...)
	for _, r := range portFilter.rawAllow {
		cur, ok := portDropFromScoped(r)
		if !ok {
			continue
		}
		dup := false
		for _, k := range out.KeepPorts {
			if samePortDrop(k, cur) {
				dup = true
				break
			}
		}
		if !dup {
			out.KeepPorts = append(out.KeepPorts, cur)
		}
	}
	if out.hasLegacyLateDrop() {
		// Borrow the confirmed history. The ordinary rebuild prunes it
		// against the resulting late drops and durable keeps before writing.
		out.wholeDNSKeeps = d.wholeDNSKeeps
	}
	return out
}

// A plain apply must keep flows genuinely admitted by a live DNS lease under
// either policy, but must not replace port-specific admission with a host keep.
func (m *Manager) keepOrdinaryWholeDNSLocked(plan *staticApplyPlan, p *policy.NetworkPolicy, now time.Time) error {
	drops := &plan.drops
	if len(drops.wholeDNSKeeps) == 0 && len(m.domains)+len(plan.domains) == 0 {
		return nil
	}
	var current wholeDNSReadmission
	current.index(p, *drops, m.opts)
	// Deduplicate owners before computing port windows. Collect only deadlines
	// here; stage one host at a time so the span budget also bounds pending history.
	const oldView, newView = 0, 1
	live := make(map[netip.Addr][2]time.Time)
	collect := func(view int, pol *policy.NetworkPolicy, domains map[string]*resolvedDomain, installed map[netip.Addr]time.Time) {
		for domain, entry := range domains {
			if pol.Evaluate(domain) != policy.ActionAllow {
				continue
			}
			for addr, lease := range entry.addresses {
				expiry := lease.deadline()
				if actual := installed[addr]; actual.Before(expiry) {
					expiry = actual
				}
				deadlines := live[addr]
				if expiry.After(now) && expiry.After(deadlines[view]) {
					deadlines[view] = expiry
					live[addr] = deadlines
				}
			}
		}
	}
	var previous wholeDNSReadmission
	sameAdmission := false
	if m.domainPolicy != nil && len(m.domains) != 0 {
		// Both views include the same operator floor. Reuse the current deny
		// view only when the policy and all explicit teardown denies coincide.
		sameAdmission = m.domainPolicy == p &&
			slices.Equal(m.lastDrops.DenyAddrs, drops.DenyAddrs) &&
			slices.Equal(m.lastDrops.DenyPrefixes, drops.DenyPrefixes) &&
			slices.EqualFunc(m.lastDrops.DenyPortDrops, drops.DenyPortDrops, samePortDrop)
		if !sameAdmission {
			previous.compileDenies(m.domainPolicy, m.lastDrops, m.opts)
			// Reloads can decode identical rules into separate policies. The
			// indexed scopes and normalized spans determine the deny view.
			sameAdmission = maps.EqualFunc(previous.denyWhole.scopes, current.denyWhole.scopes, slices.Equal[tcpSpans]) &&
				maps.EqualFunc(previous.denyTCP.scopes, current.denyTCP.scopes, slices.Equal[tcpSpans])
		}
		collect(oldView, m.domainPolicy, m.domains, m.tracker.dynamicIPs)
	}
	collect(newView, p, plan.domains, plan.leases)
	views := [2]*wholeDNSReadmission{&previous, &current}
	var staged map[netip.Addr]wholeDNSEstablishedKeep
	hosts, spans := 0, 0
	finalize := func(addr netip.Addr, prior wholeDNSEstablishedKeep, deadlines [2]time.Time) error {
		if sameAdmission && !deadlines[oldView].IsZero() {
			// Identical admissions need one sweep; retain the earliest live
			// witness so the rebuild refreshes expiry at the same boundary.
			if deadlines[newView].IsZero() || deadlines[oldView].Before(deadlines[newView]) {
				deadlines[newView] = deadlines[oldView]
			}
			deadlines[oldView] = time.Time{}
		}
		window := current.lateWindow(*drops, addr)
		// Confirmed history depends on the remaining late drops and durable
		// keeps, not on a transient DNS permit or the replacement's denies.
		next := wholeDNSEstablishedKeep{ports: prior.ports.intersect(window.ports), other: prior.other && window.other}
		var kept tcpSpans
		if len(window.ports) != 0 && (len(next.ports) != 0 || !deadlines[oldView].IsZero() || !deadlines[newView].IsZero()) {
			kept = current.keepTCP.spansAt(addr)
			next.ports = next.ports.subtract(kept)
		}
		for view, expiry := range deadlines {
			if expiry.IsZero() {
				continue
			}
			admitted := views[view].admitted(addr, window, prior, kept)
			if admitted.size() == 0 {
				continue
			}
			if plan.nextExpiry.IsZero() || expiry.Before(plan.nextExpiry) {
				plan.nextExpiry = expiry
			}
			next.ports = next.ports.union(admitted.ports)
			next.other = next.other || admitted.other
		}
		// Coalescing live admissions can undo fragmentation from projection.
		// Charge only the finalized host, once, so the count is monotone.
		size := next.size()
		if size != 0 {
			hosts++
			if err := checkWholeDNSHostCount(hosts); err != nil {
				return err
			}
			spans += size
			if err := checkWholeDNSSpanCount(spans); err != nil {
				return err
			}
		}
		if next.other == prior.other && slices.Equal(next.ports, prior.ports) {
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
			staged[addr] = next
		}
		return nil
	}
	for addr, prior := range drops.wholeDNSKeeps {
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
	if staged != nil {
		if len(staged) == 0 {
			staged = nil
		}
		drops.wholeDNSKeeps = staged
	}
	return nil
}

func portDropFromScoped(r policy.PortScopedRule) (EstablishedPortDrop, bool) {
	pd := EstablishedPortDrop{
		Ports:  append([]int(nil), r.Ports...),
		Ranges: append([]policy.PortRange(nil), r.Ranges...),
	}
	if len(pd.Ports) == 0 && len(pd.Ranges) == 0 {
		return EstablishedPortDrop{}, false
	}
	if r.Target == "" {
		return pd, true
	}
	if ip, err := netip.ParseAddr(r.Target); err == nil {
		pd.Addr = ip.Unmap()
		return pd, true
	}
	if pfx, err := netip.ParsePrefix(r.Target); err == nil {
		pd.Prefix = pfx.Masked()
		return pd, true
	}
	return EstablishedPortDrop{}, false
}

func samePortDrop(a, b EstablishedPortDrop) bool {
	if a.Addr != b.Addr || a.Prefix != b.Prefix || len(a.Ports) != len(b.Ports) || len(a.Ranges) != len(b.Ranges) {
		return false
	}
	for i := range a.Ports {
		if a.Ports[i] != b.Ports[i] {
			return false
		}
	}
	for i := range a.Ranges {
		if a.Ranges[i] != b.Ranges[i] {
			return false
		}
	}
	return true
}

// Reuse the legacy portless rule prefixes for explicit denies and keep
// construction. Address admission still uses the policy's typed EvaluateIP.
type portlessIPPolicy struct {
	allow  []teardownSelector
	deny   []netip.Prefix
	policy *policy.NetworkPolicy
}

func compilePortlessIPPolicy(p *policy.NetworkPolicy) portlessIPPolicy {
	if p == nil {
		return portlessIPPolicy{}
	}
	view := portlessIPPolicy{policy: p}
	for _, r := range p.Egress {
		if len(r.Ports)+len(r.PortRanges) != 0 {
			continue
		}
		if s := teardownSelectorFor(r.Target); s.prefix.IsValid() {
			switch r.Action {
			case policy.ActionAllow:
				view.allow = append(view.allow, s)
			case policy.ActionDeny:
				view.deny = append(view.deny, s.prefix)
			}
		}
	}
	return view
}

func (p portlessIPPolicy) denies(addr netip.Addr) bool {
	return targetsMatch(nil, p.deny, nil, addr.Unmap(), 0)
}

func (p portlessIPPolicy) allows(addr netip.Addr) bool {
	return p.policy.EvaluateIP(addr) == policy.ActionAllow
}

func (p portlessIPPolicy) addKeeps(addrs *addrSet, prefixes *prefixSet) {
	for _, allowed := range p.allow {
		for _, part := range prefixDiff(allowed.prefix, p.deny) {
			if part.IsSingleIP() {
				addrs.add(part.Addr())
			} else {
				prefixes.add(part)
			}
		}
	}
}

func hostPrefix(ip netip.Addr) netip.Prefix {
	if !ip.IsValid() {
		return netip.Prefix{}
	}
	ip = ip.Unmap()
	p, err := ip.Prefix(ip.BitLen())
	if err != nil {
		return netip.Prefix{}
	}
	return p
}

type addrSet struct {
	seen map[netip.Addr]struct{}
	list []netip.Addr
}

func newAddrSet() *addrSet { return &addrSet{seen: make(map[netip.Addr]struct{})} }

func (s *addrSet) add(a netip.Addr) {
	if !a.IsValid() {
		return
	}
	a = a.Unmap()
	if _, ok := s.seen[a]; ok {
		return
	}
	s.seen[a] = struct{}{}
	s.list = append(s.list, a)
}

func (s *addrSet) sorted() []netip.Addr {
	sort.Slice(s.list, func(i, j int) bool { return s.list[i].Compare(s.list[j]) < 0 })
	return s.list
}

type prefixSet struct {
	seen map[netip.Prefix]struct{}
	list []netip.Prefix
}

func newPrefixSet() *prefixSet { return &prefixSet{seen: make(map[netip.Prefix]struct{})} }

func (s *prefixSet) add(p netip.Prefix) {
	if !p.IsValid() {
		return
	}
	p = p.Masked()
	if _, ok := s.seen[p]; ok {
		return
	}
	s.seen[p] = struct{}{}
	s.list = append(s.list, p)
}

func (s *prefixSet) sorted() []netip.Prefix {
	sort.Slice(s.list, func(i, j int) bool { return s.list[i].String() < s.list[j].String() })
	return s.list
}

func looksLikeIP(r policy.EgressRule) bool {
	_, err := netip.ParseAddr(r.Target)
	return err == nil
}

func looksLikeCIDR(r policy.EgressRule) bool {
	_, err := netip.ParsePrefix(r.Target)
	return err == nil
}

func parseRuleIP(r policy.EgressRule) netip.Addr {
	ip, err := netip.ParseAddr(r.Target)
	if err != nil {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func parseRulePrefix(r policy.EgressRule) netip.Prefix {
	pfx, err := netip.ParsePrefix(r.Target)
	if err != nil {
		return netip.Prefix{}
	}
	return pfx
}

// removedPrefixParts returns the portions of oldPfx that newPol no longer
// allows portlessly. When a retained allow covers only a subnet, the
// complementary prefixes are returned instead of the whole old range.
func removedPrefixParts(ipPolicy portlessIPPolicy, oldPfx netip.Prefix) []netip.Prefix {
	if !oldPfx.IsValid() {
		return nil
	}
	oldPfx = oldPfx.Masked()
	// Under a default-allow new policy only the explicit portless denies stop
	// traffic, and those already land in the Deny bucket; nothing else in the
	// old range belongs in the removed bucket.
	if ipPolicy.policy != nil && ipPolicy.policy.DefaultAction == policy.ActionAllow {
		return nil
	}
	if prefixFullyAllowedPortless(ipPolicy, oldPfx) {
		return nil
	}
	keepers := overlappingPortlessAllows(ipPolicy, oldPfx)
	if len(keepers) == 0 {
		return []netip.Prefix{oldPfx}
	}
	return prefixDiff(oldPfx, keepers)
}

func prefixFullyAllowedPortless(ipPolicy portlessIPPolicy, pfx netip.Prefix) bool {
	if !pfx.IsValid() || !ipPolicy.allows(pfx.Addr()) {
		return false
	}
	for _, deny := range ipPolicy.deny {
		if deny.Overlaps(pfx) {
			return false
		}
	}
	last := lastAddr(pfx)
	if last.IsValid() && last != pfx.Addr() && !ipPolicy.allows(last) {
		return false
	}
	return true
}

// overlappingPortlessAllows returns newPol's portless allows inside/overlapping
// oldPfx, minus newPol's portless denies (a deny inside a retained allow is not
// retained).
func overlappingPortlessAllows(ipPolicy portlessIPPolicy, oldPfx netip.Prefix) []netip.Prefix {
	var allows []netip.Prefix
	for _, s := range ipPolicy.allow {
		// Contains on a literal preserves its zone; forming a prefix first
		// would incorrectly turn a zoned host into an unzoned CIDR exception.
		if s.literal.IsValid() && oldPfx.Contains(s.literal) || !s.literal.IsValid() && s.prefix.Overlaps(oldPfx) {
			allows = append(allows, prefixDiff(s.prefix, ipPolicy.deny)...)
		}
	}
	return allows
}

// prefixDiff returns the parts of whole not covered by any keeper.
func prefixDiff(whole netip.Prefix, keepers []netip.Prefix) []netip.Prefix {
	remaining := []netip.Prefix{whole.Masked()}
	for _, k := range keepers {
		if !k.IsValid() {
			continue
		}
		k = k.Masked()
		var next []netip.Prefix
		for _, r := range remaining {
			next = append(next, excludePrefix(r, k)...)
		}
		remaining = next
		if len(remaining) == 0 {
			break
		}
	}
	return remaining
}

// excludePrefix returns the parts of whole that are not inside exclude.
func excludePrefix(whole, exclude netip.Prefix) []netip.Prefix {
	if !whole.IsValid() {
		return nil
	}
	whole = whole.Masked()
	if !exclude.IsValid() || !whole.Overlaps(exclude) {
		return []netip.Prefix{whole}
	}
	exclude = exclude.Masked()
	// exclude covers whole entirely.
	if exclude.Bits() <= whole.Bits() && exclude.Contains(whole.Addr()) {
		return nil
	}
	// whole is more specific than exclude and contained → fully excluded.
	if whole.Bits() >= exclude.Bits() && exclude.Contains(whole.Addr()) {
		return nil
	}
	// Bisect whole and recurse until exclude can be carved out.
	if whole.Bits() >= bitLen(whole) {
		if exclude.Contains(whole.Addr()) {
			return nil
		}
		return []netip.Prefix{whole}
	}
	left, right := splitPrefix(whole)
	var out []netip.Prefix
	out = append(out, excludePrefix(left, exclude)...)
	out = append(out, excludePrefix(right, exclude)...)
	return out
}

func bitLen(p netip.Prefix) int {
	if p.Addr().Is4() {
		return 32
	}
	return 128
}

func splitPrefix(p netip.Prefix) (netip.Prefix, netip.Prefix) {
	bits := p.Bits() + 1
	addr := p.Addr()
	left, err := addr.Prefix(bits)
	if err != nil {
		return p, netip.Prefix{}
	}
	left = left.Masked()
	// Flip the bit that distinguishes the two halves.
	rightAddr := setHostBit(addr, bits)
	right, err := rightAddr.Prefix(bits)
	if err != nil {
		return left, netip.Prefix{}
	}
	return left, right.Masked()
}

func setHostBit(addr netip.Addr, bitIndexAfterMSB int) netip.Addr {
	// bitIndexAfterMSB is the new prefix length (1..bitLen); the bit at
	// position (bitIndexAfterMSB-1) from the MSB is the one that splits the
	// parent prefix into left (0) and right (1).
	if addr.Is4() {
		var b [4]byte
		copy(b[:], addr.AsSlice())
		bit := bitIndexAfterMSB - 1 // 0..31
		b[bit/8] |= 1 << (7 - uint(bit%8))
		return netip.AddrFrom4(b)
	}
	var b [16]byte
	copy(b[:], addr.AsSlice())
	bit := bitIndexAfterMSB - 1 // 0..127
	b[bit/8] |= 1 << (7 - uint(bit%8))
	return netip.AddrFrom16(b)
}

// portsNoLongerAllowed returns the subset of ports/ranges that newPol no
// longer admits for new TCP dials to addr, evaluated in chain order (port
// deny, plain deny, port allow, plain allow, default).
func (f *teardownPortFilter) portsNoLongerAllowed(addr netip.Addr, ports []int, ranges []policy.PortRange) ([]int, []policy.PortRange) {
	if len(ports)+len(ranges) == 0 {
		return nil, nil
	}
	denied := f.deniedWindow(addr, tcpRuleSpans(ports, ranges))
	var outPorts []int
	for _, p := range ports {
		if p < 1 || p > 65535 || denied.contains(p) {
			outPorts = append(outPorts, p)
		}
	}
	var outRanges []policy.PortRange
	for _, r := range ranges {
		// Expand small ranges into the ports still denied; for large floor
		// ranges keep the whole range if any boundary port is denied.
		if r.Hi-r.Lo > 64 {
			if tail := denied.from(r.Lo); r.Lo < 1 || r.Hi > 65535 || len(tail) != 0 && tail[0].Lo <= r.Hi {
				outRanges = append(outRanges, r)
			}
			continue
		}
		for p := r.Lo; p <= r.Hi; p++ {
			if p < 1 || p > 65535 || denied.contains(p) {
				outPorts = append(outPorts, p)
			}
		}
	}
	return outPorts, outRanges
}

func (f *teardownPortFilter) portsFullyAllowedOnPrefix(pfx netip.Prefix, ports []int, ranges []policy.PortRange) bool {
	// Sample the network and last address plus every rule target inside the
	// prefix (where the verdict can differ); if all still allow every listed
	// port, treat the port-scoped allow as retained for the whole prefix.
	pfx = pfx.Masked()
	samples := []netip.Addr{pfx.Addr()}
	if last := lastAddr(pfx); last.IsValid() && last != pfx.Addr() {
		samples = append(samples, last)
	}
	if f.policy != nil {
		for _, r := range f.policy.Egress {
			t := tcpPrefix(r.Target)
			if t.IsValid() && t.Overlaps(pfx) {
				if pfx.Contains(t.Addr()) {
					samples = append(samples, t.Addr())
				}
				if l := lastAddr(t); pfx.Contains(l) {
					samples = append(samples, l)
				}
			}
		}
	}
	for _, addr := range samples {
		leftPorts, leftRanges := f.portsNoLongerAllowed(addr, ports, ranges)
		if len(leftPorts) > 0 || len(leftRanges) > 0 {
			return false
		}
	}
	return true
}

func lastAddr(pfx netip.Prefix) netip.Addr {
	if !pfx.IsValid() {
		return netip.Addr{}
	}
	addr := pfx.Addr()
	bits := pfx.Bits()
	if addr.Is4() {
		var b [4]byte
		copy(b[:], addr.AsSlice())
		hostBits := 32 - bits
		if hostBits <= 0 {
			return addr
		}
		mask := uint32((1 << hostBits) - 1)
		v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
		v |= mask
		return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	}
	var b [16]byte
	copy(b[:], addr.AsSlice())
	hostBits := 128 - bits
	for i := 15; hostBits > 0; i-- {
		take := hostBits
		if take > 8 {
			take = 8
		}
		b[i] |= byte((1 << take) - 1)
		hostBits -= take
	}
	return netip.AddrFrom16(b)
}
