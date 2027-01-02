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

// Package fastsandboxnft applies source-IP-scoped enforcement in the Fast Sandbox Pod namespace.
// Bridge netfilter reports the bridge as ingress device, so dispatch cannot match the sandbox veth.
// Source-IP integrity relies on IPAM and withholding NET_ADMIN/NET_RAW from sandboxes.
// Explicit forward accepts can bypass IP postrouting in this topology; mark allowed traffic in prerouting and drop unmarked traffic.
// Mark 0x2 is distinct from DNS proxy SO_MARK 0x1; DNATed MITM traffic is enforced through INPUT.
package fastsandboxnft

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// TableName is the fast-sandbox-profile nftables table, kept distinct from the
// sidecar profile's "opensandbox" table (the two profiles never run in the
// same process, but distinct names make a stale leftover impossible to
// confuse with live rules).
const TableName = constants.NftTableFastSandbox

const (
	dispatchChain    = "dispatch"
	dispatchPriority = 0
	// markChain is the shared prerouting hook chain where per-subject allow
	// marks are set (see the package comment: the forward path never accepts
	// explicitly — it only drops, so bridge topologies keep routing). The
	// name avoids the nft keyword `mark` (chain names cannot be keywords).
	markChain    = "marking"
	markPriority = 0
	allowMark    = constants.FastSandboxAllowMarkValue // distinct from the DNS proxy's SO_MARK 0x1 bypass
	// inputChain is the authoritative enforcement layer for MITM traffic:
	// intercepted HTTP(S) is DNATed to the shared mitmproxy port and
	// delivered locally, so it never traverses the forward hook. The input
	// chain (policy accept, matching ONLY ct-status-DNAT packets) runs the
	// same subject policy on the conntrack ORIGINAL destination — a
	// compromised sandbox flushing its own OUTPUT table cannot bypass the
	// authoritative layers, and Pod's own traffic never matches (no DNAT).
	inputChain     = "input"
	inputPriority  = 0
	dynSetTimeoutS = 360

	// Master verdict maps and MITM direct-gateway drop sets give O(1) packet
	// dispatch and O(1) per-subject removal (delete element + delete chain +
	// delete set in one plain `nft -f -` transaction, without rebuilding the
	// whole table or invoking `nft -a -e` handle dumps).
	dispatchV4Map   = "dispatch_v4"
	dispatchV6Map   = "dispatch_v6"
	markingV4Map    = "marking_v4"
	markingV6Map    = "marking_v6"
	mitmInputV4Map  = "mitm_input_v4"
	mitmInputV6Map  = "mitm_input_v6"
	mitmGwDropV4Set = "mitm_gw_drop_v4"
	mitmGwDropV6Set = "mitm_gw_drop_v6"

	dohBlockV4Set = "doh_block_v4"
	dohBlockV6Set = "doh_block_v6"

	upstreamProxyV4Set = "upstream_proxy_v4"
	upstreamProxyV6Set = "upstream_proxy_v6"
)

// Runner executes an nft script; nil selects DefaultRunner.
type Runner func(ctx context.Context, script string) ([]byte, error)

var (
	defaultNetlinkRunner         = nftnetlink.NewRunner(cliRunner)
	defaultCompiledNetlinkRunner = nftnetlink.NewCompiledRunner(cliRunner)
)

func cliRunner(ctx context.Context, script string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("nft apply failed: %w (output: %s)", err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

// DefaultRunner runs hot-path scripts via direct netlink with `nft -f -` fallback.
func DefaultRunner(ctx context.Context, script string) ([]byte, error) {
	return defaultNetlinkRunner(ctx, script)
}

// ErrUnknownSubject is returned when an operation targets a subject whose
// deny-first rules have not been installed yet.
var ErrUnknownSubject = fmt.Errorf("fastsandboxnft: subject rules not installed")

// ErrLeaseRejected is returned when a DNS answer that was in flight during a
// rule change (overlay tightened, or the subject reverted to deny-first)
// carries a domain the installed policy no longer authorizes.
var ErrLeaseRejected = fmt.Errorf("fastsandboxnft: DNS lease rejected by the installed policy")

// Options carries fast-sandbox-profile-wide enforcement toggles, applied to
// every table (re)build; ApplyAlwaysRulesReload also re-swaps
// PortFloorDenyRanges at runtime.
type Options struct {
	DropTelemetry *droptelemetry.Runtime
	// SubjectQuarantine enables persistent early hooks; state is loaded before reset.
	SubjectQuarantine bool
	Quarantined       map[subject.Subject]netip.Addr
	QuarantineStatus  func(subject.Subject) (bool, error)

	// BlockDoH443 drops TCP 443 to the DoH blocklist (or all TCP 443 when
	// no blocklist is provided — strict mode). Same semantics as the sidecar
	// profile's OPENSANDBOX_EGRESS_BLOCK_DOH_443: the rules are global, in
	// the master dispatch chain, so they apply to every subject regardless
	// of policy.
	BlockDoH443 bool
	// DoHBlocklistV4/V6 are IP/CIDR lists of known DoH endpoints (from
	// OPENSANDBOX_EGRESS_DOH_BLOCKLIST); tcp 443 to them is dropped.
	DoHBlocklistV4 []string
	DoHBlocklistV6 []string
	// MitmRedirectPort is the shared mitmproxy port that intercepted
	// HTTP(S) is DNATed to. DNATed traffic is delivered locally (INPUT), so
	// the forward hook never sees it; the input enforcement chain (below)
	// executes the same policy on it using the conntrack ORIGINAL
	// destination. 0 disables the input chain entirely (no MITM).
	MitmRedirectPort int
	// UpstreamProxy, when set, drops the chained upstream CONNECT proxy
	// endpoint for EVERY subject profile-wide (forward and — with MITM —
	// input path), ahead of the per-subject chains. The mitmdump dial is
	// locally generated and never policed by this table (the profile
	// installs no OUTPUT enforcement), so no accept-side exception is
	// needed; the drop is the source-IP-model equivalent of the sidecar
	// profile's uid-scoped upstream rules.
	UpstreamProxy *UpstreamProxyEndpoint
	// PortFloorDenyRanges carries the platform port cap (reachable.ports.cap
	// complement), enforced profile-wide in the master chains.
	PortFloorDenyRanges []policy.PortRange
}

// installedSubject tracks the enforcement state the applier owns in memory;
// it is the source for table rebuilds (subject removal) and the idempotency
// guard for deny-first installs.
type installedSubject struct {
	att actionhandler.NetworkAttachment
	pol *policy.NetworkPolicy // nil while denying
}

// Applier applies per-subject rules to table TableName. All methods are safe
// for concurrent use; each operation is one atomic nft transaction.
type Applier struct {
	mu                sync.Mutex
	run               Runner
	runPolicyCompiled nftnetlink.CompiledRunner
	runElemCompiled   nftnetlink.CompiledRunner
	opts              Options
	tableReady        bool
	subjects          map[subject.Subject]installedSubject
	quarantined       map[subject.Subject]netip.Addr

	// Per-subject dynamic-lease mirror used by the connection refresh loop
	// (refresh.go): which IPs each subject's dyn sets currently authorize and
	// when they expire. Kept in sync by AddResolvedIPs and cleared on
	// deny-first resets and unloads.
	states     map[subject.Subject]*refreshState
	conntrack  func(context.Context) ([]conntrackEntry, error) // injectable for tests
	now        func() time.Time                                // injectable for tests
	sandboxMir func(context.Context, subject.Subject, []nftables.ResolvedIP) error

	// upstreamIPs mirrors the DNS-learned upstream-proxy drop-set elements
	// and counts successful refreshes missing each address. Elements are
	// permanent; SyncUpstreamProxyIPs owns expiry, not kernel timeouts. Rebuilds
	// (subject removal, startup reset) re-seed them deterministically
	// instead of losing the hostname containment until the next refresh
	// tick. Literal endpoints are not mirrored: they are re-emitted from
	// Options on every rebuild.
	upstreamIPs map[netip.Addr]uint8

	// upstreamSeedTimeout bounds the first-seed retry window of
	// SeedUpstreamProxyIPs (injectable for tests). Past it the caller
	// fails startup: fail closed, like every other initialization step.
	upstreamSeedTimeout time.Duration

	// ruleCount incrementally mirrors the sum of telemetry.NftRuleCountFromPolicy
	// across all installed subjects so hot-path updates stay O(1) instead of O(N).
	ruleCount int64

	// policyBatchMu coordinates leader-follower micro-batching for concurrent
	// ApplyPolicy mutations across distinct subjects. When a single caller
	// arrives, it immediately leads with zero artificial delay; while a netlink
	// commit is in flight, concurrent callers queue and commit together in one
	// NFNL_MSG_BATCH transaction (bounded by maxPolicyBatch and wire bytes).
	policyBatchMu     sync.Mutex
	policyBatchActive bool
	policyBatchQueue  []*policyBatchReq
	maxPolicyBatch    int
	maxPolicyBytes    int

	// Refresh chunk bounds keep periodic connection refresh ticks within the
	// direct netlink wire budget and release a.mu between chunks so policy
	// mutations and DNS AddResolvedIPs can interleave without long stalls.
	maxRefreshBatch   int
	maxRefreshBytes   int
	afterRefreshChunk func() // injectable for tests; runs between chunks with a.mu unlocked
}

const defaultMaxPolicyBatch = 16

type policyBatchReq struct {
	ctx      context.Context
	subj     subject.Subject
	pol      *policy.NetworkPolicy
	done     chan error
	lead     chan struct{}
	popped   bool
	isLeader bool
}

type preparedPolicyReq struct {
	req        *policyBatchReq
	fragment   string
	compiled   nftnetlink.CompiledBatch
	compiledOK bool
}

// NewApplier returns an Applier using r (nil selects DefaultRunner). Pass
// Options (DoH-443 blocking) to enable profile-wide master-chain rules.
func NewApplier(r Runner, opts ...Options) *Applier {
	useDefaultRunner := r == nil
	if useDefaultRunner {
		r = DefaultRunner
	}
	a := &Applier{
		run:                 r,
		subjects:            make(map[subject.Subject]installedSubject),
		states:              make(map[subject.Subject]*refreshState),
		upstreamIPs:         make(map[netip.Addr]uint8),
		upstreamSeedTimeout: upstreamProxySeedTimeout,
		conntrack:           readConntrack,
		now:                 time.Now,
		maxPolicyBatch:      defaultMaxPolicyBatch,
		maxPolicyBytes:      nftnetlink.MaxBatchWireBytes,
		maxRefreshBatch:     defaultMaxRefreshBatch,
		maxRefreshBytes:     nftnetlink.MaxBatchWireBytes,
	}
	if len(opts) > 0 {
		a.opts = opts[0]
	}
	if a.opts.SubjectQuarantine {
		a.quarantined = make(map[subject.Subject]netip.Addr, len(a.opts.Quarantined))
		for subj, ip := range a.opts.Quarantined {
			a.quarantined[subj] = ip.Unmap()
		}
	}
	if a.opts.DropTelemetry != nil {
		a.run = func(ctx context.Context, script string) ([]byte, error) {
			return a.opts.DropTelemetry.Wrap(droptelemetry.Runner(r), dropReasons(script))(ctx, script)
		}
	}
	if useDefaultRunner {
		// Dynamic set element updates preserve counters and skip DropTelemetry
		// rewriting; policy rule swaps only bypass DropTelemetry when disabled.
		a.runElemCompiled = defaultCompiledNetlinkRunner
		if !a.opts.DropTelemetry.Enabled() {
			a.runPolicyCompiled = defaultCompiledNetlinkRunner
		}
	}
	return a
}

// ApplyReset atomically swaps the ruleset for an EMPTY master drop chain:
// the drop-by-default dispatch chain (with its established/DoT rules) stays
// installed with no subjects, so unregistered sources remain denied while the
// handler replays bindings after an egress restart — the fail-closed
// guarantee must not have a window where the hook is gone. Recovery protocol:
// the caller must reset before serving action requests at startup, so stale
// rules from a previous egress generation can never carry old policy into a
// new sandbox. A missing table is not an error (fallback retry without the
// delete line).
func (a *Applier) ApplyReset(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx, finish := a.opts.DropTelemetry.BeginReplacement(ctx)
	defer finish()
	var b strings.Builder
	if err := a.writeTableHeader(&b, nil); err != nil {
		return err
	}
	if err := a.applyWithMissingTableFallback(ctx, b.String()); err != nil {
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpReset)
		return err
	}
	a.tableReady = true
	a.subjects = make(map[subject.Subject]installedSubject)
	a.states = make(map[subject.Subject]*refreshState)
	a.ruleCount = 0
	telemetry.SetNftablesRuleCount(0)
	telemetry.RecordNftablesUpdate()
	return nil
}

// recomputeRuleCountLocked recalculates ruleCount from scratch after a
// whole-table reload. Per-subject mutations adjust ruleCount incrementally.
func (a *Applier) recomputeRuleCountLocked() {
	var total int64
	for _, inst := range a.subjects {
		if inst.pol != nil {
			total += telemetry.NftRuleCountFromPolicy(inst.pol)
		}
	}
	a.ruleCount = total
	telemetry.SetNftablesRuleCount(total)
}

func (a *Applier) adjustRuleCountLocked(oldPol, newPol *policy.NetworkPolicy) {
	if oldPol != nil {
		a.ruleCount -= telemetry.NftRuleCountFromPolicy(oldPol)
	}
	if newPol != nil {
		a.ruleCount += telemetry.NftRuleCountFromPolicy(newPol)
	}
	if a.ruleCount < 0 {
		a.ruleCount = 0
	}
}

// applyWithMissingTableFallback runs the script; if the batch fails because
// `delete table` targets a missing table (e.g. first boot, or a prior reset
// already removed it), retry without the delete line, with the same helpers
// as the sidecar manager's fallback.
func (a *Applier) applyWithMissingTableFallback(ctx context.Context, script string) error {
	if _, err := a.run(ctx, script); err == nil {
		return nil
	} else if nftables.IsMissingTableError(err, TableName) {
		if ctx.Err() != nil {
			return err
		}
		ctx, finish := a.opts.DropTelemetry.BeginReplacement(ctx)
		defer finish()
		if fallback := nftables.RemoveDeleteTableLine(script, TableName); fallback != script {
			if _, retryErr := a.run(ctx, fallback); retryErr == nil {
				return nil
			}
		}
		return err
	} else {
		return err
	}
}

// ApplyDenyFirst registers a subject in deny-first state: empty static sets,
// drop policy chain, and a dispatch rule keyed on the sandbox source IP
// (the dispatch key; see the package comment for why iifname is not used).
// The first call also installs the master dispatch chain.
//
// Re-registration (e.g. a fencing rebind, where the controller re-observes
// the same subject): the subject is force-reset to deny-first — chain, static
// sets, and DNS-learned dynamic leases are wiped — so a previous sandbox's
// policy can never carry into a new sandbox. (Registry + DNS already fail
// closed on rebind; this closes the nft layer, which keeps the old allow sets
// otherwise.)
func (a *Applier) ApplyDenyFirst(ctx context.Context, s subject.Subject, att actionhandler.NetworkAttachment) error {
	return a.ApplyDenyFirstWithExtra(ctx, s, att, "")
}

// ApplyDenyFirstWithExtra installs deny-first rules for s and, when extraScript
// is non-empty, appends it to the same atomic nft -f - transaction (used to
// fold O(1) MITM set/map element updates into the deny-first batch).
func (a *Applier) ApplyDenyFirstWithExtra(ctx context.Context, s subject.Subject, att actionhandler.NetworkAttachment, extraScript string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	att = normalizeAttachment(att)
	var b strings.Builder
	if !a.tableReady {
		var finish func()
		ctx, finish = a.opts.DropTelemetry.BeginReplacement(ctx)
		defer finish()
		if err := a.writeTableHeader(&b, &s); err != nil {
			return err
		}
	}
	if prev, ok := a.subjects[s]; ok {
		if err := writeSubjectResetFragment(&b, s, prev.att, att, a.opts.MitmRedirectPort); err != nil {
			return err
		}
	} else {
		if err := writeSubjectDenyFirstFragment(&b, s, att, a.opts.MitmRedirectPort); err != nil {
			return err
		}
	}
	quarantined := false
	if a.opts.SubjectQuarantine {
		if err := a.checkQuarantineOwner(s, att.IP); err != nil {
			return err
		}
		_, quarantined = a.quarantined[s]
		if a.opts.QuarantineStatus != nil {
			persisted, err := a.opts.QuarantineStatus(s)
			if err != nil {
				return err
			}
			// Rebinding cannot release an existing fence; only retirement can.
			if quarantined && !persisted {
				return fmt.Errorf("quarantine status missing for isolated subject %s", s)
			}
			quarantined = persisted
		}
		if old, ok := a.quarantined[s]; ok && a.tableReady && old != att.IP {
			writeQuarantineElement(&b, "delete", old)
		}
		if quarantined {
			writeQuarantineElement(&b, "add", att.IP)
		}
	}
	if extraScript != "" {
		b.WriteString(extraScript)
	}
	if err := a.applyWithMissingTableFallback(ctx, b.String()); err != nil {
		// The batch is atomic: on failure nothing was installed, so keep the
		// flag consistent (the controller retries).
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpDenyFirst)
		return err
	}
	a.tableReady = true
	prevPol := a.subjects[s].pol
	a.subjects[s] = installedSubject{att: att}
	if quarantined {
		a.quarantined[s] = att.IP
	} else {
		delete(a.quarantined, s)
	}
	delete(a.states, s) // deny-first: no policy, no leases (nft dyn sets were flushed)
	a.adjustRuleCountLocked(prevPol, nil)
	telemetry.SetNftablesRuleCount(a.ruleCount)
	telemetry.RecordNftablesUpdate()
	return nil
}

// ApplyPolicy swaps a subject's static sets and chain content atomically in
// one transaction; dynamic DNS-learned sets are untouched. Deny-first
// subjects move to active only via this call.
//
// Concurrent calls for distinct subjects automatically coalesce into a single
// netlink batch (bounded by item count and wire bytes) with per-subject
// fallback on batch error so an individual failure never aborts unrelated
// subjects.
func (a *Applier) ApplyPolicy(ctx context.Context, s subject.Subject, pol *policy.NetworkPolicy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pol == nil {
		pol = policy.DefaultDenyPolicy()
	}
	req := &policyBatchReq{
		ctx:  ctx,
		subj: s,
		pol:  pol,
		done: make(chan error, 1),
		lead: make(chan struct{}, 1),
	}

	a.policyBatchMu.Lock()
	a.policyBatchQueue = append(a.policyBatchQueue, req)
	leader := !a.policyBatchActive
	if leader {
		a.policyBatchActive = true
		req.isLeader = true
	}
	a.policyBatchMu.Unlock()

	if leader {
		a.runOnePolicyBatch()
		return <-req.done
	}
	select {
	case err := <-req.done:
		return err
	case <-req.lead:
		a.runOnePolicyBatch()
		return <-req.done
	case <-ctx.Done():
		a.policyBatchMu.Lock()
		if !req.popped {
			if idx := slices.Index(a.policyBatchQueue, req); idx >= 0 {
				a.policyBatchQueue = slices.Delete(a.policyBatchQueue, idx, idx+1)
			}
			if req.isLeader {
				a.handoffPolicyBatchLeaderLocked()
			}
			a.policyBatchMu.Unlock()
			return ctx.Err()
		}
		a.policyBatchMu.Unlock()
		// Already popped into an active batch: wait for the batch outcome (and
		// honor leadership handoff if returned to remaining) so caller return
		// and persistence rollback stay strictly synchronized with kernel state.
		select {
		case err := <-req.done:
			return err
		case <-req.lead:
			a.runOnePolicyBatch()
			return <-req.done
		}
	}
}

func (a *Applier) runOnePolicyBatch() {
	// Acquire and release a.mu for one batch so barrier operations (Remove,
	// ApplyDenyFirst, ApplyAlwaysRulesReload, AddResolvedIPs) interleave
	// fairly, and hand off leadership to the next queued waiter so the initial
	// leader returns immediately after its own batch completes.
	a.mu.Lock()
	batch := a.popPolicyBatchLocked()
	if len(batch) > 0 {
		a.commitPolicyBatchLocked(batch)
	}
	a.mu.Unlock()

	a.policyBatchMu.Lock()
	a.handoffPolicyBatchLeaderLocked()
	a.policyBatchMu.Unlock()
}

func (a *Applier) handoffPolicyBatchLeaderLocked() {
	if len(a.policyBatchQueue) == 0 {
		a.policyBatchActive = false
		return
	}
	next := a.policyBatchQueue[0]
	next.isLeader = true
	select {
	case next.lead <- struct{}{}:
	default:
	}
}

func (a *Applier) popPolicyBatchLocked() []preparedPolicyReq {
	a.policyBatchMu.Lock()
	pending := a.policyBatchQueue
	a.policyBatchQueue = nil
	for _, req := range pending {
		req.popped = true
	}
	a.policyBatchMu.Unlock()

	if len(pending) == 0 {
		return nil
	}

	maxItems := a.maxPolicyBatch
	if maxItems <= 0 {
		maxItems = defaultMaxPolicyBatch
	}
	maxBytes := a.maxPolicyBytes
	if maxBytes <= 0 {
		maxBytes = nftnetlink.MaxBatchWireBytes
	}

	prepared := make([]preparedPolicyReq, 0, min(len(pending), maxItems))
	seen := make(map[subject.Subject]struct{}, min(len(pending), maxItems))
	var (
		remaining     []*policyBatchReq
		batchBytes    = nftnetlink.BatchEnvelopeWireBytes
		batchCompiled = true
	)

	for i, req := range pending {
		if err := req.ctx.Err(); err != nil {
			req.done <- err
			continue
		}
		if _, ok := a.subjects[req.subj]; !ok {
			req.done <- ErrUnknownSubject
			continue
		}
		if _, dup := seen[req.subj]; dup {
			remaining = append(remaining, pending[i:]...)
			break
		}
		var b strings.Builder
		if err := writeSubjectPolicySwapFragment(&b, req.subj, req.pol, a.opts.MitmRedirectPort); err != nil {
			req.done <- err
			continue
		}
		if st := a.states[req.subj]; st != nil && st.hasRevokedDomains(req.pol) {
			fmt.Fprintf(&b, "flush set inet %s %s\n", TableName, dynSetName(req.subj, "v4"))
			fmt.Fprintf(&b, "flush set inet %s %s\n", TableName, dynSetName(req.subj, "v6"))
			writeClampedIPsFragment(&b, req.subj, st.survivingLeases(req.pol, a.now()))
		}
		frag := b.String()
		fragBatch, compileOK, compileErr := nftnetlink.CompileScript(frag)
		fragCompiled := compileErr == nil && compileOK
		fragBytes := 0
		if fragCompiled {
			fragBytes = fragBatch.InnerWireBytes()
		}

		if len(prepared) > 0 {
			// Split before exceeding item limit, wire-byte netlink budget, or
			// mixing a non-netlink script into a direct-netlink batch.
			if len(prepared) >= maxItems || !batchCompiled || !fragCompiled || batchBytes+fragBytes > maxBytes {
				remaining = append(remaining, pending[i:]...)
				break
			}
		} else {
			batchCompiled = fragCompiled
		}
		if fragCompiled {
			batchBytes += fragBytes
		}
		seen[req.subj] = struct{}{}
		prepared = append(prepared, preparedPolicyReq{
			req:        req,
			fragment:   frag,
			compiled:   fragBatch,
			compiledOK: fragCompiled,
		})
	}

	if len(remaining) > 0 {
		requeue := remaining[:0]
		for _, req := range remaining {
			if err := req.ctx.Err(); err != nil {
				req.done <- err
				continue
			}
			requeue = append(requeue, req)
		}
		if len(requeue) > 0 {
			a.policyBatchMu.Lock()
			for _, req := range requeue {
				req.popped = false
				req.isLeader = false
			}
			a.policyBatchQueue = append(requeue, a.policyBatchQueue...)
			a.policyBatchMu.Unlock()
		}
	}
	return prepared
}

func (a *Applier) execPolicyScriptLocked(ctx context.Context, script string, batch nftnetlink.CompiledBatch, batchOK bool) error {
	if a.runPolicyCompiled != nil && batchOK {
		_, err := a.runPolicyCompiled(ctx, script, batch)
		return err
	}
	_, err := a.run(ctx, script)
	return err
}

func (a *Applier) commitPolicyBatchLocked(batch []preparedPolicyReq) {
	if len(batch) == 1 {
		item := batch[0]
		if err := a.execPolicyScriptLocked(item.req.ctx, item.fragment, item.compiled, item.compiledOK); err != nil {
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpStaticApply)
			item.req.done <- err
			return
		}
		a.applyCommittedPolicyLocked(item.req.subj, item.req.pol)
		telemetry.SetNftablesRuleCount(a.ruleCount)
		telemetry.RecordNftablesUpdate()
		item.req.done <- nil
		return
	}

	var combined strings.Builder
	totalLen := 0
	for _, item := range batch {
		totalLen += len(item.fragment)
	}
	combined.Grow(totalLen)
	var compiledBatches []nftnetlink.CompiledBatch
	allCompiled := a.runPolicyCompiled != nil
	if allCompiled {
		compiledBatches = make([]nftnetlink.CompiledBatch, 0, len(batch))
	}
	for _, item := range batch {
		combined.WriteString(item.fragment)
		if allCompiled {
			if !item.compiledOK {
				allCompiled = false
			} else {
				compiledBatches = append(compiledBatches, item.compiled)
			}
		}
	}
	var (
		merged   nftnetlink.CompiledBatch
		mergedOK bool
	)
	if allCompiled {
		merged, mergedOK = nftnetlink.MergeBatches(compiledBatches)
	}

	batchCtx, cancel := batchContext(batch)
	defer cancel()

	if err := a.execPolicyScriptLocked(batchCtx, combined.String(), merged, mergedOK); err == nil {
		for _, item := range batch {
			a.applyCommittedPolicyLocked(item.req.subj, item.req.pol)
			item.req.done <- nil
		}
		telemetry.SetNftablesRuleCount(a.ruleCount)
		telemetry.RecordNftablesUpdate()
		return
	}

	// Batch failed: fall back to per-subject transactions so a single bad
	// subject never aborts unrelated subjects sharing the batch.
	for _, item := range batch {
		if err := item.req.ctx.Err(); err != nil {
			item.req.done <- err
			continue
		}
		if err := a.execPolicyScriptLocked(item.req.ctx, item.fragment, item.compiled, item.compiledOK); err != nil {
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpStaticApply)
			item.req.done <- err
			continue
		}
		a.applyCommittedPolicyLocked(item.req.subj, item.req.pol)
		telemetry.RecordNftablesUpdate()
		item.req.done <- nil
	}
	telemetry.SetNftablesRuleCount(a.ruleCount)
}

func (a *Applier) applyCommittedPolicyLocked(s subject.Subject, pol *policy.NetworkPolicy) {
	inst := a.subjects[s]
	a.adjustRuleCountLocked(inst.pol, pol)
	inst.pol = pol
	a.subjects[s] = inst
	if st := a.states[s]; st != nil {
		st.pruneForPolicy(pol, a.now())
	}
}

func batchContext(batch []preparedPolicyReq) (context.Context, context.CancelFunc) {
	if len(batch) == 0 {
		return context.Background(), func() {}
	}
	if len(batch) == 1 {
		return context.WithCancel(batch[0].req.ctx)
	}
	var (
		allHaveDeadline = true
		latest          time.Time
	)
	for _, item := range batch {
		d, ok := item.req.ctx.Deadline()
		if !ok {
			allHaveDeadline = false
			continue
		}
		if d.After(latest) {
			latest = d
		}
	}
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if allHaveDeadline {
		ctx, cancel = context.WithDeadline(context.Background(), latest)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	var remaining atomic.Int32
	remaining.Store(int32(len(batch)))
	stops := make([]func() bool, 0, len(batch))
	for _, item := range batch {
		stops = append(stops, context.AfterFunc(item.req.ctx, func() {
			if remaining.Add(-1) == 0 {
				cancel()
			}
		}))
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

// AddResolvedIPs adds DNS-learned IPs to a subject's dynamic allow sets with
// a bounded timeout (mirrors the sidecar profile's lease behavior). The
// domain is re-authorized against the installed policy under the same lock
// the always-rule reload rebuilds under, so an answer that was in flight
// while the overlay tightened cannot re-authorize a revoked domain's IP.
// Returns ErrLeaseRejected (expected race outcome, not an nft failure — the
// answer still reaches the client) or ErrUnknownSubject.
func (a *Applier) AddResolvedIPs(ctx context.Context, s subject.Subject, domain string, ips []nftables.ResolvedIP) error {
	if len(ips) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	inst, ok := a.subjects[s]
	if !ok {
		return ErrUnknownSubject
	}
	// Serialized with ApplyAlwaysRulesReload; inst.pol carries the always
	// overlay and Evaluate is what the DNS selector used at query time.
	// Deny-first subjects admit no leases.
	if _, quarantined := a.quarantined[s]; quarantined {
		return ErrLeaseRejected
	}
	if inst.pol == nil || inst.pol.Evaluate(domain) == policy.ActionDeny {
		return ErrLeaseRejected
	}
	clamped := clampResolvedIPs(ips)
	if len(clamped) == 0 {
		return nil
	}
	var b strings.Builder
	writeClampedIPsFragment(&b, s, clamped)
	if b.Len() == 0 {
		return nil
	}
	if _, err := a.run(ctx, b.String()); err != nil {
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpDynamicAdd)
		return err
	}
	a.trackDynamicIPs(s, domain, clamped)
	telemetry.RecordNftablesUpdate()
	return nil
}

// trackDynamicIPs mirrors the just-added leases and their source domain into
// the refresh state, so policy updates and the connection refresh loop can
// revoke or re-authorize dynamic IPs per domain.
func (a *Applier) trackDynamicIPs(s subject.Subject, domain string, ips []clampedResolvedIP) {
	st := a.states[s]
	if st == nil {
		st = &refreshState{}
		a.states[s] = st
	}
	if st.dyn == nil {
		st.dyn = make(map[netip.Addr]time.Time, len(ips))
	}
	normDomain := normalizeLeaseDomain(domain)
	var domainLeases map[netip.Addr]time.Time
	if normDomain != "" {
		if st.domains == nil {
			st.domains = make(map[string]map[netip.Addr]time.Time)
		}
		domainLeases = st.domains[normDomain]
		if domainLeases == nil {
			domainLeases = make(map[netip.Addr]time.Time, len(ips))
			st.domains[normDomain] = domainLeases
		}
	}
	now := a.now()
	for _, r := range ips {
		exp := now.Add(r.ttl)
		if prev, exists := st.dyn[r.addr]; !exists || exp.After(prev) {
			st.dyn[r.addr] = exp
		}
		if domainLeases != nil {
			if prev, exists := domainLeases[r.addr]; !exists || exp.After(prev) {
				domainLeases[r.addr] = exp
			}
		}
	}
}

// Remove deletes a subject's enforcement in one O(1) atomic `nft -f -`
// transaction: remove its master verdict-map/set elements (dropping all
// references to its chains), flush and delete its per-subject chains, then
// delete its per-subject sets. Removing the last subject leaves the fail-closed
// master chains and empty maps intact. If the incremental transaction fails for
// a non-canceled error (e.g. ENOENT/EBUSY after external table desync), Remove
// falls back to a deterministic full table rebuild of the remaining subjects.
//
// The in-memory state mutates only AFTER the transaction commits: a failed
// removal must stay retryable, since a subject forgotten from the map while
// its kernel entries survive would turn the retry into a no-op that blocks
// reuse of the same IP by a successor.
func (a *Applier) Remove(ctx context.Context, s subject.Subject) error {
	return a.remove(ctx, s, false)
}

// RemoveKeepingQuarantine retires policy rules while retaining the isolation
// element until the caller confirms durable marker deletion or finishes rebind.
func (a *Applier) RemoveKeepingQuarantine(ctx context.Context, s subject.Subject) error {
	return a.remove(ctx, s, true)
}

func (a *Applier) remove(ctx context.Context, s subject.Subject, keepQuarantine bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	inst, ok := a.subjects[s]
	qip, quarantined := a.quarantined[s]
	if !ok && (!quarantined || keepQuarantine) {
		return nil
	}
	var b strings.Builder
	if ok {
		writeSubjectRemoveFragment(&b, s, inst.att, a.opts.MitmRedirectPort)
	}
	if quarantined && !keepQuarantine {
		if err := validateQuarantineAddress(qip); err != nil {
			return err
		}
		writeQuarantineElement(&b, "delete", qip)
	}
	if _, err := a.run(ctx, b.String()); err != nil {
		if ctx.Err() != nil {
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpRemove)
			return err
		}
		log.Warnf("fastsandboxnft: incremental remove for %s failed (%v); falling back to full table rebuild", s, err)
		if rebuildErr := a.rebuildWithoutSubjectLocked(ctx, s, keepQuarantine); rebuildErr != nil {
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpRemove)
			return rebuildErr
		}
	}
	delete(a.subjects, s)
	if !keepQuarantine {
		delete(a.quarantined, s)
	}
	delete(a.states, s)
	a.tableReady = true
	a.adjustRuleCountLocked(inst.pol, nil)
	telemetry.SetNftablesRuleCount(a.ruleCount)
	telemetry.RecordNftablesUpdate()
	return nil
}

// rebuildWithoutSubjectLocked atomically replaces the entire table from
// in-memory state excluding s, preserving remaining subjects' policies and
// unexpired DNS leases. Callers must hold a.mu.
func (a *Applier) rebuildWithoutSubjectLocked(ctx context.Context, exclude subject.Subject, keepQuarantine bool) error {
	ctx, finish := a.opts.DropTelemetry.BeginReplacement(ctx)
	defer finish()
	var b strings.Builder
	var omit *subject.Subject
	if !keepQuarantine {
		omit = &exclude
	}
	if err := a.writeTableHeader(&b, omit); err != nil {
		return err
	}
	now := a.now()
	for subj, inst := range a.subjects {
		if subj == exclude {
			continue
		}
		var err error
		if inst.pol == nil {
			err = writeSubjectDenyFirstFragment(&b, subj, inst.att, a.opts.MitmRedirectPort)
		} else {
			err = writeSubjectInitialPolicyFragment(&b, subj, inst.att, inst.pol, a.opts.MitmRedirectPort)
		}
		if err != nil {
			return err
		}
		writeRemainingLeasesFragment(&b, subj, a.states[subj], now)
	}
	return a.applyWithMissingTableFallback(ctx, b.String())
}

// ApplyAlwaysRulesReload rebuilds the whole table (as Remove does) after an
// always-rule reload: the port floor is swapped into the master chains and
// every installed subject re-emitted with the NEW merged policy from pols.
// Subjects the applier holds deny-first (inst.pol == nil) stay deny-first
// even when pols carries a policy for them — a deny-first transition that
// raced the caller's snapshot must never be resurrected by the rebuild.
// Every DNS-learned lease is dropped (sidecar parity): a tightened overlay
// must not keep a revoked domain's IP authorized, and a late DNS answer
// cannot re-admit one — AddResolvedIPs re-authorizes under this same lock.
// Active flows keep passing via the established-state accept; a still-
// allowed domain recovers with the next DNS lookup (the refresh loop renews
// only mirrored leases, never re-learns). In-memory state mutates only after
// the transaction commits, so a failed reload stays retryable.
func (a *Applier) ApplyAlwaysRulesReload(ctx context.Context, portFloor []policy.PortRange, pols map[subject.Subject]*policy.NetworkPolicy) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx, finish := a.opts.DropTelemetry.BeginReplacement(ctx)
	defer finish()
	// Stage the floor into opts so the script builders emit it; revert on
	// failure so the applier state matches what the kernel still enforces.
	previousFloor := a.opts.PortFloorDenyRanges
	a.opts.PortFloorDenyRanges = portFloor
	var b strings.Builder
	if err := a.writeTableHeader(&b, nil); err != nil {
		a.opts.PortFloorDenyRanges = previousFloor
		return err
	}
	for subj, inst := range a.subjects {
		// Kernel truth wins over the caller's snapshot: deny-first stays
		// deny-first (see the doc comment).
		pol := pols[subj]
		if inst.pol == nil {
			pol = nil
		}
		var err error
		if pol == nil {
			err = writeSubjectDenyFirstFragment(&b, subj, inst.att, a.opts.MitmRedirectPort)
		} else {
			err = writeSubjectInitialPolicyFragment(&b, subj, inst.att, pol, a.opts.MitmRedirectPort)
		}
		if err != nil {
			a.opts.PortFloorDenyRanges = previousFloor
			return err
		}
	}
	if err := a.applyWithMissingTableFallback(ctx, b.String()); err != nil {
		a.opts.PortFloorDenyRanges = previousFloor
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpStaticApply)
		return err
	}
	for subj, inst := range a.subjects {
		pol := pols[subj]
		if inst.pol == nil {
			pol = nil
		}
		inst.pol = pol
		a.subjects[subj] = inst
	}
	a.states = make(map[subject.Subject]*refreshState) // leases cleared with the table; the refresh mirror renews, never re-learns
	a.tableReady = true
	a.recomputeRuleCountLocked()
	telemetry.RecordNftablesUpdate()
	return nil
}

// writeTableHeader writes the idempotent table, its master verdict maps/sets,
// the mark hook chain, the master dispatch chain, and (with MITM) the input
// chain. The dispatch chain policy is ACCEPT with an unmarked-drop tail: the
// forward path never issues an explicit accept (bridge-netfilter semantics,
// see the package comment), so allowed traffic is marked in prerouting and
// simply not dropped, while unregistered/deny-first/unmarked traffic is dropped
// by the tail — fail closed. The DoH-443 blocking rules (when enabled) are
// global — they live in the master chain ahead of the dispatch vmaps, so they
// apply to every subject regardless of policy, matching the sidecar profile's
// semantics.
func (a *Applier) writeTableHeader(b *strings.Builder, omitQuarantine *subject.Subject) error {
	fmt.Fprintf(b, "delete table inet %s\n", TableName)
	fmt.Fprintf(b, "add table inet %s\n", TableName)
	if a.opts.SubjectQuarantine {
		if err := a.writeQuarantineHeader(b, omitQuarantine); err != nil {
			return err
		}
	}
	fmt.Fprintf(b, "add map inet %s %s { type ipv4_addr : verdict; }\n", TableName, dispatchV4Map)
	fmt.Fprintf(b, "add map inet %s %s { type ipv6_addr : verdict; }\n", TableName, dispatchV6Map)
	fmt.Fprintf(b, "add map inet %s %s { type ipv4_addr : verdict; }\n", TableName, markingV4Map)
	fmt.Fprintf(b, "add map inet %s %s { type ipv6_addr : verdict; }\n", TableName, markingV6Map)
	fmt.Fprintf(b, "add chain inet %s %s { type filter hook prerouting priority %d; }\n",
		TableName, markChain, markPriority)
	fmt.Fprintf(b, "add rule inet %s %s ip saddr vmap @%s\n", TableName, markChain, markingV4Map)
	fmt.Fprintf(b, "add rule inet %s %s ip6 saddr vmap @%s\n", TableName, markChain, markingV6Map)
	fmt.Fprintf(b, "add chain inet %s %s { type filter hook forward priority %d; policy accept; }\n",
		TableName, dispatchChain, dispatchPriority)
	if a.opts.UpstreamProxy != nil {
		a.writeUpstreamProxyStatic(b)
	}
	fmt.Fprintf(b, "add rule inet %s %s ct state established,related accept\n", TableName, dispatchChain)
	fmt.Fprintf(b, "add rule inet %s %s tcp dport 853 drop\n", TableName, dispatchChain)
	fmt.Fprintf(b, "add rule inet %s %s udp dport 853 drop\n", TableName, dispatchChain)
	// input enforcement chain for MITM traffic: accept-by-default, only
	// ct-status-DNAT packets (the intercepted HTTP(S) delivered locally) are
	// dispatched. Pod's own traffic is never DNATed, so it never matches.
	if a.opts.MitmRedirectPort > 0 {
		fmt.Fprintf(b, "add map inet %s %s { type ipv4_addr : verdict; }\n", TableName, mitmInputV4Map)
		fmt.Fprintf(b, "add map inet %s %s { type ipv6_addr : verdict; }\n", TableName, mitmInputV6Map)
		fmt.Fprintf(b, "add set inet %s %s { type ipv4_addr . ipv4_addr; }\n", TableName, mitmGwDropV4Set)
		fmt.Fprintf(b, "add set inet %s %s { type ipv6_addr . ipv6_addr; }\n", TableName, mitmGwDropV6Set)
		fmt.Fprintf(b, "add chain inet %s %s { type filter hook input priority %d; policy accept; }\n",
			TableName, inputChain, inputPriority)
		if a.opts.UpstreamProxy != nil {
			a.writeUpstreamProxyInputRules(b)
		}
		fmt.Fprintf(b, "add rule inet %s %s ct state established,related accept\n", TableName, inputChain)
	}
	if a.opts.BlockDoH443 {
		if err := a.writeDoHBlockFragment(b); err != nil {
			return err
		}
	}
	a.writePortFloorFragment(b)
	fmt.Fprintf(b, "add rule inet %s %s ip saddr vmap @%s\n", TableName, dispatchChain, dispatchV4Map)
	fmt.Fprintf(b, "add rule inet %s %s ip6 saddr vmap @%s\n", TableName, dispatchChain, dispatchV6Map)
	writeFailClosedTail(b)
	if a.opts.MitmRedirectPort > 0 {
		fmt.Fprintf(b, "add rule inet %s %s tcp dport %d ct status dnat ip saddr vmap @%s\n",
			TableName, inputChain, a.opts.MitmRedirectPort, mitmInputV4Map)
		fmt.Fprintf(b, "add rule inet %s %s tcp dport %d ct status dnat ip6 saddr vmap @%s\n",
			TableName, inputChain, a.opts.MitmRedirectPort, mitmInputV6Map)
		// Direct (non-DNATed) connections to the gateway MITM port must be
		// dropped so default-allow sandboxes cannot bypass interception. Every
		// subject input chain terminates with accept or drop, so DNATed traffic
		// never falls through to these rules.
		fmt.Fprintf(b, "add rule inet %s %s ip saddr . ip daddr @%s tcp dport %d drop\n",
			TableName, inputChain, mitmGwDropV4Set, a.opts.MitmRedirectPort)
		fmt.Fprintf(b, "add rule inet %s %s ip6 saddr . ip6 daddr @%s tcp dport %d drop\n",
			TableName, inputChain, mitmGwDropV6Set, a.opts.MitmRedirectPort)
	}
	return nil
}

// writePortFloorFragment emits the cap complement as one drop rule per
// master chain. The input rule only fires on MITM-redirected flows
// (tcp dport <MitmRedirectPort>); fsb DNS shares the same DNAT gate
// (REDIRECT to :15353) and must not match, and the original — not the
// redirect — port is evaluated via ct.
func (a *Applier) writePortFloorFragment(b *strings.Builder) {
	if len(a.opts.PortFloorDenyRanges) == 0 {
		return
	}
	members := make([]string, 0, len(a.opts.PortFloorDenyRanges))
	for _, rg := range a.opts.PortFloorDenyRanges {
		members = append(members, fmt.Sprintf("%d-%d", rg.Lo, rg.Hi))
	}
	fmt.Fprintf(b, "add rule inet %s %s tcp dport { %s } drop\n", TableName, dispatchChain, strings.Join(members, ", "))
	if a.opts.MitmRedirectPort > 0 {
		fmt.Fprintf(b,
			"add rule inet %s %s ct status dnat tcp dport %d ct original proto-dst { %s } drop\n",
			TableName, inputChain, a.opts.MitmRedirectPort, strings.Join(members, ", "))
	}
}

// writeFailClosedTail appends the master-chain rule that drops every
// unmarked outbound packet: the forward path only drops (never accepts), so
// per-subject allow/dyn marks set in prerouting are the ONLY way a packet
// passes the tail. Unregistered sources and deny-first subjects carry no
// mark and are denied here (the empty table after ApplyReset therefore stays
// fail-closed). The tail's position relative to the per-subject jumps is
// irrelevant: marked and unmarked packets are disjoint predicates.
func writeFailClosedTail(b *strings.Builder) {
	fmt.Fprintf(b, "add rule inet %s %s meta mark & 0x%x != 0x%x drop\n",
		TableName, dispatchChain, allowMark, allowMark)
}

// writeDoHBlockFragment emits the DoH-443 blocking sets and rules for BOTH
// paths: the forward chain (non-MITM traffic sees the real destination) and
// the input chain (MITM traffic is DNATed; the real destination and port
// come from conntrack). With a blocklist: interval sets + per-family drop
// rules. Without one (strict mode): a bare drop of all tcp 443. Mirrors the
// sidecar manager's BlockDoH443 handling.
func (a *Applier) writeDoHBlockFragment(b *strings.Builder) error {
	if len(a.opts.DoHBlocklistV4) == 0 && len(a.opts.DoHBlocklistV6) == 0 {
		// strict: drop all 443 when enabled but no blocklist provided
		fmt.Fprintf(b, "add rule inet %s %s tcp dport 443 drop\n", TableName, dispatchChain)
		if a.opts.MitmRedirectPort > 0 {
			fmt.Fprintf(b, "add rule inet %s %s ct status dnat meta l4proto tcp ct original proto-dst 443 drop\n", TableName, inputChain)
		}
		return nil
	}
	if len(a.opts.DoHBlocklistV4) > 0 {
		fmt.Fprintf(b, "add set inet %s %s { type ipv4_addr; flags interval; }\n", TableName, dohBlockV4Set)
		if err := writeSetElements(b, dohBlockV4Set, a.opts.DoHBlocklistV4); err != nil {
			return fmt.Errorf("doh blocklist v4: %w", err)
		}
		fmt.Fprintf(b, "add rule inet %s %s ip daddr @%s tcp dport 443 drop\n", TableName, dispatchChain, dohBlockV4Set)
		if a.opts.MitmRedirectPort > 0 {
			fmt.Fprintf(b, "add rule inet %s %s ct status dnat meta l4proto tcp ct original ip daddr @%s ct original proto-dst 443 drop\n",
				TableName, inputChain, dohBlockV4Set)
		}
	}
	if len(a.opts.DoHBlocklistV6) > 0 {
		fmt.Fprintf(b, "add set inet %s %s { type ipv6_addr; flags interval; }\n", TableName, dohBlockV6Set)
		if err := writeSetElements(b, dohBlockV6Set, a.opts.DoHBlocklistV6); err != nil {
			return fmt.Errorf("doh blocklist v6: %w", err)
		}
		fmt.Fprintf(b, "add rule inet %s %s ip6 daddr @%s tcp dport 443 drop\n", TableName, dispatchChain, dohBlockV6Set)
		if a.opts.MitmRedirectPort > 0 {
			fmt.Fprintf(b, "add rule inet %s %s ct status dnat meta l4proto tcp ct original ip6 daddr @%s ct original proto-dst 443 drop\n",
				TableName, inputChain, dohBlockV6Set)
		}
	}
	return nil
}

// writeSubjectDenyFirstFragment installs a subject in deny-first state:
// empty static sets, a drop-only forward chain, NO prerouting marks (the
// master-chain fail-closed tail drops all unmarked outbound), and O(1)
// verdict-map/set elements keyed on the sandbox source IP. Applies against an
// existing table (or right after the header).
func writeSubjectDenyFirstFragment(b *strings.Builder, s subject.Subject, att actionhandler.NetworkAttachment, mitmPort int) error {
	if err := writeSubjectSets(b, s, nil); err != nil {
		return err
	}
	writeSubjectChain(b, s, mitmPort)
	writeDispatchElements(b, s, att, mitmPort)
	writeSubjectForwardDenyRules(b, s, nil, true)
	writeSubjectInputVerdictRules(b, s, nil, mitmPort)
	return nil
}

// writeSubjectInitialPolicyFragment installs a subject with full policy
// content on a fresh table (used by rebuilds).
func writeSubjectInitialPolicyFragment(b *strings.Builder, s subject.Subject, att actionhandler.NetworkAttachment, pol *policy.NetworkPolicy, mitmPort int) error {
	if err := writeSubjectSets(b, s, pol); err != nil {
		return err
	}
	writeSubjectChain(b, s, mitmPort)
	writeDispatchElements(b, s, att, mitmPort)
	writeSubjectForwardDenyRules(b, s, pol, false)
	writeSubjectMarkRules(b, s, pol)
	writeSubjectInputVerdictRules(b, s, pol, mitmPort)
	return nil
}

// writeSubjectResetFragment force-resets an already-installed subject back to
// deny-first: chain and all sets (static + dynamic) are FLUSHED (not deleted —
// the master verdict maps reference the chains, and deleting a referenced
// chain/set fails with EBUSY) and the deny-first content is re-added. If the
// subject moved to a different source IP or gateway, its stale master map/set
// elements are deleted before installing the new attachment's entries so no
// stale key leaks or blocks future O(1) Remove.
func writeSubjectResetFragment(b *strings.Builder, s subject.Subject, prevAtt, att actionhandler.NetworkAttachment, mitmPort int) error {
	fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, subjectChain(s))
	fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, markChainName(s))
	if mitmPort > 0 {
		fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, subjectChainIn(s))
	}
	for _, name := range allSetNames(s) {
		fmt.Fprintf(b, "flush set inet %s %s\n", TableName, name)
	}
	prevIP, newIP := prevAtt.IP.Unmap(), att.IP.Unmap()
	prevGW, newGW := prevAtt.Gateway.Unmap(), att.Gateway.Unmap()
	if prevIP != newIP {
		writeDeleteDispatchElements(b, prevAtt, mitmPort)
	} else if mitmPort > 0 && prevGW != newGW && prevGW.IsValid() && prevGW.Is4() == prevIP.Is4() {
		gwSet := mitmGwDropV6Set
		if prevIP.Is4() {
			gwSet = mitmGwDropV4Set
		}
		fmt.Fprintf(b, "delete element inet %s %s { %s . %s }\n", TableName, gwSet, prevIP, prevGW)
	}
	writeDispatchElements(b, s, att, mitmPort)
	writeSubjectForwardDenyRules(b, s, nil, true)
	writeSubjectInputVerdictRules(b, s, nil, mitmPort)
	return nil
}

// writeSubjectRemoveFragment deletes a single subject in one atomic O(1)
// transaction:
//  1. delete master vmap/set elements referencing the subject's chains,
//  2. flush and delete the subject's chains (releasing references to its sets),
//  3. delete the subject's static and dynamic sets.
func writeSubjectRemoveFragment(b *strings.Builder, s subject.Subject, att actionhandler.NetworkAttachment, mitmPort int) {
	writeDeleteDispatchElements(b, att, mitmPort)
	fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, subjectChain(s))
	fmt.Fprintf(b, "delete chain inet %s %s\n", TableName, subjectChain(s))
	fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, markChainName(s))
	fmt.Fprintf(b, "delete chain inet %s %s\n", TableName, markChainName(s))
	if mitmPort > 0 {
		fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, subjectChainIn(s))
		fmt.Fprintf(b, "delete chain inet %s %s\n", TableName, subjectChainIn(s))
	}
	for _, name := range allSetNames(s) {
		fmt.Fprintf(b, "delete set inet %s %s\n", TableName, name)
	}
}

// writeSubjectPolicySwapFragment atomically replaces a subject's chain rules
// and static set elements. The chain and set objects are FLUSHED, not
// deleted: the master-chain dispatch rule references the chain (and the
// verdict rules reference the sets), and deleting referenced objects fails
// with EBUSY. Dynamic DNS-learned sets and the dispatch rules are untouched.
// Regular chains have no policy, so re-adding the rules after the flush is a
// complete swap; the prerouting mark chain is flushed and rebuilt alongside
// (a default-action change flips the mark strategy).
func writeSubjectPolicySwapFragment(b *strings.Builder, s subject.Subject, pol *policy.NetworkPolicy, mitmPort int) error {
	fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, subjectChain(s))
	fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, markChainName(s))
	if mitmPort > 0 {
		fmt.Fprintf(b, "flush chain inet %s %s\n", TableName, subjectChainIn(s))
	}
	for _, name := range staticSetNames(s) {
		fmt.Fprintf(b, "flush set inet %s %s\n", TableName, name)
	}
	allowV4, allowV6, denyV4, denyV6 := pol.StaticIPSets()
	if err := writeSetElements(b, allowSetName(s, "v4"), allowV4); err != nil {
		return err
	}
	if err := writeSetElements(b, allowSetName(s, "v6"), allowV6); err != nil {
		return err
	}
	if err := writeSetElements(b, denySetName(s, "v4"), denyV4); err != nil {
		return err
	}
	if err := writeSetElements(b, denySetName(s, "v6"), denyV6); err != nil {
		return err
	}
	writeSubjectForwardDenyRules(b, s, pol, false)
	writeSubjectMarkRules(b, s, pol)
	writeSubjectInputVerdictRules(b, s, pol, mitmPort)
	return nil
}

// writeSubjectSets creates the subject's static (interval) and dynamic
// (timeout) sets; static sets are populated from the policy when non-nil.
func writeSubjectSets(b *strings.Builder, s subject.Subject, pol *policy.NetworkPolicy) error {
	for _, name := range staticSetNames(s) {
		fmt.Fprintf(b, "add set inet %s %s { type %s; flags interval; }\n", TableName, name, ipSetType(name))
	}
	fmt.Fprintf(b, "add set inet %s %s { type ipv4_addr; timeout %ds; }\n", TableName, dynSetName(s, "v4"), dynSetTimeoutS)
	fmt.Fprintf(b, "add set inet %s %s { type ipv6_addr; timeout %ds; }\n", TableName, dynSetName(s, "v6"), dynSetTimeoutS)
	if pol == nil {
		return nil
	}
	allowV4, allowV6, denyV4, denyV6 := pol.StaticIPSets()
	if err := writeSetElements(b, allowSetName(s, "v4"), allowV4); err != nil {
		return err
	}
	if err := writeSetElements(b, allowSetName(s, "v6"), allowV6); err != nil {
		return err
	}
	if err := writeSetElements(b, denySetName(s, "v4"), denyV4); err != nil {
		return err
	}
	if err := writeSetElements(b, denySetName(s, "v6"), denyV6); err != nil {
		return err
	}
	return nil
}

// writeSetElements writes static set elements, normalized first: an interval
// set rejects overlapping entries in one add element ("conflicting intervals
// specified"), e.g. an always-deny host 10.99.0.9 inside a policy deny CIDR
// 10.99.0.0/24. Normalization drops strict subnets (shared with the sidecar's
// nftables manager semantics).
func writeSetElements(b *strings.Builder, setName string, elems []string) error {
	if len(elems) == 0 {
		return nil
	}
	normalized, err := nftables.NormalizeIntervalSet(elems)
	if err != nil {
		return fmt.Errorf("normalize interval set %s: %w", setName, err)
	}
	if len(normalized) == 0 {
		return nil
	}
	fmt.Fprintf(b, "add element inet %s %s { %s }\n", TableName, setName, strings.Join(normalized, ", "))
	return nil
}

// writeSubjectChain creates the subject chains as REGULAR (non-hook) chains:
// nf_tables rejects `jump` to hook-bound chains (EOPNOTSUPP), and subject
// chains are only ever entered through the master dispatch jumps. The
// per-subject prerouting mark chain and the per-subject input chain (MITM)
// are created alongside.
func writeSubjectChain(b *strings.Builder, s subject.Subject, mitmPort int) {
	fmt.Fprintf(b, "add chain inet %s %s\n", TableName, subjectChain(s))
	fmt.Fprintf(b, "add chain inet %s %s\n", TableName, markChainName(s))
	if mitmPort > 0 {
		fmt.Fprintf(b, "add chain inet %s %s\n", TableName, subjectChainIn(s))
	}
}

// writeSubjectForwardDenyRules emits the forward-path subject chain content:
// the deny-set and port-scoped drops ONLY. No accept verdicts exist in the forward path
// (bridge-netfilter semantics — an explicit accept would return the frame to
// the bridge L2 path and drop it); allowed traffic is marked in prerouting
// and simply not dropped by the master-chain tail. denyFirst additionally
// appends a bare drop so a deny-first subject is blocked even before any
// marks could exist.
func writeSubjectForwardDenyRules(b *strings.Builder, s subject.Subject, pol *policy.NetworkPolicy, denyFirst bool) {
	chain := subjectChain(s)
	deny, _ := pol.PortScopedRules()
	writeSubjectPortRules(b, chain, deny, false, "drop")
	fmt.Fprintf(b, "add rule inet %s %s ip daddr @%s drop\n", TableName, chain, denySetName(s, "v4"))
	fmt.Fprintf(b, "add rule inet %s %s ip6 daddr @%s drop\n", TableName, chain, denySetName(s, "v6"))
	if denyFirst {
		fmt.Fprintf(b, "add rule inet %s %s drop\n", TableName, chain)
	}
}

// writeSubjectMarkRules emits the prerouting mark content for a subject:
// default-deny policies mark allow/dyn set members (everything else stays
// unmarked and is dropped by the master-chain tail); default-allow policies
// mark EVERY outbound packet (the deny sets still drop). Deny-first subjects
// carry no mark rules at all.
func writeSubjectMarkRules(b *strings.Builder, s subject.Subject, pol *policy.NetworkPolicy) {
	chain := markChainName(s)
	if pol.DefaultAction == policy.ActionAllow {
		fmt.Fprintf(b, "add rule inet %s %s meta mark set 0x%x\n", TableName, chain, allowMark)
		return
	}
	_, allow := pol.PortScopedRules()
	writeSubjectPortRules(b, chain, allow, false, fmt.Sprintf("meta mark set 0x%x", allowMark))
	fmt.Fprintf(b, "add rule inet %s %s ip daddr @%s meta mark set 0x%x\n", TableName, chain, allowSetName(s, "v4"), allowMark)
	fmt.Fprintf(b, "add rule inet %s %s ip6 daddr @%s meta mark set 0x%x\n", TableName, chain, allowSetName(s, "v6"), allowMark)
	fmt.Fprintf(b, "add rule inet %s %s ip daddr @%s meta mark set 0x%x\n", TableName, chain, dynSetName(s, "v4"), allowMark)
	fmt.Fprintf(b, "add rule inet %s %s ip6 daddr @%s meta mark set 0x%x\n", TableName, chain, dynSetName(s, "v6"), allowMark)
}

// writeSubjectInputVerdictRules emits the INPUT-path (MITM) enforcement: the
// intercepted traffic is DNATed and delivered locally, so it never traverses
// the forward hook. The input chain keeps the full set-based verdicts —
// accept semantics are normal for local delivery, and the conntrack ORIGINAL
// destination is matched. The trailing rule carries the default action: drop
// for default-deny (deny-first and enforcing), accept for default-allow.
func writeSubjectInputVerdictRules(b *strings.Builder, s subject.Subject, pol *policy.NetworkPolicy, mitmPort int) {
	if mitmPort <= 0 {
		return
	}
	in := subjectChainIn(s)
	deny, allow := pol.PortScopedRules()
	writeSubjectPortRules(b, in, deny, true, "drop")
	fmt.Fprintf(b, "add rule inet %s %s ct original ip daddr @%s drop\n", TableName, in, denySetName(s, "v4"))
	fmt.Fprintf(b, "add rule inet %s %s ct original ip6 daddr @%s drop\n", TableName, in, denySetName(s, "v6"))
	writeSubjectPortRules(b, in, allow, true, "accept")
	fmt.Fprintf(b, "add rule inet %s %s ct original ip daddr @%s accept\n", TableName, in, dynSetName(s, "v4"))
	fmt.Fprintf(b, "add rule inet %s %s ct original ip6 daddr @%s accept\n", TableName, in, dynSetName(s, "v6"))
	fmt.Fprintf(b, "add rule inet %s %s ct original ip daddr @%s accept\n", TableName, in, allowSetName(s, "v4"))
	fmt.Fprintf(b, "add rule inet %s %s ct original ip6 daddr @%s accept\n", TableName, in, allowSetName(s, "v6"))
	if pol == nil || pol.DefaultAction == policy.ActionDeny {
		fmt.Fprintf(b, "add rule inet %s %s drop\n", TableName, in)
	} else {
		fmt.Fprintf(b, "add rule inet %s %s accept\n", TableName, in)
	}
}

func writeSubjectPortRules(b *strings.Builder, chain string, rules []policy.PortScopedRule, original bool, verdict string) {
	for _, r := range rules {
		// PortRanges-only rules are the platform cap, already enforced in the master chains.
		if len(r.Ports) == 0 {
			continue
		}
		members := make([]string, 0, len(r.Ports))
		for _, port := range r.Ports {
			members = append(members, fmt.Sprintf("%d", port))
		}
		target := ""
		if r.Target != "" {
			daddr := "ip daddr"
			if r.IsV6 {
				daddr = "ip6 daddr"
			}
			if original {
				daddr = "ct original " + daddr
			}
			target = daddr + " " + r.Target + " "
		}
		dport := "tcp dport"
		if original {
			dport = "meta l4proto tcp ct original proto-dst"
		}
		fmt.Fprintf(b, "add rule inet %s %s %s%s { %s } %s\n", TableName, chain, target, dport, strings.Join(members, ", "), verdict)
	}
}

func normalizeAttachment(att actionhandler.NetworkAttachment) actionhandler.NetworkAttachment {
	if att.IP.IsValid() {
		att.IP = att.IP.Unmap()
	}
	if att.Gateway.IsValid() {
		att.Gateway = att.Gateway.Unmap()
	}
	return att
}

// writeDispatchElements inserts the subject's O(1) master verdict-map and
// MITM direct-gateway drop-set entries.
func writeDispatchElements(b *strings.Builder, s subject.Subject, att actionhandler.NetworkAttachment, mitmPort int) {
	ip := att.IP.Unmap()
	gw := att.Gateway.Unmap()
	if ip.Is4() {
		fmt.Fprintf(b, "add element inet %s %s { %s : jump %s }\n",
			TableName, dispatchV4Map, ip, subjectChain(s))
		fmt.Fprintf(b, "add element inet %s %s { %s : jump %s }\n",
			TableName, markingV4Map, ip, markChainName(s))
		if mitmPort > 0 {
			fmt.Fprintf(b, "add element inet %s %s { %s : jump %s }\n",
				TableName, mitmInputV4Map, ip, subjectChainIn(s))
			if gw.IsValid() && gw.Is4() {
				fmt.Fprintf(b, "add element inet %s %s { %s . %s }\n",
					TableName, mitmGwDropV4Set, ip, gw)
			}
		}
		return
	}
	fmt.Fprintf(b, "add element inet %s %s { %s : jump %s }\n",
		TableName, dispatchV6Map, ip, subjectChain(s))
	fmt.Fprintf(b, "add element inet %s %s { %s : jump %s }\n",
		TableName, markingV6Map, ip, markChainName(s))
	if mitmPort > 0 {
		fmt.Fprintf(b, "add element inet %s %s { %s : jump %s }\n",
			TableName, mitmInputV6Map, ip, subjectChainIn(s))
		if gw.IsValid() && gw.Is6() {
			fmt.Fprintf(b, "add element inet %s %s { %s . %s }\n",
				TableName, mitmGwDropV6Set, ip, gw)
		}
	}
}

// writeDeleteDispatchElements removes a subject's O(1) master verdict-map and
// MITM direct-gateway drop-set entries.
func writeDeleteDispatchElements(b *strings.Builder, att actionhandler.NetworkAttachment, mitmPort int) {
	ip := att.IP.Unmap()
	gw := att.Gateway.Unmap()
	if ip.Is4() {
		fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, dispatchV4Map, ip)
		fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, markingV4Map, ip)
		if mitmPort > 0 {
			fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, mitmInputV4Map, ip)
			if gw.IsValid() && gw.Is4() {
				fmt.Fprintf(b, "delete element inet %s %s { %s . %s }\n", TableName, mitmGwDropV4Set, ip, gw)
			}
		}
		return
	}
	fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, dispatchV6Map, ip)
	fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, markingV6Map, ip)
	if mitmPort > 0 {
		fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, mitmInputV6Map, ip)
		if gw.IsValid() && gw.Is6() {
			fmt.Fprintf(b, "delete element inet %s %s { %s . %s }\n", TableName, mitmGwDropV6Set, ip, gw)
		}
	}
}

type clampedResolvedIP struct {
	addr netip.Addr
	ttl  time.Duration
}

// clampResolvedIPs unmaps, filters invalid addresses, clamps TTLs once, and
// deduplicates repeated addresses by retaining the longest clamped TTL so
// kernel nft writes and in-memory st.dyn mirrors always agree.
func clampResolvedIPs(ips []nftables.ResolvedIP) []clampedResolvedIP {
	if len(ips) == 0 {
		return nil
	}
	out := make([]clampedResolvedIP, 0, len(ips))
	idxByAddr := make(map[netip.Addr]int, len(ips))
	for _, r := range ips {
		addr := r.Addr.Unmap()
		if !addr.IsValid() {
			continue
		}
		ttl := nftables.ClampTTL(r.TTL)
		if idx, seen := idxByAddr[addr]; seen {
			if ttl > out[idx].ttl {
				out[idx].ttl = ttl
			}
			continue
		}
		idxByAddr[addr] = len(out)
		out = append(out, clampedResolvedIP{addr: addr, ttl: ttl})
	}
	return out
}

// writeResolvedIPsFragment adds or renews DNS-learned IPs in a subject's
// dynamic sets with clamped TTLs (mirrors pkg/nftables lease behavior).
// Addresses are grouped per family and deduplicated so multi-IP updates emit
// one add/delete/add-timeout triple per set instead of three commands per IP.
func writeResolvedIPsFragment(b *strings.Builder, s subject.Subject, ips []nftables.ResolvedIP) {
	writeClampedIPsFragment(b, s, clampResolvedIPs(ips))
}

func writeClampedIPsFragment(b *strings.Builder, s subject.Subject, ips []clampedResolvedIP) {
	var v4, v6 []clampedResolvedIP
	for _, r := range ips {
		if r.addr.Is4() {
			v4 = append(v4, r)
		} else if r.addr.Is6() {
			v6 = append(v6, r)
		}
	}
	writeGroupedTimedElements(b, dynSetName(s, "v4"), v4)
	writeGroupedTimedElements(b, dynSetName(s, "v6"), v6)
}

func writeGroupedTimedElements(b *strings.Builder, set string, ips []clampedResolvedIP) {
	if len(ips) == 0 {
		return
	}
	if len(ips) == 1 {
		nftables.WriteTimedElement(b, TableName, set, ips[0].addr, ips[0].ttl)
		return
	}
	plain := make([]string, len(ips))
	timed := make([]string, len(ips))
	for i, r := range ips {
		s := r.addr.String()
		plain[i] = s
		timed[i] = fmt.Sprintf("%s timeout %ds", s, int(r.ttl/time.Second))
	}
	joinedPlain := strings.Join(plain, ", ")
	fmt.Fprintf(b, "add element inet %s %s { %s }\n", TableName, set, joinedPlain)
	fmt.Fprintf(b, "delete element inet %s %s { %s }\n", TableName, set, joinedPlain)
	fmt.Fprintf(b, "add element inet %s %s { %s }\n", TableName, set, strings.Join(timed, ", "))
}

// writeRemainingLeasesFragment re-adds a subject's unexpired DNS-learned IPs
// to its freshly rebuilt dynamic sets with the time each lease has left, so
// rebuilding the table to remove another subject keeps them allowed.
func writeRemainingLeasesFragment(b *strings.Builder, s subject.Subject, st *refreshState, now time.Time) {
	if st == nil {
		return
	}
	for addr, expiresAt := range st.dyn {
		left := expiresAt.Sub(now)
		if left <= 0 {
			continue
		}
		var set string
		if addr.Is4() {
			set = dynSetName(s, "v4")
		} else if addr.Is6() {
			set = dynSetName(s, "v6")
		} else {
			continue
		}
		seconds := int((left + time.Second - 1) / time.Second)
		fmt.Fprintf(b, "add element inet %s %s { %s timeout %ds }\n", TableName, set, addr, seconds)
	}
}

// Subject names appear in nft identifiers: sanitize to [a-z0-9_].
func subjectChain(s subject.Subject) string {
	return "subj_" + sanitize(string(s))
}

// markChainName is the subject's regular prerouting mark chain (reached via
// the shared mark hook chain's per-subject jump).
func markChainName(s subject.Subject) string {
	return "mark_" + sanitize(string(s))
}

// subjectChainIn is the per-subject INPUT enforcement chain (MITM traffic).
func subjectChainIn(s subject.Subject) string {
	return subjectChain(s) + "_in"
}

func sanitize(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(id) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	return b.String()
}

func staticSetNames(s subject.Subject) []string {
	return []string{
		allowSetName(s, "v4"), allowSetName(s, "v6"),
		denySetName(s, "v4"), denySetName(s, "v6"),
	}
}

// allSetNames includes the dynamic DNS-learned sets; used by the reset
// fragment so a rebind also drops the previous sandbox's leases.
func allSetNames(s subject.Subject) []string {
	return append(staticSetNames(s), dynSetName(s, "v4"), dynSetName(s, "v6"))
}

func allowSetName(s subject.Subject, fam string) string { return subjectChain(s) + "_allow_" + fam }
func denySetName(s subject.Subject, fam string) string  { return subjectChain(s) + "_deny_" + fam }
func dynSetName(s subject.Subject, fam string) string   { return subjectChain(s) + "_dyn_" + fam }

func ipSetType(name string) string {
	if strings.HasSuffix(name, "_v6") {
		return "ipv6_addr"
	}
	return "ipv4_addr"
}
