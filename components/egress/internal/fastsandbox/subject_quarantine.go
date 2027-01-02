// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package fastsandbox

import (
	"context"
	"net/netip"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/observability/telemetry"
)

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
	// Forget the owner only after both durable and kernel retirement succeed.
	q.mu.Lock()
	delete(q.isolated, subj)
	delete(q.bindings, subj)
	q.mu.Unlock()
	telemetry.SetSubjectQuarantineActive(q.count())
	return nil
}

func (s *fastSandboxPolicyServer) clearSubjectScanAddress(subj subject.Subject) error {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	return s.nft.ClearQuarantine(ctx, subj)
}

func (s *fastSandboxPolicyServer) removeSubjectRules(ctx context.Context, subj subject.Subject) error {
	if s.scan.isIsolated(subj) {
		return s.nft.RemoveKeepingQuarantine(ctx, subj)
	}
	return s.nft.Remove(ctx, subj)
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
	if d == nil { // MITM disabled. All-mode quarantine is rejected at startup.
		return true
	}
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

func (d *fastSandboxSubjectDrain) recordScanSuspendLocked(intent fastSandboxSubjectIntent, outcome string, err error) {
	current, ok := d.scanSuspensions[intent.subj]
	if !ok || current.epoch != d.current || current.registration != intent.registration {
		return
	}
	switch outcome {
	case "suspended":
		current.confirmed = err == nil
	case "subject_unknown":
		current.registerBeforeRetry = true
	case "subject_generation_mismatch":
		// Rebind or child replacement will install a fresh registration.
		d.degradeLocked(outcome)
		return
	default:
		delete(d.scanSuspensions, intent.subj)
		return
	}
	d.scanSuspensions[intent.subj] = current
}
