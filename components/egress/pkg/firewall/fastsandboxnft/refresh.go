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

package fastsandboxnft

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/internal/safego"
)

const (
	// connectionRefreshInterval is how often active TCP connections renew their
	// dynamic set leases (matches the sidecar profile's default).
	connectionRefreshInterval = 30 * time.Second
	// defaultMaxRefreshBatch caps subjects per refresh nft transaction so each
	// a.mu hold stays short and policy/DNS updates can interleave between chunks.
	defaultMaxRefreshBatch = 32
	// refreshOpTimeout bounds a single conntrack read or nft chunk commit so a
	// slow kernel call cannot wedge the refresh loop indefinitely.
	refreshOpTimeout         = 5 * time.Second
	slowRefreshWarnThreshold = 500 * time.Millisecond
)

// conntrackEntry is one Pod-netns conntrack flow in its ORIGINAL direction
// (src = the sandbox's own IP, which REDIRECT preserves).
type conntrackEntry struct {
	src   netip.Addr
	dst   netip.Addr
	state string // TCP state name (e.g. ESTABLISHED)
}

// refreshState is the per-subject lease mirror: which dynamic-set IPs the
// subject currently carries and when they expire, plus the previous tick's
// active set (used for the end-of-activity final refresh) and a pending
// set of IPs whose redelivery to the sandbox layer is still owed.
type refreshState struct {
	dyn     map[netip.Addr]time.Time
	domains map[string]map[netip.Addr]time.Time
	prev    map[netip.Addr]struct{}
	pending map[netip.Addr]struct{}
}

func normalizeLeaseDomain(domain string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
}

func (st *refreshState) hasRevokedDomains(pol *policy.NetworkPolicy) bool {
	if st == nil || len(st.domains) == 0 {
		return false
	}
	for domain := range st.domains {
		if pol == nil || pol.Evaluate(domain) != policy.ActionAllow {
			return true
		}
	}
	return false
}

// survivingLeases returns unexpired leases owned by at least one domain still
// permitted under pol, preserving each surviving IP's remaining TTL without
// re-adding a fresh grace window.
func (st *refreshState) survivingLeases(pol *policy.NetworkPolicy, now time.Time) []clampedResolvedIP {
	if st == nil || pol == nil || len(st.domains) == 0 {
		return nil
	}
	bestExpiry := make(map[netip.Addr]time.Time)
	for domain, addrs := range st.domains {
		if pol.Evaluate(domain) != policy.ActionAllow {
			continue
		}
		for addr, exp := range addrs {
			if !exp.After(now) {
				continue
			}
			addr = addr.Unmap()
			if !addr.IsValid() {
				continue
			}
			if prev, exists := bestExpiry[addr]; !exists || exp.After(prev) {
				bestExpiry[addr] = exp
			}
		}
	}
	if len(bestExpiry) == 0 {
		return nil
	}
	out := make([]clampedResolvedIP, 0, len(bestExpiry))
	for addr, exp := range bestExpiry {
		seconds := int((exp.Sub(now) + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		out = append(out, clampedResolvedIP{addr: addr, ttl: time.Duration(seconds) * time.Second})
	}
	return out
}

// pruneForPolicy drops revoked or expired domain records and derives dynamic IP
// expiries solely from surviving allowed domains under pol.
func (st *refreshState) pruneForPolicy(pol *policy.NetworkPolicy, now time.Time) {
	if st == nil || len(st.domains) == 0 {
		return
	}
	nextDyn := make(map[netip.Addr]time.Time, len(st.dyn))
	for domain, addrs := range st.domains {
		if pol == nil || pol.Evaluate(domain) != policy.ActionAllow {
			delete(st.domains, domain)
			continue
		}
		for addr, exp := range addrs {
			if !exp.After(now) {
				delete(addrs, addr)
				continue
			}
			if prev, exists := nextDyn[addr]; !exists || exp.After(prev) {
				nextDyn[addr] = exp
			}
		}
		if len(addrs) == 0 {
			delete(st.domains, domain)
		}
	}
	for addr := range st.prev {
		if _, kept := nextDyn[addr]; !kept {
			delete(st.prev, addr)
		}
	}
	for addr := range st.pending {
		if _, kept := nextDyn[addr]; !kept {
			delete(st.pending, addr)
		}
	}
	st.dyn = nextDyn
}

func (st *refreshState) addrAuthorizedByPolicy(addr netip.Addr, pol *policy.NetworkPolicy) bool {
	if pol == nil || len(st.domains) == 0 {
		return true
	}
	for domain, addrs := range st.domains {
		if _, ok := addrs[addr]; ok && pol.Evaluate(domain) == policy.ActionAllow {
			return true
		}
	}
	return false
}

// readConntrack streams the Pod netns conntrack table and returns only active
// TCP entries. The forward hook traverses every sandbox flow, so one scan
// serves all subjects (the OSEP's bucketed-per-subject refresh) while skipping
// UDP and inactive TCP states without allocating per-line slices.
func readConntrack(ctx context.Context) ([]conntrackEntry, error) {
	f, err := os.Open("/proc/net/nf_conntrack")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readConntrackFrom(ctx, f)
}

func readConntrackFrom(ctx context.Context, r io.Reader) ([]conntrackEntry, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var out []conntrackEntry
	for i := 0; scanner.Scan(); i++ {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if e, ok := parseConntrackTCPLine(scanner.Bytes(), true); ok {
			out = append(out, e)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseConntrackTCPEntries parses /proc/net/nf_conntrack lines. Only TCP
// entries with a parseable original-direction src/dst are returned; the
// first src=/dst= tokens on a line are the original direction (the reply
// direction follows for NAT'd flows).
func parseConntrackTCPEntries(data []byte) []conntrackEntry {
	var out []conntrackEntry
	for len(data) > 0 {
		var line []byte
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			line = data[:idx]
			data = data[idx+1:]
		} else {
			line = data
			data = nil
		}
		if e, ok := parseConntrackTCPLine(line, false); ok {
			out = append(out, e)
		}
	}
	return out
}

func nextASCIIField(b []byte) (tok, rest []byte) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r') {
		i++
	}
	if i == len(b) {
		return nil, nil
	}
	j := i
	for j < len(b) && b[j] != ' ' && b[j] != '\t' && b[j] != '\r' {
		j++
	}
	return b[i:j], b[j:]
}

func parseConntrackTCPLine(line []byte, activeOnly bool) (conntrackEntry, bool) {
	var tok []byte
	rest := line
	// Columns: 0=l3proto 1=l3num 2=l4proto 3=l4num 4=timeout 5=state 6..=kv
	for col := 0; col < 6; col++ {
		tok, rest = nextASCIIField(rest)
		if len(tok) == 0 {
			return conntrackEntry{}, false
		}
		if col == 2 && !bytes.Equal(tok, []byte("tcp")) {
			return conntrackEntry{}, false
		}
	}
	state := string(tok)
	if activeOnly && !activeConntrackTCPState(state) {
		return conntrackEntry{}, false
	}

	e := conntrackEntry{state: state}
	for len(rest) > 0 {
		tok, rest = nextASCIIField(rest)
		if len(tok) == 0 {
			break
		}
		if !e.src.IsValid() && bytes.HasPrefix(tok, []byte("src=")) {
			if a, err := netip.ParseAddr(string(tok[4:])); err == nil {
				e.src = a
			}
			if e.src.IsValid() && e.dst.IsValid() {
				break
			}
			continue
		}
		if !e.dst.IsValid() && bytes.HasPrefix(tok, []byte("dst=")) {
			if a, err := netip.ParseAddr(string(tok[4:])); err == nil {
				e.dst = a
			}
			if e.src.IsValid() && e.dst.IsValid() {
				break
			}
		}
	}
	if !e.src.IsValid() || !e.dst.IsValid() {
		return conntrackEntry{}, false
	}
	return e, true
}

// activeConntrackTCPState reports whether a conntrack TCP state represents
// an active connection (mirrors the sidecar's activeTCPState; conntrack
// collapses FIN_WAIT1/2 into FIN_WAIT, and TIME_WAIT is deliberately
// excluded — the final refresh covers the reconnect grace period instead).
func activeConntrackTCPState(state string) bool {
	switch state {
	case "ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT", "CLOSE_WAIT", "CLOSING", "LAST_ACK":
		return true
	default:
		return false
	}
}

// StartConnectionRefresh keeps each subject's DNS-learned IPs authorized
// while TCP connections to them are active; the set timeout remains as the
// grace period after the connection closes. sandboxMir, when non-nil, is
// invoked per subject with the refreshed IPs so a mirror layer (e.g. a
// per-sandbox netns enforcement) carries identical leases; the fast-sandbox profile
// passes nil (no mirror layer).
//
// Renewal is best-effort, per subject: a connection that starts and closes
// between polls is never observed (needs a later DNS lookup), an entry that
// expired before its first observation is restored on the next poll, and an
// nft failure extends the gap (existing connections survive through the
// `ct state established` rule). Only TCP is tracked — UDP/QUIC (HTTP/3,
// DoH-over-UDP) sessions are never renewed and rely on their DNS lease
// TTLs (sidecar parity). Renewal runs as a background goroutine; a
// conntrack read failure clears the previous-activity state and skips the
// tick.
//
// A refresh whose Pod-netns apply succeeds but whose sandbox mirror fails
// marks the IPs as pending redelivery: the next tick re-adds them
// unconditionally (even without conntrack activity), so a transient
// sandbox-layer miss never leaves the subject self-locked until the lease
// expires and the client re-resolves.
func (a *Applier) StartConnectionRefresh(ctx context.Context, sandboxMir func(context.Context, subject.Subject, []nftables.ResolvedIP) error) {
	a.mu.Lock()
	a.sandboxMir = sandboxMir
	a.mu.Unlock()
	safego.Go(func() {
		ticker := time.NewTicker(connectionRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.refreshTick(ctx)
			}
		}
	})
}

// A fresh lease state is allocated after a binding is retired or its leases are cleared.
type refreshCandidate struct {
	s     subject.Subject
	state *refreshState
}

type subjectRefreshPlan struct {
	refreshCandidate
	ips []nftables.ResolvedIP
}

// refreshTick performs one refresh pass without holding a.mu across conntrack
// reads or unbounded nft transactions:
//  1. Briefly snapshot candidate subjects and source-IP index under a.mu.
//  2. Read and bucket the Pod-netns conntrack table outside a.mu.
//  3. Plan and apply bounded chunks (within MaxBatchWireBytes so direct netlink
//     never falls back to CLI `nft -f -`), acquiring and releasing a.mu per
//     chunk so ApplyPolicy / AddResolvedIPs / Remove interleave fairly. Each
//     chunk re-validates a.subjects and a.states under the same a.mu hold as
//     its nft commit so concurrent Remove, ApplyDenyFirst, or
//     ApplyAlwaysRulesReload can never have revoked leases resurrected.
//  4. Run sandbox mirror updates outside a.mu.
func (a *Applier) refreshTick(ctx context.Context) {
	a.mu.Lock()
	if len(a.states) == 0 {
		a.mu.Unlock()
		return
	}
	candidates := make([]refreshCandidate, 0, len(a.states))
	for s, st := range a.states {
		if _, isolated := a.quarantined[s]; st != nil && !isolated {
			candidates = append(candidates, refreshCandidate{s: s, state: st})
		}
	}
	srcIdx := a.buildSrcIndexLocked()
	sandboxMir := a.sandboxMir
	a.mu.Unlock()

	conntrackStart := time.Now()
	ctCtx, ctCancel := context.WithTimeout(ctx, refreshOpTimeout)
	entries, err := a.conntrack(ctCtx)
	ctCancel()
	conntrackDur := time.Since(conntrackStart)
	if err != nil {
		// No trustworthy activity data: drop the previous-activity set so no
		// stale "was active" state keeps leases alive beyond their expiry.
		a.mu.Lock()
		for _, c := range candidates {
			if a.states[c.s] == c.state {
				c.state.prev = make(map[netip.Addr]struct{})
			}
		}
		a.mu.Unlock()
		log.Warnf("fastsandboxnft: conntrack read failed, skipping refresh: %v", err)
		return
	}
	activeBySubject := bucketActive(entries, srcIdx)

	applyStart := time.Now()
	now := a.now()
	var (
		plans    []subjectRefreshPlan
		chunks   int
		totalIPs int
	)
	for idx := 0; idx < len(candidates); {
		if ctx.Err() != nil {
			return
		}
		chunkPlans, ran := a.runOneRefreshChunk(ctx, candidates, &idx, activeBySubject, now)
		if ran {
			chunks++
		}
		for _, p := range chunkPlans {
			totalIPs += len(p.ips)
		}
		plans = append(plans, chunkPlans...)
		if idx < len(candidates) {
			if a.afterRefreshChunk != nil {
				a.afterRefreshChunk()
			}
			runtime.Gosched()
		}
	}
	applyDur := time.Since(applyStart)
	if conntrackDur+applyDur >= slowRefreshWarnThreshold {
		log.Warnf("fastsandboxnft: slow connection refresh (conntrack=%s apply=%s chunks=%d subjects=%d ips=%d)",
			conntrackDur, applyDur, chunks, len(plans), totalIPs)
	}

	if sandboxMir == nil {
		return
	}
	for _, p := range plans {
		a.mu.Lock()
		current := a.states[p.s] == p.state
		a.mu.Unlock()
		if !current {
			continue
		}
		err := sandboxMir(ctx, p.s, p.ips)
		if err != nil {
			log.Warnf("fastsandboxnft: sandbox mirror refresh for subject %s failed: %v", p.s, err)
		}
		a.mu.Lock()
		// The callback can outlive this binding, even if the Subject is already active again.
		if a.states[p.s] == p.state {
			if err != nil {
				a.markPendingLocked(p.s, p.ips)
			} else {
				a.clearPendingLocked(p.s, p.ips)
			}
		}
		a.mu.Unlock()
	}
}

func (a *Applier) runOneRefreshChunk(
	ctx context.Context,
	candidates []refreshCandidate,
	idx *int,
	activeBySubject map[subject.Subject]map[netip.Addr]struct{},
	now time.Time,
) ([]subjectRefreshPlan, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	maxItems := a.maxRefreshBatch
	if maxItems <= 0 {
		maxItems = defaultMaxRefreshBatch
	}
	maxBytes := a.maxRefreshBytes
	if maxBytes <= 0 {
		maxBytes = nftnetlink.MaxBatchWireBytes
	}

	var (
		b             strings.Builder
		fragBuf       strings.Builder
		chunkPlans    []subjectRefreshPlan
		chunkBatches  []nftnetlink.CompiledBatch
		batchBytes    = nftnetlink.BatchEnvelopeWireBytes
		batchCompiled = true
	)
	for *idx < len(candidates) {
		candidate := candidates[*idx]
		s := candidate.s
		inst, ok := a.subjects[s]
		st := a.states[s]
		// Skip subjects removed, reset to deny-first, or cleared by an
		// always-rules reload since the candidate snapshot was taken.
		if !ok || inst.pol == nil || st != candidate.state {
			*idx++
			continue
		}
		planned := st.computePlanForPolicy(activeBySubject[s], now, inst.pol)
		if len(planned.ips) == 0 {
			st.applyPlanForPolicy(planned, now, inst.pol)
			*idx++
			continue
		}
		fragBuf.Reset()
		writeResolvedIPsFragment(&fragBuf, s, planned.ips)
		frag := fragBuf.String()
		fragBatch, compileOK, compileErr := nftnetlink.CompileScript(frag)
		fragCompiled := compileErr == nil && compileOK
		fragBytes := 0
		if fragCompiled {
			fragBytes = fragBatch.InnerWireBytes()
		}

		if len(chunkPlans) > 0 &&
			(len(chunkPlans) >= maxItems || !batchCompiled || !fragCompiled || batchBytes+fragBytes > maxBytes) {
			break
		}
		if len(chunkPlans) == 0 {
			batchCompiled = fragCompiled
		}
		if fragCompiled {
			batchBytes += fragBytes
			if a.runElemCompiled != nil {
				chunkBatches = append(chunkBatches, fragBatch)
			}
		}
		st.applyPlanForPolicy(planned, now, inst.pol)
		chunkPlans = append(chunkPlans, subjectRefreshPlan{refreshCandidate: candidate, ips: planned.ips})
		b.WriteString(frag)
		*idx++
	}
	if b.Len() == 0 {
		return nil, false
	}

	runCtx, cancel := context.WithTimeout(ctx, refreshOpTimeout)
	var err error
	if a.runElemCompiled != nil && batchCompiled {
		if merged, ok := nftnetlink.MergeBatches(chunkBatches); ok {
			_, err = a.runElemCompiled(runCtx, b.String(), merged)
		} else {
			_, err = a.run(runCtx, b.String())
		}
	} else {
		_, err = a.run(runCtx, b.String())
	}
	cancel()
	if err != nil {
		// The lease mirror was already extended in the plan phase: mark every
		// planned IP in this chunk pending so the next tick redelivers
		// unconditionally (self-healing, no self-lock).
		for _, p := range chunkPlans {
			a.markPendingLocked(p.s, p.ips)
		}
		telemetry.RecordNftablesUpdateFailed(telemetry.NftOpDynamicAdd)
		log.Warnf("fastsandboxnft: refresh dynamic sets failed: %v", err)
		return nil, true
	}
	// When no sandbox mirror layer is configured, Pod-netns commit completes
	// delivery; clear any pending redeliveries from an earlier transient failure
	// so idle leases age out normally instead of renewing indefinitely.
	if a.sandboxMir == nil {
		for _, p := range chunkPlans {
			a.clearPendingLocked(p.s, p.ips)
		}
	}
	telemetry.RecordNftablesUpdate()
	return chunkPlans, true
}

// buildSrcIndexLocked maps each installed subject's source IP to its subject
// (built once per tick instead of scanning the subject map per conntrack
// entry).
func (a *Applier) buildSrcIndexLocked() map[netip.Addr]subject.Subject {
	idx := make(map[netip.Addr]subject.Subject, len(a.subjects))
	for s, inst := range a.subjects {
		idx[inst.att.IP] = s
	}
	return idx
}

// bucketActive groups the active conntrack flows by subject, keyed on the
// source IP (the dispatch key; REDIRECT preserves it).
func bucketActive(entries []conntrackEntry, srcIdx map[netip.Addr]subject.Subject) map[subject.Subject]map[netip.Addr]struct{} {
	out := make(map[subject.Subject]map[netip.Addr]struct{})
	for _, e := range entries {
		if !activeConntrackTCPState(e.state) {
			continue
		}
		s, ok := srcIdx[e.src.Unmap()]
		if !ok {
			continue
		}
		m := out[s]
		if m == nil {
			m = make(map[netip.Addr]struct{})
			out[s] = m
		}
		m[e.dst.Unmap()] = struct{}{}
	}
	return out
}

func (a *Applier) markPendingLocked(s subject.Subject, ips []nftables.ResolvedIP) {
	inst, ok := a.subjects[s]
	if !ok || inst.pol == nil {
		return // subject unloaded or reset to deny-first: nothing to redeliver
	}
	st := a.states[s]
	if st == nil {
		return // leases were cleared (e.g. always-rules reload): do not resurrect pending state
	}
	if st.pending == nil {
		st.pending = make(map[netip.Addr]struct{})
	}
	for _, r := range ips {
		st.pending[r.Addr.Unmap()] = struct{}{}
	}
}

func (a *Applier) clearPendingLocked(s subject.Subject, ips []nftables.ResolvedIP) {
	st := a.states[s]
	if st == nil || len(st.pending) == 0 {
		return
	}
	for _, r := range ips {
		delete(st.pending, r.Addr.Unmap())
	}
}

type computedRefreshPlan struct {
	ips     []nftables.ResolvedIP
	current map[netip.Addr]struct{}
	expired []netip.Addr
}

// computePlan derives the refresh actions for one subject without mutating st,
// allowing chunked callers to defer a subject to the next batch cleanly.
func (st *refreshState) computePlan(active map[netip.Addr]struct{}, now time.Time) computedRefreshPlan {
	return st.computePlanForPolicy(active, now, nil)
}

func (st *refreshState) computePlanForPolicy(active map[netip.Addr]struct{}, now time.Time, pol *policy.NetworkPolicy) computedRefreshPlan {
	var expired []netip.Addr
	for addr, expiresAt := range st.dyn {
		if !st.addrAuthorizedByPolicy(addr, pol) {
			expired = append(expired, addr)
			continue
		}
		if expiresAt.After(now) {
			continue
		}
		if _, isActive := active[addr]; isActive {
			continue
		}
		if _, wasActive := st.prev[addr]; wasActive {
			continue
		}
		expired = append(expired, addr)
	}

	current := make(map[netip.Addr]struct{}, len(active))
	refresh := make(map[netip.Addr]struct{})
	for addr := range active {
		if _, ok := st.dyn[addr]; ok && st.addrAuthorizedByPolicy(addr, pol) {
			current[addr] = struct{}{}
			refresh[addr] = struct{}{}
		}
	}
	// A final refresh when activity ends: the re-added timeout is the
	// reconnect grace period instead of extending every DNS answer globally.
	for addr := range st.prev {
		if _, stillActive := current[addr]; stillActive {
			continue
		}
		if _, known := st.dyn[addr]; known && st.addrAuthorizedByPolicy(addr, pol) {
			refresh[addr] = struct{}{}
		}
	}
	// Pending redelivery: owed regardless of conntrack activity if still authorized.
	for addr := range st.pending {
		if st.addrAuthorizedByPolicy(addr, pol) {
			refresh[addr] = struct{}{}
		}
	}

	ips := make([]nftables.ResolvedIP, 0, len(refresh))
	for addr := range refresh {
		ips = append(ips, nftables.ResolvedIP{Addr: addr, TTL: time.Duration(dynSetTimeoutS) * time.Second})
	}
	return computedRefreshPlan{ips: ips, current: current, expired: expired}
}

func (st *refreshState) applyPlan(p computedRefreshPlan, now time.Time) {
	st.applyPlanForPolicy(p, now, nil)
}

func (st *refreshState) applyPlanForPolicy(p computedRefreshPlan, now time.Time, pol *policy.NetworkPolicy) {
	if st.dyn == nil {
		st.dyn = make(map[netip.Addr]time.Time)
	}
	if pol != nil && st.hasRevokedDomains(pol) {
		st.pruneForPolicy(pol, now)
	}
	for _, addr := range p.expired {
		delete(st.dyn, addr)
		delete(st.pending, addr)
		for domain, addrs := range st.domains {
			delete(addrs, addr)
			if len(addrs) == 0 {
				delete(st.domains, domain)
			}
		}
	}
	expiry := now.Add(time.Duration(dynSetTimeoutS) * time.Second)
	for _, r := range p.ips {
		st.dyn[r.Addr] = expiry
		for domain, addrs := range st.domains {
			if _, ok := addrs[r.Addr]; ok && (pol == nil || pol.Evaluate(domain) == policy.ActionAllow) {
				addrs[r.Addr] = expiry
			}
		}
	}
	st.prev = p.current
}

// plan computes the refresh for one subject given its currently active
// remote IPs: renew active leases, drop expired leases that are neither
// active nor ending, issue one final refresh when activity ends so the
// re-added timeout becomes the bounded reconnect grace period (sidecar
// parity), and redeliver any pending IPs unconditionally (a previous
// sandbox-mirror failure must not leave the subject self-locked). Mutates
// the state's dyn/prev mirrors.
func (st *refreshState) plan(active map[netip.Addr]struct{}, now time.Time) []nftables.ResolvedIP {
	p := st.computePlan(active, now)
	st.applyPlan(p, now)
	return p.ips
}
