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
	// DNS must not wait behind filesystem or packet-policy mutations. If a
	// transition is in progress this query can still receive its ordinary
	// policy-approved DNS answer without acquiring destination evidence.
	if !s.policyCommitMu.TryRLock() {
		return nil
	}
	defer s.policyCommitMu.RUnlock()
	live, ok := s.reg.Resolve(subject.SubjectKey{SourceIP: source})
	if !ok || live != subj || effective == nil || s.reg.EffectivePolicy(subj) != effective {
		return nil
	}

	fence, registered := s.reg.Fence(subj)
	if !registered {
		return nil
	}
	if !s.mu.TryRLock() {
		return nil
	}
	defer s.mu.RUnlock()
	d := s.subjectDrain
	if d == nil || !d.tlsAdmission || d.httpOrigins[subj] == nil {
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
	return d.httpOrigins[subj]
}

// Revoke held DNS query and connection handles before replacing an ACK.
func (d *fastSandboxSubjectDrain) revokeHTTPOriginsLocked(subj subject.Subject) {
	if origins := d.httpOrigins[subj]; origins != nil {
		origins.Revoke()
		delete(d.httpOrigins, subj)
	}
}

func (d *fastSandboxSubjectDrain) discardACKLocked(subj subject.Subject) {
	d.revokeHTTPOriginsLocked(subj)
	delete(d.acked, subj)
}

func (d *fastSandboxSubjectDrain) revokeAllHTTPOriginsLocked() {
	for subj := range d.httpOrigins {
		d.revokeHTTPOriginsLocked(subj)
	}
}

func (d *fastSandboxSubjectDrain) replaceHTTPOriginsLocked(subj subject.Subject) {
	if origins := d.httpOrigins[subj]; origins != nil {
		origins.Revoke()
		d.httpOrigins[subj] = dnsproxy.NewHTTPOrigins()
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
	for subj := range d.httpOrigins {
		d.replaceHTTPOriginsLocked(subj)
	}
}
