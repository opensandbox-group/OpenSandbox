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
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// policyVerdictResponse is the wire form of GET /policy/verdict.
type policyVerdictResponse struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

// handlePolicyVerdict serves GET /policy/verdict?ip=<dst>&port=<p>&host=<name>
// (host may repeat: SNI and a recorded HTTP Host), the single-source-of-truth
// dial verdict for the mesh-compat MITM policy verdict addon
// (mitmscripts/policy_verdict.py). Under mesh compat the mesh's outbound
// REDIRECT rewrites mitmproxy's upstream dials to 127.0.0.1:<mesh outbound
// port> before the egress nft filter chain runs, so the addon asks this
// endpoint — the Go policy engine itself — about every upstream dial instead
// of keeping its own policy copy: the evaluation uses the engine's current
// effective policy (operator deny.always / allow.always / reachable-ports
// floor merged ahead of the user policy, exactly MergeAlwaysOverlay), binds
// domain-rule allows to the DNS proxy's actual lease state (never a fresh
// lookup), and falls to defaultAction for unmatched dials — so POST/PATCH
// updates and overlay reloads apply to MITM legs the moment they commit.
//
// The endpoint is loopback-only on top of the usual token auth: it exists for
// the local mitmdump child, and verdicts would leak policy contents.
func (s *policyServer) handlePolicyVerdict(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !isLoopbackRequest(r) {
		http.Error(w, "policy verdicts are served on loopback only", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	query := r.URL.Query()
	port, err := strconv.Atoi(strings.TrimSpace(query.Get("port")))
	if err != nil || port < 1 || port > 65535 {
		http.Error(w, "invalid port: must be 1-65535", http.StatusBadRequest)
		return
	}
	var addr netip.Addr
	if raw := strings.TrimSpace(query.Get("ip")); raw != "" {
		addr, err = netip.ParseAddr(raw)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid ip %q", raw), http.StatusBadRequest)
			return
		}
		addr = addr.Unmap()
	}
	var names []string
	for _, raw := range query["host"] {
		name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
		if name == "" {
			continue
		}
		if _, err := netip.ParseAddr(name); err == nil {
			// An IP-literal identity must ride the ip parameter so it meets the
			// IP rules; accepting it as a name would dodge them.
			http.Error(w, fmt.Sprintf("host %q must be a DNS name, not an IP literal", raw), http.StatusBadRequest)
			return
		}
		names = append(names, name)
	}
	if !addr.IsValid() && len(names) == 0 {
		http.Error(w, "at least one of ip or host is required", http.StatusBadRequest)
		return
	}

	action, reason := s.dialVerdict(addr, names, port)
	writeJSON(w, http.StatusOK, policyVerdictResponse{Action: action, Reason: reason})
}

// dialVerdict evaluates one upstream dial against the current effective policy
// with the nft chain's precedence: a deny on any identity refuses (every deny
// bucket renders before every allow bucket — the reachable-ports floor is such
// a deny), an IP/port-rule allow passes, a domain-rule allow passes only when
// the dial address holds an active DNS-proxy lease for that name, and an
// unmatched dial falls to defaultAction.
//
// Read consistency matches handleGet: the proxy policy and always overlay are
// each internally synchronized, and s.mu is deliberately not taken — a dial
// verdict must not queue behind a 30s nftables apply.
func (s *policyServer) dialVerdict(addr netip.Addr, names []string, port int) (action, reason string) {
	pol := s.effectivePolicy()

	ipIdentity := "port rule"
	if addr.IsValid() {
		ipIdentity = fmt.Sprintf("ip rule for %s", addr)
	}
	ipAction, ipMatched := pol.AddrPortRuleAction(addr, port)
	if ipMatched && ipAction == policy.ActionDeny {
		return policy.ActionDeny, ipIdentity
	}
	var allowNames []string
	for _, name := range names {
		domainAction, matched := pol.DomainRuleAction(name)
		if !matched {
			continue
		}
		if domainAction == policy.ActionDeny {
			return policy.ActionDeny, fmt.Sprintf("domain rule for %s", name)
		}
		allowNames = append(allowNames, name)
	}
	if ipMatched {
		return policy.ActionAllow, ipIdentity
	}
	if len(allowNames) > 0 {
		if !addr.IsValid() {
			// Hostname dial: mitmproxy resolves the name through the egress DNS
			// proxy, which evaluates the same policy and feeds the leases.
			return policy.ActionAllow, fmt.Sprintf("domain rule for %s", allowNames[0])
		}
		if pol.DefaultAction == policy.ActionAllow {
			// Lease binding mirrors the dyn-set gating of a default-deny nft
			// chain; a default-allow chain passes unmatched destinations anyway
			// (and tracks no leases), so binding would add nothing here.
			return policy.ActionAllow, fmt.Sprintf("domain rule for %s", allowNames[0])
		}
		if s.domainLeaseActive == nil {
			return policy.ActionDeny, fmt.Sprintf(
				"domain allow for %s cannot be bound to %s: no DNS lease bookkeeping under this enforcement mode (fail closed)",
				allowNames[0], addr)
		}
		for _, name := range allowNames {
			if s.domainLeaseActive(name, addr) {
				return policy.ActionAllow, fmt.Sprintf("domain rule for %s bound to %s", name, addr)
			}
		}
		return policy.ActionDeny, fmt.Sprintf(
			"domain allow not bound to the dial address (%s holds no active DNS lease for %s)",
			addr, strings.Join(allowNames, ", "))
	}
	if pol.DefaultAction == policy.ActionAllow {
		return policy.ActionAllow, "defaultAction (no matching rule)"
	}
	return policy.ActionDeny, "defaultAction (no matching rule)"
}
