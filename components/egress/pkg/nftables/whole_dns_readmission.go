// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
)

// History maps need not exist just because the timed bypass has a deny guard.
func wholeDNSHistoryEnabled(p *policy.NetworkPolicy, d EstablishedDrops) bool {
	if !d.guardWholeDNS {
		return false
	}
	if len(d.wholeDNSKeeps) != 0 {
		return true
	}
	// Default-allow DNS uses the direct grant path.
	if p.DefaultAction != policy.ActionDeny {
		return false
	}
	for _, rule := range p.Egress {
		if rule.Action == policy.ActionAllow && len(rule.Ports)+len(rule.PortRanges) == 0 && !teardownSelectorFor(rule.Target).prefix.IsValid() {
			return true
		}
	}
	return false
}

// The address ledger lives in lastDrops. These indexes and counts are derived
// from that generation and the exact references staged by the renderer.
type wholeDNSReadmission struct {
	wholeDNSAdmissionView
	spans  int
	groups wholeDNSGroupRefs
}

func newWholeDNSReadmission(p *policy.NetworkPolicy, d EstablishedDrops, opts Options, refs wholeDNSGroupRefs) *wholeDNSReadmission {
	if refs.byPorts == nil { // The renderer did not install history maps.
		return nil
	}
	r := &wholeDNSReadmission{groups: refs}
	if p.DefaultAction == policy.ActionDeny {
		r.index(p, d, opts)
	}
	for _, keep := range d.wholeDNSKeeps {
		r.spans += keep.size()
	}
	return r
}

func (r *wholeDNSReadmission) newAdmission(d EstablishedDrops, addr netip.Addr) wholeDNSEstablishedKeep {
	window := r.lateWindow(d, addr)
	prior := d.wholeDNSKeeps[addr]
	window.other = window.other && !prior.other
	if prior.ports.coversBounds(window.ports) {
		window.ports = nil
	}
	if window.size() == 0 || len(r.denyWhole.spansAt(addr)) != 0 {
		return wholeDNSEstablishedKeep{}
	}
	if len(window.ports) != 0 {
		window.ports = window.ports.subtractCoverage(prior.ports, r.keepTCP.spansAt(addr), r.denyTCP.spansAt(addr))
	}
	return window
}

type wholeDNSReadmissionPlan struct {
	keeps map[netip.Addr]wholeDNSEstablishedKeep
	spans int // Net size, including untouched hosts.
}

func (r *wholeDNSReadmission) plan(d EstablishedDrops, deadlines map[netip.Addr]time.Time) (wholeDNSReadmissionPlan, error) {
	plan := wholeDNSReadmissionPlan{spans: r.spans}
	hosts, stagedSpans := len(d.wholeDNSKeeps), 0
	for addr := range deadlines {
		added := r.newAdmission(d, addr)
		if added.size() == 0 {
			continue
		}
		prior, tracked := d.wholeDNSKeeps[addr]
		if !tracked {
			hosts++
			if hosts > maxWholeDNSHistoryHosts {
				return wholeDNSReadmissionPlan{}, fmt.Errorf("%w (limit %d)", errWholeDNSHistoryHosts, maxWholeDNSHistoryHosts)
			}
		}
		next := wholeDNSEstablishedKeep{ports: prior.ports.union(added.ports), other: prior.other || added.other}
		size := next.size()
		stagedSpans += size
		if err := checkWholeDNSSpanCount(stagedSpans); err != nil {
			return wholeDNSReadmissionPlan{}, err
		}
		plan.spans += size - prior.size()
		if plan.keeps == nil {
			plan.keeps = make(map[netip.Addr]wholeDNSEstablishedKeep)
		}
		next.ports = next.ports.compact()
		plan.keeps[addr] = next
	}
	// Bound pending allocations above, but check the net size only after
	// every host: coalescing one host can offset growth at another.
	if err := checkWholeDNSSpanCount(plan.spans); err != nil {
		return wholeDNSReadmissionPlan{}, err
	}
	return plan, nil
}

func checkWholeDNSSpanCount(spans int) error {
	if spans > maxWholeDNSHistoryEntries {
		return fmt.Errorf("%w (limit %d)", errWholeDNSHistoryEntries, maxWholeDNSHistoryEntries)
	}
	return nil
}

// Only an aged, acknowledged teardown generation can be reclaimed here.
// The caller retries its original answer once, after retirement commits.
func (m *Manager) reclaimDNSHistoryQuotaLocked(ctx context.Context, deadlines map[netip.Addr]time.Time, cause error) (time.Time, error) {
	quota := errors.Is(cause, errWholeDNSHistoryHosts) || errors.Is(cause, errWholeDNSHistoryEntries)
	if !quota || m.lastDropsAt.IsZero() || m.now().Sub(m.lastDropsAt) < establishedCarryTTL() {
		return time.Time{}, cause
	}
	if err := m.retireDNSHistoryLocked(ctx); err != nil {
		return time.Time{}, fmt.Errorf("reclaim expired DNS history: %w", err)
	}
	m.setLastDropsLocked(EstablishedDrops{}, time.Time{}, wholeDNSGroupRefs{})
	m.pruneExpiredReclaimCreditLocked(m.tracker.now())
	now := m.tracker.now()
	if m.quiesced.Load() {
		return time.Time{}, ErrQuiesced
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	for addr, expiry := range deadlines {
		if !expiry.After(now) {
			return time.Time{}, fmt.Errorf("DNS grant for %s expired during history reclamation", addr)
		}
	}
	return now, nil
}

// The base chain keeps its jump, which now returns without a verdict. No
// timed grants, fresh rules, infrastructure, or counters are rebuilt here.
func (m *Manager) retireDNSHistoryLocked(ctx context.Context) error {
	var b strings.Builder
	fmt.Fprintf(&b, "flush chain inet %s %s\n", tableName, withdrawalChain)
	for _, family := range wholeDNSKeepSets {
		fmt.Fprintf(&b, "delete map inet %s %s\ndelete set inet %s %s\n", tableName, family.tcp, tableName, family.other)
	}
	m.wholeDNSReadmission.groups.writeDeletes(&b)
	if m.wholeDNSReadmission.groups.guard {
		fmt.Fprintf(&b, "delete chain inet %s %s\n", tableName, wholeDNSGuardChain)
	}
	if m.quiesced.Load() {
		return &ApplyError{Effect: ApplyUnchanged, Err: ErrQuiesced}
	}
	if err := ctx.Err(); err != nil {
		return &ApplyError{Effect: ApplyUnchanged, Err: err}
	}
	if _, err := m.run(ctx, b.String()); err != nil {
		if ApplyEffectOf(err) != ApplyUnchanged {
			m.staticStateUncertain = true
		}
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpStaticApply)
		return err
	}
	telemetry.RecordNftablesUpdate()
	return nil
}
