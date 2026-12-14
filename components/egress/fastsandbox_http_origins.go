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

package main

import (
	"net/netip"

	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
)

// A DNS query is associated with the source's current published registration
// and decision before it is sent upstream. A query that outlives a mutation
// holds a revoked scope and cannot populate the successor.
func (s *fastSandboxPolicyServer) httpOriginsForDNS(subj subject.Subject, source netip.Addr, effective *policy.NetworkPolicy) *dnsproxy.HTTPOrigins {
	d := s.subjectDrain // attached before DNS starts
	if d == nil {
		return nil
	}
	origins := d.originsForSubject(subj)
	if origins == nil {
		return nil
	}
	// A busy writer prevents a new grant, but a delivered DNS reply still
	// needs to withdraw earlier addresses and mark shared addresses ambiguous.
	unlockCommit, policyStable := s.tryRLockSubjectCommit(subj)
	if policyStable {
		defer unlockCommit()
	}
	live, ok := s.reg.Resolve(subject.SubjectKey{SourceIP: source})
	if !ok || live != subj || effective == nil || s.reg.EffectivePolicy(subj) != effective {
		return nil
	}

	fence, registered := s.reg.Fence(subj)
	if !registered {
		return nil
	}
	if !policyStable || !s.mu.TryRLock() {
		return origins.WithdrawalsOnly()
	}
	defer s.mu.RUnlock()
	if d.originsForSubject(subj) != origins {
		return nil
	}
	if s.subjectRebindingLocked(subj) || s.vaultRecoveryActive() || s.policyRecovery.Load() != nil {
		return nil
	}
	if pol := s.policies[subj]; pol != nil && pol.degraded != "" {
		return nil
	}
	if s.subjAtt[subj].IP.Unmap() != source.Unmap() || !s.subjectSnapshotAcknowledgedLocked(subj, fence) {
		return nil
	}
	return origins
}

func (d *fastSandboxSubjectDrain) originsForSubject(subj subject.Subject) *dnsproxy.HTTPOrigins {
	value, ok := d.httpOrigins.Load(subj)
	if !ok {
		return nil
	}
	return value.(*dnsproxy.HTTPOrigins)
}

// Revoke held DNS query and connection handles before replacing an ACK.
func (d *fastSandboxSubjectDrain) revokeHTTPOriginsLocked(subj subject.Subject) {
	if origins := d.originsForSubject(subj); origins != nil {
		origins.Revoke()
		d.httpOrigins.Delete(subj)
	}
}

func (d *fastSandboxSubjectDrain) discardACKLocked(subj subject.Subject) {
	d.revokeHTTPOriginsLocked(subj)
	delete(d.acked, subj)
}

func (d *fastSandboxSubjectDrain) revokeAllHTTPOriginsLocked() {
	d.httpOrigins.Range(func(key, _ any) bool {
		d.revokeHTTPOriginsLocked(key.(subject.Subject))
		return true
	})
}

func (d *fastSandboxSubjectDrain) replaceHTTPOriginsLocked(subj subject.Subject) {
	if origins := d.originsForSubject(subj); origins != nil {
		origins.Revoke()
		d.httpOrigins.Store(subj, dnsproxy.NewHTTPOrigins())
	}
}

func (s *fastSandboxPolicyServer) replaceHTTPOrigins(subj subject.Subject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subjectDrain != nil {
		s.subjectDrain.replaceHTTPOriginsLocked(subj)
	}
}

// The effective overlay changes independently of the public policy and Vault
// revisions. Preserve installed decision receipts but replace all DNS scopes.
func (s *fastSandboxPolicyServer) replaceOverlayHTTPOrigins() {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.subjectDrain
	if d == nil {
		return
	}
	d.httpOrigins.Range(func(key, _ any) bool {
		d.replaceHTTPOriginsLocked(key.(subject.Subject))
		return true
	})
}
