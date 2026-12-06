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

package policy

import (
	"net/netip"
	"strings"
)

// AddrPortRuleAction evaluates the policy's IP/CIDR/port-only rules for one
// dial to addr:port, without applying DefaultAction. Any matching deny —
// port-scoped or plain — wins over any allow regardless of declaration order,
// matching the sidecar nftables chain where every deny bucket renders before
// every allow bucket (see PortScopedRules and EvaluateIP). Port-only rules
// (empty target) match every destination, including dials whose address is
// unknown (invalid addr, e.g. a hostname dial). Domain rules are not visible
// here; see DomainRuleAction. matched reports whether any rule applied.
func (p *NetworkPolicy) AddrPortRuleAction(addr netip.Addr, port int) (action string, matched bool) {
	if p == nil {
		return "", false
	}
	if addr.IsValid() {
		addr = addr.Unmap()
	}
	allowed := false
	for i := range p.Egress {
		r := &p.Egress[i]
		if r.targetKind != targetIP && r.targetKind != targetCIDR && r.targetKind != targetPortOnly {
			continue
		}
		if !rulePortApplies(r, port) {
			continue
		}
		if r.targetKind != targetPortOnly && !(addr.IsValid() && r.matchesAddr(addr)) {
			continue
		}
		if r.Action == ActionDeny {
			return ActionDeny, true
		}
		if r.Action == ActionAllow {
			allowed = true
		}
	}
	if allowed {
		return ActionAllow, true
	}
	return "", false
}

// rulePortApplies reports whether port falls inside the rule's Ports list or
// PortRanges intervals; a rule with neither is not port-scoped and applies to
// every port.
func rulePortApplies(r *EgressRule, port int) bool {
	if len(r.Ports) == 0 && len(r.PortRanges) == 0 {
		return true
	}
	for _, p := range r.Ports {
		if p == port {
			return true
		}
	}
	for _, rg := range r.PortRanges {
		if rg.Contains(port) {
			return true
		}
	}
	return false
}

// DomainRuleAction evaluates the policy's domain rules for name without
// applying DefaultAction: the first matching domain rule wins, exactly like
// Evaluate. matched reports whether any domain rule applied.
func (p *NetworkPolicy) DomainRuleAction(name string) (action string, matched bool) {
	if p == nil {
		return "", false
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if p.domainIndex != nil {
		action, ok := p.domainIndex.match(name)
		if !ok {
			return "", false
		}
		if action == "" {
			action = ActionDeny
		}
		return action, true
	}
	// Keep compatibility for policies built manually without ParsePolicy/ensureDefaults.
	return p.evaluateLinear(name)
}
