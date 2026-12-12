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
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// DomainPermissions separates DNS admission from the network permissions learned
// from its answer. Only Unrestricted may populate a whole-address allow set.
type DomainPermissions struct {
	Allowed      bool
	Unrestricted bool
	AllowPorts   []int
}

func isDomainRule(r EgressRule) bool {
	if r.targetKind == targetDomain {
		return true
	}
	if r.targetKind != 0 {
		return false
	}
	target := strings.TrimSpace(r.Target)
	if target == "" {
		return false
	}
	if _, err := netip.ParseAddr(target); err == nil {
		return false
	}
	if _, err := netip.ParsePrefix(target); err == nil {
		return false
	}
	return true
}

func (p *NetworkPolicy) hasIndexedDomainPorts() bool {
	if p == nil {
		return false
	}
	if p.domainIndex != nil {
		return len(p.domainIndex.scoped) != 0
	}
	return p.HasDomainPorts()
}

// HasDomainPorts reports whether DNS answers need TCP endpoint enforcement.
// It inspects Egress directly so both parsed policies and hand-constructed
// structs are checked without requiring re-indexing.
func (p *NetworkPolicy) HasDomainPorts() bool {
	if p == nil {
		return false
	}
	for _, r := range p.Egress {
		if len(r.Ports) != 0 && isDomainRule(r) {
			return true
		}
	}
	return false
}

// ValidateClassicDomainPorts bounds Classic port-scoped grants to TCP
// allow rules under a default-deny policy.
func (p *NetworkPolicy) ValidateClassicDomainPorts() error {
	if !p.HasDomainPorts() {
		return nil
	}
	defaultAction := strings.ToLower(strings.TrimSpace(p.DefaultAction))
	if defaultAction == "" {
		defaultAction = ActionDeny
	}
	if defaultAction != ActionDeny {
		return errors.New("domain targets with TCP ports require a default-deny policy")
	}
	for _, rule := range p.Egress {
		if len(rule.Ports) == 0 || !isDomainRule(rule) {
			continue
		}
		action := strings.ToLower(strings.TrimSpace(rule.Action))
		if action == "" {
			action = ActionDeny
		}
		if action != ActionAllow {
			return errors.New("only allow rules may combine domain targets with TCP ports")
		}
		if err := normalizePorts(rule.Ports); err != nil {
			return fmt.Errorf("egress target %q: %w", rule.Target, err)
		}
		if !isValidClassicDomainPattern(rule.Target) {
			return errors.New("domain targets with TCP ports must be ASCII FQDNs or leftmost wildcards")
		}
	}
	return nil
}

// isValidClassicDomainPattern accepts ASCII dotted FQDNs (e.g. api.example.com,
// db.internal) and leftmost wildcards over one or more valid ASCII DNS labels
// (e.g. *.example.com, *.internal), rejecting IP literals, dotless exact names,
// all-numeric TLDs, empty/malformed labels, and non-ASCII characters.
func isValidClassicDomainPattern(raw string) bool {
	if strings.IndexFunc(raw, func(r rune) bool { return r > 127 }) >= 0 {
		return false
	}
	pattern := normalizeDomainPattern(raw)
	if pattern == "" || len(pattern) > 253 {
		return false
	}
	wildcard := strings.HasPrefix(pattern, "*.")
	base := pattern
	if wildcard {
		base = strings.TrimPrefix(pattern, "*.")
		if len(base) == 0 || len(base) > 251 {
			return false
		}
	} else if !strings.Contains(base, ".") {
		return false
	}
	if _, err := netip.ParseAddr(base); err == nil {
		return false
	}
	var lastLabel string
	for _, label := range strings.Split(base, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
		lastLabel = label
	}
	allDigits := true
	for i := 0; i < len(lastLabel); i++ {
		if lastLabel[i] < '0' || lastLabel[i] > '9' {
			allDigits = false
			break
		}
	}
	return !allDigits
}

func (p *NetworkPolicy) matchPortlessDomainRule(domain string) (compiledDomainRule, bool) {
	if p.domainIndex != nil {
		return p.domainIndex.matchRule(domain)
	}
	return p.evaluateLinearRule(domain)
}

// DomainPermissions evaluates domain rules in declaration order: an unrestricted
// portless allow preceding any portless deny grants whole-address access;
// otherwise matching scoped allows declared before the first matching portless
// deny are unioned in declaration order.
func (p *NetworkPolicy) DomainPermissions(domain string) DomainPermissions {
	return p.domainPermissions(domain, true)
}

// DNS admission needs only the first matching scoped allow before any portless
// deny. Grant installation needs all matching ports in declaration order.
func (p *NetworkPolicy) domainPermissions(domain string, collectPorts bool) DomainPermissions {
	if p == nil {
		return DomainPermissions{}
	}
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	// Reject escaped DNS wire presentation labels (e.g. `x\.api.example.test`)
	// before either matcher on policies with domain-port rules so literal dots
	// inside a label can never be mistaken for label boundaries.
	if p.hasIndexedDomainPorts() && strings.IndexByte(domain, '\\') >= 0 {
		return DomainPermissions{}
	}
	portless, matched := p.matchPortlessDomainRule(domain)
	if matched && portless.action == ActionAllow {
		return DomainPermissions{Allowed: true, Unrestricted: true}
	}
	if !matched && p.DefaultAction == ActionAllow {
		return DomainPermissions{Allowed: true, Unrestricted: true}
	}
	limit := -1
	if matched {
		limit = portless.index
	}
	if p.domainIndex != nil {
		return p.domainIndex.scopedPermissions(domain, limit, collectPorts)
	}
	var ports domainPortUnion
	for i, r := range p.Egress {
		if limit >= 0 && i >= limit {
			break
		}
		if !isDomainRule(r) || r.Action != ActionAllow || len(r.Ports) == 0 || !r.matchesDomain(domain) {
			continue
		}
		if !collectPorts {
			return DomainPermissions{Allowed: true}
		}
		ports.add(r.Ports)
	}
	return DomainPermissions{Allowed: len(ports.ports) != 0, AllowPorts: ports.ports}
}

type domainPortUnion struct {
	ports []int
	seen  map[int]struct{}
}

func (u *domainPortUnion) add(ports []int) {
	if u.ports == nil {
		u.ports = make([]int, 0, len(ports))
	}
	if u.seen == nil {
		const linearLimit = 8
		if len(u.ports)+len(ports) <= linearLimit {
			for _, port := range ports {
				if !slices.Contains(u.ports, port) {
					u.ports = append(u.ports, port)
				}
			}
			return
		}
		u.seen = make(map[int]struct{}, len(u.ports)+len(ports))
		for _, port := range u.ports {
			u.seen[port] = struct{}{}
		}
	}
	for _, port := range ports {
		if _, seen := u.seen[port]; !seen {
			u.seen[port] = struct{}{}
			u.ports = append(u.ports, port)
		}
	}
}
