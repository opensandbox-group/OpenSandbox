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
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/revision"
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
	policyStable := s.policyCommitMu.TryRLock()
	if policyStable {
		defer s.policyCommitMu.RUnlock()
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
	if s.currentHTTPOriginsLocked(subj, source, fence) != origins {
		return nil
	}
	return origins
}

func (s *fastSandboxPolicyServer) currentHTTPOriginsLocked(subj subject.Subject, source netip.Addr, fence subject.Fencing) *dnsproxy.HTTPOrigins {
	d := s.subjectDrain
	if d == nil || !d.tlsAdmission {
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
	return d.originsForSubject(subj)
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

// Only the launched subject receiver may attest to socket-derived fields. The
// accepted timestamp is fixed at connection creation; a check on a later request
// never grants a new DNS association to an already-open connection.
type httpOriginCheck struct {
	Subject      subject.Subject   `json:"subjectKey"`
	Revision     revision.Identity `json:"revision"`
	Source       netip.Addr        `json:"source"`
	Destination  netip.AddrPort    `json:"destination"`
	AcceptedBoot int64             `json:"acceptedBootNanos"`
	Host         string            `json:"host"`
}

func (s *fastSandboxPolicyServer) permitsHTTPOrigin(pid int, authorization string, check httpOriginCheck) bool {
	if pid <= 0 || authorization == "" || !s.policyCommitMu.TryRLock() {
		return false
	}
	defer s.policyCommitMu.RUnlock()
	live, ok := s.reg.Resolve(subject.SubjectKey{SourceIP: check.Source})
	if !ok || live != check.Subject {
		return false
	}
	effective := s.reg.EffectivePolicy(live)
	if effective == nil || effective.Evaluate(check.Host) != policy.ActionAllow {
		return false
	}
	fence, registered := s.reg.Fence(live)
	if !registered || !s.mu.TryRLock() {
		return false
	}
	defer s.mu.RUnlock()
	origins := s.currentHTTPOriginsLocked(live, check.Source, fence)
	if origins == nil {
		return false
	}
	d := s.subjectDrain
	if d.current.proxyPID != pid || subtle.ConstantTimeCompare([]byte(authorization), []byte("Bearer "+d.current.handoff.SessionToken)) != 1 ||
		d.acked[live].identity != check.Revision {
		return false
	}
	return origins.AllowsAt(check.Destination, check.Host, check.AcceptedBoot)
}

func (s *fastSandboxPolicyServer) httpOriginHandler() http.Handler {
	slots := make(chan struct{}, 64)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(time.Second))
		defer controller.SetReadDeadline(time.Time{})
		body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		body.DisallowUnknownFields()
		var check httpOriginCheck
		if body.Decode(&check) != nil || body.Decode(&struct{}{}) != io.EOF ||
			!s.permitsHTTPOrigin(credentialvault.ActiveSocketPeerPID(r.Context()), r.Header.Get("Authorization"), check) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
