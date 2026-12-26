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
	q := &subjectScanRuntime{
		cfg: c, store: store,
		isolated: make(map[subject.Subject]netip.Addr),
		bindings: make(map[subject.Subject]*subjectScanBinding),
		wake:     make(chan struct{}, 1), notices: make(chan events.ScanEvent, 64),
	}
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
	if q == nil || !p.HookKnown || p.SampledAt.IsZero() || p.SampledAt.After(time.Now()) ||
		!p.SrcIP.IsValid() || p.SrcIP.Zone() != "" || !droptelemetry.ValidReason(p.Reason) {
		return
	}
	// SubjectInputDeny and shared INPUT drops do not carry a trustworthy
	// pre-DNAT tuple. GatewayMITMDirect identifies the separate direct-access
	// drop after the terminal per-subject DNAT verdict; validate its endpoint.
	direct := p.Hook == droptelemetry.HookInput && p.Reason == droptelemetry.GatewayMITMDirect
	forward := p.Hook == droptelemetry.HookForward && p.Reason != droptelemetry.SubjectInputDeny && p.Reason != droptelemetry.GatewayMITMDirect
	if !direct && !forward {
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
	if direct && (p.Proto != "tcp" || q.inputPort == 0 || p.DstPort != q.inputPort || !b.gateway.IsValid() || p.DstIP.Unmap() != b.gateway) {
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
		applyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := srv.nft.Quarantine(applyCtx, s)
		cancel()
		if err != nil {
			return err
		}
		q.mu.Lock()
		b.kernel = true
		q.mu.Unlock()
	}
	if q.cfg.Mode == "quarantine" {
		if !srv.subjectScanSuspendConfirmed(s, b.fence) {
			return fmt.Errorf("subject transport suspension unconfirmed")
		}
		telemetry.SetSubjectQuarantineActive(q.count())
		telemetry.RecordSubjectQuarantine(string(ev.Trigger))
	}
	q.mu.Lock()
	b.notified = true
	b.pending = nil
	q.mu.Unlock()
	srv.mu.RLock()
	id := srv.subjSandbox[s]
	srv.mu.RUnlock()
	notice := q.cfg.Event(ev, constants.ProfileFastSandbox, id, string(s))
	log.Logger.With(slogger.Field{Key: "opensandbox.event", Value: notice.Event}, slogger.Field{Key: "sandbox_id", Value: id}, slogger.Field{Key: "subject_id", Value: notice.SubjectID}, slogger.Field{Key: "profile", Value: notice.Profile}, slogger.Field{Key: "trigger", Value: notice.Trigger}, slogger.Field{Key: "evidence", Value: notice.Evidence}).Warnf("subject scan detection")
	select {
	case q.notices <- notice:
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

func (q *subjectScanRuntime) updateAddress(subj subject.Subject, ip netip.Addr) error {
	if !q.isIsolated(subj) {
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

func (q *subjectScanRuntime) configureDNS() error {
	if q == nil || q.cfg.Webhook == "" {
		return nil
	}
	// Pod-originated control traffic never matches a quarantined slot address.
	dial, err := scan.ControlDNS(q.cfg.Webhook, constants.SystemHostsPath, constants.SystemResolvPath, nil)
	if err != nil {
		return err
	}
	q.send, err = events.NewScanWebhook(q.cfg.Webhook, dial)
	return err
}
