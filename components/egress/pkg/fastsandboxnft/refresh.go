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
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
	"github.com/alibaba/opensandbox/internal/safego"
)

// connectionRefreshInterval is how often active TCP connections renew their
// dynamic set leases (matches the sidecar profile's default).
const (
	connectionRefreshInterval = 30 * time.Second
	defaultConntrackPath      = "/proc/net/nf_conntrack"
	conntrackScannerInitBytes = 64 * 1024
	conntrackScannerMaxBytes  = 1024 * 1024
)

var conntrackBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, conntrackScannerInitBytes)
		return &buf
	},
}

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
	prev    map[netip.Addr]struct{}
	pending map[netip.Addr]struct{}
}

type refreshTarget struct {
	subj subject.Subject
	ip   netip.Addr
	gen  uint64
}

func (a *Applier) allocSubjectGenLocked() uint64 {
	a.nextSubjectGen++
	return a.nextSubjectGen
}

// parseConntrackTCPEntries parses /proc/net/nf_conntrack lines. Only TCP
// entries with a parseable original-direction src/dst are returned; the
// first src=/dst= tokens on a line are the original direction (the reply
// direction follows for NAT'd flows).
func parseConntrackTCPEntries(data []byte) []conntrackEntry {
	var out []conntrackEntry
	for len(data) > 0 {
		var line []byte
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			line = data[:nl]
			data = data[nl+1:]
		} else {
			line = data
			data = nil
		}
		if e, ok := parseConntrackTCPLineBytes(line); ok {
			out = append(out, e)
		}
	}
	return out
}

func parseConntrackTCPLineBytes(line []byte) (conntrackEntry, bool) {
	_, rest, ok := nextConntrackField(line) // l3proto
	if !ok {
		return conntrackEntry{}, false
	}
	_, rest, ok = nextConntrackField(rest) // l3num
	if !ok {
		return conntrackEntry{}, false
	}
	proto, rest, ok := nextConntrackField(rest)
	if !ok || len(proto) != 3 || proto[0] != 't' || proto[1] != 'c' || proto[2] != 'p' {
		return conntrackEntry{}, false
	}
	_, rest, ok = nextConntrackField(rest) // l4num
	if !ok {
		return conntrackEntry{}, false
	}
	_, rest, ok = nextConntrackField(rest) // timeout
	if !ok {
		return conntrackEntry{}, false
	}
	stateTok, rest, ok := nextConntrackField(rest)
	if !ok {
		return conntrackEntry{}, false
	}
	var e conntrackEntry
	for len(rest) > 0 && (!e.src.IsValid() || !e.dst.IsValid()) {
		var tok []byte
		tok, rest, ok = nextConntrackField(rest)
		if !ok {
			break
		}
		if !e.src.IsValid() && len(tok) > 4 && tok[0] == 's' && tok[1] == 'r' && tok[2] == 'c' && tok[3] == '=' {
			if a, addrOK := parseAddrFastBytes(tok[4:]); addrOK {
				e.src = a
			}
			continue
		}
		if !e.dst.IsValid() && len(tok) > 4 && tok[0] == 'd' && tok[1] == 's' && tok[2] == 't' && tok[3] == '=' {
			if a, addrOK := parseAddrFastBytes(tok[4:]); addrOK {
				e.dst = a
			}
		}
	}
	if !e.src.IsValid() || !e.dst.IsValid() {
		return conntrackEntry{}, false
	}
	e.state = string(stateTok)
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

func activeConntrackTCPStateBytes(state []byte) bool {
	switch len(state) {
	case 11:
		return string(state) == "ESTABLISHED"
	case 8:
		s := string(state)
		return s == "SYN_SENT" || s == "SYN_RECV" || s == "FIN_WAIT" || s == "LAST_ACK"
	case 10:
		return string(state) == "CLOSE_WAIT"
	case 7:
		return string(state) == "CLOSING"
	default:
		return false
	}
}

func nextConntrackField(b []byte) (tok, rest []byte, ok bool) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r') {
		i++
	}
	if i >= len(b) {
		return nil, nil, false
	}
	j := i + 1
	for j < len(b) && b[j] != ' ' && b[j] != '\t' && b[j] != '\r' {
		j++
	}
	return b[i:j], b[j:], true
}

type srcLookupIndex struct {
	byString  map[string]int
	byAddr    map[netip.Addr]int
	hasV6Slot bool
}

func buildSrcLookupIndex(targets []refreshTarget) srcLookupIndex {
	idx := srcLookupIndex{
		byString: make(map[string]int, len(targets)),
		byAddr:   make(map[netip.Addr]int, len(targets)),
	}
	for i, t := range targets {
		idx.byString[t.ip.String()] = i
		idx.byAddr[t.ip] = i
		if t.ip.Is6() {
			idx.hasV6Slot = true
		}
	}
	return idx
}

func (idx srcLookupIndex) lookupBytes(raw []byte) (int, bool) {
	if targetIdx, ok := idx.byString[string(raw)]; ok {
		return targetIdx, true
	}
	if idx.hasV6Slot && bytes.IndexByte(raw, ':') >= 0 {
		if parsed, ok := parseAddrFastBytes(raw); ok {
			targetIdx, exists := idx.byAddr[parsed]
			return targetIdx, exists
		}
	}
	return 0, false
}

// parseAddrFastBytes parses canonical dotted-quad IPv4 without heap allocation,
// falling back to netip.Addr.UnmarshalText for IPv6 or non-standard forms.
func parseAddrFastBytes(b []byte) (netip.Addr, bool) {
	if len(b) >= 7 && len(b) <= 15 {
		var octets [4]byte
		octetIdx := 0
		val := 0
		digits := 0
		validV4 := true
		for i := 0; i < len(b); i++ {
			c := b[i]
			if c >= '0' && c <= '9' {
				if digits > 0 && val == 0 {
					validV4 = false
					break
				}
				val = val*10 + int(c-'0')
				digits++
				if digits > 3 || val > 255 {
					validV4 = false
					break
				}
			} else if c == '.' {
				if digits == 0 || octetIdx >= 3 {
					validV4 = false
					break
				}
				octets[octetIdx] = byte(val)
				octetIdx++
				val = 0
				digits = 0
			} else {
				validV4 = false
				break
			}
		}
		if validV4 && octetIdx == 3 && digits > 0 {
			octets[3] = byte(val)
			return netip.AddrFrom4(octets), true
		}
	}
	var addr netip.Addr
	if addr.UnmarshalText(b) != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// scanConntrackStream streams /proc/net/nf_conntrack line-by-line without
// holding a.mu, filtering for active TCP flows whose original-direction
// source IP belongs to srcIndex before allocating destination sets.
func scanConntrackStream(ctx context.Context, r io.Reader, srcIndex srcLookupIndex, activeByTarget []map[netip.Addr]struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bufPtr := conntrackBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]
	defer func() {
		if cap(buf) <= 4*conntrackScannerInitBytes {
			*bufPtr = buf[:0]
			conntrackBufPool.Put(bufPtr)
		}
	}()

	scanner := bufio.NewScanner(r)
	scanner.Buffer(buf, conntrackScannerMaxBytes)
	doneCh := ctx.Done()
	for scanner.Scan() {
		if doneCh != nil {
			select {
			case <-doneCh:
				return ctx.Err()
			default:
			}
		}
		targetIdx, dst, matched := matchActiveConntrackLine(scanner.Bytes(), srcIndex)
		if !matched {
			continue
		}
		m := activeByTarget[targetIdx]
		if m == nil {
			m = make(map[netip.Addr]struct{})
			activeByTarget[targetIdx] = m
		}
		m[dst] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return ctx.Err()
}

func matchActiveConntrackLine(line []byte, srcIndex srcLookupIndex) (targetIdx int, dst netip.Addr, matched bool) {
	_, rest, ok := nextConntrackField(line) // l3proto
	if !ok {
		return 0, netip.Addr{}, false
	}
	_, rest, ok = nextConntrackField(rest) // l3num
	if !ok {
		return 0, netip.Addr{}, false
	}
	proto, rest, ok := nextConntrackField(rest)
	if !ok || len(proto) != 3 || proto[0] != 't' || proto[1] != 'c' || proto[2] != 'p' {
		return 0, netip.Addr{}, false
	}
	_, rest, ok = nextConntrackField(rest) // l4num
	if !ok {
		return 0, netip.Addr{}, false
	}
	_, rest, ok = nextConntrackField(rest) // timeout
	if !ok {
		return 0, netip.Addr{}, false
	}
	state, rest, ok := nextConntrackField(rest)
	if !ok || !activeConntrackTCPStateBytes(state) {
		return 0, netip.Addr{}, false
	}

	var hasSrc, hasDst bool
	for len(rest) > 0 {
		var tok []byte
		tok, rest, ok = nextConntrackField(rest)
		if !ok {
			break
		}
		if !hasSrc && len(tok) > 4 && tok[0] == 's' && tok[1] == 'r' && tok[2] == 'c' && tok[3] == '=' {
			idx, exists := srcIndex.lookupBytes(tok[4:])
			if !exists {
				return 0, netip.Addr{}, false
			}
			targetIdx = idx
			hasSrc = true
			if hasDst {
				return targetIdx, dst, true
			}
			continue
		}
		if !hasDst && len(tok) > 4 && tok[0] == 'd' && tok[1] == 's' && tok[2] == 't' && tok[3] == '=' {
			var parsedOK bool
			dst, parsedOK = parseAddrFastBytes(tok[4:])
			if !parsedOK {
				return 0, netip.Addr{}, false
			}
			hasDst = true
			if hasSrc {
				return targetIdx, dst, true
			}
		}
	}
	return 0, netip.Addr{}, false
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

// refreshTick snapshots subjects carrying active dynamic leases or pending
// redeliveries under a.mu, streams /proc/net/nf_conntrack outside a.mu so
// policy and DNS control operations never stall on conntrack scans, and then
// re-verifies each subject's source IP and incarnation fence under a.mu before
// applying all subject updates in one nft transaction.
func (a *Applier) refreshTick(ctx context.Context) {
	type subjectPlan struct {
		s   subject.Subject
		gen uint64
		ips []nftables.ResolvedIP
	}

	a.mu.Lock()
	var targets []refreshTarget
	for s, st := range a.states {
		if st == nil || (len(st.dyn) == 0 && len(st.prev) == 0 && len(st.pending) == 0) {
			continue
		}
		inst, ok := a.subjects[s]
		if !ok {
			continue
		}
		if targets == nil {
			targets = make([]refreshTarget, 0, len(a.states))
		}
		targets = append(targets, refreshTarget{
			subj: s,
			ip:   inst.att.IP.Unmap(),
			gen:  inst.gen,
		})
	}
	if len(targets) == 0 {
		a.mu.Unlock()
		return
	}
	srcIndex := buildSrcLookupIndex(targets)
	conntrackFn := a.conntrack
	openFn := a.conntrackOpen
	conntrackPath := a.conntrackPath
	a.mu.Unlock()

	activeByTarget := make([]map[netip.Addr]struct{}, len(targets))
	var scanErr error
	if conntrackFn != nil {
		entries, err := conntrackFn(ctx)
		if err != nil {
			scanErr = err
		} else {
			bucketActiveTargets(entries, srcIndex.byAddr, activeByTarget)
		}
	} else {
		var rc io.ReadCloser
		if openFn != nil {
			rc, scanErr = openFn()
		} else {
			rc, scanErr = os.Open(conntrackPath)
		}
		if scanErr == nil {
			scanErr = scanConntrackStream(ctx, rc, srcIndex, activeByTarget)
			_ = rc.Close()
		}
	}

	a.mu.Lock()
	if scanErr != nil {
		// Clear previous-activity state only for subjects whose registration
		// generation matches the pre-scan snapshot.
		for _, t := range targets {
			inst, ok := a.subjects[t.subj]
			if !ok || inst.gen != t.gen || inst.att.IP.Unmap() != t.ip {
				continue
			}
			if st := a.states[t.subj]; st != nil {
				st.prev = make(map[netip.Addr]struct{})
			}
		}
		a.mu.Unlock()
		log.Warnf("fastsandboxnft: conntrack read failed, skipping refresh: %v", scanErr)
		return
	}

	var plans []subjectPlan
	var b strings.Builder
	now := a.now()
	for i, t := range targets {
		inst, ok := a.subjects[t.subj]
		if !ok || inst.gen != t.gen || inst.att.IP.Unmap() != t.ip {
			continue
		}
		st := a.states[t.subj]
		if st == nil {
			continue
		}
		ips := st.plan(activeByTarget[i], now)
		if len(ips) == 0 {
			continue
		}
		plans = append(plans, subjectPlan{s: t.subj, gen: t.gen, ips: ips})
		writeResolvedIPsFragment(&b, t.subj, ips)
	}
	if b.Len() > 0 {
		if _, err := a.run(ctx, b.String()); err != nil {
			// The lease mirror was already extended in the plan phase: mark
			// every planned IP pending so the next tick redelivers
			// unconditionally (self-healing, no self-lock).
			for _, p := range plans {
				a.markPendingLocked(p.s, p.gen, p.ips)
			}
			a.mu.Unlock()
			telemetry.RecordNftablesUpdateFailed(telemetry.NftOpDynamicAdd)
			log.Warnf("fastsandboxnft: refresh dynamic sets failed: %v", err)
			return
		}
		telemetry.RecordNftablesUpdate()
	}
	mirrorFn := a.sandboxMir
	a.mu.Unlock()

	for _, p := range plans {
		if mirrorFn == nil {
			continue
		}
		if err := mirrorFn(ctx, p.s, p.ips); err != nil {
			log.Warnf("fastsandboxnft: sandbox mirror refresh for subject %s failed: %v", p.s, err)
			a.markPendingRedelivery(p.s, p.gen, p.ips)
			continue
		}
		a.clearPending(p.s, p.gen, p.ips)
	}
}

func bucketActiveTargets(entries []conntrackEntry, srcIndex map[netip.Addr]int, activeByTarget []map[netip.Addr]struct{}) {
	for _, e := range entries {
		if !activeConntrackTCPState(e.state) {
			continue
		}
		idx, ok := srcIndex[e.src.Unmap()]
		if !ok {
			continue
		}
		m := activeByTarget[idx]
		if m == nil {
			m = make(map[netip.Addr]struct{})
			activeByTarget[idx] = m
		}
		m[e.dst.Unmap()] = struct{}{}
	}
}

// markPendingRedelivery records IPs whose sandbox mirror delivery failed, so
// the next tick re-adds them unconditionally.
func (a *Applier) markPendingRedelivery(s subject.Subject, gen uint64, ips []nftables.ResolvedIP) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.markPendingLocked(s, gen, ips)
}

func (a *Applier) markPendingLocked(s subject.Subject, gen uint64, ips []nftables.ResolvedIP) {
	inst, ok := a.subjects[s]
	if !ok || inst.gen != gen {
		return // subject unloaded or rebound meanwhile: nothing to redeliver
	}
	st := a.states[s]
	if st == nil {
		st = &refreshState{}
		a.states[s] = st
	}
	if st.pending == nil {
		st.pending = make(map[netip.Addr]struct{})
	}
	for _, r := range ips {
		st.pending[r.Addr.Unmap()] = struct{}{}
	}
}

// clearPending drops IPs from the pending set after their mirror delivery
// succeeded.
func (a *Applier) clearPending(s subject.Subject, gen uint64, ips []nftables.ResolvedIP) {
	a.mu.Lock()
	defer a.mu.Unlock()
	inst, ok := a.subjects[s]
	if !ok || inst.gen != gen {
		return
	}
	st := a.states[s]
	if st == nil || len(st.pending) == 0 {
		return
	}
	for _, r := range ips {
		delete(st.pending, r.Addr.Unmap())
	}
}

// plan computes the refresh for one subject given its currently active
// remote IPs: renew active leases, drop expired leases that are neither
// active nor ending, issue one final refresh when activity ends so the
// re-added timeout becomes the bounded reconnect grace period (sidecar
// parity), and redeliver any pending IPs unconditionally (a previous
// sandbox-mirror failure must not leave the subject self-locked). Mutates
// the state's dyn/prev mirrors.
func (st *refreshState) plan(active map[netip.Addr]struct{}, now time.Time) []nftables.ResolvedIP {
	if st.dyn == nil {
		st.dyn = make(map[netip.Addr]time.Time)
	}
	if st.prev == nil {
		st.prev = make(map[netip.Addr]struct{})
	}
	for addr, expiresAt := range st.dyn {
		if expiresAt.After(now) {
			continue
		}
		if _, isActive := active[addr]; isActive {
			continue
		}
		if _, wasActive := st.prev[addr]; wasActive {
			continue
		}
		delete(st.dyn, addr)
		delete(st.prev, addr)
	}

	current := make(map[netip.Addr]struct{}, len(active))
	refresh := make(map[netip.Addr]struct{})
	for addr := range active {
		if _, ok := st.dyn[addr]; ok {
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
		if _, known := st.dyn[addr]; known {
			refresh[addr] = struct{}{}
		}
	}
	// Pending redelivery: owed regardless of conntrack activity.
	for addr := range st.pending {
		refresh[addr] = struct{}{}
	}

	ips := make([]nftables.ResolvedIP, 0, len(refresh))
	for addr := range refresh {
		ips = append(ips, nftables.ResolvedIP{Addr: addr, TTL: time.Duration(dynSetTimeoutS) * time.Second})
		st.dyn[addr] = now.Add(time.Duration(dynSetTimeoutS) * time.Second)
	}
	st.prev = current
	return ips
}
