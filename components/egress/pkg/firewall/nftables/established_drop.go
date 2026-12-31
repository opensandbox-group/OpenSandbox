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
	"cmp"
	"encoding/binary"
	"math/bits"
	"net/netip"
	"slices"
	"sort"
	"strings"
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
	// UDP also covers UDP flows (keeps for DNS resolver endpoints).
	UDP bool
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
	teardown := !liveAt.IsZero()
	capacity := len(m.domains)
	if teardown {
		capacity += len(m.retiredDomains)
	}
	history = make(map[string][]netip.Addr, capacity)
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
	if teardown {
		for domain, retired := range m.retiredDomains {
			if len(retired) == 0 {
				continue
			}
			addrs := history[domain]
			var seen map[netip.Addr]struct{}
			if len(addrs) > 0 {
				seen = make(map[netip.Addr]struct{}, len(addrs))
				for _, addr := range addrs {
					seen[addr] = struct{}{}
				}
			}
			for addr := range retired {
				if _, dup := seen[addr]; !dup {
					addrs = append(addrs, addr)
				}
			}
			if len(addrs) > 0 {
				history[domain] = addrs
			}
		}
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
				for _, removed := range removedPrefixParts(&ipPolicy, parseRulePrefix(r)) {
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

// domainRulesPreserveAllAllows conservatively reports whether every domain
// allowed by oldPol is guaranteed to remain allowed by newPol. Used to decide
// whether an overflowed retiredDomains table must fail closed with CatchAll on
// dropEstablished=true (issue #4062).
func domainRulesPreserveAllAllows(oldPol, newPol *policy.NetworkPolicy) bool {
	if oldPol == nil || newPol == nil || oldPol.DefaultAction != newPol.DefaultAction {
		return false
	}
	oldDomain := domainOnlyRules(oldPol.Egress)
	newDomain := domainOnlyRules(newPol.Egress)
	if len(newDomain) < len(oldDomain) {
		return false
	}
	for i, r := range oldDomain {
		nr := newDomain[i]
		if r.Action != nr.Action || normalizeRuleDomain(r.Target) != normalizeRuleDomain(nr.Target) {
			return false
		}
	}
	for _, nr := range newDomain[len(oldDomain):] {
		if nr.Action != policy.ActionAllow {
			return false
		}
	}
	return true
}

func domainOnlyRules(rules []policy.EgressRule) []policy.EgressRule {
	var out []policy.EgressRule
	for _, r := range rules {
		if strings.TrimSpace(r.Target) == "" || looksLikeIP(r) || looksLikeCIDR(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func normalizeRuleDomain(target string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(target), "."))
}

// stillRelevant returns the part of a previously applied teardown set that
// must be re-emitted when p is applied without dropEstablished, so the next
// full ruleset rebuild does not silently reopen flows a dropEstablished commit
// closed. Keeps accumulate from static allows; DNS history is carried
// separately so it cannot revive denied siblings.
func (d EstablishedDrops) stillRelevant(p *policy.NetworkPolicy) EstablishedDrops {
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
		for _, part := range removedPrefixParts(&ipPolicy, pfx) {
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

	// Keeps accumulate: previous keeps ∪ p's static allows.
	keepAddrs := newAddrSet()
	for _, a := range d.KeepAddrs {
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
	if out.CatchAll || len(out.Addrs)+len(out.Prefixes)+len(out.PortDrops) != 0 {
		out.guardWholeDNS = true
		// Borrow the confirmed history; static planning projects it before writing.
		out.wholeDNSKeeps = d.wholeDNSKeeps
	}
	return out
}

func portDropFromScoped(r policy.PortScopedRule) (EstablishedPortDrop, bool) {
	pd := EstablishedPortDrop{
		Ports:  append([]int(nil), r.Ports...),
		Ranges: append([]policy.PortRange(nil), r.Ranges...),
		UDP:    r.UDP,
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
	if a.Addr != b.Addr || a.Prefix != b.Prefix || a.UDP != b.UDP || len(a.Ports) != len(b.Ports) || len(a.Ranges) != len(b.Ranges) {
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
	allow         []teardownSelector
	deny          []netip.Prefix
	denyV4        []v4Span // sorted, merged, non-adjacent
	denyV6        []v6Span // sorted, merged, non-adjacent
	effAllowReady bool
	effAllowV4    []v4Span // sorted, merged unzoned allow minus deny
	effAllowV6    []v6Span // sorted, merged unzoned allow minus deny
	policy        *policy.NetworkPolicy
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
				if s.prefix.Addr().Is4() {
					view.denyV4 = append(view.denyV4, v4SpanFor(s.prefix))
				} else {
					view.denyV6 = append(view.denyV6, v6SpanFor(s.prefix))
				}
			}
		}
	}
	view.denyV4 = mergeV4Spans(view.denyV4)
	view.denyV6 = mergeV6Spans(view.denyV6)
	return view
}

func (p portlessIPPolicy) denies(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Zone() != "" {
		return false
	}
	if addr.Is4() {
		return v4SpansContain(p.denyV4, u32FromAddr(addr))
	}
	return v6SpansContain(p.denyV6, u128FromAddr(addr))
}

func (p *portlessIPPolicy) ensureEffectiveAllows() {
	if p.effAllowReady {
		return
	}
	p.effAllowReady = true
	var rawV4 []v4Span
	var rawV6 []v6Span
	for _, s := range p.allow {
		// Match oldPfx.Contains(s.literal): zoned IPv6 literals are never
		// contained in an unzoned CIDR prefix and must not carve exceptions.
		if s.literal.IsValid() && s.literal.Zone() != "" {
			continue
		}
		if s.prefix.Addr().Is4() {
			rawV4 = append(rawV4, v4SpanFor(s.prefix))
		} else {
			rawV6 = append(rawV6, v6SpanFor(s.prefix))
		}
	}
	p.effAllowV4 = subtractV4Spans(mergeV4Spans(rawV4), p.denyV4)
	p.effAllowV6 = subtractV6Spans(mergeV6Spans(rawV6), p.denyV6)
}

func (p portlessIPPolicy) allows(addr netip.Addr) bool {
	return p.policy.EvaluateIP(addr) == policy.ActionAllow
}

func (p portlessIPPolicy) addKeeps(addrs *addrSet, prefixes *prefixSet) {
	for _, allowed := range p.allow {
		for _, part := range diffPrefixAgainstSpans(allowed.prefix, p.denyV4, p.denyV6) {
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
func removedPrefixParts(ipPolicy *portlessIPPolicy, oldPfx netip.Prefix) []netip.Prefix {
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
	ipPolicy.ensureEffectiveAllows()
	return diffPrefixAgainstSpans(oldPfx, ipPolicy.effAllowV4, ipPolicy.effAllowV6)
}

// prefixDiff returns the maximal aligned prefixes of whole not covered by any
// keeper, in ascending numerical order. Sorting and sweeping closed integer
// ranges avoids the O(K^2 * W) fragmentation of subtracting keepers one by one.
func prefixDiff(whole netip.Prefix, keepers []netip.Prefix) []netip.Prefix {
	if !whole.IsValid() {
		return nil
	}
	whole = whole.Masked()
	if len(keepers) == 0 {
		return []netip.Prefix{whole}
	}
	if whole.Addr().Is4() {
		w := v4SpanFor(whole)
		var spans []v4Span
		for _, k := range keepers {
			if !k.IsValid() || !k.Addr().Is4() {
				continue
			}
			s := v4SpanFor(k)
			if s.hi < w.lo || s.lo > w.hi {
				continue
			}
			s.lo = max(s.lo, w.lo)
			s.hi = min(s.hi, w.hi)
			if s.lo == w.lo && s.hi == w.hi {
				return nil
			}
			spans = append(spans, s)
		}
		if len(spans) == 0 {
			return []netip.Prefix{whole}
		}
		slices.SortFunc(spans, func(a, b v4Span) int { return cmp.Compare(a.lo, b.lo) })
		return emitV4PrefixGaps(w, spans)
	}
	w := v6SpanFor(whole)
	var spans []v6Span
	for _, k := range keepers {
		if !k.IsValid() || k.Addr().Is4() {
			continue
		}
		s := v6SpanFor(k)
		if s.hi.cmp(w.lo) < 0 || s.lo.cmp(w.hi) > 0 {
			continue
		}
		if s.lo.cmp(w.lo) < 0 {
			s.lo = w.lo
		}
		if s.hi.cmp(w.hi) > 0 {
			s.hi = w.hi
		}
		if s.lo == w.lo && s.hi == w.hi {
			return nil
		}
		spans = append(spans, s)
	}
	if len(spans) == 0 {
		return []netip.Prefix{whole}
	}
	slices.SortFunc(spans, func(a, b v6Span) int { return a.lo.cmp(b.lo) })
	return emitV6PrefixGaps(w, spans)
}

func diffPrefixAgainstSpans(whole netip.Prefix, v4 []v4Span, v6 []v6Span) []netip.Prefix {
	if !whole.IsValid() {
		return nil
	}
	whole = whole.Masked()
	if whole.Addr().Is4() {
		w := v4SpanFor(whole)
		i := firstV4EndingAtOrAfter(v4, w.lo)
		if i == len(v4) || v4[i].lo > w.hi {
			return []netip.Prefix{whole}
		}
		if v4[i].lo <= w.lo && v4[i].hi >= w.hi {
			return nil
		}
		return emitV4PrefixGaps(w, v4[i:])
	}
	w := v6SpanFor(whole)
	i := firstV6EndingAtOrAfter(v6, w.lo)
	if i == len(v6) || v6[i].lo.cmp(w.hi) > 0 {
		return []netip.Prefix{whole}
	}
	if v6[i].lo.cmp(w.lo) <= 0 && v6[i].hi.cmp(w.hi) >= 0 {
		return nil
	}
	return emitV6PrefixGaps(w, v6[i:])
}

type v4Span struct {
	lo, hi uint32
}

func u32FromAddr(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

func v4SpanFor(p netip.Prefix) v4Span {
	p = p.Masked()
	lo := u32FromAddr(p.Addr())
	return v4Span{lo: lo, hi: lo | (^uint32(0) >> p.Bits())}
}

func mergeV4Spans(spans []v4Span) []v4Span {
	if len(spans) <= 1 {
		return spans
	}
	slices.SortFunc(spans, func(a, b v4Span) int { return cmp.Compare(a.lo, b.lo) })
	out := spans[:1]
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if last.hi == ^uint32(0) || s.lo <= last.hi+1 {
			last.hi = max(last.hi, s.hi)
		} else {
			out = append(out, s)
		}
	}
	return out
}

func firstV4EndingAtOrAfter(spans []v4Span, x uint32) int {
	i, _ := slices.BinarySearchFunc(spans, x, func(s v4Span, target uint32) int {
		return cmp.Compare(s.hi, target)
	})
	return i
}

func v4SpansContain(spans []v4Span, x uint32) bool {
	i := firstV4EndingAtOrAfter(spans, x)
	return i < len(spans) && spans[i].lo <= x
}

func subtractV4Spans(allows, denies []v4Span) []v4Span {
	if len(allows) == 0 || len(denies) == 0 {
		return allows
	}
	var out []v4Span
	j := firstV4EndingAtOrAfter(denies, allows[0].lo)
	for _, a := range allows {
		for j < len(denies) && denies[j].hi < a.lo {
			j++
		}
		cur := a.lo
		exhausted := false
		for j < len(denies) && denies[j].lo <= a.hi {
			if denies[j].lo > cur {
				out = append(out, v4Span{lo: cur, hi: denies[j].lo - 1})
			}
			if denies[j].hi >= a.hi {
				exhausted = true
				break
			}
			cur = denies[j].hi + 1
			j++
		}
		if !exhausted {
			out = append(out, v4Span{lo: cur, hi: a.hi})
		}
	}
	return out
}

func emitV4PrefixGaps(w v4Span, sorted []v4Span) []netip.Prefix {
	var out []netip.Prefix
	cur := w.lo
	for _, iv := range sorted {
		if iv.lo > w.hi {
			break
		}
		if iv.hi < cur {
			continue
		}
		if iv.lo > cur {
			out = appendV4RangePrefixes(out, cur, iv.lo-1)
		}
		if iv.hi >= w.hi {
			return out
		}
		cur = iv.hi + 1
	}
	return appendV4RangePrefixes(out, cur, w.hi)
}

func appendV4RangePrefixes(out []netip.Prefix, lo, hi uint32) []netip.Prefix {
	for {
		tz := bits.TrailingZeros32(lo)
		rem := hi - lo
		maxHost := 32
		if rem != ^uint32(0) {
			maxHost = bits.Len32(rem+1) - 1
		}
		prefixBits := 32 - min(tz, maxHost)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], lo)
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(b), prefixBits))
		blockEnd := lo | (^uint32(0) >> prefixBits)
		if blockEnd >= hi {
			return out
		}
		lo = blockEnd + 1
	}
}

type u128 struct {
	hi, lo uint64
}

type v6Span struct {
	lo, hi u128
}

func u128FromAddr(a netip.Addr) u128 {
	b := a.As16()
	return u128{
		hi: binary.BigEndian.Uint64(b[:8]),
		lo: binary.BigEndian.Uint64(b[8:]),
	}
}

func (u u128) addr() netip.Addr {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], u.hi)
	binary.BigEndian.PutUint64(b[8:], u.lo)
	return netip.AddrFrom16(b)
}

func (u u128) cmp(o u128) int {
	if c := cmp.Compare(u.hi, o.hi); c != 0 {
		return c
	}
	return cmp.Compare(u.lo, o.lo)
}

func (u u128) isMax() bool {
	return u.hi == ^uint64(0) && u.lo == ^uint64(0)
}

func (u u128) add1() u128 {
	lo, carry := bits.Add64(u.lo, 1, 0)
	return u128{hi: u.hi + carry, lo: lo}
}

func (u u128) sub1() u128 {
	lo, borrow := bits.Sub64(u.lo, 1, 0)
	return u128{hi: u.hi - borrow, lo: lo}
}

func (u u128) sub(o u128) u128 {
	lo, borrow := bits.Sub64(u.lo, o.lo, 0)
	return u128{hi: u.hi - o.hi - borrow, lo: lo}
}

func (u u128) trailingZeros() int {
	if u.lo != 0 {
		return bits.TrailingZeros64(u.lo)
	}
	return 64 + bits.TrailingZeros64(u.hi)
}

func (u u128) bitLen() int {
	if u.hi != 0 {
		return 64 + bits.Len64(u.hi)
	}
	return bits.Len64(u.lo)
}

func v6HostMask(prefixBits int) u128 {
	if prefixBits == 0 {
		return u128{hi: ^uint64(0), lo: ^uint64(0)}
	}
	if prefixBits < 64 {
		return u128{hi: ^uint64(0) >> prefixBits, lo: ^uint64(0)}
	}
	return u128{hi: 0, lo: ^uint64(0) >> (prefixBits - 64)}
}

func v6SpanFor(p netip.Prefix) v6Span {
	p = p.Masked()
	lo := u128FromAddr(p.Addr())
	m := v6HostMask(p.Bits())
	return v6Span{lo: lo, hi: u128{hi: lo.hi | m.hi, lo: lo.lo | m.lo}}
}

func mergeV6Spans(spans []v6Span) []v6Span {
	if len(spans) <= 1 {
		return spans
	}
	slices.SortFunc(spans, func(a, b v6Span) int { return a.lo.cmp(b.lo) })
	out := spans[:1]
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if last.hi.isMax() || s.lo.cmp(last.hi.add1()) <= 0 {
			if s.hi.cmp(last.hi) > 0 {
				last.hi = s.hi
			}
		} else {
			out = append(out, s)
		}
	}
	return out
}

func firstV6EndingAtOrAfter(spans []v6Span, x u128) int {
	i, _ := slices.BinarySearchFunc(spans, x, func(s v6Span, target u128) int {
		return s.hi.cmp(target)
	})
	return i
}

func v6SpansContain(spans []v6Span, x u128) bool {
	i := firstV6EndingAtOrAfter(spans, x)
	return i < len(spans) && spans[i].lo.cmp(x) <= 0
}

func subtractV6Spans(allows, denies []v6Span) []v6Span {
	if len(allows) == 0 || len(denies) == 0 {
		return allows
	}
	var out []v6Span
	j := firstV6EndingAtOrAfter(denies, allows[0].lo)
	for _, a := range allows {
		for j < len(denies) && denies[j].hi.cmp(a.lo) < 0 {
			j++
		}
		cur := a.lo
		exhausted := false
		for j < len(denies) && denies[j].lo.cmp(a.hi) <= 0 {
			if denies[j].lo.cmp(cur) > 0 {
				out = append(out, v6Span{lo: cur, hi: denies[j].lo.sub1()})
			}
			if denies[j].hi.cmp(a.hi) >= 0 {
				exhausted = true
				break
			}
			cur = denies[j].hi.add1()
			j++
		}
		if !exhausted {
			out = append(out, v6Span{lo: cur, hi: a.hi})
		}
	}
	return out
}

func emitV6PrefixGaps(w v6Span, sorted []v6Span) []netip.Prefix {
	var out []netip.Prefix
	cur := w.lo
	for _, iv := range sorted {
		if iv.lo.cmp(w.hi) > 0 {
			break
		}
		if iv.hi.cmp(cur) < 0 {
			continue
		}
		if iv.lo.cmp(cur) > 0 {
			out = appendV6RangePrefixes(out, cur, iv.lo.sub1())
		}
		if iv.hi.cmp(w.hi) >= 0 {
			return out
		}
		cur = iv.hi.add1()
	}
	return appendV6RangePrefixes(out, cur, w.hi)
}

func appendV6RangePrefixes(out []netip.Prefix, lo, hi u128) []netip.Prefix {
	for {
		tz := lo.trailingZeros()
		rem := hi.sub(lo)
		maxHost := 128
		if !rem.isMax() {
			maxHost = rem.add1().bitLen() - 1
		}
		prefixBits := 128 - min(tz, maxHost)
		out = append(out, netip.PrefixFrom(lo.addr(), prefixBits))
		m := v6HostMask(prefixBits)
		blockEnd := u128{hi: lo.hi | m.hi, lo: lo.lo | m.lo}
		if blockEnd.cmp(hi) >= 0 {
			return out
		}
		lo = blockEnd.add1()
	}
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
				// Sample both each overlapping rule's interior endpoints and the
				// adjacent addresses outside it so gaps between non-contiguous
				// retained subnets are always probed.
				if first := t.Addr(); pfx.Contains(first) {
					samples = append(samples, first)
					if prev := first.Prev(); pfx.Contains(prev) {
						samples = append(samples, prev)
					}
				}
				if last := lastAddr(t); pfx.Contains(last) {
					samples = append(samples, last)
					if next := last.Next(); pfx.Contains(next) {
						samples = append(samples, next)
					}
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
