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
	"net/netip"
	"sort"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	"github.com/alibaba/opensandbox/internal/safego"
)

type connectionTracker struct {
	dynamicIPs        map[netip.Addr]time.Time
	previousActiveIPs map[netip.Addr]struct{}
	listConnections   func(context.Context) ([]tcpConnection, error)
	now               func() time.Time

	// Explicit IP grants do not need a DNS owner for TCP renewal.
	directIPs map[netip.Addr]struct{}
	// Deadline credited by the last successful poll to previousActiveIPs.
	previousActiveGrace time.Time
}

type refreshPlan struct {
	addresses  []netip.Addr
	refreshing map[netip.Addr]bool // candidates become true after owner admission
	active     map[netip.Addr]struct{}
	at         time.Time
}

func newConnectionTracker() *connectionTracker {
	return &connectionTracker{
		dynamicIPs:        make(map[netip.Addr]time.Time),
		previousActiveIPs: make(map[netip.Addr]struct{}),
		listConnections:   listTCPConnections,
		now:               time.Now,
	}
}

func (t *connectionTracker) start(ctx context.Context, interval time.Duration, manager *Manager) {
	safego.Go(func() {
		t.run(ctx, interval, manager)
	})
}

func (t *connectionTracker) run(ctx context.Context, interval time.Duration, manager *Manager) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if manager.isQuiesced() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if manager.isQuiesced() {
				return
			}
			connections, err := t.listConnections(ctx)
			if manager.isQuiesced() {
				return
			}
			if err != nil {
				t.clearPreviousActiveIPs(manager)
				log.Warnf("nftables: list active TCP connections failed: %v", err)
				continue
			}
			refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = t.refreshActiveConnections(refreshCtx, connections, manager)
			cancel()
			if errors.Is(err, ErrQuiesced) {
				return
			}
			if err != nil {
				log.Warnf("nftables: refresh active DNS IPs failed: %v", err)
			}
		}
	}
}

func (t *connectionTracker) refreshActiveConnections(ctx context.Context, connections []tcpConnection, manager *Manager) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.quiesced.Load() {
		return ErrQuiesced
	}
	if manager.staticStateUncertain {
		return errStaticStateUncertain
	}
	plan := t.refreshCandidates(connections)
	credits := manager.authorizeDNSRefreshLocked(&plan)
	if len(plan.addresses) > 0 {
		script := buildRefreshResolvedIPsScript(tableName, plan.addresses)
		if _, err := manager.run(ctx, script); err != nil {
			return err
		}
		telemetry.RecordNftablesUpdate()
		grace := plan.at.Add(dynSetTimeoutS * time.Second)
		for _, credit := range credits {
			lease := credit.domain.addresses[credit.addr]
			lease.tcpUntil = grace
			credit.domain.addresses[credit.addr] = lease
		}
	}
	t.recordRefresh(plan)
	return nil
}

type dnsRefreshCredit struct {
	domain *resolvedDomain
	addr   netip.Addr
}

// Stage source credits before the nft write so the batch and the domain
// ledger describe the same set of grants. The caller holds m.mu.
func (m *Manager) authorizeDNSRefreshLocked(plan *refreshPlan) []dnsRefreshCredit {
	if len(plan.addresses) == 0 || m.domainPolicy == nil || m.domainPolicy.DefaultAction != policy.ActionDeny {
		return nil
	}
	var credits []dnsRefreshCredit
	for _, domain := range m.domains {
		for addr, lease := range domain.addresses {
			if _, pending := plan.refreshing[addr]; !pending {
				continue
			}
			_, active := plan.active[addr]
			// A close poll extends existing credit, never credits a new source.
			if (active && lease.deadline().After(plan.at)) || m.tracker.previouslyCredited(addr, lease.tcpUntil) {
				plan.refreshing[addr] = true
				credits = append(credits, dnsRefreshCredit{domain: domain, addr: addr})
			}
		}
	}
	allowed := plan.addresses[:0]
	for _, addr := range plan.addresses {
		_, direct := m.tracker.directIPs[addr]
		if direct || plan.refreshing[addr] {
			allowed = append(allowed, addr)
		} else {
			delete(plan.active, addr)
		}
	}
	plan.addresses = allowed
	return credits
}

func (t *connectionTracker) previouslyCredited(addr netip.Addr, grace time.Time) bool {
	_, active := t.previousActiveIPs[addr]
	return active && !grace.IsZero() && grace.Equal(t.previousActiveGrace)
}

func (t *connectionTracker) clearPreviousActiveIPs(manager *Manager) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.quiesced.Load() {
		return
	}
	t.clearPreviousActiveIPsLocked()
}

func (t *connectionTracker) refreshCandidates(connections []tcpConnection) refreshPlan {
	active := activeRemoteIPs(connections)
	now := t.now()
	for addr, expiresAt := range t.dynamicIPs {
		if !expiresAt.After(now) {
			if _, isActive := active[addr]; isActive {
				continue
			}
			if _, wasActive := t.previousActiveIPs[addr]; wasActive {
				continue
			}
			delete(t.dynamicIPs, addr)
			delete(t.previousActiveIPs, addr)
			delete(t.directIPs, addr)
		}
	}

	current := make(map[netip.Addr]struct{})
	refresh := make(map[netip.Addr]bool)
	for addr := range active {
		if _, ok := t.dynamicIPs[addr]; ok {
			current[addr] = struct{}{}
			refresh[addr] = false
		}
	}
	// A final refresh when activity ends makes the existing timeout the
	// reconnect grace period instead of extending every DNS answer globally.
	for addr := range t.previousActiveIPs {
		if _, stillActive := current[addr]; !stillActive {
			if _, known := t.dynamicIPs[addr]; known {
				refresh[addr] = false
			}
		}
	}

	addresses := make([]netip.Addr, 0, len(refresh))
	for addr := range refresh {
		addresses = append(addresses, addr)
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Compare(addresses[j]) < 0 })
	return refreshPlan{addresses: addresses, refreshing: refresh, active: current, at: now}
}

func (t *connectionTracker) recordRefresh(plan refreshPlan) {
	grace := plan.at.Add(dynSetTimeoutS * time.Second)
	for _, addr := range plan.addresses {
		t.dynamicIPs[addr] = grace
	}
	t.previousActiveIPs = plan.active
	t.previousActiveGrace = grace
}

func (t *connectionTracker) clearPreviousActiveIPsLocked() {
	t.previousActiveIPs = make(map[netip.Addr]struct{})
	t.previousActiveGrace = time.Time{}
}

// Clear stale credit per owner. A live owner can still be owed its closing
// poll even when the shared timestamp has elapsed.
func (m *Manager) pruneExpiredReclaimCreditLocked(now time.Time) {
	t := m.tracker
	if len(t.previousActiveIPs) != 0 && !t.previousActiveGrace.After(now) {
		for _, domain := range m.domains {
			for addr, lease := range domain.addresses {
				if !lease.deadline().After(now) && t.previouslyCredited(addr, lease.tcpUntil) {
					lease.tcpUntil = time.Time{}
					domain.addresses[addr] = lease
				}
			}
		}
	}
	for addr, expiry := range t.dynamicIPs {
		if !expiry.After(now) {
			// Leave direct permits and closing credit to the normal poll.
			if _, direct := t.directIPs[addr]; direct {
				continue
			}
			delete(t.dynamicIPs, addr)
			delete(t.previousActiveIPs, addr)
		}
	}
	if len(t.previousActiveIPs) == 0 {
		t.previousActiveGrace = time.Time{}
	}
}

func (t *connectionTracker) clear() {
	t.dynamicIPs = make(map[netip.Addr]time.Time)
	t.directIPs = nil
	t.clearPreviousActiveIPsLocked()
}

func activeRemoteIPs(connections []tcpConnection) map[netip.Addr]struct{} {
	active := make(map[netip.Addr]struct{})
	for _, connection := range connections {
		if !activeTCPState(connection.state) || !connection.remote.IsValid() {
			continue
		}
		active[connection.remote.Unmap()] = struct{}{}
	}
	return active
}

func activeTCPState(state string) bool {
	switch state {
	case "ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT1", "FIN_WAIT2", "CLOSE_WAIT", "CLOSING", "LAST_ACK":
		return true
	default:
		return false
	}
}
