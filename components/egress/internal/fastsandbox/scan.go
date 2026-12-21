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

package fastsandbox

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/egress/internal/scan"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/observability/events"
	"github.com/alibaba/opensandbox/egress/pkg/observability/scandetection"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/safego"
)

// All-mode interception has no Subject lifecycle receiver to confirm transport
// revocation. Disabled MITM needs no receiver; retain its existing validation.
func ValidateSubjectScanInterception(profile string, c scan.Config, mode InterceptionMode, transparent bool) error {
	if profile == constants.ProfileFastSandbox && c.Mode == "quarantine" && transparent && !mode.installReceiver {
		return fmt.Errorf("Fast Sandbox quarantine with transparent MITM requires credential-bound interception; use detect with all interception")
	}
	return nil
}

type subjectScanBinding struct {
	fence    subject.Fencing
	ip       netip.Addr
	gateway  netip.Addr
	since    time.Time
	detector *scandetection.Detector
	pending  *scandetection.Detection
	kernel   bool
	notified bool
}

// One bounded detector/pending result per admitted binding; no work or goroutine
// is allocated for unknown sources. The action gate serializes identity changes.
type subjectScanRuntime struct {
	mu        sync.Mutex
	cfg       scan.Config
	store     *subjectQuarantineStore
	isolated  map[subject.Subject]netip.Addr // A zero address retains isolation until the Subject rebinds.
	inputPort uint16
	bindings  map[subject.Subject]*subjectScanBinding
	wake      chan struct{}
	notices   chan events.ScanEvent
	send      func(context.Context, events.ScanEvent)
}

func newSubjectScan(c scan.Config, store *subjectQuarantineStore, restored map[subject.Subject]netip.Addr) *subjectScanRuntime {
	if c.Mode == "off" {
		return nil
	}
	q := &subjectScanRuntime{cfg: c, store: store, isolated: make(map[subject.Subject]netip.Addr), bindings: make(map[subject.Subject]*subjectScanBinding), wake: make(chan struct{}, 1), notices: make(chan events.ScanEvent, 64)}
	for s, ip := range restored {
		q.isolated[s] = ip
		q.bindings[s] = nil // Reserve capacity for this marker until replay or retirement.
	}
	telemetry.SetSubjectQuarantineActive(int64(len(restored)))
	return q
}

// Before replay, only Subjects that still own an address contribute nft elements.
func (q *subjectScanRuntime) restoredSlots() map[subject.Subject]netip.Addr {
	q.mu.Lock()
	defer q.mu.Unlock()
	slots := make(map[subject.Subject]netip.Addr)
	for s, ip := range q.isolated {
		if ip.IsValid() {
			slots[s] = ip
		}
	}
	return slots
}

func (q *subjectScanRuntime) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
func (q *subjectScanRuntime) isIsolated(s subject.Subject) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.isolated[s]
	return ok
}
func (q *subjectScanRuntime) persisted(s subject.Subject) (bool, error) { return q.isIsolated(s), nil }
func (q *subjectScanRuntime) registered(s subject.Subject, fence subject.Fencing, ip, gateway netip.Addr) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	previous, tracked := q.bindings[s]
	if previous != nil && previous.fence == fence && previous.ip == ip {
		return
	}
	if !tracked && len(q.bindings) >= fastSandboxRevisionMaxSubjects {
		log.Warnf("subject scan detector capacity exhausted")
		return
	}
	next := &subjectScanBinding{fence: fence, ip: ip, gateway: gateway.Unmap()}
	if previous != nil {
		next.pending, next.notified = previous.pending, previous.notified
	}
	q.bindings[s] = next
	q.signal()
}
func (q *subjectScanRuntime) setActive(s subject.Subject, active bool) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if b := q.bindings[s]; b != nil {
		if !active {
			b.since = time.Time{}
		} else if b.since.IsZero() {
			b.since = time.Now()
		}
	}
}
func (q *subjectScanRuntime) observe(srv *fastSandboxPolicyServer, p droptelemetry.Packet) {
	if q == nil || !p.HookKnown || (p.Hook != 2 && p.Hook != 1) || p.SampledAt.IsZero() || p.SampledAt.After(time.Now()) || !p.SrcIP.IsValid() || p.SrcIP.Zone() != "" || !droptelemetry.ValidReason(p.Reason) {
		return
	}
	// SubjectInputDeny and shared INPUT drops do not carry a trustworthy
	// pre-DNAT tuple. GatewayMITMDirect identifies the separate direct-access
	// drop after the terminal per-subject DNAT verdict; validate its endpoint.
	if p.Reason == droptelemetry.SubjectInputDeny || (p.Hook == 1 && p.Reason != droptelemetry.GatewayMITMDirect) || (p.Hook == 2 && p.Reason == droptelemetry.GatewayMITMDirect) {
		return
	}
	select {
	case srv.actionGate <- struct{}{}:
	default:
		return
	}
	defer func() { <-srv.actionGate }()
	s, ok := srv.reg.Resolve(subject.SubjectKey{SourceIP: p.SrcIP.Unmap()})
	if !ok {
		return
	}
	state, _ := srv.reg.Get(s)
	if state != subject.StateActive {
		return
	}
	fence, ok := srv.reg.Fence(s)
	if !ok {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, isolated := q.isolated[s]; isolated {
		return
	}
	b := q.bindings[s]
	if b == nil || b.fence != fence || b.ip != p.SrcIP.Unmap() || b.since.IsZero() || !p.SampledAt.After(b.since) || b.pending != nil || b.notified {
		return
	}
	if p.Hook == 1 && (p.Proto != "tcp" || q.inputPort == 0 || p.DstPort != q.inputPort || !b.gateway.IsValid() || p.DstIP.Unmap() != b.gateway) {
		return
	}
	if b.detector == nil {
		b.detector, _ = scandetection.New(q.cfg.Detector)
	}
	if ev := b.detector.Observe(p.SampledAt, p); ev != nil {
		b.pending = ev
		q.signal()
	}
}
func (q *subjectScanRuntime) run(ctx context.Context, srv *fastSandboxPolicyServer) {
	safego.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-q.notices:
				if q.send != nil {
					q.send(ctx, ev)
				}
			}
		}
	})
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.wake:
		case <-ticker.C:
		}
		srv.retrySubjectScanSuspensions()
		q.mu.Lock()
		pending := make(map[subject.Subject]*subjectScanBinding)
		for s, b := range q.bindings {
			if b != nil && b.pending != nil && !b.notified {
				pending[s] = b
			}
		}
		q.mu.Unlock()
		for s, b := range pending {
			release, err := srv.acquireAction(ctx)
			if err != nil {
				return
			}
			err = q.enforce(ctx, srv, s, b)
			release()
			if err != nil && ctx.Err() == nil {
				log.Warnf("subject %s scan containment pending: %v", s, err)
			}
		}
	}
}
func (q *subjectScanRuntime) enforce(ctx context.Context, srv *fastSandboxPolicyServer, s subject.Subject, b *subjectScanBinding) error {
	fence, ok := srv.reg.Fence(s)
	q.mu.Lock()
	if !ok || b == nil || fence != b.fence || q.bindings[s] != b || b.pending == nil || b.notified {
		q.mu.Unlock()
		return nil
	}
	ev := *b.pending
	apply := q.cfg.Mode == "quarantine" && !b.kernel
	if apply {
		q.isolated[s] = b.ip // Refuse locally even when persistence or nft needs retry.
	}
	q.mu.Unlock()
	if apply {
		if err := q.store.save(s, b.ip); err != nil {
			return err
		}
		applier, ok := srv.nft.(interface {
			Quarantine(context.Context, subject.Subject) error
		})
		if !ok {
			return fmt.Errorf("subject containment unavailable")
		}
		applyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := applier.Quarantine(applyCtx, s)
		cancel()
		if err != nil {
			return err
		}
		q.mu.Lock()
		b.kernel = true
		q.mu.Unlock()
	}
	event := "egress.scan_detected"
	if q.cfg.Mode == "quarantine" {
		if !srv.subjectScanSuspendConfirmed(s, b.fence) {
			return fmt.Errorf("subject transport suspension unconfirmed")
		}
		telemetry.SetSubjectQuarantineActive(q.count())
		telemetry.RecordSubjectQuarantine(string(ev.Trigger))
		event = "egress.quarantined"
	}
	q.mu.Lock()
	b.notified = true
	b.pending = nil
	q.mu.Unlock()
	evidence := make([]string, 0, len(ev.Evidence))
	for _, ep := range ev.Evidence {
		evidence = append(evidence, ep.String())
	}
	srv.mu.RLock()
	id := srv.subjSandbox[s]
	srv.mu.RUnlock()
	log.Logger.With(slogger.Field{Key: "opensandbox.event", Value: event}, slogger.Field{Key: "sandbox_id", Value: id}, slogger.Field{Key: "subject_id", Value: string(s)}, slogger.Field{Key: "profile", Value: "fast-sandbox"}, slogger.Field{Key: "trigger", Value: string(ev.Trigger)}, slogger.Field{Key: "evidence", Value: evidence}).Warnf("subject scan detection")
	select {
	case q.notices <- events.ScanEvent{Event: event, SandboxID: id, SubjectID: string(s), Profile: "fast-sandbox", Trigger: string(ev.Trigger), Evidence: evidence, Timestamp: ev.Timestamp}:
	default:
		log.Warnf("subject scan notification queue full")
	}
	return nil
}
func (q *subjectScanRuntime) count() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	var count int64
	for subj := range q.isolated {
		b := q.bindings[subj]
		if b == nil || b.pending == nil || b.kernel {
			count++
		}
	}
	return count
}

// Terminal removal/takeover must confirm marker deletion before acknowledging
// retirement; otherwise a restart could isolate an unrelated slot successor.
func (q *subjectScanRuntime) forget(s subject.Subject) {
	if q == nil {
		return
	}
	q.mu.Lock()
	delete(q.isolated, s)
	delete(q.bindings, s)
	q.mu.Unlock()
	telemetry.SetSubjectQuarantineActive(q.count())
}

// Called under the action gate, before registration. Covers persisted owners
// not yet replayed into the registry after egress restarted.
func (s *fastSandboxPolicyServer) prepareSubjectScanBinding(subj subject.Subject, ip netip.Addr) error {
	q := s.scan
	if q == nil {
		return nil
	}
	q.mu.Lock()
	var stale []subject.Subject
	for owner, held := range q.isolated {
		if owner != subj && held.IsValid() && held == ip.Unmap() {
			stale = append(stale, owner)
		}
	}
	q.mu.Unlock()
	for _, owner := range stale {
		// Registered owners retire inside RegisterAndEnforce's takeover callback.
		if _, registered := s.reg.Fence(owner); registered {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		err := s.removeSubjectRules(ctx, owner)
		cancel()
		if err != nil {
			return err
		}
		// Slot reuse before replay proves nothing about the old Subject's
		// lifetime. Persist its decision before releasing the address, and
		// keep the in-memory owner for retry if the kernel update fails.
		if err := q.store.detach(owner); err != nil {
			return err
		}
		if err := s.clearSubjectScanAddress(owner); err != nil {
			return err
		}
		q.mu.Lock()
		q.isolated[owner] = netip.Addr{}
		q.mu.Unlock()
	}
	return nil
}
func (q *subjectScanRuntime) configureDNS() error {
	if q == nil || q.cfg.Webhook == "" {
		return nil
	}
	// Pod-originated control traffic never matches a quarantined slot address.
	var dial func(context.Context, string, string) (net.Conn, error)
	var err error
	dial, err = scan.ControlDNS(q.cfg.Webhook, "/etc/hosts", "/etc/resolv.conf", nil)
	if err != nil {
		return err
	}
	q.send, err = events.NewScanWebhook(q.cfg.Webhook, dial)
	return err
}

type subjectScanSuspension struct {
	epoch               *fastSandboxSubjectEpoch
	registration        uint64
	confirmed           bool
	registerBeforeRetry bool
}

// All lifecycle IPC stays on the existing serial worker, outside business locks.
func (s *fastSandboxPolicyServer) queueSubjectScanSuspendLocked(subj subject.Subject) {
	d := s.subjectDrain
	if d == nil || d.current == nil || !s.scan.isIsolated(subj) {
		return
	}
	fence, ok := d.fences[subj]
	if !ok {
		return
	}
	target := mustSubjectTarget(subj, fence)
	if old, exists := d.scanSuspensions[subj]; exists && old.epoch == d.current && old.registration == d.registrations[subj] {
		if !old.registerBeforeRetry {
			return
		}
		// An absent receiver has not drained the slot. Register fences its
		// source address before the subsequent Suspend can confirm closure.
		ip := s.subjAtt[subj].IP
		if !ip.IsValid() {
			return
		}
		d.queue.push(fastSandboxSubjectIntent{subj: subj, fence: fence, target: target, epoch: d.current, registration: old.registration, sourceAddresses: []netip.Addr{ip}})
	}
	if d.scanSuspensions == nil {
		d.scanSuspensions = make(map[subject.Subject]subjectScanSuspension)
	}
	d.scanSuspensions[subj] = subjectScanSuspension{epoch: d.current, registration: d.registrations[subj]}
	d.dropInstallsLocked(target)
	d.authorityGenerations[subj]++
	delete(d.acked, subj)
	d.wakeACKWaitersLocked(subj)
	d.queue.push(fastSandboxSubjectIntent{subj: subj, fence: fence, target: target, suspend: true, scanSuspend: true, epoch: d.current, registration: d.registrations[subj]})
	d.signal()
}
func (s *fastSandboxPolicyServer) subjectScanSuspendConfirmed(subj subject.Subject, fence subject.Fencing) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.subjectDrain
	if d == nil {
		return true
	} // MITM disabled; all-mode quarantine is validated at startup.
	if !s.fenceMatchesLocked(subj, fence) || d.current == nil {
		return false
	}
	s.queueSubjectScanSuspendLocked(subj)
	state := d.scanSuspensions[subj]
	return state.epoch == d.current && state.registration == d.registrations[subj] && state.confirmed
}
func (s *fastSandboxPolicyServer) retrySubjectScanSuspensions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.subjectDrain; d != nil {
		for subj := range d.fences {
			s.queueSubjectScanSuspendLocked(subj)
		}
	}
}
func (q *subjectScanRuntime) updateAddress(subj subject.Subject, ip netip.Addr) error {
	if q == nil || !q.isIsolated(subj) {
		return nil
	}
	if err := q.store.save(subj, ip); err != nil {
		return err
	}
	q.mu.Lock()
	q.isolated[subj] = ip.Unmap()
	q.mu.Unlock()
	return nil
}

func (s *fastSandboxPolicyServer) clearSubjectScan(subj subject.Subject) error {
	q := s.scan
	if q == nil {
		return nil
	}
	if q.store != nil {
		if err := q.store.remove(subj); err != nil {
			return err
		}
	}
	if err := s.clearSubjectScanAddress(subj); err != nil {
		return err
	}
	q.forget(subj)
	return nil
}

func (s *fastSandboxPolicyServer) clearSubjectScanAddress(subj subject.Subject) error {
	if nft, ok := s.nft.(interface {
		ClearQuarantine(context.Context, subject.Subject) error
	}); ok {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		return nft.ClearQuarantine(ctx, subj)
	}
	return nil
}

func (s *fastSandboxPolicyServer) removeSubjectRules(ctx context.Context, subj subject.Subject) error {
	if s.scan.isIsolated(subj) {
		if nft, ok := s.nft.(interface {
			RemoveKeepingQuarantine(context.Context, subject.Subject) error
		}); ok {
			return nft.RemoveKeepingQuarantine(ctx, subj)
		}
	}
	return s.nft.Remove(ctx, subj)
}
