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
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	"github.com/alibaba/opensandbox/internal/safego"
)

const (
	maxResolvedDomains    = 128
	maxDomainAddresses    = 64
	domainRefreshWorkers  = 4
	domainRefreshInterval = 30 * time.Second
	domainLookupTimeout   = 5 * time.Second
	domainRefreshBudget   = 20 * time.Second
	// domainRefreshLead is how far ahead of lease expiry a domain becomes
	// due for revalidation: two ticks absorb the jittered interval (up to
	// 1.5x) plus lookup latency while still leaving a spare tick before the
	// lease actually lapses. Domains with longer-lived leases are not
	// queried at all, which keeps revalidation volume proportional to the
	// number of leases about to expire instead of the number of tracked
	// domains (issue #1805).
	domainRefreshLead = 2 * domainRefreshInterval
	// domainBackoffMax caps the exponential retry delay for a domain whose
	// revalidation keeps failing; domainBackoffMaxStep bounds the shift so
	// the delay calculation cannot overflow.
	domainBackoffMax     = 10 * time.Minute
	domainBackoffMaxStep = 5
)

type resolvedDomain struct {
	addresses   map[netip.Addr]domainLease
	lastAttempt time.Time
	failures    int
	retryAt     time.Time
}

// A source lease is independent of the effective kernel deadline for a shared
// IP. An unconfirmed address still holds capacity, but cannot be DNS-renewed.
type domainLease struct {
	dnsUntil  time.Time
	tcpUntil  time.Time
	renewable bool
}

func (l domainLease) deadline() time.Time {
	if l.tcpUntil.After(l.dnsUntil) {
		return l.tcpUntil
	}
	return l.dnsUntil
}

func (e *resolvedDomain) nextExpiry() (earliest time.Time, renewable bool) {
	for _, lease := range e.addresses {
		if lease.renewable {
			expiry := lease.deadline()
			if !renewable || expiry.Before(earliest) {
				earliest = expiry
			}
			renewable = true
		}
	}
	return earliest, renewable
}

type grantReq struct {
	ctx         context.Context
	trackDomain bool
	domain      string
	deadlines   map[netip.Addr]time.Time
	epoch       uint64
	done        chan struct{}
	err         error
	completed   bool
	canceled    bool
}

func (m *Manager) AddResolvedDomain(ctx context.Context, domain string, ips []ResolvedIP) error {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	m.mu.Lock()
	if m.quiesced.Load() {
		m.mu.Unlock()
		return ErrQuiesced
	}
	if m.staticStateUncertain {
		m.mu.Unlock()
		return errStaticStateUncertain
	}
	if m.domainPolicy == nil {
		m.mu.Unlock()
		return fmt.Errorf("no nftables policy applied; dropping resolved domain %q", domain)
	}
	if domain == "" || m.domainPolicy.Evaluate(domain) != policy.ActionAllow {
		m.mu.Unlock()
		return fmt.Errorf("resolved domain %q is no longer allowed", domain)
	}
	if len(ips) == 0 {
		m.mu.Unlock()
		return nil
	}
	if m.domainPolicy.DefaultAction == policy.ActionAllow {
		return m.submitResolvedIPsLocked(ctx, domain, ips)
	}
	return m.submitResolvedDomainLocked(ctx, domain, ips)
}

func (m *Manager) submitResolvedIPsLocked(ctx context.Context, domain string, ips []ResolvedIP) error {
	if len(ips) == 0 {
		m.mu.Unlock()
		return nil
	}
	now := m.tracker.now()
	deadlines := answerDeadlines(ips, now, len(ips))
	if len(deadlines) == 0 {
		m.mu.Unlock()
		return nil
	}
	if m.deadlinesCoveredLocked(deadlines) {
		direct := domain == "" && m.domainPolicy != nil && m.domainPolicy.DefaultAction == policy.ActionDeny
		m.recordDynamicDeadlinesLocked(deadlines, direct)
		m.mu.Unlock()
		return nil
	}
	return m.enqueueGrantLocked(ctx, false, domain, deadlines)
}

func (m *Manager) submitResolvedDomainLocked(ctx context.Context, domain string, ips []ResolvedIP) error {
	now := m.tracker.now()
	deadlines := answerDeadlines(ips, now, maxDomainAddresses)
	if len(deadlines) == 0 {
		m.mu.Unlock()
		return nil
	}
	if len(deadlines) > maxDomainAddresses {
		m.mu.Unlock()
		return fmt.Errorf("too many DNS addresses to track for %q (limit %d)", domain, maxDomainAddresses)
	}
	if err := m.checkDomainCapacityLocked(domain, deadlines, now); err != nil {
		m.mu.Unlock()
		return err
	}
	if m.canCommitCoveredDomainImmediatelyLocked(domain, now) && m.deadlinesCoveredLocked(deadlines) {
		m.commitDomainObservationLocked(domain, deadlines, now, nil)
		m.recordDynamicDeadlinesLocked(deadlines, false)
		m.mu.Unlock()
		return nil
	}
	return m.enqueueGrantLocked(ctx, true, domain, deadlines)
}

func (m *Manager) entryHoldsDomainCapacityLocked(tracked *resolvedDomain, now time.Time) bool {
	if tracked == nil {
		return false
	}
	for address, lease := range tracked.addresses {
		if m.holdsDomainCapacity(address, lease, now) {
			return true
		}
	}
	return false
}

func (m *Manager) canCommitCoveredDomainImmediatelyLocked(domain string, now time.Time) bool {
	if len(m.activeGrants) == 0 && len(m.pendingGrants) == 0 {
		return true
	}
	previous := m.domains[domain]
	return previous != nil && m.entryHoldsDomainCapacityLocked(previous, now)
}

// checkDomainCapacityLocked validates per-domain address and global domain
// tracking budgets across both committed entries and in-flight grant requests.
func (m *Manager) checkDomainCapacityLocked(domain string, deadlines map[netip.Addr]time.Time, now time.Time) error {
	addrCount := len(deadlines)
	previous := m.domains[domain]
	if previous != nil {
		for addr, lease := range previous.addresses {
			if _, inFresh := deadlines[addr]; !inFresh && m.holdsDomainCapacity(addr, lease, now) {
				addrCount++
				if addrCount > maxDomainAddresses {
					return fmt.Errorf("no expired DNS address slot for %q (limit %d)", domain, maxDomainAddresses)
				}
			}
		}
	}
	var inflightSeen map[netip.Addr]struct{}
	// Canceled active grants may still commit kernel permits; keep their slots.
	checkInflightAddrs := func(reqs []*grantReq, active bool) error {
		for _, r := range reqs {
			if (r.canceled && !active) || !r.trackDomain || r.domain != domain {
				continue
			}
			for addr := range r.deadlines {
				if _, inFresh := deadlines[addr]; inFresh {
					continue
				}
				if previous != nil {
					if lease, exists := previous.addresses[addr]; exists && m.holdsDomainCapacity(addr, lease, now) {
						continue
					}
				}
				if _, seen := inflightSeen[addr]; seen {
					continue
				}
				if inflightSeen == nil {
					inflightSeen = make(map[netip.Addr]struct{})
				}
				inflightSeen[addr] = struct{}{}
				addrCount++
				if addrCount > maxDomainAddresses {
					return fmt.Errorf("no expired DNS address slot for %q (limit %d)", domain, maxDomainAddresses)
				}
			}
		}
		return nil
	}
	if err := checkInflightAddrs(m.activeGrants, true); err != nil {
		return err
	}
	if err := checkInflightAddrs(m.pendingGrants, false); err != nil {
		return err
	}

	if previous != nil {
		return nil
	}
	var inflightDomains map[string]struct{}
	collectDomains := func(reqs []*grantReq, active bool) {
		for _, r := range reqs {
			if (r.canceled && !active) || !r.trackDomain {
				continue
			}
			if inflightDomains == nil {
				inflightDomains = make(map[string]struct{})
			}
			inflightDomains[r.domain] = struct{}{}
		}
	}
	collectDomains(m.activeGrants, true)
	collectDomains(m.pendingGrants, false)
	if _, alreadyReserved := inflightDomains[domain]; alreadyReserved {
		return nil
	}
	if len(m.domains)+len(inflightDomains) < maxResolvedDomains {
		return nil
	}
	liveExisting := 0
	for candidate, tracked := range m.domains {
		if _, reserved := inflightDomains[candidate]; reserved || m.entryHoldsDomainCapacityLocked(tracked, now) {
			liveExisting++
		}
	}
	inflightNew := 0
	for d := range inflightDomains {
		if m.domains[d] == nil {
			inflightNew++
		}
	}
	if liveExisting+inflightNew+1 > maxResolvedDomains {
		return fmt.Errorf("no expired DNS domain slot for %q (limit %d)", domain, maxResolvedDomains)
	}
	return nil
}

func (m *Manager) commitDomainObservationLocked(domain string, deadlines map[netip.Addr]time.Time, now time.Time, protected map[string]struct{}) {
	entry := &resolvedDomain{addresses: make(map[netip.Addr]domainLease, len(deadlines))}
	for addr, expiry := range deadlines {
		entry.addresses[addr] = domainLease{dnsUntil: expiry, renewable: true}
	}
	if previous := m.domains[domain]; previous != nil {
		entry.lastAttempt = previous.lastAttempt
		// Prefer live observations; use any remaining slots for expired
		// addresses still eligible for a background lookup.
		for address, lease := range previous.addresses {
			if fresh, observed := entry.addresses[address]; observed {
				if fresh.dnsUntil.After(lease.dnsUntil) {
					lease.dnsUntil = fresh.dnsUntil
				}
				lease.renewable = true
				entry.addresses[address] = lease
			} else if len(entry.addresses) < maxDomainAddresses && m.holdsDomainCapacity(address, lease, now) {
				entry.addresses[address] = lease
			}
		}
		for address, lease := range previous.addresses {
			if len(entry.addresses) == maxDomainAddresses {
				break
			}
			if _, exists := entry.addresses[address]; !exists && lease.renewable {
				entry.addresses[address] = lease
			}
		}
	} else if len(m.domains) >= maxResolvedDomains {
		evicted := false
		for candidate, tracked := range m.domains {
			if _, keep := protected[candidate]; keep {
				continue
			}
			if !m.entryHoldsDomainCapacityLocked(tracked, now) {
				delete(m.domains, candidate)
				evicted = true
				break
			}
		}
		if !evicted {
			return
		}
	}
	m.domains[domain] = entry
}

func (m *Manager) recordDynamicDeadlinesLocked(deadlines map[netip.Addr]time.Time, markDirect bool) {
	if markDirect && len(deadlines) != 0 {
		if m.tracker.directIPs == nil {
			m.tracker.directIPs = make(map[netip.Addr]struct{})
		}
	}
	for addr, expiry := range deadlines {
		if previous := m.tracker.dynamicIPs[addr]; previous.After(expiry) {
			expiry = previous
		}
		m.tracker.dynamicIPs[addr] = expiry
		if markDirect {
			m.tracker.directIPs[addr] = struct{}{}
		}
	}
}

func (m *Manager) deadlinesCoveredLocked(deadlines map[netip.Addr]time.Time) bool {
	if len(m.committedExpiry) == 0 {
		return false
	}
	for addr, expiry := range deadlines {
		if previous := m.tracker.dynamicIPs[addr]; previous.After(expiry) {
			expiry = previous
		}
		committed, ok := m.committedExpiry[addr]
		if !ok || expiry.After(committed) {
			return false
		}
	}
	return true
}

func (m *Manager) setCommittedExpiryLocked(addr netip.Addr, expiry time.Time) {
	if m.committedExpiry == nil {
		m.committedExpiry = make(map[netip.Addr]time.Time)
	} else if _, exists := m.committedExpiry[addr]; !exists && len(m.committedExpiry) >= max(256, m.committedPruneAt) {
		now := m.tracker.now()
		for k, exp := range m.committedExpiry {
			if !exp.After(now) {
				delete(m.committedExpiry, k)
			}
		}
		// Next sweep only after the map doubles, keeping inserts amortized O(1).
		m.committedPruneAt = max(256, len(m.committedExpiry)*2)
	}
	if expiry.After(m.committedExpiry[addr]) {
		m.committedExpiry[addr] = expiry
	}
}

func (m *Manager) enqueueGrantLocked(ctx context.Context, trackDomain bool, domain string, deadlines map[netip.Addr]time.Time) error {
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	req := &grantReq{
		ctx:         ctx,
		trackDomain: trackDomain,
		domain:      domain,
		deadlines:   deadlines,
		epoch:       m.policyEpoch,
		done:        make(chan struct{}),
	}
	m.pendingGrants = append(m.pendingGrants, req)
	if !m.grantRunning && m.exclusiveWaiters == 0 {
		m.startGrantWorkerLocked()
	}
	m.mu.Unlock()

	select {
	case <-req.done:
		return req.err
	case <-ctx.Done():
		return m.cancelGrantReq(req, ctx.Err())
	}
}

func (m *Manager) cancelGrantReq(req *grantReq, err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.completed {
		return req.err
	}
	req.canceled = true
	req.completed = true
	req.err = err
	close(req.done)
	return err
}

func (m *Manager) completeGrantReqLocked(req *grantReq, err error) {
	if req.completed {
		return
	}
	req.completed = true
	req.err = err
	close(req.done)
}

func (m *Manager) failPendingGrantsLocked(err error) {
	for _, req := range m.pendingGrants {
		m.completeGrantReqLocked(req, err)
	}
	m.pendingGrants = nil
}

// waitGrantDrainLocked waits for an active dynamic grant batch to finish its
// nft execution. Caller holds m.mu; returns with m.mu held.
func (m *Manager) waitGrantDrainLocked() {
	for m.grantRunning {
		done := m.grantDone
		m.mu.Unlock()
		<-done
		m.mu.Lock()
	}
}

// waitExclusiveLocked gives control operations (ApplyStatic, RemoveEnforcement,
// refreshes) priority over queued dynamic grant batches and waits for any
// running dynamic batch to finish before mutating the kernel ruleset.
func (m *Manager) waitExclusiveLocked() {
	if !m.grantRunning {
		return
	}
	m.exclusiveWaiters++
	m.waitGrantDrainLocked()
	m.exclusiveWaiters--
}

func (m *Manager) kickPendingGrantsLocked() {
	if m.quiesced.Load() {
		m.failPendingGrantsLocked(ErrQuiesced)
		return
	}
	if m.staticStateUncertain {
		m.failPendingGrantsLocked(errStaticStateUncertain)
		return
	}
	if len(m.pendingGrants) > 0 && !m.grantRunning && m.exclusiveWaiters == 0 {
		m.startGrantWorkerLocked()
	}
}

func (m *Manager) startGrantWorkerLocked() {
	m.grantRunning = true
	done := make(chan struct{})
	m.grantDone = done
	safego.Go(func() {
		m.runGrantWorker(done)
	})
}

func (m *Manager) revalidateGrantReqLocked(req *grantReq) error {
	if req.domain != "" {
		if m.domainPolicy == nil {
			return fmt.Errorf("no nftables policy applied; dropping resolved domain %q", req.domain)
		}
		if m.domainPolicy.Evaluate(req.domain) != policy.ActionAllow {
			return fmt.Errorf("resolved domain %q is no longer allowed", req.domain)
		}
		if m.domainPolicy.DefaultAction == policy.ActionAllow {
			req.trackDomain = false
		} else {
			if len(req.deadlines) > maxDomainAddresses {
				return fmt.Errorf("too many DNS addresses to track for %q (limit %d)", req.domain, maxDomainAddresses)
			}
			req.trackDomain = true
		}
	}
	req.epoch = m.policyEpoch
	return nil
}

func (m *Manager) checkBatchDomainAddrsLocked(domain string, deadlines map[netip.Addr]time.Time, now time.Time, batchAddrs map[netip.Addr]struct{}) error {
	addrCount := len(deadlines)
	previous := m.domains[domain]
	if previous != nil {
		for addr, lease := range previous.addresses {
			if _, inFresh := deadlines[addr]; !inFresh && m.holdsDomainCapacity(addr, lease, now) {
				addrCount++
				if addrCount > maxDomainAddresses {
					return fmt.Errorf("no expired DNS address slot for %q (limit %d)", domain, maxDomainAddresses)
				}
			}
		}
	}
	for addr := range batchAddrs {
		if _, inFresh := deadlines[addr]; inFresh {
			continue
		}
		if previous != nil {
			if lease, exists := previous.addresses[addr]; exists && m.holdsDomainCapacity(addr, lease, now) {
				continue
			}
		}
		addrCount++
		if addrCount > maxDomainAddresses {
			return fmt.Errorf("no expired DNS address slot for %q (limit %d)", domain, maxDomainAddresses)
		}
	}
	return nil
}

func (m *Manager) planGrantBatchLocked(batch []*grantReq, now time.Time) []*grantReq {
	candidates := make([]*grantReq, 0, len(batch))
	for _, req := range batch {
		if req.canceled {
			continue
		}
		if err := req.ctx.Err(); err != nil {
			m.completeGrantReqLocked(req, err)
			continue
		}
		if req.epoch != m.policyEpoch {
			if err := m.revalidateGrantReqLocked(req); err != nil {
				m.completeGrantReqLocked(req, err)
				continue
			}
		}
		candidates = append(candidates, req)
	}
	if len(candidates) == 0 {
		return nil
	}

	// Validate per-domain address budgets for already-tracked domains first so
	// existing domains refreshed in this batch retain their slots instead of
	// being counted as evictable for newly admitted domains.
	var seenAddrsByDomain map[string]map[netip.Addr]struct{}
	var refreshedExisting map[string]struct{}
	recordBatchAddrs := func(domain string, deadlines map[netip.Addr]time.Time) {
		if seenAddrsByDomain == nil {
			seenAddrsByDomain = make(map[string]map[netip.Addr]struct{})
		}
		set := seenAddrsByDomain[domain]
		if set == nil {
			set = make(map[netip.Addr]struct{}, len(deadlines))
			seenAddrsByDomain[domain] = set
		}
		for addr := range deadlines {
			set[addr] = struct{}{}
		}
	}

	existingRejected := make([]bool, len(candidates))
	hasNewDomain := false
	for i, req := range candidates {
		if !req.trackDomain {
			continue
		}
		if m.domains[req.domain] == nil {
			hasNewDomain = true
			continue
		}
		if err := m.checkBatchDomainAddrsLocked(req.domain, req.deadlines, now, seenAddrsByDomain[req.domain]); err != nil {
			m.completeGrantReqLocked(req, err)
			existingRejected[i] = true
			continue
		}
		recordBatchAddrs(req.domain, req.deadlines)
		if refreshedExisting == nil {
			refreshedExisting = make(map[string]struct{})
		}
		refreshedExisting[req.domain] = struct{}{}
	}

	availableNewSlots := maxResolvedDomains
	if hasNewDomain {
		pinnedExisting := 0
		for candidate, tracked := range m.domains {
			if _, refreshed := refreshedExisting[candidate]; refreshed || m.entryHoldsDomainCapacityLocked(tracked, now) {
				pinnedExisting++
			}
		}
		availableNewSlots = maxResolvedDomains - pinnedExisting
	}

	var admittedNewDomains map[string]struct{}
	admitted := make([]*grantReq, 0, len(candidates))
	for i, req := range candidates {
		if existingRejected[i] {
			continue
		}
		if req.trackDomain && m.domains[req.domain] == nil {
			if _, alreadyAdmitted := admittedNewDomains[req.domain]; !alreadyAdmitted && len(admittedNewDomains) >= availableNewSlots {
				m.completeGrantReqLocked(req, fmt.Errorf("no expired DNS domain slot for %q (limit %d)", req.domain, maxResolvedDomains))
				continue
			}
			if err := m.checkBatchDomainAddrsLocked(req.domain, req.deadlines, now, seenAddrsByDomain[req.domain]); err != nil {
				m.completeGrantReqLocked(req, err)
				continue
			}
			if admittedNewDomains == nil {
				admittedNewDomains = make(map[string]struct{})
			}
			admittedNewDomains[req.domain] = struct{}{}
			recordBatchAddrs(req.domain, req.deadlines)
		}
		admitted = append(admitted, req)
	}
	return admitted
}

func (m *Manager) runGrantWorker(done chan struct{}) {
	finishedCleanly := false
	defer func() {
		if finishedCleanly {
			return
		}
		m.mu.Lock()
		err := errors.New("nftables dynamic grant worker aborted")
		for _, r := range m.activeGrants {
			m.completeGrantReqLocked(r, err)
		}
		m.activeGrants = nil
		m.failPendingGrantsLocked(err)
		m.grantRunning = false
		m.grantDone = nil
		close(done)
		m.mu.Unlock()
	}()

	for {
		m.mu.Lock()
		if m.exclusiveWaiters > 0 || len(m.pendingGrants) == 0 {
			m.grantRunning = false
			m.grantDone = nil
			close(done)
			finishedCleanly = true
			m.mu.Unlock()
			return
		}
		if m.quiesced.Load() {
			m.failPendingGrantsLocked(ErrQuiesced)
			m.grantRunning = false
			m.grantDone = nil
			close(done)
			finishedCleanly = true
			m.mu.Unlock()
			return
		}
		if m.staticStateUncertain {
			m.failPendingGrantsLocked(errStaticStateUncertain)
			m.grantRunning = false
			m.grantDone = nil
			close(done)
			finishedCleanly = true
			m.mu.Unlock()
			return
		}

		batch := m.pendingGrants
		m.pendingGrants = nil
		now := m.tracker.now()

		admitted := m.planGrantBatchLocked(batch, now)
		if len(admitted) == 0 {
			m.mu.Unlock()
			continue
		}

		buildAt := m.tracker.now()
		// Judge staleness per request from its own deadlines: an uncovered address
		// that is already expired at buildAt can never be installed, so fail the
		// request instead of completing it with nil.
		kept := admitted[:0:0]
		var batchUpdates map[netip.Addr]time.Time
		for _, req := range admitted {
			stale := false
			updates := make(map[netip.Addr]time.Time, len(req.deadlines))
			for addr, expiry := range req.deadlines {
				if previous := m.tracker.dynamicIPs[addr]; previous.After(expiry) {
					expiry = previous
				}
				if committed, ok := m.committedExpiry[addr]; ok && !expiry.After(committed) {
					continue
				}
				if !req.canceled && !expiry.After(buildAt) {
					stale = true
					break
				}
				updates[addr] = expiry
			}
			if stale {
				m.completeGrantReqLocked(req, errStaleGrant)
				continue
			}
			kept = append(kept, req)
			if batchUpdates == nil {
				batchUpdates = make(map[netip.Addr]time.Time, len(updates))
			}
			for addr, expiry := range updates {
				if expiry.After(batchUpdates[addr]) {
					batchUpdates[addr] = expiry
				}
			}
		}
		admitted = kept
		script, confirmed := buildGrantBatchScript(batchUpdates, buildAt)
		if len(admitted) == 0 {
			m.mu.Unlock()
			continue
		}
		if script == "" {
			m.commitGrantBatchLocked(admitted, nil, time.Time{})
			m.mu.Unlock()
			continue
		}

		m.activeGrants = admitted
		runFn := m.run
		batchCtx, cleanupCtx := buildGrantBatchContext(admitted)
		m.mu.Unlock()

		log.Debugf("nftables: adding %d resolved IP(s) to dynamic allow sets with script statement %s", len(confirmed), script)
		_, runErr := runFn(batchCtx, script)
		cleanupCtx()

		m.mu.Lock()
		m.activeGrants = nil
		if runErr != nil {
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpDynamicAdd)
			if ApplyEffectOf(runErr) != ApplyUnchanged {
				for addr := range confirmed {
					delete(m.committedExpiry, addr)
				}
			}
			for _, req := range admitted {
				if !req.canceled {
					m.completeGrantReqLocked(req, runErr)
				}
			}
			m.mu.Unlock()
			continue
		}

		telemetry.RecordNftablesUpdate()
		m.commitGrantBatchLocked(admitted, confirmed, buildAt)
		m.mu.Unlock()
	}
}

var errStaleGrant = errors.New("nftables dynamic grant expired before it could be installed")

func (m *Manager) commitGrantBatchLocked(admitted []*grantReq, confirmed map[netip.Addr]time.Time, buildAt time.Time) {
	commitNow := m.tracker.now()
	directForPlain := m.domainPolicy != nil && m.domainPolicy.DefaultAction == policy.ActionDeny
	var batchDomains map[string]struct{}
	for _, req := range admitted {
		if !req.canceled && req.trackDomain {
			if batchDomains == nil {
				batchDomains = make(map[string]struct{}, len(admitted))
			}
			batchDomains[req.domain] = struct{}{}
		}
	}
	for _, req := range admitted {
		if req.canceled {
			m.recordCanceledPermitsLocked(req, confirmed, commitNow)
			continue
		}
		if req.trackDomain {
			m.commitDomainObservationLocked(req.domain, req.deadlines, commitNow, batchDomains)
			m.recordDynamicDeadlinesLocked(req.deadlines, false)
		} else {
			m.recordDynamicDeadlinesLocked(req.deadlines, req.domain == "" && directForPlain)
		}
		if len(confirmed) != 0 {
			for addr := range req.deadlines {
				cExp, ok := confirmed[addr]
				if !ok {
					continue
				}
				eff := m.tracker.dynamicIPs[addr]
				if eff.After(buildAt) {
					sec := int((eff.Sub(buildAt) + time.Second - time.Nanosecond) / time.Second)
					if reqConfirmed := buildAt.Add(time.Duration(sec) * time.Second); reqConfirmed.Before(cExp) {
						cExp = reqConfirmed
					}
				}
				m.setCommittedExpiryLocked(addr, cExp)
			}
		}
		m.completeGrantReqLocked(req, nil)
	}
}

// recordCanceledPermitsLocked tracks addresses a canceled co-waiter's batch
// installed in the kernel as non-renewable leases, so revocation teardown sees
// them without feeding unacknowledged entries to background renewal.
func (m *Manager) recordCanceledPermitsLocked(req *grantReq, confirmed map[netip.Addr]time.Time, now time.Time) {
	if !req.trackDomain {
		return
	}
	var entry *resolvedDomain
	for addr, expiry := range req.deadlines {
		if _, ok := confirmed[addr]; !ok {
			continue
		}
		if entry == nil {
			if entry = m.domains[req.domain]; entry == nil {
				if len(m.domains) >= maxResolvedDomains && !m.evictExpiredDomainLocked(now) {
					return
				}
				entry = &resolvedDomain{addresses: make(map[netip.Addr]domainLease)}
				m.domains[req.domain] = entry
			}
		}
		if lease, exists := entry.addresses[addr]; exists {
			if expiry.After(lease.dnsUntil) {
				lease.dnsUntil = expiry
				entry.addresses[addr] = lease
			}
		} else {
			if len(entry.addresses) >= maxDomainAddresses {
				for a, l := range entry.addresses {
					if !m.holdsDomainCapacity(a, l, now) {
						delete(entry.addresses, a)
						break
					}
				}
			}
			if len(entry.addresses) < maxDomainAddresses {
				entry.addresses[addr] = domainLease{dnsUntil: expiry}
			}
		}
	}
}

func (m *Manager) evictExpiredDomainLocked(now time.Time) bool {
	for name, tracked := range m.domains {
		if !m.entryHoldsDomainCapacityLocked(tracked, now) {
			delete(m.domains, name)
			return true
		}
	}
	return false
}

func buildGrantBatchScript(deadlines map[netip.Addr]time.Time, buildAt time.Time) (string, map[netip.Addr]time.Time) {
	var b strings.Builder
	confirmed := make(map[netip.Addr]time.Time, len(deadlines))
	for addr, expiry := range deadlines {
		rem := expiry.Sub(buildAt)
		if rem <= 0 {
			continue
		}
		// nft uses whole seconds; round up rather than shorten the deadline.
		ttlArg := rem + time.Second - time.Nanosecond
		sec := int(ttlArg / time.Second)
		if sec <= 0 {
			continue
		}
		WriteTimedElement(&b, tableName, resolvedIPSet(addr), addr, ttlArg)
		confirmed[addr] = buildAt.Add(time.Duration(sec) * time.Second)
	}
	return b.String(), confirmed
}

func buildGrantBatchContext(admitted []*grantReq) (context.Context, func()) {
	if len(admitted) == 1 {
		return admitted[0].ctx, func() {}
	}
	for _, r := range admitted {
		if r.ctx.Done() == nil {
			return context.Background(), func() {}
		}
	}
	batchCtx, cancel := context.WithCancel(context.Background())
	var remaining atomic.Int32
	remaining.Store(int32(len(admitted)))
	stops := make([]func() bool, len(admitted))
	for i, r := range admitted {
		stops[i] = context.AfterFunc(r.ctx, func() {
			if remaining.Add(-1) == 0 {
				cancel()
			}
		})
	}
	return batchCtx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

// holdsDomainCapacity is called with m.mu held. Activity may extend this
// source's live lease or continue a grace period credited by the last active
// poll, but cannot revive an unrelated expired owner of the shared IP.
func (m *Manager) holdsDomainCapacity(addr netip.Addr, lease domainLease, now time.Time) bool {
	return lease.deadline().After(now) || m.tracker.previouslyCredited(addr, lease.tcpUntil)
}

func (m *Manager) StartDomainRefresh(ctx context.Context, lookup func(context.Context, string) ([]ResolvedIP, error)) {
	if m.isQuiesced() {
		return
	}
	safego.Go(func() {
		timer := time.NewTimer(jitteredRefreshDelay())
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if m.isQuiesced() {
				return
			}
			// Arm the next deadline before the batch: a batch that consumes
			// part of its budget then delays the following tick by only the
			// remaining jitter, keeping the worst tick-to-tick gap at
			// max(jitter, batch budget) rather than their sum.
			timer.Reset(jitteredRefreshDelay())
			m.refreshDomains(ctx, lookup)
		}
	})
}

// jitteredRefreshDelay returns a uniform [interval/2, 3*interval/2) delay
// (mean interval). Per-tick jitter keeps batch-started sidecars from pulsing
// the shared resolver in phase (issue #1805).
func jitteredRefreshDelay() time.Duration {
	return domainRefreshInterval/2 + time.Duration(rand.Int64N(int64(domainRefreshInterval)))
}

func (m *Manager) refreshDomains(ctx context.Context, lookup func(context.Context, string) ([]ResolvedIP, error)) {
	type candidate struct {
		domain      string
		entry       *resolvedDomain
		lastAttempt time.Time
	}
	m.mu.Lock()
	if m.quiesced.Load() || m.staticStateUncertain {
		m.mu.Unlock()
		return
	}
	now := m.tracker.now()
	due := now.Add(domainRefreshLead)
	candidates := make([]candidate, 0, len(m.domains))
	for domain, entry := range m.domains {
		// Only query domains whose earliest observed-address lease expires
		// within the lead window (or has already lapsed), unless a previous
		// failure put the domain on backoff.
		if now.Before(entry.retryAt) {
			continue
		}
		expiry, renewable := entry.nextExpiry()
		if !renewable || expiry.After(due) {
			continue
		}
		candidates = append(candidates, candidate{domain, entry, entry.lastAttempt})
	}
	m.mu.Unlock()
	sort.Slice(candidates, func(left, right int) bool {
		return candidates[left].lastAttempt.Before(candidates[right].lastAttempt)
	})
	jobs := make(chan candidate, len(candidates))
	for _, item := range candidates {
		jobs <- item
	}
	close(jobs)
	batchCtx, cancel := context.WithTimeout(ctx, domainRefreshBudget)
	defer cancel()
	var workers sync.WaitGroup
	for worker := 0; worker < min(domainRefreshWorkers, len(candidates)); worker++ {
		workers.Add(1)
		safego.Go(func() {
			defer workers.Done()
			for item := range jobs {
				if batchCtx.Err() != nil {
					return
				}
				m.mu.Lock()
				if m.quiesced.Load() {
					m.mu.Unlock()
					return
				}
				current := m.domains[item.domain] == item.entry
				if current {
					item.entry.lastAttempt = m.tracker.now()
				}
				m.mu.Unlock()
				if !current {
					continue
				}
				lookupCtx, lookupCancel := context.WithTimeout(batchCtx, domainLookupTimeout)
				ips, err := lookup(lookupCtx, item.domain)
				if err == nil {
					err = lookupCtx.Err()
				}
				lookupCancel()
				if err != nil {
					var retryIn time.Duration
					m.mu.Lock()
					if m.quiesced.Load() {
						m.mu.Unlock()
						return
					}
					if m.domains[item.domain] == item.entry {
						now := m.tracker.now()
						item.entry.failures++
						// The first failure retries at the base interval (the
						// pre-backoff cadence) so a single transient failure can
						// still recover before the due lease lapses; exponential
						// growth starts from the second failure.
						step := min(item.entry.failures-1, domainBackoffMaxStep)
						retryIn = min(domainRefreshInterval*time.Duration(1<<step), domainBackoffMax)
						// Clamp the delay so one retry stays possible before the
						// earliest tracked lease expires (less one lookup
						// timeout); once the lease has lapsed the full backoff
						// applies.
						if expiry, _ := item.entry.nextExpiry(); expiry.After(now) {
							if budget := expiry.Sub(now) - domainLookupTimeout; budget < retryIn {
								retryIn = max(budget, 0)
							}
						}
						item.entry.retryAt = now.Add(retryIn)
					}
					m.mu.Unlock()
					log.Warnf("[dns] domain revalidation failed for %q (next retry in %s): %v",
						item.domain, retryIn.Round(time.Second), err)
					continue
				}
				if err := m.applyDomainRefresh(batchCtx, item.domain, item.entry, ips); err != nil {
					// A slow warning sink must not hold the lock needed by foreground DNS grants.
					log.Warnf("[dns] domain revalidation nft update failed for %q: %v", item.domain, err)
				}
			}
		})
	}
	workers.Wait()
}

func (m *Manager) applyDomainRefresh(ctx context.Context, domain string, entry *resolvedDomain, ips []ResolvedIP) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waitExclusiveLocked()
	defer m.kickPendingGrantsLocked()
	if m.quiesced.Load() || m.staticStateUncertain || ctx.Err() != nil || m.domains[domain] != entry || m.domainPolicy == nil || m.domainPolicy.Evaluate(domain) != policy.ActionAllow {
		return nil
	}
	now := m.tracker.now()
	var confirmed, updates map[netip.Addr]time.Time
	for _, ip := range ips {
		addr := ip.Addr.Unmap()
		if !entry.addresses[addr].renewable {
			continue
		}
		expiry := now.Add(ClampTTL(ip.TTL))
		if confirmed == nil {
			confirmed = make(map[netip.Addr]time.Time)
		}
		if expiry.After(confirmed[addr]) {
			confirmed[addr] = expiry
		}
		if !m.tracker.dynamicIPs[addr].After(expiry) && expiry.After(updates[addr]) {
			if updates == nil {
				updates = make(map[netip.Addr]time.Time)
			}
			updates[addr] = expiry
		}
	}
	if len(updates) != 0 {
		updateCtx, cancel := context.WithTimeout(ctx, domainLookupTimeout)
		err := m.addResolvedDeadlinesLocked(updateCtx, updates, now)
		cancel()
		if err != nil {
			return err
		}
	}
	for addr, lease := range entry.addresses {
		if expiry, stillObserved := confirmed[addr]; stillObserved {
			if expiry.After(lease.dnsUntil) {
				lease.dnsUntil = expiry
			}
		} else {
			if !m.holdsDomainCapacity(addr, lease, now) {
				delete(entry.addresses, addr)
				continue
			}
			lease.renewable = false
		}
		entry.addresses[addr] = lease
	}
	if len(entry.addresses) == 0 {
		delete(m.domains, domain)
	}
	entry.failures = 0
	entry.retryAt = time.Time{}
	return nil
}

const (
	dynAllowV4Set  = "dyn_allow_v4"
	dynAllowV6Set  = "dyn_allow_v6"
	dynSetTimeoutS = 360
	// nftTTLSlackSec is added to the DNS TTL before clamping, so allow entries
	// slightly outlive the resolver cache and reduce races with short TTLs.
	nftTTLSlackSec = 60
	minTTLSec      = 60
	maxTTLSec      = 360 // max DNS TTL (300) + nftTTLSlackSec
)

// ResolvedIP is a single IP learned from DNS with TTL for dynamic nft set.
type ResolvedIP struct {
	Addr netip.Addr
	TTL  time.Duration
}

// answerDeadlines keeps the longest deadline per address and stops on the
// first distinct address beyond the caller's budget.
func answerDeadlines(ips []ResolvedIP, now time.Time, limit int) map[netip.Addr]time.Time {
	var deadlines map[netip.Addr]time.Time
	for _, ip := range ips {
		if addr := ip.Addr.Unmap(); addr.IsValid() {
			expiry := now.Add(ClampTTL(ip.TTL))
			if deadlines == nil {
				deadlines = make(map[netip.Addr]time.Time, min(len(ips), limit))
			}
			if expiry.After(deadlines[addr]) {
				deadlines[addr] = expiry
				if len(deadlines) > limit {
					break
				}
			}
		}
	}
	return deadlines
}

// ClampTTL turns a DNS TTL into the lifetime of a DNS-learned set element:
// the TTL plus nftTTLSlackSec, kept within [minTTLSec, maxTTLSec].
func ClampTTL(d time.Duration) time.Duration {
	sec := int(d.Seconds()) + nftTTLSlackSec
	sec = min(max(sec, minTTLSec), maxTTLSec)
	return time.Duration(sec) * time.Second
}

// buildRefreshResolvedIPsScript renders active connection refreshes with the
// full set timeout rather than the DNS TTL. Activity proves the address is
// still in use, and the final refresh after the connection closes makes this
// same bounded timeout the reconnect grace period.
func buildRefreshResolvedIPsScript(table string, ips []netip.Addr) string {
	elements := make([]ResolvedIP, 0, len(ips))
	for _, addr := range ips {
		elements = append(elements, ResolvedIP{
			Addr: addr,
			TTL:  dynSetTimeoutS * time.Second,
		})
	}
	return buildResolvedIPElementsScript(table, elements)
}

func buildResolvedIPElementsScript(table string, elements []ResolvedIP) string {
	var script strings.Builder
	for _, element := range elements {
		addr := element.Addr.Unmap()
		var setName string
		if addr.Is4() {
			setName = dynAllowV4Set
		} else if addr.Is6() {
			setName = dynAllowV6Set
		} else {
			continue
		}
		WriteTimedElement(&script, table, setName, addr, element.TTL)
	}
	return script.String()
}

// WriteTimedElement writes nft commands that leave addr in set with exactly
// ttl left, whether or not it is already there. Adding an element that already
// exists succeeds without changing its kernel expiry on some kernels (#1738),
// so the element is added, deleted and added again within the same script.
func WriteTimedElement(b *strings.Builder, table, set string, addr netip.Addr, ttl time.Duration) {
	fmt.Fprintf(b, "add element inet %s %s { %s }\n", table, set, addr)
	fmt.Fprintf(b, "delete element inet %s %s { %s }\n", table, set, addr)
	fmt.Fprintf(b, "add element inet %s %s { %s timeout %ds }\n", table, set, addr, int(ttl/time.Second))
}
