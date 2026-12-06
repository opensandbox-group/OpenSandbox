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

package dnsproxy

import (
	"net/netip"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/nftables"
)

// Bounds mirror the nft manager's dynamic-set bookkeeping
// (nftables.maxResolvedDomains / maxDomainAddresses) so the two lease sources
// degrade alike; TTLs are clamped with the same nftables.ClampTTL. When a
// bound is hit the cache drops the LEAST useful record it can find (expired
// first, then the soonest-expiring) — a dropped record can only turn an allow
// into a deny (fail closed), never the reverse.
const (
	recentAnswersMaxDomains      = 128
	recentAnswersMaxAddrsPerName = 64
)

// recentAnswers is a minimal in-process record of the A/AAAA addresses the
// proxy actually answered per domain, with per-address TTL expiry. It exists
// for enforcement modes without an nft manager (mode="dns"): the mesh-compat
// policy verdict endpoint binds domain-rule allows to it, so a dial to an
// arbitrary IP wearing an allowed SNI/Host stays denied unless this proxy
// really handed that address out for that name. Lookups on names or addresses
// it never answered fail closed.
type recentAnswers struct {
	mu      sync.Mutex
	entries map[string]map[netip.Addr]time.Time // normalized domain -> addr -> expiry
	now     func() time.Time                    // injectable for tests
}

func newRecentAnswers() *recentAnswers {
	return &recentAnswers{
		entries: make(map[string]map[netip.Addr]time.Time),
		now:     time.Now,
	}
}

// record stores the answered addresses for domain (already normalized by
// serveDNS) with ClampTTL expiries, keeping the longer deadline on repeats.
func (c *recentAnswers) record(domain string, ips []nftables.ResolvedIP) {
	if c == nil || domain == "" || len(ips) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	addrs := c.entries[domain]
	if addrs == nil {
		if len(c.entries) >= recentAnswersMaxDomains {
			c.evictDomainLocked(now)
		}
		addrs = make(map[netip.Addr]time.Time, min(len(ips), recentAnswersMaxAddrsPerName))
		c.entries[domain] = addrs
	}
	for _, ip := range ips {
		addr := ip.Addr.Unmap()
		if !addr.IsValid() {
			continue
		}
		expiry := now.Add(nftables.ClampTTL(ip.TTL))
		if current, ok := addrs[addr]; ok {
			if expiry.After(current) {
				addrs[addr] = expiry
			}
			continue
		}
		if len(addrs) >= recentAnswersMaxAddrsPerName {
			evictSoonestLocked(addrs)
		}
		addrs[addr] = expiry
	}
}

// active reports whether addr currently holds an unexpired answer record for
// domain. Signature matches nftables.Manager.DomainLeaseActive.
func (c *recentAnswers) active(domain string, addr netip.Addr) bool {
	if c == nil {
		return false
	}
	domain = normalizeDNSHost(domain)
	if domain == "" || !addr.IsValid() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	expiry, ok := c.entries[domain][addr.Unmap()]
	return ok && expiry.After(c.now())
}

// evictDomainLocked frees one domain slot: a fully expired domain if any,
// otherwise the domain whose latest answer expires soonest.
func (c *recentAnswers) evictDomainLocked(now time.Time) {
	victim := ""
	victimLatest := time.Time{}
	for domain, addrs := range c.entries {
		latest := time.Time{}
		for _, expiry := range addrs {
			if expiry.After(latest) {
				latest = expiry
			}
		}
		if !latest.After(now) {
			victim = domain // fully expired: drop immediately
			break
		}
		if victim == "" || latest.Before(victimLatest) {
			victim, victimLatest = domain, latest
		}
	}
	delete(c.entries, victim)
}

// evictSoonestLocked removes the soonest-expiring address from addrs.
func evictSoonestLocked(addrs map[netip.Addr]time.Time) {
	var victim netip.Addr
	victimExpiry := time.Time{}
	for addr, expiry := range addrs {
		if !victim.IsValid() || expiry.Before(victimExpiry) {
			victim, victimExpiry = addr, expiry
		}
	}
	delete(addrs, victim)
}
