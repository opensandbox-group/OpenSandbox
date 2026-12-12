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
	"strings"

	"github.com/alibaba/opensandbox/egress/pkg/hostselector"
)

// AllowsEntireHostSelector conservatively proves portless domain coverage
// for a credential selector. A scoped rule can admit a DNS lookup, but cannot
// on its own authorize a binding whose destination port has not been checked.
// A wildcard proof requires a covering allow (or default allow) and no earlier
// unshadowed overlapping deny. Several narrower selectors are not treated as
// exhaustive coverage, even at the maximum DNS length; this may reject a safe
// candidate but cannot authorize a denied member of its selector.
func (p *NetworkPolicy) AllowsEntireHostSelector(host string) bool {
	if p == nil {
		return false
	}
	if _, err := hostselector.ParseCanonical(host); err != nil {
		return false
	}
	if !strings.HasPrefix(host, "*.") {
		if rule, ok := p.evaluateLinearRule(strings.ToLower(strings.TrimSuffix(host, "."))); ok {
			return rule.action == ActionAllow
		}
		return p.DefaultAction == ActionAllow
	}
	var allowed []string
	for _, rule := range p.Egress {
		if !isDomainRule(rule) || len(rule.Ports) != 0 {
			continue
		}
		// Match compileDomainIndex exactly. In particular, Unicode is not
		// converted to an ASCII A-label.
		target := normalizeDomainPattern(rule.Target)
		overlap, ok := selectorIntersection(host, target)
		if !ok {
			continue
		}
		if rule.Action == ActionAllow {
			if selectorContains(target, host) {
				return true
			}
			allowed = append(allowed, target)
			continue
		}
		shadowed := false
		for _, earlier := range allowed {
			if selectorContains(earlier, overlap) {
				shadowed = true
				break
			}
		}
		if !shadowed {
			return false
		}
	}
	return p.DefaultAction == ActionAllow
}

// Domain selector sets are nested or disjoint. These helpers intentionally
// also support policy suffixes such as *.com, unlike credential selectors.
func selectorContains(outer, inner string) bool {
	if outer == inner {
		return true
	}
	if !strings.HasPrefix(outer, "*.") {
		return false
	}
	suffix := strings.TrimPrefix(outer, "*")
	if strings.HasPrefix(inner, "*.") {
		inner = strings.TrimPrefix(inner, "*.")
	}
	return strings.HasSuffix(inner, suffix)
}

func selectorIntersection(a, b string) (string, bool) {
	if selectorContains(a, b) {
		return b, true
	}
	if selectorContains(b, a) {
		return a, true
	}
	return "", false
}
