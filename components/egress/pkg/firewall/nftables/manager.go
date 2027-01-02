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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// TableName is the sidecar-owned nftables policy table.
const TableName = constants.NftTableSidecar

const (
	tableName                        = TableName
	chainName                        = "egress"
	wholeDNSGuardChain               = "established_whole_dns"
	allowV4Set                       = "allow_v4"
	allowV6Set                       = "allow_v6"
	denyV4Set                        = "deny_v4"
	denyV6Set                        = "deny_v6"
	dohBlockV4Set                    = "doh_block_v4"
	dohBlockV6Set                    = "doh_block_v6"
	preInboundV4Set                  = "pre_inbound_v4"
	preInboundV6Set                  = "pre_inbound_v6"
	preInboundTimeoutS               = 60
	defaultConnectionRefreshInterval = 30 * time.Second
	// leaseExtendMinDelta avoids issuing redundant kernel set refreshes for
	// concurrent or back-to-back DNS lookups whose new deadline barely moves
	// past an already-installed lease (nftTTLSlackSec provides a 60s buffer).
	leaseExtendMinDelta = 10 * time.Second
)

type runner func(ctx context.Context, script string) ([]byte, error)

type Options struct {
	ControlTraffic bool // Trusted sidecar scan notification and telemetry sockets.
	// ContainmentIngressPorts admits only replies to inbound TCP connections
	// on administrator-owned containment ports, before established teardown.
	// It is effective only with ControlTraffic; callers enable it for quarantine.
	ContainmentIngressPorts []uint16
	DropTelemetry           *droptelemetry.Runtime

	// QuiesceOnApplyFailure freezes runtime writes on an unknown static effect.
	// Explicit Quiesce calls always take effect, regardless of this option.
	QuiesceOnApplyFailure bool
	BlockDoT              bool
	BlockDoH443           bool
	DoHBlocklistV4        []string
	DoHBlocklistV6        []string
	// ConnectionRefreshInterval controls how often active TCP connections renew
	// DNS-derived nft leases. Shorter intervals reduce the maximum temporary
	// reconnect gap, but increase /proc scans and nft updates. The 30-second
	// default is half the minimum 60-second DNS lease.
	ConnectionRefreshInterval time.Duration
	// UpstreamProxy, when set, adds an infrastructure-only accept scoped to the
	// mitmproxy UID (or forwarder mark) and the configured proxy endpoint.
	UpstreamProxy *UpstreamProxyEndpoint
	// Telemetry, when set, adds a capability-gated (SO_MARK) and endpoint-scoped
	// accept for the sidecar's own OTLP collector in forward mode (OSEP-0030).
	Telemetry *UpstreamProxyEndpoint
	// BlockedWebhook, when set, adds a capability-gated (SO_MARK) and
	// endpoint-scoped accept for OPENSANDBOX_EGRESS_DENY_WEBHOOK delivery.
	BlockedWebhook *UpstreamProxyEndpoint
	// SnapshotPreInboundOnFirstApply scans /proc/net/tcp(6) once before the
	// first static apply and emits short-lived (60s) exact-tuple rules that
	// admit ack-bearing reply packets for pre-existing inbound TCP sockets
	// established before conntrack hooks registered.
	SnapshotPreInboundOnFirstApply bool
}

var errStaticStateUncertain = errors.New("nftables policy state is uncertain; a successful policy apply is required")
var errStaticPlanExpired = errors.New("nftables replacement expired before submission")

type Manager struct {
	run               runner // Raw nft runner; full table writes add telemetry at submission.
	runDNSLease       runner // Netlink runner for DNS lease writes. If nil, use run.
	opts              Options
	mu                sync.Mutex
	quiesced          atomic.Bool
	tracker           *connectionTracker
	domainPolicy      *policy.NetworkPolicy
	domains           map[string]*resolvedDomain
	retiredDomains    map[string]map[netip.Addr]struct{}
	retiredAddrCount  int
	retiredOverflowed bool

	staticStateUncertain bool // Protected by mu; cleared only by a successful apply.

	// lastDrops is the teardown set currently installed. A plain ApplyStatic
	// re-emits its still-relevant part, because every full apply starts with
	// `delete table` and would otherwise reopen flows a dropEstablished commit
	// closed (e.g. ones still retransmitting).
	lastDrops EstablishedDrops
	// lastDropsAt is when the dropEstablished commit behind lastDrops was
	// applied. Carries keep the original timestamp and stop once the conntrack
	// established timeout has passed, so a sandbox that tightens once does not
	// hold (and re-emit) its teardown set forever.
	lastDropsAt      time.Time
	now              func() time.Time
	preInboundDone   bool
	preInbound       []preInboundTuple
	preInboundExpiry time.Time
	listPreInbound   func(context.Context) ([]preInboundTuple, error)
}

func NewManagerWithRunner(r runner) *Manager {
	return newManager(r, Options{BlockDoT: true})
}

func NewManagerWithRunnerAndOptions(r runner, opts Options) *Manager {
	return newManager(r, opts)
}

func NewManagerWithOptions(opts Options) *Manager {
	m := newManager(defaultRunner, opts)
	m.runDNSLease = runner(nftnetlink.NewRunner(defaultRunner))
	return m
}

func newManager(r runner, opts Options) *Manager {
	opts.ContainmentIngressPorts = slices.Clone(opts.ContainmentIngressPorts)
	if opts.ConnectionRefreshInterval <= 0 {
		opts.ConnectionRefreshInterval = defaultConnectionRefreshInterval
	}
	return &Manager{
		run:            r,
		opts:           opts,
		tracker:        newConnectionTracker(),
		domains:        make(map[string]*resolvedDomain),
		now:            time.Now,
		listPreInbound: listPreInboundTCP,
	}
}

func (m *Manager) ApplyStatic(ctx context.Context, p *policy.NetworkPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p == nil {
		p = policy.DefaultDenyPolicy()
	}
	var buildDrops staticDropBuilder
	if !m.lastDrops.Empty() && m.now().Sub(m.lastDropsAt) < establishedCarryTTL() {
		buildDrops = func(at time.Time) (EstablishedDrops, time.Time) {
			expiry := m.lastDropsAt.Add(establishedCarryTTL())
			if !expiry.After(at) {
				return EstablishedDrops{}, time.Time{}
			}
			return m.lastDrops.stillRelevant(p), expiry
		}
	}
	_, err := m.applyStaticDropEstablishedLocked(ctx, p, buildDrops, nil, m.lastDropsAt, dropReason)
	return err
}

// applyStaticDropEstablished applies p like ApplyStatic, and when drops is
// non-empty installs destination drops ahead of the established/related accept
// so keep-alive flows to removed allows stop on the next packet. The returned
// count is the number of matching TCP conntrack flows observed just before the
// apply (best-effort; 0 when /proc/net/nf_conntrack is unavailable).
//
// Test-only: drops is a caller-supplied snapshot counted and computed before
// m.mu is taken, so a concurrent AddResolvedDomain can admit an address in
// between. Production code must use ApplyStaticComputingEstablishedDrops,
// which snapshots, computes and applies under one lock.
func (m *Manager) applyStaticDropEstablished(ctx context.Context, p *policy.NetworkPolicy, drops EstablishedDrops) (int, error) {
	var flows []byte
	if !drops.Empty() {
		flows = snapshotTeardownFlows()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	fixedDrops := func(time.Time) (EstablishedDrops, time.Time) { return drops, time.Time{} }
	return m.applyStaticDropEstablishedLocked(ctx, p, fixedDrops, flows, m.now(), dropReason)
}

// ApplyStaticComputingEstablishedDrops snapshots DNS leases, computes the
// teardown set, and applies newPol under one manager lock so AddResolvedDomain
// cannot admit an old-policy address between snapshot and apply.
func (m *Manager) ApplyStaticComputingEstablishedDrops(ctx context.Context, oldPol, newPol *policy.NetworkPolicy) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.quiesced.Load() {
		return 0, &ApplyError{Effect: ApplyUnchanged, Err: ErrQuiesced}
	}
	if err := ctx.Err(); err != nil {
		return 0, &ApplyError{Effect: ApplyUnchanged, Err: err}
	}
	if newPol == nil {
		newPol = policy.DefaultDenyPolicy()
	}
	flows := snapshotTeardownFlows()
	buildDrops := func(at time.Time) (EstablishedDrops, time.Time) {
		prior, live := m.snapshotResolvedDomainsLocked(at)
		drops := computeEstablishedDrops(oldPol, newPol, prior, live)
		if m.retiredOverflowed && newPol.DefaultAction != policy.ActionAllow && !domainRulesPreserveAllAllows(oldPol, newPol) {
			drops.CatchAll = true
		}
		return drops, time.Time{}
	}
	return m.applyStaticDropEstablishedLocked(ctx, newPol, buildDrops, flows, m.now(), dropReason)
}

func snapshotTeardownFlows() []byte {
	flows, err := readConntrackFlows()
	if err != nil {
		log.Warnf("nftables: counting conntrack flows for established drops failed: %v", err)
	}
	return flows
}

type staticApplyPlan struct {
	drops          EstablishedDrops
	domains        map[string]*resolvedDomain
	leases         map[netip.Addr]time.Time
	active         map[netip.Addr]struct{}
	expiredCredits []dnsRefreshCredit
	nextExpiry     time.Time
}

type staticDropBuilder func(time.Time) (EstablishedDrops, time.Time)

func (m *Manager) applyStaticDropEstablishedLocked(ctx context.Context, p *policy.NetworkPolicy, buildDrops staticDropBuilder, flows []byte, committedAt time.Time, classify func(string) droptelemetry.Reason) (int, error) {
	if m.quiesced.Load() {
		return 0, &ApplyError{Effect: ApplyUnchanged, Err: ErrQuiesced}
	}
	if err := ctx.Err(); err != nil {
		return 0, &ApplyError{Effect: ApplyUnchanged, Err: err}
	}
	if p == nil {
		p = policy.DefaultDenyPolicy()
	}
	var preInbound []preInboundTuple
	var preInboundExpiry time.Time
	preInboundScanned := false
	if m.opts.SnapshotPreInboundOnFirstApply {
		if !m.preInboundDone && m.listPreInbound != nil {
			snapshot, snapErr := m.listPreInbound(ctx)
			if snapErr != nil {
				log.Warnf("nftables: pre-inbound TCP snapshot failed (will retry on next apply): %v", snapErr)
			} else {
				preInboundScanned = true
				if len(snapshot) > 0 {
					preInbound = snapshot
					preInboundExpiry = m.tracker.now().Add(preInboundTimeoutS * time.Second)
				}
			}
		} else if len(m.preInbound) > 0 && m.tracker.now().Before(m.preInboundExpiry) {
			// Carry unexpired pre-inbound exemptions across table rebuilds so
			// replies remain accepted until conntrack observes the peer ACK.
			preInbound = m.preInbound
			preInboundExpiry = m.preInboundExpiry
		}
	}
	ctx, finish := m.opts.DropTelemetry.BeginReplacement(ctx)
	defer finish()
	plan, err := m.runStaticApplyLocked(ctx, p, buildDrops, preInbound, preInboundExpiry, true, classify)
	if IsMissingTableError(err, tableName) {
		// The first batch may have spent part or all of a lease. Re-plan before
		// retrying instead of reusing relative timeouts or stale keeps.
		fallback, retryErr := m.runStaticApplyLocked(ctx, p, buildDrops, preInbound, preInboundExpiry, false, classify)
		if retryErr == nil {
			plan, err = fallback, nil
		} else {
			effect := ApplyUnknown
			if ApplyEffectOf(err) == ApplyUnchanged && ApplyEffectOf(retryErr) == ApplyUnchanged {
				effect = ApplyUnchanged
			}
			err = &ApplyError{Effect: effect, Err: fmt.Errorf("nft missing-table fallback failed: %w", errors.Join(err, retryErr))}
		}
	}
	if err != nil {
		// Keep the failure and freeze in the same critical section so queued
		// writers cannot publish old permits before the owner receives it.
		if ApplyEffectOf(err) != ApplyUnchanged {
			m.staticStateUncertain = true
			if m.opts.QuiesceOnApplyFailure {
				m.quiesced.Store(true)
			}
		}
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpStaticApply)
		return 0, err
	}
	for _, credit := range plan.expiredCredits {
		lease := credit.domain.addresses[credit.addr]
		lease.tcpUntil = time.Time{}
		credit.domain.addresses[credit.addr] = lease
	}
	m.tracker.dynamicIPs = plan.leases
	m.tracker.directIPs = nil
	m.tracker.previousActiveIPs = plan.active
	if len(plan.active) == 0 {
		m.tracker.previousActiveGrace = time.Time{}
	}
	m.domainPolicy = p
	m.domains = plan.domains
	if p.DefaultAction == policy.ActionAllow {
		m.retiredDomains = nil
		m.retiredAddrCount = 0
		m.retiredOverflowed = false
	} else {
		for name, addrs := range m.retiredDomains {
			if p.Evaluate(name) != policy.ActionAllow {
				m.retiredAddrCount -= len(addrs)
				delete(m.retiredDomains, name)
			}
		}
		if plan.drops.CatchAll {
			m.retiredOverflowed = false
		}
	}
	m.staticStateUncertain = false
	if preInboundScanned {
		m.preInboundDone = true
	}
	if len(preInbound) > 0 && m.tracker.now().Before(preInboundExpiry) {
		m.preInbound = preInbound
		m.preInboundExpiry = preInboundExpiry
	} else {
		m.preInbound = nil
		m.preInboundExpiry = time.Time{}
	}
	m.setLastDropsLocked(plan.drops, committedAt)
	telemetry.SetNftablesRuleCount(telemetry.NftRuleCountFromPolicy(p))
	telemetry.RecordNftablesUpdate()
	matched := countMatchingConntrackFlowsDataWithLocal(flows, plan.drops, localInterfaceAddrs())
	log.Infof("nftables: static policy applied successfully (established_drop_flows=%d)", matched)
	return matched, nil
}

func (m *Manager) runStaticApplyLocked(ctx context.Context, p *policy.NetworkPolicy, buildDrops staticDropBuilder, preInbound []preInboundTuple, preInboundExpiry time.Time, replace bool, classify func(string) droptelemetry.Reason) (staticApplyPlan, error) {
	// Reserve space for timeouts so address formatting and telemetry
	// instrumentation both finish before the final expiry check.
	const timeoutSlot = "          " // Enough digits for a time.Duration in seconds.
	type timedElement struct {
		offset int
		expiry time.Time
	}
	at := m.tracker.now()
	for {
		if err := ctx.Err(); err != nil {
			return staticApplyPlan{}, &ApplyError{Effect: ApplyUnchanged, Err: err}
		}
		plan := m.retainedDomainLeasesLocked(p, at, buildDrops != nil)
		if buildDrops != nil {
			var dropExpiry time.Time
			plan.drops, dropExpiry = buildDrops(at)
			if !dropExpiry.IsZero() && (plan.nextExpiry.IsZero() || dropExpiry.Before(plan.nextExpiry)) {
				plan.nextExpiry = dropExpiry
			}
			if plan.drops.guardWholeDNS {
				if err := m.keepOrdinaryWholeDNSLocked(&plan, p, at); err != nil {
					at = m.tracker.now()
					if !plan.nextExpiry.After(at) {
						continue
					}
					return staticApplyPlan{}, &ApplyError{Effect: ApplyUnchanged, Err: err}
				}
			}
		}
		var activePreInbound []preInboundTuple
		preInboundTTL := 0
		if len(preInbound) > 0 && preInboundExpiry.After(at) {
			remaining := preInboundExpiry.Sub(at)
			seconds := remaining / time.Second
			if remaining%time.Second != 0 {
				seconds++
			}
			activePreInbound = preInbound
			preInboundTTL = int(seconds)
			if plan.nextExpiry.IsZero() || preInboundExpiry.Before(plan.nextExpiry) {
				plan.nextExpiry = preInboundExpiry
			}
		}
		script, err := buildRulesetWithPreInbound(p, m.opts, plan.drops, activePreInbound, preInboundTTL)
		if err != nil {
			return staticApplyPlan{}, &ApplyError{Effect: ApplyUnchanged, Err: err}
		}
		renderedAt := m.tracker.now()
		if !plan.nextExpiry.IsZero() && !plan.nextExpiry.After(renderedAt) {
			at = renderedAt
			continue
		}
		if !replace {
			script = RemoveDeleteTableLine(script, tableName)
		}
		var b bytes.Buffer
		elements := make([]timedElement, 0, len(plan.leases))
		if len(plan.leases) != 0 {
			if !strings.HasSuffix(script, "\n") {
				b.WriteByte('\n')
			}
			for addr, expiry := range plan.leases {
				fmt.Fprintf(&b, "add element inet %s %s { %s timeout ", tableName, resolvedIPSet(addr), addr)
				elements = append(elements, timedElement{offset: b.Len(), expiry: expiry})
				b.WriteString(timeoutSlot + "s }\n")
			}
		}
		// Wrap renders telemetry first, then calls this submitter.
		submit := m.opts.DropTelemetry.Wrap(func(ctx context.Context, rendered string) ([]byte, error) {
			if !plan.nextExpiry.IsZero() {
				at = m.tracker.now()
				if !plan.nextExpiry.After(at) {
					return nil, errStaticPlanExpired
				}
				raw := b.Bytes()
				var digits [len(timeoutSlot)]byte
				for _, elem := range elements {
					remaining := elem.expiry.Sub(at)
					seconds := remaining / time.Second
					if remaining%time.Second != 0 {
						seconds++
					}
					ttl := strconv.AppendInt(digits[:0], int64(seconds), 10)
					end := elem.offset + len(timeoutSlot)
					copy(raw[end-len(ttl):end], ttl)
				}
				if len(raw) != 0 {
					rendered += string(raw)
					at = m.tracker.now()
					if !plan.nextExpiry.After(at) {
						return nil, errStaticPlanExpired
					}
				}
			}
			return m.run(ctx, rendered)
		}, classify)
		if _, err := submit(ctx, script); err != errStaticPlanExpired {
			return plan, err
		}
	}
}

func (m *Manager) retainedDomainLeasesLocked(p *policy.NetworkPolicy, now time.Time, trackTeardown bool) staticApplyPlan {
	plan := staticApplyPlan{
		domains: make(map[string]*resolvedDomain, len(m.domains)),
		leases:  make(map[netip.Addr]time.Time),
	}
	keep := p.DefaultAction == policy.ActionDeny
	if !keep && !trackTeardown {
		return plan
	}
	for name, current := range m.domains {
		// Only permitted DNS names contribute to lease replay and name-based
		// teardown. Ordinary default-allow capture handles direct IP admission separately.
		if p.Evaluate(name) != policy.ActionAllow {
			continue
		}
		if keep {
			// Fence lookups begun against the old rules after acknowledgement.
			copy := *current
			plan.domains[name] = &copy
		}
		for addr, lease := range current.addresses {
			expiry := lease.deadline()
			if !expiry.After(now) {
				// Another source may keep this IP active. Do not let that
				// keep the expired source's old poll credit alive as well.
				if keep && m.tracker.previouslyCredited(addr, lease.tcpUntil) {
					plan.expiredCredits = append(plan.expiredCredits, dnsRefreshCredit{domain: plan.domains[name], addr: addr})
				}
				continue
			}
			if plan.nextExpiry.IsZero() || expiry.Before(plan.nextExpiry) {
				plan.nextExpiry = expiry
			}
			if !keep {
				continue
			}
			if expiry.After(plan.leases[addr]) {
				plan.leases[addr] = expiry
			}
			if m.tracker.previouslyCredited(addr, lease.tcpUntil) {
				if plan.active == nil {
					plan.active = make(map[netip.Addr]struct{})
				}
				plan.active[addr] = struct{}{}
			}
		}
	}
	return plan
}

func (m *Manager) setLastDropsLocked(drops EstablishedDrops, committedAt time.Time) {
	m.lastDrops = drops
	if drops.Empty() {
		m.lastDropsAt = time.Time{}
		return
	}
	m.lastDropsAt = committedAt
}

func (m *Manager) AddResolvedIPs(ctx context.Context, ips []ResolvedIP) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.quiesced.Load() {
		return ErrQuiesced
	}
	if m.staticStateUncertain {
		return errStaticStateUncertain
	}
	return m.addResolvedIPsLocked(ctx, ips)
}

// addResolvedIPsLocked completes an admitted operation. The caller must hold
// m.mu and have checked admission before changing any associated state. Do not
// recheck here: Quiesce may close admission while that operation is draining.
func (m *Manager) addResolvedIPsLocked(ctx context.Context, ips []ResolvedIP) error {
	if len(ips) == 0 {
		return nil
	}
	now := m.tracker.now()
	deadlines := answerDeadlines(ips, now, len(ips))
	if err := m.addResolvedDeadlinesLocked(ctx, deadlines, now); err != nil {
		return err
	}
	if len(deadlines) != 0 && m.domainPolicy != nil && m.domainPolicy.DefaultAction == policy.ActionDeny {
		if m.tracker.directIPs == nil {
			m.tracker.directIPs = make(map[netip.Addr]struct{})
		}
		for addr := range deadlines {
			m.tracker.directIPs[addr] = struct{}{}
		}
	}
	return nil
}

func (m *Manager) dnsLeaseRunner() runner {
	if m.runDNSLease != nil {
		return m.runDNSLease
	}
	return m.run
}

// skipsKernelDynamicAllowLocked reports whether writing to dyn_allow_v4/v6 is a
// no-op in the kernel. Under defaultAction=allow with no carried established
// drops, fresh denies run before dyn_allow and the chain default policy is
// accept; updating only the in-memory dynamicIPs ledger still preserves
// keepOrdinaryWholeDNSLocked semantics if a later apply tightens the policy.
func (m *Manager) skipsKernelDynamicAllowLocked() bool {
	return m.domainPolicy != nil &&
		m.domainPolicy.DefaultAction == policy.ActionAllow &&
		m.lastDrops.Empty()
}

// addResolvedDeadlinesLocked consumes the caller's batch. The kernel lease
// must not shorten an independently learned lease or a TCP reconnect grace.
func (m *Manager) addResolvedDeadlinesLocked(ctx context.Context, deadlines map[netip.Addr]time.Time, now time.Time) error {
	if len(deadlines) == 0 {
		return nil
	}
	if m.skipsKernelDynamicAllowLocked() {
		for addr, expiry := range deadlines {
			if previous := m.tracker.dynamicIPs[addr]; expiry.After(previous) {
				m.tracker.dynamicIPs[addr] = expiry
			}
		}
		return nil
	}
	var b strings.Builder
	var updates map[netip.Addr]time.Time
	for addr, expiry := range deadlines {
		previous := m.tracker.dynamicIPs[addr]
		if previous.After(now) && expiry.Sub(previous) < leaseExtendMinDelta {
			continue
		}
		if updates == nil {
			updates = make(map[netip.Addr]time.Time, len(deadlines))
		}
		updates[addr] = expiry
		set := resolvedIPSet(addr)
		// nft uses whole seconds; round up rather than shorten the deadline.
		WriteTimedElement(&b, tableName, set, addr, expiry.Sub(now)+time.Second-time.Nanosecond)
	}
	if len(updates) == 0 {
		return nil
	}
	script := b.String()
	log.Debugf("nftables: adding %d resolved IP(s) to dynamic allow sets with script statement %s", len(updates), script)
	_, err := m.dnsLeaseRunner()(ctx, script)
	if err != nil {
		// The policy allows these destinations but the kernel does not know it yet, so
		// the chain's final rule drops them. Indistinguishable from a policy denial
		// inside the sandbox, hence its own counter.
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpDynamicAdd)
		return err
	}
	for addr, expiry := range updates {
		m.tracker.dynamicIPs[addr] = expiry
	}
	telemetry.RecordNftablesUpdate()
	return nil
}

func resolvedIPSet(addr netip.Addr) string {
	if addr.Is4() {
		return dynAllowV4Set
	}
	return dynAllowV6Set
}

// StartConnectionRefresh keeps DNS-learned IPs authorized while a TCP
// connection to them is active; the set timeout remains as the grace period
// after the connection closes.
//
// Renewal is best-effort. Default-deny DNS grants can be renewed only while
// a source lease is live or has credit from the previous active poll. The
// final poll after close extends existing credit; it does not admit new
// sources. TCP connections that open and close between polls are not seen.
// UDP and QUIC rely on DNS-driven refresh.
func (m *Manager) StartConnectionRefresh(ctx context.Context) {
	m.tracker.start(ctx, m.opts.ConnectionRefreshInterval, m)
}

// RemoveEnforcement drops inet opensandbox; missing table is not an error.
// Shutdown may remove the table even when quiesced, but never unfreezes writes.
func (m *Manager) RemoveEnforcement(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctx, finish := m.opts.DropTelemetry.BeginReplacement(ctx)
	defer finish()
	script := fmt.Sprintf("delete table inet %s\n", tableName)
	_, err := m.opts.DropTelemetry.Wrap(droptelemetry.Runner(m.run), dropReason)(ctx, script)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "no such file") && !strings.Contains(msg, "does not exist") {
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpRemove)
			return err
		}
		log.Infof("nftables: table inet %s already absent", tableName)
	} else {
		log.Infof("nftables: removed table inet %s", tableName)
	}
	m.tracker.clear()
	m.domainPolicy = nil
	m.domains = make(map[string]*resolvedDomain)
	m.retiredDomains = nil
	m.retiredAddrCount = 0
	m.retiredOverflowed = false
	m.preInbound = nil
	m.preInboundExpiry = time.Time{}
	m.setLastDropsLocked(EstablishedDrops{}, time.Time{})
	return nil
}

func buildRuleset(p *policy.NetworkPolicy, opts Options, drops EstablishedDrops) (string, error) {
	return buildRulesetWithPreInbound(p, opts, drops, nil, 0)
}

func buildRulesetWithPreInbound(p *policy.NetworkPolicy, opts Options, drops EstablishedDrops, preInbound []preInboundTuple, preInboundTTLS int) (string, error) {
	allowV4, allowV6, denyV4, denyV6 := p.StaticIPSets()
	var err error
	if allowV4, err = normalizeNFTIntervalSet(allowV4); err != nil {
		return "", err
	}
	if allowV6, err = normalizeNFTIntervalSet(allowV6); err != nil {
		return "", err
	}
	if denyV4, err = normalizeNFTIntervalSet(denyV4); err != nil {
		return "", err
	}
	if denyV6, err = normalizeNFTIntervalSet(denyV6); err != nil {
		return "", err
	}
	dohBlockV4 := opts.DoHBlocklistV4
	dohBlockV6 := opts.DoHBlocklistV6
	if len(dohBlockV4) > 0 {
		if dohBlockV4, err = normalizeNFTIntervalSet(dohBlockV4); err != nil {
			return "", err
		}
	}
	if len(dohBlockV6) > 0 {
		if dohBlockV6, err = normalizeNFTIntervalSet(dohBlockV6); err != nil {
			return "", err
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "delete table inet %s\n", tableName)
	fmt.Fprintf(&b, "add table inet %s\n", tableName)

	fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr; flags interval; }\n", tableName, allowV4Set)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr; flags interval; }\n", tableName, denyV4Set)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr; flags interval; }\n", tableName, allowV6Set)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr; flags interval; }\n", tableName, denyV6Set)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr; timeout %ds; }\n", tableName, dynAllowV4Set, dynSetTimeoutS)
	fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr; timeout %ds; }\n", tableName, dynAllowV6Set, dynSetTimeoutS)

	var preV4, preV6 []string
	for _, t := range preInbound {
		addr := t.remote.Unmap()
		elem := fmt.Sprintf("%s . %d . %d", addr, t.localPort, t.remotePort)
		if addr.Is4() {
			preV4 = append(preV4, elem)
		} else if addr.Is6() {
			preV6 = append(preV6, elem)
		}
	}

	if len(dohBlockV4) > 0 {
		fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr; flags interval; }\n", tableName, dohBlockV4Set)
	}
	if len(dohBlockV6) > 0 {
		fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr; flags interval; }\n", tableName, dohBlockV6Set)
	}
	if preInboundTTLS <= 0 {
		preInboundTTLS = preInboundTimeoutS
	}
	if len(preV4) > 0 {
		fmt.Fprintf(&b, "add set inet %s %s { type ipv4_addr . inet_service . inet_service; timeout %ds; }\n", tableName, preInboundV4Set, preInboundTTLS)
	}
	if len(preV6) > 0 {
		fmt.Fprintf(&b, "add set inet %s %s { type ipv6_addr . inet_service . inet_service; timeout %ds; }\n", tableName, preInboundV6Set, preInboundTTLS)
	}

	writeElements(&b, allowV4Set, allowV4)
	writeElements(&b, denyV4Set, denyV4)
	writeElements(&b, allowV6Set, allowV6)
	writeElements(&b, denyV6Set, denyV6)
	writeElements(&b, dohBlockV4Set, dohBlockV4)
	writeElements(&b, dohBlockV6Set, dohBlockV6)
	writeElements(&b, preInboundV4Set, preV4)
	writeElements(&b, preInboundV6Set, preV6)

	chainPolicy := "drop"
	if p.DefaultAction == policy.ActionAllow {
		chainPolicy = "accept"
	}
	fmt.Fprintf(&b, "add chain inet %s %s { type filter hook output priority 0; policy %s; }\n", tableName, chainName, chainPolicy)
	// Infrastructure accepts come first so established-flow teardown can never
	// catch them: DNS replies from the :15353 redirect (ct established, daddr
	// the sandbox's own address), loopback TCP, marked proxy upstream flows,
	// IPv6 ND and the upstream-proxy dial are all accepted before any drop.
	if opts.ControlTraffic {
		if len(opts.ContainmentIngressPorts) > 64 {
			return "", errors.New("at most 64 containment ingress ports")
		}
		ports := slices.Clone(opts.ContainmentIngressPorts)
		slices.Sort(ports)
		for _, port := range slices.Compact(ports) {
			if port == 0 {
				return "", errors.New("invalid containment ingress port")
			}
			fmt.Fprintf(&b, "add rule inet %s %s meta l4proto tcp ct direction reply ct original proto-dst %d accept\n", tableName, chainName, port)
		}
		fmt.Fprintf(&b, "add rule inet %s %s meta mark 0x10 accept\n", tableName, chainName)
		fmt.Fprintf(&b, "add rule inet %s %s meta mark 0x8 accept\n", tableName, chainName)
	}
	fmt.Fprintf(&b, "add rule inet %s %s meta mark %s accept\n", tableName, chainName, constants.MarkHex)
	fmt.Fprintf(&b, "add rule inet %s %s oifname \"lo\" accept\n", tableName, chainName)
	// IPv6 neighbor discovery is locally generated ICMPv6 that never matches an allow set: without
	// this rule a host whose default route is IPv6 (a link-local gateway) loses its neighbor entry
	// as soon as the cache goes stale and becomes unreachable in both directions.
	fmt.Fprintf(&b, "add rule inet %s %s icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, nd-router-solicit } accept\n", tableName, chainName)
	// OUTPUT REDIRECTs (DNS → :15353, MITM → :18081, forwarder → :18082, or a
	// workload-installed transparent proxy) land on loopback with the original
	// egress interface still selected, so oifname "lo" does not match them.
	// Accept loopback destinations explicitly ahead of teardown and port-scoped
	// rules; direct workload dials already pass via oifname "lo", and re-originated
	// upstream connections target external IPs and remain policed.
	fmt.Fprintf(&b, "add rule inet %s %s ip daddr 127.0.0.0/8 accept\n", tableName, chainName)
	fmt.Fprintf(&b, "add rule inet %s %s ip6 daddr ::1 accept\n", tableName, chainName)
	if ep := opts.UpstreamProxy; ep != nil {
		b.WriteString(buildUpstreamProxyStatic(tableName, ep))
	}
	if ep := opts.Telemetry; ep != nil {
		b.WriteString(buildTelemetryStatic(tableName, ep))
	}
	if ep := opts.BlockedWebhook; ep != nil {
		b.WriteString(buildBlockedWebhookStatic(tableName, ep))
	}
	portDeny, portAllow := p.PortScopedRules()
	// Explicit withdrawals precede DNS accepts so a shared address
	// cannot resurrect a flow the caller asked to kill.
	writeEstablishedTargets(&b, drops.DenyAddrs, drops.DenyPrefixes, drops.DenyPortDrops, "drop")
	wholeVerdict := "accept"
	if drops.guardWholeDNS && (opts.BlockDoT || opts.BlockDoH443 || len(portDeny)+len(denyV4)+len(denyV6) != 0) {
		// A timed grant can bypass late drops only for traffic it could admit.
		// The inherited keeps still protect legitimate old flows.
		fmt.Fprintf(&b, "add chain inet %s %s\n", tableName, wholeDNSGuardChain)
		writeFreshDenies(&b, wholeDNSGuardChain, opts, len(dohBlockV4) > 0, len(dohBlockV6) > 0, portDeny, "return")
		fmt.Fprintf(&b, "add rule inet %s %s accept\n", tableName, wholeDNSGuardChain)
		wholeVerdict = "jump " + wholeDNSGuardChain
	}
	fmt.Fprintf(&b, "add rule inet %s %s ip daddr @%s ct state established,related %s\n", tableName, chainName, dynAllowV4Set, wholeVerdict)
	fmt.Fprintf(&b, "add rule inet %s %s ip6 daddr @%s ct state established,related %s\n", tableName, chainName, dynAllowV6Set, wholeVerdict)
	writeEstablishedTargets(&b, drops.KeepAddrs, drops.KeepPrefixes, drops.KeepPorts, "accept")
	if len(drops.wholeDNSKeeps) != 0 {
		writeWholeDNSEstablishedKeeps(&b, drops.wholeDNSKeeps, opts.BlockDoT)
	}
	fmt.Fprintf(&b, "add rule inet %s %s ip daddr @%s ct state established,related accept\n", tableName, chainName, allowV4Set)
	fmt.Fprintf(&b, "add rule inet %s %s ip6 daddr @%s ct state established,related accept\n", tableName, chainName, allowV6Set)
	writeEstablishedTargets(&b, drops.Addrs, drops.Prefixes, drops.PortDrops, "drop")
	if drops.CatchAll {
		fmt.Fprintf(&b, "add rule inet %s %s ct direction original ct state established,related drop\n", tableName, chainName)
		fmt.Fprintf(&b, "add rule inet %s %s ct direction reply ct state established,related accept\n", tableName, chainName)
	} else {
		fmt.Fprintf(&b, "add rule inet %s %s ct state established,related accept\n", tableName, chainName)
	}
	// Intentionally placed after established accepts and before fresh denies so
	// replies for pre-conntrack inbound sockets pass until conntrack confirms
	// them (60s covers ~2x default 30s TCP KeepAlive). SetupRedirect registers
	// conntrack hooks before the first sidecar apply, so later accepts are tracked.
	if len(preV4) > 0 {
		fmt.Fprintf(&b, "add rule inet %s %s ip daddr . tcp sport . tcp dport @%s ct state new,invalid tcp flags & ack == ack accept\n", tableName, chainName, preInboundV4Set)
	}
	if len(preV6) > 0 {
		fmt.Fprintf(&b, "add rule inet %s %s ip6 daddr . tcp sport . tcp dport @%s ct state new,invalid tcp flags & ack == ack accept\n", tableName, chainName, preInboundV6Set)
	}
	writeFreshDenies(&b, chainName, opts, len(dohBlockV4) > 0, len(dohBlockV6) > 0, portDeny, "drop")
	writePortScopedRules(&b, chainName, portAllow, "accept")
	fmt.Fprintf(&b, "add rule inet %s %s ip daddr @%s accept\n", tableName, chainName, dynAllowV4Set)
	fmt.Fprintf(&b, "add rule inet %s %s ip6 daddr @%s accept\n", tableName, chainName, dynAllowV6Set)
	fmt.Fprintf(&b, "add rule inet %s %s ip daddr @%s accept\n", tableName, chainName, allowV4Set)
	fmt.Fprintf(&b, "add rule inet %s %s ip6 daddr @%s accept\n", tableName, chainName, allowV6Set)
	if chainPolicy == "drop" {
		fmt.Fprintf(&b, "add rule inet %s %s drop\n", tableName, chainName)
	}

	return b.String(), nil
}

// Use the same admission denies for fresh traffic and the ordinary DNS bypass.
// The latter returns to inherited established keeps on a match.
func writeFreshDenies(b *strings.Builder, chain string, opts Options, dohV4, dohV6 bool, portDeny []policy.PortScopedRule, verb string) {
	if opts.BlockDoT {
		fmt.Fprintf(b, "add rule inet %s %s tcp dport 853 %s\n", tableName, chain, verb)
		fmt.Fprintf(b, "add rule inet %s %s udp dport 853 %s\n", tableName, chain, verb)
	}
	if opts.BlockDoH443 {
		if !dohV4 && !dohV6 {
			fmt.Fprintf(b, "add rule inet %s %s tcp dport 443 %s\n", tableName, chain, verb)
		}
		if dohV4 {
			fmt.Fprintf(b, "add rule inet %s %s ip daddr @%s tcp dport 443 %s\n", tableName, chain, dohBlockV4Set, verb)
		}
		if dohV6 {
			fmt.Fprintf(b, "add rule inet %s %s ip6 daddr @%s tcp dport 443 %s\n", tableName, chain, dohBlockV6Set, verb)
		}
	}
	writePortScopedRules(b, chain, portDeny, verb)
	fmt.Fprintf(b, "add rule inet %s %s ip daddr @%s %s\n", tableName, chain, denyV4Set, verb)
	fmt.Fprintf(b, "add rule inet %s %s ip6 daddr @%s %s\n", tableName, chain, denyV6Set, verb)
}

func writeEstablishedTargets(b *strings.Builder, addrs []netip.Addr, prefixes []netip.Prefix, ports []EstablishedPortDrop, verb string) {
	for _, addr := range addrs {
		writeEstablishedAddrRule(b, addr, verb)
	}
	for _, pfx := range prefixes {
		writeEstablishedPrefixRule(b, pfx, verb)
	}
	for _, pd := range ports {
		writeEstablishedPortRule(b, pd, verb)
	}
}

func establishedMatchVerdict(verb string) string {
	if verb == "drop" {
		return "ct direction original ct state established,related drop"
	}
	return "ct state established,related " + verb
}

func writeEstablishedAddrRule(b *strings.Builder, addr netip.Addr, verb string) {
	if !addr.IsValid() {
		return
	}
	addr = addr.Unmap()
	clause := establishedMatchVerdict(verb)
	if addr.Is4() {
		fmt.Fprintf(b, "add rule inet %s %s ip daddr %s %s\n", tableName, chainName, addr, clause)
	} else if addr.Is6() {
		fmt.Fprintf(b, "add rule inet %s %s ip6 daddr %s %s\n", tableName, chainName, addr, clause)
	}
}

func writeEstablishedPrefixRule(b *strings.Builder, pfx netip.Prefix, verb string) {
	if !pfx.IsValid() {
		return
	}
	pfx = pfx.Masked()
	clause := establishedMatchVerdict(verb)
	if pfx.Addr().Is4() {
		fmt.Fprintf(b, "add rule inet %s %s ip daddr %s %s\n", tableName, chainName, pfx, clause)
	} else if pfx.Addr().Is6() {
		fmt.Fprintf(b, "add rule inet %s %s ip6 daddr %s %s\n", tableName, chainName, pfx, clause)
	}
}

func writeEstablishedPortRule(b *strings.Builder, pd EstablishedPortDrop, verb string) {
	members := make([]string, 0, len(pd.Ports)+len(pd.Ranges))
	for _, port := range pd.Ports {
		members = append(members, fmt.Sprintf("%d", port))
	}
	for _, rg := range pd.Ranges {
		members = append(members, fmt.Sprintf("%d-%d", rg.Lo, rg.Hi))
	}
	if len(members) == 0 {
		return
	}
	portsClause := strings.Join(members, ", ")
	clause := establishedMatchVerdict(verb)
	switch {
	case pd.Addr.IsValid():
		addr := pd.Addr.Unmap()
		daddr := "ip daddr"
		if addr.Is6() {
			daddr = "ip6 daddr"
		}
		fmt.Fprintf(b, "add rule inet %s %s %s %s tcp dport { %s } %s\n",
			tableName, chainName, daddr, addr, portsClause, clause)
		if pd.UDP {
			fmt.Fprintf(b, "add rule inet %s %s %s %s udp dport { %s } %s\n",
				tableName, chainName, daddr, addr, portsClause, clause)
		}
	case pd.Prefix.IsValid():
		pfx := pd.Prefix.Masked()
		daddr := "ip daddr"
		if pfx.Addr().Is6() {
			daddr = "ip6 daddr"
		}
		fmt.Fprintf(b, "add rule inet %s %s %s %s tcp dport { %s } %s\n",
			tableName, chainName, daddr, pfx, portsClause, clause)
	default:
		fmt.Fprintf(b, "add rule inet %s %s tcp dport { %s } %s\n",
			tableName, chainName, portsClause, clause)
	}
}

func writeElements(b *strings.Builder, setName string, elems []string) {
	if len(elems) == 0 {
		return
	}
	fmt.Fprintf(b, "add element inet %s %s { %s }\n", tableName, setName, strings.Join(elems, ", "))
}

// writePortScopedRules emits one "add rule" line per rule, preserving
// declaration order. A rule with no Target applies to all destinations
// (bare "tcp dport { ... }" covers both address families); the dport set
// mixes ports and lo-hi intervals. TCP only, except that a rule for a DNS
// resolver endpoint (UDP set) also covers UDP.
func writePortScopedRules(b *strings.Builder, chain string, rules []policy.PortScopedRule, verb string) {
	for _, r := range rules {
		members := make([]string, 0, len(r.Ports)+len(r.Ranges))
		for _, port := range r.Ports {
			members = append(members, fmt.Sprintf("%d", port))
		}
		for _, rg := range r.Ranges {
			members = append(members, fmt.Sprintf("%d-%d", rg.Lo, rg.Hi))
		}
		portsClause := strings.Join(members, ", ")
		if r.Target == "" {
			fmt.Fprintf(b, "add rule inet %s %s tcp dport { %s } %s\n", tableName, chain, portsClause, verb)
			continue
		}
		daddr := "ip daddr"
		if r.IsV6 {
			daddr = "ip6 daddr"
		}
		fmt.Fprintf(b, "add rule inet %s %s %s %s tcp dport { %s } %s\n", tableName, chain, daddr, r.Target, portsClause, verb)
		if r.UDP {
			fmt.Fprintf(b, "add rule inet %s %s %s %s udp dport { %s } %s\n", tableName, chain, daddr, r.Target, portsClause, verb)
		}
	}
}

func defaultRunner(ctx context.Context, script string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	return runNftCommand(ctx, cmd)
}

func runNftCommand(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, &ApplyError{Effect: ApplyUnchanged, Err: err}
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return output.Bytes(), &ApplyError{Effect: ApplyUnchanged, Err: fmt.Errorf("nft start failed: %w (output: %s)", err, strings.TrimSpace(output.String()))}
	}
	// A nonzero exit or diagnostic text cannot prove that no kernel operation
	// ran. Wait also reports cancellation, signals and I/O-copy failures.
	if err := cmd.Wait(); err != nil {
		return output.Bytes(), &ApplyError{Effect: ApplyUnknown, Err: fmt.Errorf("nft apply failed: %w (output: %s)", err, strings.TrimSpace(output.String()))}
	}
	return output.Bytes(), nil
}

var deleteTableRegexCache sync.Map

// deleteTableStatement matches `delete table inet <table>` naming the whole
// table, so the statement for "opensandbox" does not also match
// "opensandbox-fast-sandbox".
func deleteTableStatement(table string) *regexp.Regexp {
	if cached, ok := deleteTableRegexCache.Load(table); ok {
		return cached.(*regexp.Regexp)
	}
	compiled := regexp.MustCompile(`delete table inet ` + regexp.QuoteMeta(table) + `(?:[^A-Za-z0-9_./-]|$)`)
	actual, _ := deleteTableRegexCache.LoadOrStore(table, compiled)
	return actual.(*regexp.Regexp)
}

// IsMissingTableError reports whether a batch failed because its
// `delete table inet <table>` line targets a table that does not exist yet
// (first start, or a reset that already removed it).
func IsMissingTableError(err error, table string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file or directory") && deleteTableStatement(strings.ToLower(table)).MatchString(msg)
}

// RemoveDeleteTableLine drops the `delete table inet <table>` line, and blank
// lines, so a batch that failed on a missing table can be retried.
func RemoveDeleteTableLine(script, table string) string {
	statement := deleteTableStatement(table)
	lines := strings.Split(script, "\n")
	var filtered []string
	for _, l := range lines {
		if loc := statement.FindStringIndex(l); loc != nil && loc[0] == 0 {
			continue
		}
		if strings.TrimSpace(l) == "" {
			continue
		}
		filtered = append(filtered, l)
	}
	return strings.Join(filtered, "\n")
}
